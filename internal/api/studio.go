// Package api 提供前端创作台所需的 HTTP REST、SSE 实时推流、第三方模型连通性检测与 MP4 播放接口。
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/afspero/agent-manim/internal/agent"
	"github.com/afspero/agent-manim/internal/agent/decision"
	"github.com/afspero/agent-manim/internal/config"
	"github.com/afspero/agent-manim/internal/media"
	"github.com/afspero/agent-manim/internal/sandbox"
)

const (
	maxJSONBodyBytes = 1 << 20 // 1 MiB
	sseHeartbeat     = 15 * time.Second
)

// ModelOverride 允许前端按次指定任意第三方 OpenAI 兼容端点与密钥。
type ModelOverride struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

// JevOverride 允许前端按次配置或开关 Jev (System 1) Decisions API 端点。
type JevOverride struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Enabled *bool  `json:"enabled,omitempty"`
}

// ModelSettingsPayload 封装前端提交的各角色模型覆盖配置。
type ModelSettingsPayload struct {
	Strong *ModelOverride `json:"strong,omitempty"`
	Light  *ModelOverride `json:"light,omitempty"`
	VLM    *ModelOverride `json:"vlm,omitempty"`
	Jev    *JevOverride   `json:"jev,omitempty"`
}

// TestModelRequest 是前端点击“测试连通性”时提交的参数。
type TestModelRequest struct {
	Role    string `json:"role"` // strong / light / vlm / jev
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

// TestModelResponse 返回模型连通性测试结果与真实耗时。
type TestModelResponse struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	LatencyMs int64  `json:"latency_ms"`
	Reply     string `json:"reply,omitempty"`
	Error     string `json:"error,omitempty"`
}

// CreateTaskRequest 是前端提交生成科普视频的请求体。
type CreateTaskRequest struct {
	Topic             string               `json:"topic"`
	MaxScenes         int                  `json:"max_scenes"`
	Quality           string               `json:"quality"` // ql / qh
	EnableLayoutProbe *bool                `json:"enable_layout_probe"`
	EnableRepair      *bool                `json:"enable_repair"`
	MaxRepairRounds   int                  `json:"max_repair_rounds"`
	Models            ModelSettingsPayload `json:"models"`
}

// LogEntry 记录一条实时流水线日志。
type LogEntry struct {
	Time    string `json:"time"`
	Stage   string `json:"stage"`
	Level   string `json:"level"` // info / warn / error / success
	Message string `json:"message"`
}

// SceneState 保存单个分镜的实时状态与最新产物。
type SceneState struct {
	SceneIdx     int                        `json:"scene_idx"`
	Title        string                     `json:"title"`
	Status       string                     `json:"status"` // PENDING / CODING / RENDERING / AUDITING / REPAIRING / DONE / FAILED / CANCELED
	Spec         agent.SceneSpec            `json:"spec"`
	Code         string                     `json:"code"`
	SceneName    string                     `json:"scene_name"`
	RepairRounds int                        `json:"repair_rounds"`
	LastError    string                     `json:"last_error,omitempty"`
	LayoutAudit  *sandbox.LayoutAuditResult `json:"layout_audit,omitempty"`
	VideoURL     string                     `json:"video_url,omitempty"`
	LocalPath    string                     `json:"local_path,omitempty"`
}

// TaskSnapshot 表示一个视频生成任务的完整可序列化快照（用于 SSE 首连快照与增量同步）。
type TaskSnapshot struct {
	ID            string       `json:"id"`
	Topic         string       `json:"topic"`
	Status        string       `json:"status"` // PENDING / PLANNING / RUNNING / DONE / FAILED / CANCELED
	CurrentStage  string       `json:"current_stage"`
	Quality       string       `json:"quality"`
	ModelUsed     string       `json:"model_used"`
	TotalTokens   int64        `json:"total_tokens"`
	ElapsedMs     int64        `json:"elapsed_ms"`
	PlanTitle      string       `json:"plan_title,omitempty"`
	PlanSummary    string       `json:"plan_summary,omitempty"`
	FinalVideoURL  string       `json:"final_video_url,omitempty"`
	FinalVideoPath string       `json:"final_video_path,omitempty"`
	Scenes         []SceneState `json:"scenes"`
	Error         string       `json:"error,omitempty"`
	OutputDir     string       `json:"output_dir"`
	Logs          []LogEntry   `json:"logs"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	Finished      bool         `json:"finished"`
}

type taskRuntime struct {
	mu       sync.RWMutex
	snapshot TaskSnapshot
	started  time.Time
	cancel   context.CancelFunc
	subs     map[chan TaskSnapshot]struct{}
	tokens   atomic.Int64
}

func (tr *taskRuntime) cloneSnapshotLocked() TaskSnapshot {
	snap := tr.snapshot
	snap.TotalTokens = tr.tokens.Load()
	if !tr.started.IsZero() && !snap.Finished {
		snap.ElapsedMs = time.Since(tr.started).Milliseconds()
	}
	if len(tr.snapshot.Scenes) > 0 {
		snap.Scenes = make([]SceneState, len(tr.snapshot.Scenes))
		copy(snap.Scenes, tr.snapshot.Scenes)
	}
	if len(tr.snapshot.Logs) > 0 {
		snap.Logs = make([]LogEntry, len(tr.snapshot.Logs))
		copy(snap.Logs, tr.snapshot.Logs)
	}
	return snap
}

func (tr *taskRuntime) snapshotCopy() TaskSnapshot {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	return tr.cloneSnapshotLocked()
}

func (tr *taskRuntime) update(fn func(s *TaskSnapshot)) {
	tr.mu.Lock()
	fn(&tr.snapshot)
	tr.snapshot.UpdatedAt = time.Now()
	tr.snapshot.TotalTokens = tr.tokens.Load()
	if !tr.started.IsZero() {
		tr.snapshot.ElapsedMs = time.Since(tr.started).Milliseconds()
	}
	snap := tr.cloneSnapshotLocked()
	subs := make([]chan TaskSnapshot, 0, len(tr.subs))
	for ch := range tr.subs {
		subs = append(subs, ch)
	}
	tr.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- snap:
		default:
			// 慢消费者丢弃旧帧并推入最新快照，避免阻塞流水线
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
}

func (tr *taskRuntime) addLog(stage, level, msg string) {
	tr.update(func(s *TaskSnapshot) {
		s.Logs = append(s.Logs, LogEntry{
			Time:    time.Now().Format("15:04:05"),
			Stage:   stage,
			Level:   level,
			Message: msg,
		})
	})
}

func (tr *taskRuntime) subscribe() (TaskSnapshot, chan TaskSnapshot, func()) {
	ch := make(chan TaskSnapshot, 8)
	tr.mu.Lock()
	tr.subs[ch] = struct{}{}
	initial := tr.cloneSnapshotLocked()
	tr.mu.Unlock()

	unsubscribe := func() {
		tr.mu.Lock()
		delete(tr.subs, ch)
		tr.mu.Unlock()
	}
	return initial, ch, unsubscribe
}

// SceneRenderer 抽象沙箱渲染能力，便于单元测试注入桩实现。
type SceneRenderer interface {
	Render(ctx context.Context, req sandbox.RenderRequest) (*sandbox.RenderResult, error)
}

// StudioServer 托管零构建前端页面并暴露模型测通、单/多分镜闭环生成与 SSE 进度接口。
type StudioServer struct {
	cfg        *config.Config
	webDir     string
	outputRoot string
	renderer   SceneRenderer
	newLLM     func(strong, light config.ModelEndpoint, hook agent.UsageHook) agent.ChatCompleter
	mergeFn    func(ctx context.Context, taskDir string, sceneFiles []string, outPath string) error

	mu    sync.RWMutex
	tasks map[string]*taskRuntime
}

// StudioOption 自定义 StudioServer 依赖（主要用于单测注入）。
type StudioOption func(*StudioServer)

func WithRenderer(r SceneRenderer) StudioOption {
	return func(s *StudioServer) {
		if r != nil {
			s.renderer = r
		}
	}
}

func WithLLMFactory(fn func(strong, light config.ModelEndpoint, hook agent.UsageHook) agent.ChatCompleter) StudioOption {
	return func(s *StudioServer) {
		if fn != nil {
			s.newLLM = fn
		}
	}
}

func WithMerger(fn func(ctx context.Context, taskDir string, sceneFiles []string, outPath string) error) StudioOption {
	return func(s *StudioServer) {
		if fn != nil {
			s.mergeFn = fn
		}
	}
}

// NewStudioServer 创建 StudioServer。所有输出产物均落盘在 outputRoot（项目目录下 outputs/）。
func NewStudioServer(cfg *config.Config, webDir, outputRoot string, opts ...StudioOption) *StudioServer {
	s := &StudioServer{
		cfg:        cfg,
		webDir:     webDir,
		outputRoot: outputRoot,
		renderer:   sandbox.NewRunner(cfg.Sandbox),
		newLLM: func(strong, light config.ModelEndpoint, hook agent.UsageHook) agent.ChatCompleter {
			return agent.NewClient(strong, light, agent.WithUsageHook(hook))
		},
		mergeFn: func(ctx context.Context, taskDir string, sceneFiles []string, outPath string) error {
			return media.MergeVideos(ctx, taskDir, sceneFiles, outPath, cfg.Sandbox.Image)
		},
		tasks: make(map[string]*taskRuntime),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Handler 返回注册好全部路由的 http.Handler。
func (s *StudioServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/defaults", s.handleDefaults)
	mux.HandleFunc("POST /api/models/test", s.handleTestModel)
	mux.HandleFunc("POST /api/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleGetTask)
	mux.HandleFunc("GET /api/tasks/{id}/events", s.handleTaskEvents)
	mux.HandleFunc("POST /api/tasks/{id}/cancel", s.handleCancelTask)
	mux.HandleFunc("GET /api/tasks/{id}/video/{scene}", s.handleServeVideo)
	mux.HandleFunc("GET /api/tasks/{id}/final", s.handleServeFinalVideo)
	mux.HandleFunc("GET /api/outputs/{id}/{file}", s.handleServeOutputMP4)
	mux.HandleFunc("GET /api/gallery", s.handleGallery)
	mux.HandleFunc("POST /api/gallery/{id}/merge", s.handleGalleryMerge)
	return mux
}

// CancelAll 在服务优雅退出时取消全部活跃任务。
func (s *StudioServer) CancelAll() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, tr := range s.tasks {
		if tr.cancel != nil {
			tr.cancel()
		}
	}
}

func (s *StudioServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	indexPath := filepath.Join(s.webDir, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		http.Error(w, "前端页面 web/index.html 不存在", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, indexPath)
}

func (s *StudioServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *StudioServer) handleDefaults(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"strong": map[string]any{
			"base_url":       s.cfg.StrongLLM.BaseURL,
			"model":          s.cfg.StrongLLM.Model,
			"has_server_key": isConfiguredKey(s.cfg.StrongLLM.APIKey),
		},
		"light": map[string]any{
			"base_url":       s.cfg.LightLLM.BaseURL,
			"model":          s.cfg.LightLLM.Model,
			"has_server_key": isConfiguredKey(s.cfg.LightLLM.APIKey),
		},
		"vlm": map[string]any{
			"base_url":       s.cfg.VLM.BaseURL,
			"model":          s.cfg.VLM.Model,
			"has_server_key": isConfiguredKey(s.cfg.VLM.APIKey),
		},
		"jev": map[string]any{
			"base_url":       s.cfg.Jev.BaseURL,
			"enabled":        s.cfg.Flags.EnableJev,
			"has_server_key": isConfiguredKey(s.cfg.Jev.APIKey),
		},
		"flags": map[string]any{
			"enable_repair":              s.cfg.Flags.EnableRepair,
			"enable_deterministic_audit": s.cfg.Flags.EnableDeterministicAudit,
			"enable_jev":                 s.cfg.Flags.EnableJev,
			"max_repair_rounds":          s.cfg.Governance.MaxRepairRounds,
		},
		"output_root": s.outputRoot,
	})
}

func (s *StudioServer) handleTestModel(w http.ResponseWriter, r *http.Request) {
	var req TestModelRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, TestModelResponse{OK: false, Error: err.Error()})
		return
	}

	if strings.EqualFold(strings.TrimSpace(req.Role), "jev") {
		jevCfg, _ := s.mergeJev(req.BaseURL, req.APIKey, nil)
		if strings.TrimSpace(jevCfg.BaseURL) == "" {
			writeJSON(w, http.StatusBadRequest, TestModelResponse{OK: false, Error: "请先填写 Jev Base URL"})
			return
		}
		jevClient := decision.NewClient(jevCfg, true)
		res := jevClient.Choice(
			r.Context(),
			"Classify this simple Manim animation scene difficulty: show a title and a formula.",
			[]string{"SIMPLE", "COMPLEX"},
			"COMPLEX",
		)
		if res.Degraded {
			errMsg := "Jev 请求降级失败"
			if res.Err != nil {
				errMsg = res.Err.Error()
			}
			writeJSON(w, http.StatusOK, TestModelResponse{
				OK:        false,
				Model:     "jev-system1",
				LatencyMs: res.Latency.Milliseconds(),
				Error:     errMsg,
			})
			return
		}
		writeJSON(w, http.StatusOK, TestModelResponse{
			OK:        true,
			Model:     "jev-system1",
			LatencyMs: res.Latency.Milliseconds(),
			Reply:     fmt.Sprintf("Choice=%s (置信度 %.0f%%)", res.Choice, res.Confidence*100),
		})
		return
	}

	base := s.cfg.StrongLLM
	switch strings.ToLower(strings.TrimSpace(req.Role)) {
	case "light":
		base = s.cfg.LightLLM
	case "vlm":
		base = s.cfg.VLM
	}

	ep := mergeEndpoint(base, &ModelOverride{
		BaseURL: req.BaseURL,
		APIKey:  req.APIKey,
		Model:   req.Model,
	})
	ep.Timeout = 20 * time.Second

	if strings.TrimSpace(ep.BaseURL) == "" || strings.TrimSpace(ep.Model) == "" {
		writeJSON(w, http.StatusBadRequest, TestModelResponse{OK: false, Error: "Base URL 和模型名不能为空"})
		return
	}

	client := s.newLLM(ep, ep, nil)
	start := time.Now()
	resp, err := client.Chat(r.Context(), agent.ChatRequest{
		Tier:      agent.TierStrong,
		Messages:  []agent.Message{{Role: "user", Content: "请仅回复 OK"}},
		MaxTokens: 12,
		AgentRole: "connectivity_test",
	})
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, TestModelResponse{
			OK:        false,
			Model:     ep.Model,
			LatencyMs: latencyMs,
			Error:     err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, TestModelResponse{
		OK:        true,
		Model:     resp.Model,
		LatencyMs: latencyMs,
		Reply:     strings.TrimSpace(resp.Content),
	})
}

func (s *StudioServer) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req CreateTaskRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	topic := strings.TrimSpace(req.Topic)
	if topic == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请输入科普主题"})
		return
	}

	strongEP := mergeEndpoint(s.cfg.StrongLLM, req.Models.Strong)
	lightEP := mergeEndpoint(s.cfg.LightLLM, req.Models.Light)
	if req.Models.Light == nil && req.Models.Strong != nil {
		// 如果前端只配置了主模型，默认轻量模型跟随主模型
		lightEP = strongEP
	}
	if strings.TrimSpace(strongEP.BaseURL) == "" || strings.TrimSpace(strongEP.Model) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请先配置主模型的 Base URL 和模型名"})
		return
	}

	maxScenes := req.MaxScenes
	if maxScenes <= 0 {
		maxScenes = 1
	} else if maxScenes > 4 {
		maxScenes = 4
	}

	quality := sandbox.QualityLow
	if strings.EqualFold(strings.TrimSpace(req.Quality), "qh") {
		quality = sandbox.QualityHigh
	}

	enableProbe := s.cfg.Flags.EnableDeterministicAudit
	if req.EnableLayoutProbe != nil {
		enableProbe = *req.EnableLayoutProbe
	}

	enableRepair := s.cfg.Flags.EnableRepair
	if req.EnableRepair != nil {
		enableRepair = *req.EnableRepair
	}

	maxRepairRounds := req.MaxRepairRounds
	if maxRepairRounds <= 0 {
		maxRepairRounds = s.cfg.Governance.MaxRepairRounds
	}
	if !enableRepair {
		maxRepairRounds = 0
	}

	taskID := newTaskID()
	taskDir := filepath.Join(s.outputRoot, taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "创建项目输出目录失败: " + err.Error()})
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	rt := &taskRuntime{
		started: now,
		cancel:  cancel,
		subs:    make(map[chan TaskSnapshot]struct{}),
		snapshot: TaskSnapshot{
			ID:           taskID,
			Topic:        topic,
			Status:       "PENDING",
			CurrentStage: "queued",
			Quality:      string(quality),
			ModelUsed:    strongEP.Model,
			OutputDir:    taskDir,
			CreatedAt:    now,
			UpdatedAt:    now,
			Logs: []LogEntry{{
				Time:    now.Format("15:04:05"),
				Stage:   "system",
				Level:   "info",
				Message: fmt.Sprintf("任务已创建（模型=%s，分镜上限=%d，画质=-%s，L2几何探针=%v）", strongEP.Model, maxScenes, quality, enableProbe),
			}},
		},
	}

	s.mu.Lock()
	s.tasks[taskID] = rt
	s.mu.Unlock()

	var (
		jevBaseURL string
		jevAPIKey  string
		jevEnabled *bool
	)
	if req.Models.Jev != nil {
		jevBaseURL = req.Models.Jev.BaseURL
		jevAPIKey = req.Models.Jev.APIKey
		jevEnabled = req.Models.Jev.Enabled
	}
	jevCfg, enableJev := s.mergeJev(jevBaseURL, jevAPIKey, jevEnabled)

	go s.runPipeline(ctx, rt, pipelineParams{
		strongEP:        strongEP,
		lightEP:         lightEP,
		jevCfg:          jevCfg,
		enableJev:       enableJev,
		maxScenes:       maxScenes,
		quality:         quality,
		enableProbe:     enableProbe,
		maxRepairRounds: maxRepairRounds,
		taskDir:         taskDir,
	})

	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id": taskID,
		"status":  "PENDING",
	})
}

type pipelineParams struct {
	strongEP        config.ModelEndpoint
	lightEP         config.ModelEndpoint
	jevCfg          config.JevConfig
	enableJev       bool
	maxScenes       int
	quality         sandbox.Quality
	enableProbe     bool
	maxRepairRounds int
	taskDir         string
}

func (s *StudioServer) runPipeline(ctx context.Context, rt *taskRuntime, p pipelineParams) {
	defer rt.cancel()

	usageHook := func(_ context.Context, rec agent.UsageRecord) {
		rt.tokens.Add(int64(rec.PromptTokens + rec.CompletionTokens))
	}
	llm := s.newLLM(p.strongEP, p.lightEP, usageHook)
	jevClient := decision.NewClient(p.jevCfg, p.enableJev)
	planner := agent.NewPlanner(llm)
	coder := agent.NewCoder(llm)
	repairer := agent.NewRepairer(llm)

	// 1. Planner 拆解分镜
	rt.update(func(snap *TaskSnapshot) {
		snap.Status = "PLANNING"
		snap.CurrentStage = "planner"
	})
	rt.addLog("planner", "info", "正在调用 Planner 生成结构化分镜契约 (SceneSpec)...")

	planRes, err := planner.Plan(ctx, agent.PlanRequest{
		TaskID:    rt.snapshotCopy().ID,
		Topic:     rt.snapshotCopy().Topic,
		MaxScenes: p.maxScenes,
	})
	if err != nil {
		s.finishTaskError(ctx, rt, "planner", err)
		return
	}

	scenes := make([]SceneState, len(planRes.Plan.Scenes))
	for i, sc := range planRes.Plan.Scenes {
		scenes[i] = SceneState{
			SceneIdx: sc.SceneIdx,
			Title:    sc.Title,
			Status:   "PENDING",
			Spec:     sc,
		}
	}
	rt.update(func(snap *TaskSnapshot) {
		snap.Status = "RUNNING"
		snap.PlanTitle = planRes.Plan.Title
		snap.PlanSummary = planRes.Plan.Summary
		snap.Scenes = scenes
	})
	rt.addLog("planner", "success", fmt.Sprintf("分镜规划完成：《%s》，共 %d 个分镜（%d tokens）", planRes.Plan.Title, len(scenes), planRes.Usage.TotalTokens))

	// 2. 逐分镜跑通 Coder -> L0/L1 沙箱 -> L2 几何探针 -> 无状态 Repair 闭环
	for idx := range scenes {
		if ctx.Err() != nil {
			s.finishTaskError(ctx, rt, "canceled", ctx.Err())
			return
		}
		if err := s.runSingleScene(ctx, rt, idx, planRes.Plan.Summary, jevClient, coder, repairer, p); err != nil {
			s.finishTaskError(ctx, rt, fmt.Sprintf("scene_%d", idx+1), err)
			return
		}
	}

	// 3. 将全部分镜无损拼接为最终完整成片 final.mp4
	snapNow := rt.snapshotCopy()
	sceneFiles := make([]string, 0, len(snapNow.Scenes))
	for _, sc := range snapNow.Scenes {
		if sc.LocalPath != "" {
			sceneFiles = append(sceneFiles, sc.LocalPath)
		}
	}

	rt.update(func(snap *TaskSnapshot) {
		snap.Status = "MERGING"
		snap.CurrentStage = "merging"
	})
	rt.addLog("merging", "info", fmt.Sprintf("正在将 %d 个分镜无损拼接为最终完整成片 (final.mp4)...", len(sceneFiles)))

	finalPath := filepath.Join(p.taskDir, "final.mp4")
	if err := s.mergeFn(ctx, p.taskDir, sceneFiles, finalPath); err != nil {
		s.finishTaskError(ctx, rt, "merging", fmt.Errorf("拼接最终成片失败: %w", err))
		return
	}

	_ = writeTaskMeta(p.taskDir, taskMetaFile{
		ID:         snapNow.ID,
		Title:      planRes.Plan.Title,
		Topic:      snapNow.Topic,
		SceneCount: len(sceneFiles),
		CreatedAt:  snapNow.CreatedAt,
	})

	finalURL := fmt.Sprintf("/api/outputs/%s/final.mp4", snapNow.ID)
	rt.update(func(snap *TaskSnapshot) {
		snap.Status = "DONE"
		snap.CurrentStage = "done"
		snap.FinalVideoURL = finalURL
		snap.FinalVideoPath = finalPath
		snap.Finished = true
	})
	rt.addLog("done", "success", fmt.Sprintf("最终完整成片已合成并保存在：%s", finalPath))
}

func (s *StudioServer) runSingleScene(
	ctx context.Context,
	rt *taskRuntime,
	idx int,
	planSummary string,
	jevClient *decision.Client,
	coder *agent.Coder,
	repairer *agent.Repairer,
	p pipelineParams,
) error {
	taskID := rt.snapshotCopy().ID
	sceneSpec := rt.snapshotCopy().Scenes[idx].Spec

	coderTier := agent.TierStrong
	if jevClient != nil && jevClient.IsActive() {
		routePrompt := fmt.Sprintf(
			"Classify the coding difficulty of this ManimCE scene as SIMPLE (basic text/formula/shapes) or COMPLEX (multi-step algorithm, 3D, dynamic transforms).\nTitle: %s\nVisualPlan: %s",
			sceneSpec.Title, sceneSpec.VisualPlan,
		)
		routeRes := jevClient.Choice(ctx, routePrompt, []string{"SIMPLE", "COMPLEX"}, "COMPLEX")
		if !routeRes.Degraded && routeRes.Choice == "SIMPLE" && routeRes.Confidence >= 0.85 {
			coderTier = agent.TierLight
			rt.addLog("jev", "info", fmt.Sprintf("Jev 分镜难度路由：判定分镜 %d 为 SIMPLE (置信度 %.0f%%, %dms) → 派发轻量模型 (%s)", sceneSpec.SceneIdx, routeRes.Confidence*100, routeRes.Latency.Milliseconds(), p.lightEP.Model))
		} else if !routeRes.Degraded {
			rt.addLog("jev", "info", fmt.Sprintf("Jev 分镜难度路由：判定分镜 %d 为 %s (置信度 %.0f%%, %dms) → 派发强模型 (%s)", sceneSpec.SceneIdx, routeRes.Choice, routeRes.Confidence*100, routeRes.Latency.Milliseconds(), p.strongEP.Model))
		} else {
			rt.addLog("jev", "warn", fmt.Sprintf("Jev 分镜路由已降级（%v）→ 默认走强模型 (%s)", routeRes.Err, p.strongEP.Model))
		}
	}

	rt.update(func(snap *TaskSnapshot) {
		snap.CurrentStage = "coder"
		snap.Scenes[idx].Status = "CODING"
	})
	rt.addLog("coder", "info", fmt.Sprintf("分镜 %d《%s》：Coder 正在编写 ManimCE 代码...", sceneSpec.SceneIdx, sceneSpec.Title))

	codeRes, err := coder.Generate(ctx, agent.CoderRequest{
		TaskID:      taskID,
		PlanSummary: planSummary,
		Scene:       sceneSpec,
		Tier:        coderTier,
	})
	if err != nil {
		return fmt.Errorf("Coder 生成代码失败: %w", err)
	}

	currentCode := codeRes.Code
	sceneName := codeRes.SceneName
	rt.update(func(snap *TaskSnapshot) {
		snap.Scenes[idx].Code = currentCode
		snap.Scenes[idx].SceneName = sceneName
	})
	rt.addLog("coder", "success", fmt.Sprintf("分镜 %d 代码生成完成（入口类 %s，%d tokens）", sceneSpec.SceneIdx, sceneName, codeRes.Usage.TotalTokens))

	for attempt := 0; attempt <= p.maxRepairRounds; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// 将每次尝试的工作目录固定在项目 outputs/<taskID>/scene_<n>_a<attempt> 下（绝不写 C 盘临时目录）
		attemptDir := filepath.Join(p.taskDir, fmt.Sprintf("scene_%d_a%d", sceneSpec.SceneIdx, attempt))
		if err := os.MkdirAll(attemptDir, 0o755); err != nil {
			return fmt.Errorf("创建分镜工作目录失败: %w", err)
		}

		rt.update(func(snap *TaskSnapshot) {
			snap.CurrentStage = "sandbox"
			snap.Scenes[idx].Status = "RENDERING"
			snap.Scenes[idx].RepairRounds = attempt
		})
		rt.addLog("sandbox", "info", fmt.Sprintf("分镜 %d（第 %d 次尝试）：进入无网 Docker 沙箱渲染...", sceneSpec.SceneIdx, attempt+1))

		renderRes, renderErr := s.renderer.Render(ctx, sandbox.RenderRequest{
			TaskID:            taskID,
			SceneIdx:          sceneSpec.SceneIdx,
			Attempt:           attempt,
			Code:              currentCode,
			SceneName:         sceneName,
			Quality:           p.quality,
			WorkDir:           attemptDir,
			EnableLayoutProbe: p.enableProbe && p.quality == sandbox.QualityLow,
		})

		var feedback *agent.RepairFeedback
		if renderErr != nil {
			if errors.Is(renderErr, sandbox.ErrRenderCanceled) || ctx.Err() != nil {
				return renderErr
			}
			fb := agent.RepairFeedback{Kind: agent.FeedbackCompile, RawMessage: renderErr.Error()}
			if renderRes != nil && renderRes.ParsedError != nil {
				fb.CompileError = renderRes.ParsedError
				fb.RawMessage = ""
			}
			feedback = &fb
			rt.update(func(snap *TaskSnapshot) {
				snap.Scenes[idx].LastError = fb.Format()
			})
			rt.addLog("sandbox", "warn", fmt.Sprintf("分镜 %d 编译/渲染失败：%s", sceneSpec.SceneIdx, renderErr.Error()))
		} else {
			// L1 成功，检查 L2 几何布局审计
			rt.update(func(snap *TaskSnapshot) {
				snap.CurrentStage = "layout_audit"
				snap.Scenes[idx].Status = "AUDITING"
				snap.Scenes[idx].LayoutAudit = renderRes.LayoutAudit
			})

			if renderRes.LayoutAudit != nil && !renderRes.LayoutAudit.Passed {
				fb := agent.RepairFeedback{
					Kind:        agent.FeedbackLayout,
					LayoutAudit: renderRes.LayoutAudit,
				}
				feedback = &fb
				rt.update(func(snap *TaskSnapshot) {
					snap.Scenes[idx].LastError = fb.Format()
				})
				rt.addLog("layout_audit", "warn", fmt.Sprintf("分镜 %d 被 L2 几何探针拦截（0 Token）：越界 %d 处 / 重叠 %d 处", sceneSpec.SceneIdx, renderRes.LayoutAudit.OutOfBoundsCount, renderRes.LayoutAudit.OverlapCount))
			} else {
				// 全部通过：将最终 MP4 复制到项目 outputs/<taskID>/scene_<n>.mp4 方便直接访问
				finalMP4 := filepath.Join(p.taskDir, fmt.Sprintf("scene_%d.mp4", sceneSpec.SceneIdx))
				if err := copyFile(renderRes.VideoPath, finalMP4); err != nil {
					finalMP4 = renderRes.VideoPath
				}
				_ = os.WriteFile(filepath.Join(p.taskDir, fmt.Sprintf("scene_%d.py", sceneSpec.SceneIdx)), []byte(currentCode), 0o644)

				videoURL := fmt.Sprintf("/api/tasks/%s/video/%d", taskID, sceneSpec.SceneIdx)
				rt.update(func(snap *TaskSnapshot) {
					snap.Scenes[idx].Status = "DONE"
					snap.Scenes[idx].LastError = ""
					snap.Scenes[idx].VideoURL = videoURL
					snap.Scenes[idx].LocalPath = finalMP4
				})
				rt.addLog("layout_audit", "success", fmt.Sprintf("分镜 %d 通过沙箱与 L2 几何审计，产出视频：%s", sceneSpec.SceneIdx, finalMP4))
				return nil
			}
		}

		if attempt >= p.maxRepairRounds {
			return fmt.Errorf("分镜 %d 达到最大修复上限 (%d 轮) 仍未通过: %s", sceneSpec.SceneIdx, p.maxRepairRounds, feedback.Format())
		}

		// 无状态局部修复
		rt.update(func(snap *TaskSnapshot) {
			snap.CurrentStage = "repair"
			snap.Scenes[idx].Status = "REPAIRING"
		})
		rt.addLog("repair", "info", fmt.Sprintf("分镜 %d 触发第 %d/%d 轮无状态局部修复...", sceneSpec.SceneIdx, attempt+1, p.maxRepairRounds))

		fixRes, fixErr := repairer.Fix(ctx, agent.RepairRequest{
			TaskID:      taskID,
			Scene:       sceneSpec,
			CurrentCode: currentCode,
			Feedback:    *feedback,
			Round:       attempt + 1,
			Tier:        agent.TierStrong,
		})
		if fixErr != nil {
			return fmt.Errorf("Repair 第 %d 轮调用失败: %w", attempt+1, fixErr)
		}

		currentCode = fixRes.Code
		sceneName = fixRes.SceneName
		rt.update(func(snap *TaskSnapshot) {
			snap.Scenes[idx].Code = currentCode
			snap.Scenes[idx].SceneName = sceneName
		})
		rt.addLog("repair", "info", fmt.Sprintf("分镜 %d 第 %d 轮修复代码已生成（%d tokens），重新进入沙箱校验", sceneSpec.SceneIdx, attempt+1, fixRes.Usage.TotalTokens))
	}

	return errors.New("未知流水线退出")
}

func (s *StudioServer) finishTaskError(ctx context.Context, rt *taskRuntime, stage string, err error) {
	status := "FAILED"
	level := "error"
	if ctx.Err() != nil || errors.Is(err, sandbox.ErrRenderCanceled) || errors.Is(err, context.Canceled) {
		status = "CANCELED"
		level = "warn"
	}
	rt.update(func(snap *TaskSnapshot) {
		snap.Status = status
		snap.CurrentStage = stage
		snap.Error = err.Error()
		snap.Finished = true
		for i := range snap.Scenes {
			if snap.Scenes[i].Status != "DONE" {
				snap.Scenes[i].Status = status
			}
		}
	})
	rt.addLog(stage, level, fmt.Sprintf("任务结束 (%s): %v", status, err))
}

func (s *StudioServer) handleGetTask(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.getTask(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
		return
	}
	writeJSON(w, http.StatusOK, rt.snapshotCopy())
}

func (s *StudioServer) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.getTask(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
		return
	}
	rt.addLog("cancel", "warn", "收到用户取消指令，正在中断请求并强杀活跃容器...")
	rt.cancel()
	writeJSON(w, http.StatusOK, map[string]string{"status": "canceling"})
}

func (s *StudioServer) handleTaskEvents(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.getTask(r.PathValue("id"))
	if !ok {
		http.Error(w, "任务不存在", http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "当前连接不支持 SSE", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	initial, ch, unsubscribe := rt.subscribe()
	defer unsubscribe()

	if err := writeSSE(w, flusher, "snapshot", initial); err != nil {
		return
	}
	if initial.Finished {
		return
	}

	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case snap := <-ch:
			if err := writeSSE(w, flusher, "update", snap); err != nil {
				return
			}
			if snap.Finished {
				return
			}
		}
	}
}

func (s *StudioServer) handleServeVideo(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.getTask(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	sceneIdx, err := strconv.Atoi(r.PathValue("scene"))
	if err != nil || sceneIdx <= 0 {
		http.NotFound(w, r)
		return
	}
	snap := rt.snapshotCopy()
	for _, sc := range snap.Scenes {
		if sc.SceneIdx == sceneIdx && sc.LocalPath != "" {
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeFile(w, r, sc.LocalPath)
			return
		}
	}
	http.NotFound(w, r)
}

func (s *StudioServer) handleServeFinalVideo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeSegment(id) {
		http.NotFound(w, r)
		return
	}
	finalPath := filepath.Join(s.outputRoot, id, "final.mp4")
	if info, err := os.Stat(finalPath); err == nil && !info.IsDir() && info.Size() > 0 {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeFile(w, r, finalPath)
		return
	}
	http.NotFound(w, r)
}

func (s *StudioServer) handleServeOutputMP4(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	file := r.PathValue("file")
	if !isSafeSegment(id) || !isSafeSegment(file) || !strings.HasSuffix(strings.ToLower(file), ".mp4") {
		http.NotFound(w, r)
		return
	}
	target := filepath.Join(s.outputRoot, id, file)
	info, err := os.Stat(target)
	if err != nil || info.IsDir() || info.Size() == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeFile(w, r, target)
}

type taskMetaFile struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Topic      string    `json:"topic"`
	SceneCount int       `json:"scene_count"`
	CreatedAt  time.Time `json:"created_at"`
}

type galleryScene struct {
	Idx  int    `json:"idx"`
	File string `json:"file"`
	URL  string `json:"url"`
	Path string `json:"path"`
}

type galleryItem struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Topic      string         `json:"topic,omitempty"`
	UpdatedAt  string         `json:"updated_at"`
	HasFinal   bool           `json:"has_final"`
	FinalURL   string         `json:"final_url,omitempty"`
	FinalPath  string         `json:"final_path,omitempty"`
	SceneCount int            `json:"scene_count"`
	Scenes     []galleryScene `json:"scenes"`
}

func (s *StudioServer) handleGallery(w http.ResponseWriter, _ *http.Request) {
	entries, err := os.ReadDir(s.outputRoot)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []galleryItem{}})
		return
	}

	type dirEntryWithTime struct {
		name string
		mod  time.Time
	}
	var dirs []dirEntryWithTime
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "task-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, dirEntryWithTime{name: e.Name(), mod: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].mod.After(dirs[j].mod)
	})

	items := make([]galleryItem, 0, len(dirs))
	for _, d := range dirs {
		taskDir := filepath.Join(s.outputRoot, d.name)
		scenes := scanSceneMP4s(taskDir, d.name)
		finalPath := filepath.Join(taskDir, "final.mp4")
		hasFinal := false
		if info, err := os.Stat(finalPath); err == nil && !info.IsDir() && info.Size() > 0 {
			hasFinal = true
		}
		if !hasFinal && len(scenes) == 0 {
			continue
		}

		title := d.name
		topic := ""
		if meta, err := readTaskMeta(taskDir); err == nil {
			if strings.TrimSpace(meta.Title) != "" {
				title = meta.Title
			}
			topic = meta.Topic
		}

		item := galleryItem{
			ID:         d.name,
			Title:      title,
			Topic:      topic,
			UpdatedAt:  d.mod.Format("01-02 15:04:05"),
			HasFinal:   hasFinal,
			SceneCount: len(scenes),
			Scenes:     scenes,
		}
		if hasFinal {
			item.FinalURL = fmt.Sprintf("/api/outputs/%s/final.mp4", d.name)
			item.FinalPath = finalPath
		} else if len(scenes) == 1 {
			// 兼容旧单分镜目录：单分镜本身就是完整成片
			item.HasFinal = true
			item.FinalURL = scenes[0].URL
			item.FinalPath = scenes[0].Path
		}
		items = append(items, item)
		if len(items) >= 20 {
			break
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *StudioServer) handleGalleryMerge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeSegment(id) || !strings.HasPrefix(id, "task-") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的任务目录 ID"})
		return
	}
	taskDir := filepath.Join(s.outputRoot, id)
	scenes := scanSceneMP4s(taskDir, id)
	if len(scenes) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "该任务目录下没有可拼接的分镜 MP4"})
		return
	}

	files := make([]string, 0, len(scenes))
	for _, sc := range scenes {
		files = append(files, sc.Path)
	}
	finalPath := filepath.Join(taskDir, "final.mp4")
	if err := s.mergeFn(r.Context(), taskDir, files, finalPath); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "拼接失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"final_url":  fmt.Sprintf("/api/outputs/%s/final.mp4", id),
		"final_path": finalPath,
	})
}

func scanSceneMP4s(taskDir, taskID string) []galleryScene {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return nil
	}
	var scenes []galleryScene
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "scene_") || !strings.HasSuffix(name, ".mp4") {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimPrefix(name, "scene_"), ".mp4")
		idx, err := strconv.Atoi(numStr)
		if err != nil || idx <= 0 {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			continue
		}
		scenes = append(scenes, galleryScene{
			Idx:  idx,
			File: name,
			URL:  fmt.Sprintf("/api/outputs/%s/%s", taskID, name),
			Path: filepath.Join(taskDir, name),
		})
	}
	sort.Slice(scenes, func(i, j int) bool {
		return scenes[i].Idx < scenes[j].Idx
	})
	return scenes
}

func isSafeSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, `/\`) && !strings.Contains(s, "..")
}

func writeTaskMeta(taskDir string, meta taskMetaFile) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(taskDir, "task_meta.json"), data, 0o644)
}

func readTaskMeta(taskDir string) (*taskMetaFile, error) {
	data, err := os.ReadFile(filepath.Join(taskDir, "task_meta.json"))
	if err != nil {
		return nil, err
	}
	var meta taskMetaFile
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func (s *StudioServer) getTask(id string) (*taskRuntime, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rt, ok := s.tasks[id]
	return rt, ok
}

func (s *StudioServer) mergeJev(baseURL, apiKey string, enabled *bool) (config.JevConfig, bool) {
	out := s.cfg.Jev
	if u := strings.TrimSpace(baseURL); u != "" {
		out.BaseURL = u
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		out.APIKey = k
	}
	en := s.cfg.Flags.EnableJev
	if enabled != nil {
		en = *enabled
	}
	return out, en
}

func mergeEndpoint(base config.ModelEndpoint, override *ModelOverride) config.ModelEndpoint {
	out := base
	if override != nil {
		if u := strings.TrimSpace(override.BaseURL); u != "" {
			out.BaseURL = u
		}
		if k := strings.TrimSpace(override.APIKey); k != "" {
			out.APIKey = k
		}
		if m := strings.TrimSpace(override.Model); m != "" {
			out.Model = m
		}
	}

	lowerModel := strings.ToLower(out.Model)
	isThinking := strings.Contains(lowerModel, "reasoner") ||
		strings.Contains(lowerModel, "deepseek-r1") ||
		strings.Contains(lowerModel, "thinking")
	if isThinking && out.Timeout < 240*time.Second {
		out.Timeout = 240 * time.Second
	} else if out.Timeout < 120*time.Second {
		out.Timeout = 120 * time.Second
	}
	return out
}

func isConfiguredKey(key string) bool {
	k := strings.TrimSpace(key)
	return k != "" && !strings.HasPrefix(k, "your-")
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes))
	if err != nil {
		return fmt.Errorf("读取请求体失败: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return errors.New("请求体不能为空")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("JSON 格式非法: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func newTaskID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("task-%s-%s", time.Now().Format("150405"), hex.EncodeToString(b[:]))
}
