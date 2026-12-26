package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// SceneSpec 是 Planner 输出并存入 scene_jobs.script 的结构化分镜契约。
type SceneSpec struct {
	SceneIdx          int      `json:"scene_idx"`
	Title             string   `json:"title"`
	Narration         string   `json:"narration"`
	VisualPlan        string   `json:"visual_plan"`
	TargetDurationSec int      `json:"target_duration_sec"`
	RetrievalQueries  []string `json:"retrieval_queries"`
	GroundTruthSteps  []string `json:"ground_truth_steps,omitempty"`
}

// Plan 表示 Planner 为一个科普主题产出的完整分镜方案。
type Plan struct {
	Topic   string      `json:"topic"`
	Title   string      `json:"title"`
	Summary string      `json:"summary"`
	Scenes  []SceneSpec `json:"scenes"`
}

// PlanRequest 描述 Planner 的输入参数。
type PlanRequest struct {
	TaskID    string
	Topic     string
	MaxScenes int // 可选：<=0 时默认 3~4 个分镜；传 1 可用于 S4 单分镜快速验证
}

// PlanResult 返回解析校验后的 Plan 及模型消耗信息。
type PlanResult struct {
	Plan  *Plan
	Usage ChatResponse
}

// Planner 负责将用户科普主题拆解为带真值轨迹与检索词的结构化分镜列表。
type Planner struct {
	llm ChatCompleter
}

func NewPlanner(llm ChatCompleter) *Planner {
	return &Planner{llm: llm}
}

const plannerSystemPrompt = `你是资深科普动画导演兼算法/数理教研专家，负责把用户的科普主题拆解为可直接用 Manim Community Edition (v0.22+) 实现的结构化分镜 JSON。

【硬性要求】
1. 必须且仅输出合法 JSON 对象，不要包含额外解释文字。
2. 画面布局必须遵守 Manim 16:9 安全区（X: [-6.8, 6.8], Y: [-3.7, 3.7]），每个分镜元素克制、层次清晰、留足间距，避免文字密集堆叠。
3. 凡涉及算法演示、数学推导或物理数值变化，必须在 ground_truth_steps 中写出精确的中间状态/数值真值（例如排序每轮数组快照、方程化简每一步），防止动画逻辑算错。
4. retrieval_queries 给出 2~4 个精准英文 ManimCE API 或避坑检索关键词（如 "MathTex font", "VGroup arrange", "NumberPlane axes"），用于从经验库召回避坑规则。
5. narration 使用清晰精炼的中文科普旁白；target_duration_sec 为每个分镜合理的目标时长（整数秒，通常 8~20 秒）。

【输出 JSON 结构】
{
  "title": "视频总标题",
  "summary": "一句话概括整部视频的讲解主线",
  "scenes": [
    {
      "scene_idx": 1,
      "title": "分镜标题",
      "narration": "中文旁白讲解词",
      "visual_plan": "具体的画面布局、坐标区域、颜色与动画过渡规划",
      "target_duration_sec": 12,
      "retrieval_queries": ["Text Noto Sans CJK SC", "VGroup arrange"],
      "ground_truth_steps": ["初始数组: [5, 3, 8, 1]", "第1步交换后: [3, 5, 8, 1]"]
    }
  ]
}`

// Plan 调用强 LLM 产出结构化分镜列表。
func (p *Planner) Plan(ctx context.Context, req PlanRequest) (*PlanResult, error) {
	if p == nil || p.llm == nil {
		return nil, errors.New("Planner 未初始化 LLM 客户端")
	}
	topic := strings.TrimSpace(req.Topic)
	if topic == "" {
		return nil, errors.New("科普主题不能为空")
	}

	sceneCountHint := "请拆分为 3 到 4 个逻辑连贯的分镜。"
	if req.MaxScenes == 1 {
		sceneCountHint = "本次只需输出 1 个完整精炼的核心演示分镜（scenes 数组长度为 1），覆盖核心原理与可视化动画。"
	} else if req.MaxScenes > 1 {
		sceneCountHint = fmt.Sprintf("请拆分为不超过 %d 个逻辑连贯的分镜。", req.MaxScenes)
	}

	userPrompt := fmt.Sprintf("科普主题：%s\n%s\n请严格按照指定 JSON 结构输出。", topic, sceneCountHint)

	resp, err := p.llm.Chat(ctx, ChatRequest{
		Tier: TierStrong,
		Messages: []Message{
			{Role: "system", Content: plannerSystemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature: Float64Ptr(0.2),
		JSONMode:    true,
		AgentRole:   "planner",
		TaskID:      req.TaskID,
	})
	if err != nil {
		return nil, fmt.Errorf("Planner 调用模型失败: %w", err)
	}

	plan, err := ParsePlanJSON(topic, resp.Content, req.MaxScenes)
	if err != nil {
		return nil, err
	}

	return &PlanResult{
		Plan:  plan,
		Usage: *resp,
	}, nil
}

// ParsePlanJSON 从模型响应（兼容 Markdown ```json 围栏）中提取并归一化 Plan。
func ParsePlanJSON(topic, raw string, maxScenes int) (*Plan, error) {
	jsonText, err := ExtractJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("提取 Planner JSON 失败: %w", err)
	}

	var plan Plan
	if err := json.Unmarshal([]byte(jsonText), &plan); err != nil {
		return nil, fmt.Errorf("反序列化 Planner JSON 失败: %w", err)
	}

	if len(plan.Scenes) == 0 {
		return nil, errors.New("Planner 返回的 scenes 列表为空")
	}
	if maxScenes > 0 && len(plan.Scenes) > maxScenes {
		plan.Scenes = plan.Scenes[:maxScenes]
	}

	plan.Topic = strings.TrimSpace(topic)
	if strings.TrimSpace(plan.Title) == "" {
		plan.Title = plan.Topic
	}

	for i := range plan.Scenes {
		s := &plan.Scenes[i]
		s.SceneIdx = i + 1
		s.Title = strings.TrimSpace(s.Title)
		s.Narration = strings.TrimSpace(s.Narration)
		s.VisualPlan = strings.TrimSpace(s.VisualPlan)
		if s.Title == "" {
			s.Title = fmt.Sprintf("分镜 %d", s.SceneIdx)
		}
		if s.VisualPlan == "" {
			return nil, fmt.Errorf("分镜 %d 缺少 visual_plan", s.SceneIdx)
		}
		if s.TargetDurationSec < 5 {
			s.TargetDurationSec = 10
		} else if s.TargetDurationSec > 35 {
			s.TargetDurationSec = 35
		}
	}

	return &plan, nil
}

var fencedJSONRe = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")

// ExtractJSON 从可能包含 Markdown 围栏或前后说明文字的输出中提取首个完整 JSON 对象。
func ExtractJSON(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("响应内容为空")
	}
	if m := fencedJSONRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		return strings.TrimSpace(m[1]), nil
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		return strings.TrimSpace(trimmed[start : end+1]), nil
	}
	return "", errors.New("未在响应中找到 JSON 对象")
}
