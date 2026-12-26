// Package decision 实现 Jev（System 1 非生成式决策模型）HTTP 客户端与异常降级兜底。
// 支持 Choice / Score / Boolean / Box 四类决策原语及校准置信度；
// 当关闭开关、未配置 JEV_BASE_URL 或上游超时/故障时，自动返回调用方指定的安全兜底值。
package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

const defaultJevTimeout = 5 * time.Second

// ChoiceResult 表示多选分类决策结果与校准置信度。
type ChoiceResult struct {
	Choice     string
	Confidence float64
	Degraded   bool
	Latency    time.Duration
	Err        error
}

// ScoreResult 表示连续打分决策结果（通常归一化到 [0, 1]）。
type ScoreResult struct {
	Score      float64
	Confidence float64
	Degraded   bool
	Latency    time.Duration
	Err        error
}

// BooleanResult 表示二元门控（是/否）决策结果与校准置信度。
type BooleanResult struct {
	Value      bool
	Confidence float64
	Degraded   bool
	Latency    time.Duration
	Err        error
}

// BoundingBox 表示视觉画面中检出的问题区域归一化坐标。
type BoundingBox struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Label  string  `json:"label,omitempty"`
}

// BoxResult 表示视觉定位检测结果与校准置信度。
type BoxResult struct {
	Boxes      []BoundingBox
	Confidence float64
	Degraded   bool
	Latency    time.Duration
	Err        error
}

// DecisionRecord 用于向 trace_logs 上报每次 Jev 决策耗时与成功/降级状态。
type DecisionRecord struct {
	Primitive  string // choice / score / boolean / box
	LatencyMs  int64
	Confidence float64
	Success    bool
	Degraded   bool
	Err        error
}

// DecisionHook 是 Jev 调用观测回调。
type DecisionHook func(ctx context.Context, rec DecisionRecord)

// Client 封装 Jev HTTP Decisions API 与降级开关。
type Client struct {
	cfg        config.JevConfig
	enabled    bool
	httpClient *http.Client
	onDecision DecisionHook
}

// Option 用于自定义 Jev Client。
type Option func(*Client)

func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

func WithDecisionHook(hook DecisionHook) Option {
	return func(c *Client) {
		c.onDecision = hook
	}
}

// NewClient 创建 Jev 决策客户端。若 enabled=false 或 cfg.BaseURL 为空，所有决策自动走降级兜底。
func NewClient(cfg config.JevConfig, enabled bool, opts ...Option) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultJevTimeout
	}
	c := &Client{
		cfg:        cfg,
		enabled:    enabled,
		httpClient: &http.Client{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// IsActive 返回 Jev 客户端当前是否已启用且配置了有效端点。
func (c *Client) IsActive() bool {
	return c != nil && c.enabled && strings.TrimSpace(c.cfg.BaseURL) != ""
}

// Choice 执行多选分类（如意图路由 NEW_VIDEO/EDIT_SCENE/UNSUPPORTED 或分镜难度 SIMPLE/COMPLEX）。
func (c *Client) Choice(ctx context.Context, prompt string, options []string, fallback string) ChoiceResult {
	start := time.Now()
	if !c.IsActive() || len(options) == 0 {
		res := ChoiceResult{Choice: fallback, Confidence: 0, Degraded: true, Latency: time.Since(start)}
		c.emit(ctx, "choice", res.Latency, 0, true, true, nil)
		return res
	}

	reqBody := map[string]any{
		"prompt":  prompt,
		"options": options,
	}
	var resp struct {
		Choice     string  `json:"choice"`
		Value      string  `json:"value"`
		Confidence float64 `json:"confidence"`
	}
	err := c.postJSON(ctx, "/v1/decisions/choice", reqBody, &resp)
	latency := time.Since(start)
	if err != nil {
		c.emit(ctx, "choice", latency, 0, false, true, err)
		return ChoiceResult{Choice: fallback, Confidence: 0, Degraded: true, Latency: latency, Err: err}
	}

	chosen := strings.TrimSpace(resp.Choice)
	if chosen == "" {
		chosen = strings.TrimSpace(resp.Value)
	}
	if chosen == "" {
		err = fmt.Errorf("Jev choice 返回为空")
		c.emit(ctx, "choice", latency, 0, false, true, err)
		return ChoiceResult{Choice: fallback, Confidence: 0, Degraded: true, Latency: latency, Err: err}
	}

	c.emit(ctx, "choice", latency, resp.Confidence, true, false, nil)
	return ChoiceResult{Choice: chosen, Confidence: resp.Confidence, Degraded: false, Latency: latency}
}

// Score 执行相关性/难度打分（如记忆精排、分镜复杂度评估）。
func (c *Client) Score(ctx context.Context, prompt string, fallback float64) ScoreResult {
	start := time.Now()
	if !c.IsActive() {
		res := ScoreResult{Score: fallback, Confidence: 0, Degraded: true, Latency: time.Since(start)}
		c.emit(ctx, "score", res.Latency, 0, true, true, nil)
		return res
	}

	reqBody := map[string]any{
		"prompt": prompt,
	}
	var resp struct {
		Score      float64 `json:"score"`
		Confidence float64 `json:"confidence"`
	}
	err := c.postJSON(ctx, "/v1/decisions/score", reqBody, &resp)
	latency := time.Since(start)
	if err != nil {
		c.emit(ctx, "score", latency, 0, false, true, err)
		return ScoreResult{Score: fallback, Confidence: 0, Degraded: true, Latency: latency, Err: err}
	}

	c.emit(ctx, "score", latency, resp.Confidence, true, false, nil)
	return ScoreResult{Score: resp.Score, Confidence: resp.Confidence, Degraded: false, Latency: latency}
}

// Boolean 执行二元门控判断（如安全风控、视觉前置放行、复盘门控）。
func (c *Client) Boolean(ctx context.Context, prompt string, imageBase64 string, fallback bool) BooleanResult {
	start := time.Now()
	if !c.IsActive() {
		res := BooleanResult{Value: fallback, Confidence: 0, Degraded: true, Latency: time.Since(start)}
		c.emit(ctx, "boolean", res.Latency, 0, true, true, nil)
		return res
	}

	reqBody := map[string]any{
		"prompt": prompt,
	}
	if strings.TrimSpace(imageBase64) != "" {
		reqBody["image_base64"] = imageBase64
	}

	var resp struct {
		Value      bool    `json:"value"`
		Confidence float64 `json:"confidence"`
	}
	err := c.postJSON(ctx, "/v1/decisions/boolean", reqBody, &resp)
	latency := time.Since(start)
	if err != nil {
		c.emit(ctx, "boolean", latency, 0, false, true, err)
		return BooleanResult{Value: fallback, Confidence: 0, Degraded: true, Latency: latency, Err: err}
	}

	c.emit(ctx, "boolean", latency, resp.Confidence, true, false, nil)
	return BooleanResult{Value: resp.Value, Confidence: resp.Confidence, Degraded: false, Latency: latency}
}

// Box 在视觉质检预览图上定位疑似瑕疵区域，供 VLM 聚焦审查。
func (c *Client) Box(ctx context.Context, prompt string, imageBase64 string) BoxResult {
	start := time.Now()
	if !c.IsActive() || strings.TrimSpace(imageBase64) == "" {
		res := BoxResult{Degraded: true, Latency: time.Since(start)}
		c.emit(ctx, "box", res.Latency, 0, true, true, nil)
		return res
	}

	reqBody := map[string]any{
		"prompt":       prompt,
		"image_base64": imageBase64,
	}
	var resp struct {
		Boxes      []BoundingBox `json:"boxes"`
		Confidence float64       `json:"confidence"`
	}
	err := c.postJSON(ctx, "/v1/decisions/box", reqBody, &resp)
	latency := time.Since(start)
	if err != nil {
		c.emit(ctx, "box", latency, 0, false, true, err)
		return BoxResult{Degraded: true, Latency: latency, Err: err}
	}

	c.emit(ctx, "box", latency, resp.Confidence, true, false, nil)
	return BoxResult{Boxes: resp.Boxes, Confidence: resp.Confidence, Degraded: false, Latency: latency}
}

func (c *Client) postJSON(ctx context.Context, path string, payload any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("序列化 Jev 请求失败: %w", err)
	}

	url := strings.TrimRight(c.cfg.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("构造 Jev HTTP 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(c.cfg.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.cfg.APIKey))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("请求 Jev API 失败: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("读取 Jev 响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Jev API 返回异常状态码 %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if err := json.Unmarshal(respBytes, out); err != nil {
		return fmt.Errorf("解析 Jev 响应 JSON 失败: %w", err)
	}
	return nil
}

func (c *Client) emit(ctx context.Context, primitive string, latency time.Duration, conf float64, success, degraded bool, err error) {
	if c.onDecision == nil {
		return
	}
	c.onDecision(ctx, DecisionRecord{
		Primitive:  primitive,
		LatencyMs:  latency.Milliseconds(),
		Confidence: conf,
		Success:    success,
		Degraded:   degraded,
		Err:        err,
	})
}
