package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/afspero/agent-manim/internal/sandbox"
)

// FeedbackKind 标识触发局部修复的质检层级来源。
type FeedbackKind string

const (
	FeedbackCompile FeedbackKind = "compile" // L0 静态预检 / L1 沙箱 Traceback
	FeedbackLayout  FeedbackKind = "layout"  // L2 容器内几何布局探针（越界/重叠/空屏）
	FeedbackMedia   FeedbackKind = "media"   // L2 FFmpeg 确定性媒体体检（时长/黑屏/长静止）
	FeedbackVLM     FeedbackKind = "vlm"     // L4 VLM 视觉质检 JSON 修改建议
)

// RepairFeedback 统一封装不同质检阶段产出的诊断反馈，实现无状态局部修复。
type RepairFeedback struct {
	Kind         FeedbackKind
	CompileError *sandbox.ParsedError
	LayoutAudit  *sandbox.LayoutAuditResult
	MediaSummary string
	VLMFeedback  string
	RawMessage   string
}

// Format 将任意一类质检反馈格式化为紧凑、可执行的诊断文本。
func (f RepairFeedback) Format() string {
	var parts []string
	switch f.Kind {
	case FeedbackCompile:
		if f.CompileError != nil {
			if f.CompileError.LineNumber > 0 {
				parts = append(parts, fmt.Sprintf("[编译/运行报错] 类型=%s, 行号=%d, 签名=%s", f.CompileError.ExceptionType, f.CompileError.LineNumber, f.CompileError.Signature))
			} else {
				parts = append(parts, fmt.Sprintf("[编译/运行报错] 类型=%s, 签名=%s", f.CompileError.ExceptionType, f.CompileError.Signature))
			}
			if strings.TrimSpace(f.CompileError.Summary) != "" {
				parts = append(parts, "精简堆栈:\n"+strings.TrimSpace(f.CompileError.Summary))
			}
		}
	case FeedbackLayout:
		if f.LayoutAudit != nil && strings.TrimSpace(f.LayoutAudit.Summary) != "" {
			parts = append(parts, "[L2 几何布局审计不通过]\n"+strings.TrimSpace(f.LayoutAudit.Summary))
		}
	case FeedbackMedia:
		if strings.TrimSpace(f.MediaSummary) != "" {
			parts = append(parts, "[L2 媒体体检不通过]\n"+strings.TrimSpace(f.MediaSummary))
		}
	case FeedbackVLM:
		if strings.TrimSpace(f.VLMFeedback) != "" {
			parts = append(parts, "[L4 VLM 视觉质检反馈]\n"+strings.TrimSpace(f.VLMFeedback))
		}
	}
	if strings.TrimSpace(f.RawMessage) != "" {
		parts = append(parts, strings.TrimSpace(f.RawMessage))
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// RepairRequest 描述无状态单轮局部修复请求：
// 只传入最新代码 + 最新一轮清洗后的诊断反馈，绝不追加历史多轮对话，锁死上下文为 O(1)。
type RepairRequest struct {
	TaskID      string
	Scene       SceneSpec
	CurrentCode string
	Feedback    RepairFeedback
	Memories    []MemorySnippet
	Round       int       // 当前修复轮次（1..MaxRepairRounds）
	Tier        ModelTier // 默认 TierStrong
}

// RepairResult 返回修复后的完整可运行代码与用量统计。
type RepairResult struct {
	Code      string
	SceneName string
	Usage     ChatResponse
}

// Repairer 负责无状态局部修复编译错、几何越界/重叠、媒体异常与视觉瑕疵。
type Repairer struct {
	llm ChatCompleter
}

func NewRepairer(llm ChatCompleter) *Repairer {
	return &Repairer{llm: llm}
}

const repairSystemPrompt = manimCodingSystemPrompt + `

【修复阶段额外原则】
- 你正在做无状态局部修复：请精准修复诊断报告指出的具体问题，同时保留原脚本已经正确的科普内容与动画结构。
- 若诊断为几何越界，请缩小字号、换行或调用 .scale_to_fit_width(11.8) / .to_edge(..., buff=0.45)。
- 若诊断为文字/公式重叠，请使用 VGroup.arrange(DOWN, buff=0.5) 或 .next_to(..., buff=0.5)，并在切换阶段前显式 FadeOut 旧文字。
- 输出修复后的完整可运行 ` + "```python ... ```" + ` 代码块，禁止只给 diff 片段。`

// Fix 根据最新代码与本轮诊断报告生成修复后的完整 ManimCE 代码。
func (r *Repairer) Fix(ctx context.Context, req RepairRequest) (*RepairResult, error) {
	if r == nil || r.llm == nil {
		return nil, errors.New("Repairer 未初始化 LLM 客户端")
	}
	if strings.TrimSpace(req.CurrentCode) == "" {
		return nil, errors.New("待修复代码不能为空")
	}
	diag := req.Feedback.Format()
	if diag == "" {
		return nil, errors.New("修复诊断反馈不能为空")
	}

	tier := req.Tier
	if tier == "" {
		tier = TierStrong
	}
	sceneIdx := req.Scene.SceneIdx

	userPrompt := buildRepairUserPrompt(req, diag)
	resp, err := r.llm.Chat(ctx, ChatRequest{
		Tier: tier,
		Messages: []Message{
			{Role: "system", Content: repairSystemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature: Float64Ptr(0.15),
		AgentRole:   "repair",
		TaskID:      req.TaskID,
		SceneIdx:    &sceneIdx,
	})
	if err != nil {
		return nil, fmt.Errorf("Repairer 调用模型失败: %w", err)
	}

	code, err := ExtractPythonCode(resp.Content)
	if err != nil {
		return nil, err
	}

	return &RepairResult{
		Code:      code,
		SceneName: sandbox.ExtractSceneClass(code),
		Usage:     *resp,
	}, nil
}

func buildRepairUserPrompt(req RepairRequest, diag string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "【当前修复轮次】第 %d 轮\n", req.Round)
	if req.Scene.Title != "" || req.Scene.VisualPlan != "" {
		fmt.Fprintf(&b, "【原分镜目标】%s — %s\n\n", req.Scene.Title, req.Scene.VisualPlan)
	}

	if len(req.Memories) > 0 {
		b.WriteString("【相关避坑参考】\n")
		for i, m := range req.Memories {
			fmt.Fprintf(&b, "%d. %s：%s\n", i+1, strings.TrimSpace(m.Title), strings.TrimSpace(m.Content))
		}
		b.WriteString("\n")
	}

	b.WriteString("【本轮诊断反馈】\n")
	b.WriteString(diag)
	b.WriteString("\n\n【当前需要修复的完整代码】\n```python\n")
	b.WriteString(strings.TrimSpace(req.CurrentCode))
	b.WriteString("\n```\n\n请直接输出修复后的完整 ```python ... ``` 代码块。")
	return b.String()
}
