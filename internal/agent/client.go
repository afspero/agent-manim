// Package agent 实现面向科普视频生成的 LLM 双模型客户端与 Planner/Coder/Repair 等核心 Agent。
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

// ModelTier 区分强模型（复杂规划/代码/修复）与轻量模型（简单分镜降本）。
type ModelTier string

const (
	TierStrong ModelTier = "strong"
	TierLight  ModelTier = "light"

	defaultMaxRetries     = 2
	defaultInitialBackoff = 500 * time.Millisecond
	maxErrorBodyBytes     = 4096
)

// Message 表示 OpenAI 兼容协议中的单条对话消息。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest 描述一次模型调用请求。
type ChatRequest struct {
	Tier        ModelTier
	Messages    []Message
	Temperature *float64
	MaxTokens   int
	JSONMode    bool

	// 埋点与追踪元信息（供 trace_logs 落库与 Token 预算熔断使用）
	AgentRole string
	TaskID    string
	SceneIdx  *int
}

// ChatResponse 表示模型返回内容与本次调用的用量/耗时统计。
type ChatResponse struct {
	Content          string
	ReasoningContent string
	Model            string
	FinishReason     string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	Latency          time.Duration
}

// UsageRecord 是每次模型请求结束后抛给上层的观测记录（成功和失败都会触发）。
type UsageRecord struct {
	TaskID           string
	SceneIdx         *int
	AgentRole        string
	ModelName        string
	PromptTokens     int
	CompletionTokens int
	LatencyMs        int64
	Success          bool
	Err              error
}

// UsageHook 允许调用方注入 Token 熔断统计与 trace_logs 落库逻辑。
type UsageHook func(ctx context.Context, rec UsageRecord)

// ChatCompleter 抽象模型对话接口，便于 Planner/Coder/Repair 单元测试注入桩实现。
type ChatCompleter interface {
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

// APIError 表示上游模型接口返回了非 2xx HTTP 状态码。
type APIError struct {
	StatusCode int
	Body       string
	Retryable  bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("LLM API 请求失败 (status=%d): %s", e.StatusCode, e.Body)
}

// Client 封装标准库 net/http 的 OpenAI 兼容客户端（适配 DeepSeek / OpenAI / vLLM / Ollama）。
type Client struct {
	strong         config.ModelEndpoint
	light          config.ModelEndpoint
	httpClient     *http.Client
	maxRetries     int
	initialBackoff time.Duration
	onUsage        UsageHook
}

// ClientOption 用于自定义 Client 行为（如注入重试策略、自定义 HTTPClient 或埋点回调）。
type ClientOption func(*Client)

func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

func WithRetryPolicy(maxRetries int, initialBackoff time.Duration) ClientOption {
	return func(c *Client) {
		if maxRetries >= 0 {
			c.maxRetries = maxRetries
		}
		if initialBackoff > 0 {
			c.initialBackoff = initialBackoff
		}
	}
}

func WithUsageHook(hook UsageHook) ClientOption {
	return func(c *Client) {
		c.onUsage = hook
	}
}

// NewClient 创建管理强/弱双模型端点的 OpenAI 兼容客户端。
func NewClient(strong, light config.ModelEndpoint, opts ...ClientOption) *Client {
	c := &Client{
		strong:         strong,
		light:          light,
		httpClient:     &http.Client{},
		maxRetries:     defaultMaxRetries,
		initialBackoff: defaultInitialBackoff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

type openAIChatRequest struct {
	Model          string          `json:"model"`
	Messages       []Message       `json:"messages"`
	Temperature    *float64        `json:"temperature,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type openAIChatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Chat 发送一次 OpenAI 兼容的 Chat Completions 请求，自动处理超时、429/5xx 指数退避重试与埋点。
func (c *Client) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("Chat 请求消息列表不能为空")
	}

	ep := c.endpointFor(req.Tier)
	if strings.TrimSpace(ep.BaseURL) == "" {
		return nil, fmt.Errorf("模型端点 %s 未配置 BaseURL", req.Tier)
	}
	if strings.TrimSpace(ep.Model) == "" {
		return nil, fmt.Errorf("模型端点 %s 未配置 Model", req.Tier)
	}

	payload := openAIChatRequest{
		Model:     ep.Model,
		Messages:  req.Messages,
		MaxTokens: req.MaxTokens,
	}
	// DeepSeek reasoner 等推理模型不建议传 temperature，避免部分网关报错
	if req.Temperature != nil && !isReasoningModel(ep.Model) {
		payload.Temperature = req.Temperature
	}
	if req.JSONMode && !isReasoningModel(ep.Model) {
		payload.ResponseFormat = &responseFormat{Type: "json_object"}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("序列化 Chat 请求失败: %w", err)
	}

	endpointURL := strings.TrimRight(ep.BaseURL, "/") + "/chat/completions"
	start := time.Now()

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			wait := c.initialBackoff << (attempt - 1)
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				lastErr = ctx.Err()
				c.emitUsage(ctx, req, ep.Model, nil, time.Since(start), lastErr)
				return nil, lastErr
			case <-timer.C:
			}
		}

		resp, retryable, err := c.doOnce(ctx, ep, endpointURL, bodyBytes)
		if err == nil {
			resp.Latency = time.Since(start)
			if resp.Model == "" {
				resp.Model = ep.Model
			}
			c.emitUsage(ctx, req, resp.Model, resp, resp.Latency, nil)
			return resp, nil
		}

		lastErr = err
		if !retryable || ctx.Err() != nil {
			break
		}
	}

	c.emitUsage(ctx, req, ep.Model, nil, time.Since(start), lastErr)
	return nil, lastErr
}

func (c *Client) doOnce(ctx context.Context, ep config.ModelEndpoint, endpointURL string, bodyBytes []byte) (*ChatResponse, bool, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if ep.Timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, ep.Timeout)
		defer cancel()
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, false, fmt.Errorf("构造 HTTP 请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(ep.APIKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(ep.APIKey))
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, false, fmt.Errorf("模型 %s 响应超时 (%s): %w", ep.Model, ep.Timeout, err)
		}
		// 上游主动取消或总超时不再重试；瞬时网络抖动允许重试
		retryable := ctx.Err() == nil
		return nil, retryable, fmt.Errorf("调用 LLM HTTP 接口失败: %w", err)
	}
	defer httpResp.Body.Close()

	respBytes, err := io.ReadAll(httpResp.Body)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, false, fmt.Errorf("读取模型 %s 响应超时 (%s): %w", ep.Model, ep.Timeout, err)
		}
		return nil, ctx.Err() == nil, fmt.Errorf("读取 LLM 响应失败: %w", err)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		retryable := httpResp.StatusCode == http.StatusTooManyRequests || httpResp.StatusCode >= 500
		snippet := strings.TrimSpace(string(respBytes))
		if len(snippet) > maxErrorBodyBytes {
			snippet = snippet[:maxErrorBodyBytes] + "..."
		}
		return nil, retryable, &APIError{
			StatusCode: httpResp.StatusCode,
			Body:       snippet,
			Retryable:  retryable,
		}
	}

	var decoded openAIChatResponse
	if err := json.Unmarshal(respBytes, &decoded); err != nil {
		return nil, false, fmt.Errorf("解析 LLM JSON 响应失败: %w", err)
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return nil, false, fmt.Errorf("LLM 返回错误: %s", decoded.Error.Message)
	}
	if len(decoded.Choices) == 0 {
		return nil, false, errors.New("LLM 响应中 choices 为空")
	}

	choice := decoded.Choices[0]
	total := decoded.Usage.TotalTokens
	if total == 0 {
		total = decoded.Usage.PromptTokens + decoded.Usage.CompletionTokens
	}

	return &ChatResponse{
		Content:          choice.Message.Content,
		ReasoningContent: choice.Message.ReasoningContent,
		Model:            decoded.Model,
		FinishReason:     choice.FinishReason,
		PromptTokens:     decoded.Usage.PromptTokens,
		CompletionTokens: decoded.Usage.CompletionTokens,
		TotalTokens:      total,
	}, false, nil
}

func (c *Client) endpointFor(tier ModelTier) config.ModelEndpoint {
	if tier == TierLight && strings.TrimSpace(c.light.BaseURL) != "" {
		return c.light
	}
	return c.strong
}

func (c *Client) emitUsage(ctx context.Context, req ChatRequest, model string, resp *ChatResponse, latency time.Duration, err error) {
	if c.onUsage == nil {
		return
	}
	rec := UsageRecord{
		TaskID:    req.TaskID,
		SceneIdx:  req.SceneIdx,
		AgentRole: req.AgentRole,
		ModelName: model,
		LatencyMs: latency.Milliseconds(),
		Success:   err == nil,
		Err:       err,
	}
	if resp != nil {
		rec.PromptTokens = resp.PromptTokens
		rec.CompletionTokens = resp.CompletionTokens
	}
	c.onUsage(ctx, rec)
}

func isReasoningModel(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lower, "reasoner") || strings.Contains(lower, "deepseek-r1")
}

// Float64Ptr 返回 float64 指针，方便配置可选 Temperature。
func Float64Ptr(v float64) *float64 {
	return &v
}
