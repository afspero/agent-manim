package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/afspero/agent-manim/internal/sandbox"
)

type stubLLM struct {
	lastReq ChatRequest
	resp    ChatResponse
	err     error
}

func (s *stubLLM) Chat(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	s.lastReq = req
	if s.err != nil {
		return nil, s.err
	}
	cp := s.resp
	return &cp, nil
}

func TestPlanner_ParsesFencedJSONAndNormalizes(t *testing.T) {
	llm := &stubLLM{
		resp: ChatResponse{
			Content: "好的，分镜如下：\n```json\n" + `{
				"title": "快速排序核心原理",
				"summary": "通过选基准、分区与递归三步讲清快速排序",
				"scenes": [
					{
						"scene_idx": 99,
						"title": "选基准与分区",
						"narration": "我们选择最右侧元素作为基准值。",
						"visual_plan": "画出一排数字方块并高亮 pivot",
						"target_duration_sec": 2,
						"retrieval_queries": ["VGroup arrange", "SurroundingRectangle"],
						"ground_truth_steps": ["初始: [5,3,8,4]", "分区后: [3,4,5,8]"]
					},
					{
						"scene_idx": 2,
						"title": "递归求解",
						"narration": "左右子数组递归排序。",
						"visual_plan": "分屏高亮左右区间",
						"target_duration_sec": 99,
						"retrieval_queries": ["Text Noto Sans CJK SC"]
					}
				]
			}` + "\n```",
			TotalTokens: 200,
		},
	}

	planner := NewPlanner(llm)
	res, err := planner.Plan(context.Background(), PlanRequest{
		TaskID:    "t1",
		Topic:     "快速排序",
		MaxScenes: 2,
	})
	if err != nil {
		t.Fatalf("Planner.Plan 失败: %v", err)
	}
	if len(res.Plan.Scenes) != 2 {
		t.Fatalf("期望 2 个分镜，实际=%d", len(res.Plan.Scenes))
	}
	if res.Plan.Scenes[0].SceneIdx != 1 || res.Plan.Scenes[0].TargetDurationSec != 10 {
		t.Errorf("分镜 1 归一化异常: %+v", res.Plan.Scenes[0])
	}
	if res.Plan.Scenes[1].TargetDurationSec != 35 {
		t.Errorf("分镜 2 时长上限裁剪异常: %+v", res.Plan.Scenes[1])
	}
	if llm.lastReq.AgentRole != "planner" || !llm.lastReq.JSONMode {
		t.Errorf("Planner 请求参数异常: %+v", llm.lastReq)
	}
}

func TestCoder_GeneratesAndExtractsPythonCode(t *testing.T) {
	llm := &stubLLM{
		resp: ChatResponse{
			Content: "下面是生成好的代码：\n```python\nfrom manim import *\n\nclass SortScene(Scene):\n    def construct(self):\n        t = Text(\"排序\", font=\"Noto Sans CJK SC\")\n        self.play(Write(t))\n```\n",
		},
	}

	coder := NewCoder(llm)
	res, err := coder.Generate(context.Background(), CoderRequest{
		TaskID:      "t1",
		PlanSummary: "演示快速排序",
		Scene: SceneSpec{
			SceneIdx:          1,
			Title:             "分区演示",
			Narration:         "选取基准",
			VisualPlan:        "横向排列 4 个方块",
			TargetDurationSec: 10,
			GroundTruthSteps:  []string{"[5, 3, 8, 4] -> [3, 4, 5, 8]"},
		},
		Memories: []MemorySnippet{
			{ID: 1, MemType: "ANTI_PATTERN", Title: "MathTex 禁传 font", Content: "MathTex 不要传 font 参数"},
		},
		Tier: TierLight,
	})
	if err != nil {
		t.Fatalf("Coder.Generate 失败: %v", err)
	}
	if res.SceneName != "SortScene" {
		t.Errorf("SceneName = %q, 期望 SortScene", res.SceneName)
	}
	if !strings.Contains(res.Code, "class SortScene(Scene):") {
		t.Errorf("提取的代码不正确: %q", res.Code)
	}
	if llm.lastReq.Tier != TierLight {
		t.Errorf("应透传 TierLight，实际=%s", llm.lastReq.Tier)
	}
	userMsg := llm.lastReq.Messages[1].Content
	if !strings.Contains(userMsg, "MathTex 禁传 font") || !strings.Contains(userMsg, "[5, 3, 8, 4]") {
		t.Errorf("Coder Prompt 缺少记忆或真值轨迹: %s", userMsg)
	}
}

func TestRepairer_StatelessCompileAndLayoutFeedback(t *testing.T) {
	llm := &stubLLM{
		resp: ChatResponse{
			Content: "```python\nfrom manim import *\n\nclass MainScene(Scene):\n    def construct(self):\n        t = Text(\"修复后标题\", font=\"Noto Sans CJK SC\", font_size=32).to_edge(UP)\n        self.play(Write(t))\n        self.wait(1)\n```",
		},
	}

	repairer := NewRepairer(llm)

	// 1. 测试编译报错修复
	res1, err := repairer.Fix(context.Background(), RepairRequest{
		TaskID:      "t1",
		Scene:       SceneSpec{SceneIdx: 1, Title: "标题", VisualPlan: "居中显示标题"},
		CurrentCode: "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        MathTex('x', font='Noto Sans CJK SC')",
		Round:       1,
		Feedback: RepairFeedback{
			Kind: FeedbackCompile,
			CompileError: &sandbox.ParsedError{
				ExceptionType: "TypeError",
				LineNumber:    4,
				Signature:     "TypeError: MathTex.__init__() got an unexpected keyword argument 'font'",
				Summary:       "scene.py:4 -> MathTex('x', font='Noto Sans CJK SC')\nTypeError: unexpected keyword argument 'font'",
			},
		},
	})
	if err != nil {
		t.Fatalf("编译报错修复失败: %v", err)
	}
	if res1.SceneName != "MainScene" || !strings.Contains(llm.lastReq.Messages[1].Content, "unexpected keyword argument 'font'") {
		t.Errorf("编译修复 Prompt 或结果不符合预期")
	}

	// 2. 测试 L2 几何布局审计反馈修复
	_, err = repairer.Fix(context.Background(), RepairRequest{
		TaskID:      "t1",
		Scene:       SceneSpec{SceneIdx: 1, Title: "标题", VisualPlan: "居中显示标题"},
		CurrentCode: "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
		Round:       2,
		Feedback: RepairFeedback{
			Kind: FeedbackLayout,
			LayoutAudit: &sandbox.LayoutAuditResult{
				Passed:  false,
				Summary: "L2 几何布局审计未通过：\n- 越界: Text(\"超长标题\") 超出安全区[left/right]",
			},
		},
	})
	if err != nil {
		t.Fatalf("几何越界修复失败: %v", err)
	}
	if len(llm.lastReq.Messages) != 2 {
		t.Errorf("无状态修复必须保持固定 2 条消息（system+user），实际=%d", len(llm.lastReq.Messages))
	}
	if !strings.Contains(llm.lastReq.Messages[1].Content, "L2 几何布局审计不通过") {
		t.Errorf("几何修复 Prompt 缺少审计摘要: %s", llm.lastReq.Messages[1].Content)
	}
}
