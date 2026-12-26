package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afspero/agent-manim/internal/agent"
	"github.com/afspero/agent-manim/internal/config"
	"github.com/afspero/agent-manim/internal/sandbox"
)

type stubCompleter struct {
	onChat func(req agent.ChatRequest) (*agent.ChatResponse, error)
}

func (s *stubCompleter) Chat(_ context.Context, req agent.ChatRequest) (*agent.ChatResponse, error) {
	return s.onChat(req)
}

type stubRenderer struct {
	attempts atomic.Int32
}

func (r *stubRenderer) Render(_ context.Context, req sandbox.RenderRequest) (*sandbox.RenderResult, error) {
	n := r.attempts.Add(1)
	if n == 1 {
		// 首次故意返回 L2 几何越界，触发 Repair 第 1 轮修复
		mp4 := filepath.Join(req.WorkDir, "bad.mp4")
		_ = os.WriteFile(mp4, []byte("fake-mp4-v1"), 0o644)
		return &sandbox.RenderResult{
			VideoPath: mp4,
			WorkDir:   req.WorkDir,
			LayoutAudit: &sandbox.LayoutAuditResult{
				Passed:           false,
				OutOfBoundsCount: 1,
				Summary:          "L2 几何布局审计未通过：\n- 越界: Text(\"长标题\") 超出安全区[left/right]",
			},
		}, nil
	}
	mp4 := filepath.Join(req.WorkDir, "good.mp4")
	_ = os.WriteFile(mp4, []byte("fake-mp4-v2"), 0o644)
	return &sandbox.RenderResult{
		VideoPath: mp4,
		WorkDir:   req.WorkDir,
		LayoutAudit: &sandbox.LayoutAuditResult{
			Passed:  true,
			Summary: "L2 几何布局审计通过",
		},
	}, nil
}

func TestStudioServer_TestThirdPartyModelEndpoint(t *testing.T) {
	var capturedStrong config.ModelEndpoint
	cfg, _ := config.LoadFromEnvFile("")
	srv := NewStudioServer(
		cfg,
		t.TempDir(),
		t.TempDir(),
		WithLLMFactory(func(strong, _ config.ModelEndpoint, _ agent.UsageHook) agent.ChatCompleter {
			capturedStrong = strong
			return &stubCompleter{
				onChat: func(_ agent.ChatRequest) (*agent.ChatResponse, error) {
					return &agent.ChatResponse{Content: "OK", Model: strong.Model}, nil
				},
			}
		}),
	)

	body := `{"role":"strong","base_url":"https://custom-proxy.example.com/v1","api_key":"sk-custom","model":"deepseek-chat"}`
	req := httptest.NewRequest(http.MethodPost, "/api/models/test", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp TestModelResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解码响应失败: %v", err)
	}
	if !resp.OK || resp.Model != "deepseek-chat" {
		t.Fatalf("测通结果不符合预期: %+v", resp)
	}
	if capturedStrong.BaseURL != "https://custom-proxy.example.com/v1" || capturedStrong.APIKey != "sk-custom" {
		t.Errorf("未正确透传第三方模型地址和密钥: %+v", capturedStrong)
	}
}

func TestStudioServer_TestJevEndpoint(t *testing.T) {
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions/choice" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"choice":"SIMPLE","confidence":0.94}`))
	}))
	defer jevSrv.Close()

	cfg, _ := config.LoadFromEnvFile("")
	srv := NewStudioServer(cfg, t.TempDir(), t.TempDir())

	body := `{"role":"jev","base_url":"` + jevSrv.URL + `","api_key":"jev-secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/models/test", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp TestModelResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !resp.OK || !strings.Contains(resp.Reply, "SIMPLE") {
		t.Fatalf("Jev 测通结果不符合预期: %+v", resp)
	}
}

func TestStudioServer_EndToEndWithLayoutRepairAndVideoServe(t *testing.T) {
	cfg, _ := config.LoadFromEnvFile("")
	outRoot := t.TempDir()
	renderer := &stubRenderer{}

	srv := NewStudioServer(
		cfg,
		t.TempDir(),
		outRoot,
		WithRenderer(renderer),
		WithLLMFactory(func(strong, _ config.ModelEndpoint, hook agent.UsageHook) agent.ChatCompleter {
			return &stubCompleter{
				onChat: func(req agent.ChatRequest) (*agent.ChatResponse, error) {
					if hook != nil {
						hook(context.Background(), agent.UsageRecord{PromptTokens: 100, CompletionTokens: 50, Success: true})
					}
					switch req.AgentRole {
					case "planner":
						return &agent.ChatResponse{
							Content:     `{"title":"冒泡排序","summary":"演示相邻交换","scenes":[{"scene_idx":1,"title":"相邻比较","narration":"比较相邻元素","visual_plan":"四个方块排成一排","target_duration_sec":10}]}`,
							TotalTokens: 150,
						}, nil
					case "coder", "repair":
						return &agent.ChatResponse{
							Content:     "```python\nfrom manim import *\nclass MainScene(Scene):\n    def construct(self):\n        self.wait(1)\n```",
							TotalTokens: 150,
						}, nil
					default:
						return &agent.ChatResponse{Content: "OK"}, nil
					}
				},
			}
		}),
	)

	createPayload := map[string]any{
		"topic":               "冒泡排序",
		"max_scenes":          1,
		"quality":             "ql",
		"enable_layout_probe": true,
		"enable_repair":       true,
		"models": map[string]any{
			"strong": map[string]string{
				"base_url": "https://api.deepseek.com/v1",
				"api_key":  "sk-demo",
				"model":    "deepseek-chat",
			},
		},
	}
	raw, _ := json.Marshal(createPayload)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("创建任务期望 202，实际=%d body=%s", rec.Code, rec.Body.String())
	}

	var created struct {
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// 轮询等待异步流水线完成
	var snap TaskSnapshot
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		getReq := httptest.NewRequest(http.MethodGet, "/api/tasks/"+created.TaskID, nil)
		getRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(getRec, getReq)
		_ = json.Unmarshal(getRec.Body.Bytes(), &snap)
		if snap.Finished {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if snap.Status != "DONE" {
		t.Fatalf("期望任务 DONE，实际 status=%s err=%s", snap.Status, snap.Error)
	}
	if len(snap.Scenes) != 1 || snap.Scenes[0].RepairRounds != 1 {
		t.Fatalf("期望经历 1 轮几何越界修复后通过，实际 scenes=%+v", snap.Scenes)
	}
	if !strings.HasPrefix(snap.Scenes[0].LocalPath, outRoot) {
		t.Errorf("视频应保存在项目 outputRoot 下，实际=%q", snap.Scenes[0].LocalPath)
	}

	// 验证最终成片直链与分镜直链均可读
	if snap.FinalVideoURL == "" || !strings.HasSuffix(snap.FinalVideoPath, "final.mp4") {
		t.Fatalf("期望生成最终成片 FinalVideoURL/FinalVideoPath，实际: url=%q path=%q", snap.FinalVideoURL, snap.FinalVideoPath)
	}
	finalReq := httptest.NewRequest(http.MethodGet, snap.FinalVideoURL, nil)
	finalRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(finalRec, finalReq)
	if finalRec.Code != http.StatusOK || finalRec.Body.String() != "fake-mp4-v2" {
		t.Fatalf("最终成片接口返回异常: code=%d body=%q", finalRec.Code, finalRec.Body.String())
	}

	// 验证历史成片库 /api/gallery 能列出刚刚生成的成片
	galReq := httptest.NewRequest(http.MethodGet, "/api/gallery", nil)
	galRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(galRec, galReq)
	if galRec.Code != http.StatusOK || !strings.Contains(galRec.Body.String(), created.TaskID) {
		t.Fatalf("/api/gallery 未包含刚完成的任务: code=%d body=%s", galRec.Code, galRec.Body.String())
	}

	// 验证单分镜直链可读
	vidReq := httptest.NewRequest(http.MethodGet, snap.Scenes[0].VideoURL, nil)
	vidRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(vidRec, vidReq)
	if vidRec.Code != http.StatusOK || vidRec.Body.String() != "fake-mp4-v2" {
		t.Fatalf("视频播放接口返回异常: code=%d body=%q", vidRec.Code, vidRec.Body.String())
	}
}
