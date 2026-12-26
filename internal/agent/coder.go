package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/afspero/agent-manim/internal/sandbox"
)

// MemorySnippet 表示检索并经精排后注入 Coder/Repair 上下文的长期经验条目。
type MemorySnippet struct {
	ID      int64
	MemType string // ANTI_PATTERN / SKILL / API_DOC
	Title   string
	Content string
}

// CoderRequest 描述单分镜代码生成请求。
type CoderRequest struct {
	TaskID      string
	PlanSummary string
	Scene       SceneSpec
	Memories    []MemorySnippet
	Tier        ModelTier // 默认 TierStrong；简单分镜可由 Jev 路由为 TierLight
}

// CoderResult 返回提取后的 Python 代码、入口 Scene 类名与模型用量。
type CoderResult struct {
	Code      string
	SceneName string
	Usage     ChatResponse
}

// Coder 负责根据结构化 SceneSpec 与历史避坑记忆生成可运行的 ManimCE v0.22 代码。
type Coder struct {
	llm ChatCompleter
}

func NewCoder(llm ChatCompleter) *Coder {
	return &Coder{llm: llm}
}

const manimCodingSystemPrompt = `你是精通 Manim Community Edition (v0.22+) 的科普动画工程师。请根据给定的分镜契约编写完整、可直接运行的 Python 脚本。

【绝对必须遵守的 ManimCE v0.22 编码铁律】
1. 只输出一个 ` + "```python ... ```" + ` 代码块，不要输出额外解释。代码顶部写 from manim import *，且只定义一个继承自 Scene（或 ThreeDScene）的主类 class MainScene(Scene):。
2. 中文字体规范：
   - 凡包含中文的 Text 必须显式传 font="Noto Sans CJK SC"，例如 Text("快速排序", font="Noto Sans CJK SC", font_size=36)。
   - MathTex 与 Tex 绝对禁止传 font 参数，且绝对禁止在 MathTex/Tex 内写中文！中英公式混排必须拆成 Text(...) 与 MathTex(...) 后用 VGroup(...).arrange(RIGHT, buff=0.2) 组合。
3. 画布安全区与防重叠规范（16:9 画布安全区为 X: [-6.8, 6.8], Y: [-3.7, 3.7]）：
   - 顶部标题用 .to_edge(UP, buff=0.4)，长文本务必控制字号（24~40）或调用 .scale_to_fit_width(12.0) 防止左右出界。
   - 所有并列或上下排列的元素优先使用 VGroup.arrange(..., buff=0.45) 或 .next_to(ref, DOWN, buff=0.45)，禁止随意硬编码重叠坐标。
   - 画面切换到下一小节时，先 self.play(FadeOut(...)) 清退旧元素，防止新旧文字叠在一起。
4. API 兼容性规范：
   - 使用 Create() / FadeIn() / Write() / Transform() / ReplacementTransform()，严禁使用旧版废弃的 ShowCreation()、TextMobject()、TexMobject()、GraphScene。
   - 不要调用外部文件、网络请求或系统命令（沙箱无网且会拦截危险调用）。
   - 动画结尾至少留 self.wait(1) 方便观看。`

// Generate 为单个分镜生成 ManimCE Python 脚本。
func (c *Coder) Generate(ctx context.Context, req CoderRequest) (*CoderResult, error) {
	if c == nil || c.llm == nil {
		return nil, errors.New("Coder 未初始化 LLM 客户端")
	}
	if strings.TrimSpace(req.Scene.VisualPlan) == "" && strings.TrimSpace(req.Scene.Narration) == "" {
		return nil, errors.New("分镜内容为空，无法生成代码")
	}

	tier := req.Tier
	if tier == "" {
		tier = TierStrong
	}
	sceneIdx := req.Scene.SceneIdx

	userPrompt := buildCoderUserPrompt(req)
	resp, err := c.llm.Chat(ctx, ChatRequest{
		Tier: tier,
		Messages: []Message{
			{Role: "system", Content: manimCodingSystemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature: Float64Ptr(0.2),
		AgentRole:   "coder",
		TaskID:      req.TaskID,
		SceneIdx:    &sceneIdx,
	})
	if err != nil {
		return nil, fmt.Errorf("Coder 调用模型失败: %w", err)
	}

	code, err := ExtractPythonCode(resp.Content)
	if err != nil {
		return nil, err
	}

	return &CoderResult{
		Code:      code,
		SceneName: sandbox.ExtractSceneClass(code),
		Usage:     *resp,
	}, nil
}

func buildCoderUserPrompt(req CoderRequest) string {
	var b strings.Builder

	if strings.TrimSpace(req.PlanSummary) != "" {
		b.WriteString("【整片主题大纲】\n")
		b.WriteString(strings.TrimSpace(req.PlanSummary))
		b.WriteString("\n\n")
	}

	if len(req.Memories) > 0 {
		b.WriteString("【历史避坑规则与可复用模板（务必遵守）】\n")
		for i, m := range req.Memories {
			fmt.Fprintf(&b, "%d. [%s] %s\n%s\n", i+1, m.MemType, strings.TrimSpace(m.Title), strings.TrimSpace(m.Content))
		}
		b.WriteString("\n")
	}

	s := req.Scene
	b.WriteString("【当前分镜任务】\n")
	fmt.Fprintf(&b, "- 分镜序号: %d\n", s.SceneIdx)
	fmt.Fprintf(&b, "- 分镜标题: %s\n", s.Title)
	if s.TargetDurationSec > 0 {
		fmt.Fprintf(&b, "- 目标时长: 约 %d 秒（请合理分配 play run_time 与 wait）\n", s.TargetDurationSec)
	}
	if s.Narration != "" {
		fmt.Fprintf(&b, "- 旁白内容: %s\n", s.Narration)
	}
	fmt.Fprintf(&b, "- 画面与动画规划: %s\n", s.VisualPlan)
	if len(s.GroundTruthSteps) > 0 {
		b.WriteString("- 必须严格遵守的数值/步骤真值轨迹:\n")
		for i, step := range s.GroundTruthSteps {
			fmt.Fprintf(&b, "  %d) %s\n", i+1, step)
		}
	}

	b.WriteString("\n请输出完整可运行的 ```python ... ``` 代码块。")
	return b.String()
}

var (
	pythonFenceRe = regexp.MustCompile("(?s)```(?:python|py)\\s*\n(.*?)```")
	anyFenceRe    = regexp.MustCompile("(?s)```\\s*\n(.*?)```")
)

// ExtractPythonCode 从模型回复中提取干净的 Python 源码（兼容 ```python 围栏或纯代码直出）。
func ExtractPythonCode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("模型返回内容为空，未提取到 Python 代码")
	}
	if m := pythonFenceRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		code := strings.TrimSpace(m[1])
		if code != "" {
			return code, nil
		}
	}
	if m := anyFenceRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		code := strings.TrimSpace(m[1])
		if code != "" {
			return code, nil
		}
	}
	// 无围栏时，若包含典型 Python/Manim 关键字则直接接受
	if strings.Contains(trimmed, "from manim") || strings.Contains(trimmed, "import manim") || strings.Contains(trimmed, "def construct(") {
		return trimmed, nil
	}
	return "", errors.New("未在模型回复中识别到有效的 Python 代码")
}
