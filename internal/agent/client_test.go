package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

func TestClientChat_SuccessAndUsageHook(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("意外路径: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("解码请求体失败: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "deepseek-chat",
			"choices": [{"message": {"content": "{\"ok\":true}"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 120, "completion_tokens": 45, "total_tokens": 165}
		}`))
	}))
	defer srv.Close()

	var captured UsageRecord
	client := NewClient(
		config.ModelEndpoint{BaseURL: srv.URL + "/v1", APIKey: "sk-test", Model: "deepseek-chat", Timeout: 5 * time.Second},
		config.ModelEndpoint{},
		WithUsageHook(func(_ context.Context, rec UsageRecord) {
			captured = rec
		}),
	)

	sceneIdx := 1
	resp, err := client.Chat(context.Background(), ChatRequest{
		Tier:        TierStrong,
		Messages:    []Message{{Role: "user", Content: "hi"}},
		Temperature: Float64Ptr(0.2),
		JSONMode:    true,
		AgentRole:   "planner",
		TaskID:      "task-1",
		SceneIdx:    &sceneIdx,
	})
	if err != nil {
		t.Fatalf("Chat 失败: %v", err)
	}

	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q, 期望 Bearer sk-test", gotAuth)
	}
	if _, ok := gotBody["response_format"]; !ok {
		t.Errorf("JSONMode=true 时应携带 response_format: %+v", gotBody)
	}
	if resp.Content != `{"ok":true}` || resp.TotalTokens != 165 {
		t.Errorf("响应不符合预期: %+v", resp)
	}
	if !captured.Success || captured.PromptTokens != 120 || captured.CompletionTokens != 45 || captured.AgentRole != "planner" {
		t.Errorf("UsageHook 记录不符合预期: %+v", captured)
	}
}

func TestClientChat_Retries429And500ThenSucceeds(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`bad gateway`))
			return
		}
		_, _ = w.Write([]byte(`{
			"model": "deepseek-chat",
			"choices": [{"message": {"content": "recovered"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5}
		}`))
	}))
	defer srv.Close()

	client := NewClient(
		config.ModelEndpoint{BaseURL: srv.URL, Model: "deepseek-chat", Timeout: 5 * time.Second},
		config.ModelEndpoint{},
		WithRetryPolicy(2, 10*time.Millisecond),
	)

	resp, err := client.Chat(context.Background(), ChatRequest{
		Tier:     TierStrong,
		Messages: []Message{{Role: "user", Content: "retry me"}},
	})
	if err != nil {
		t.Fatalf("重试后应成功，实际报错: %v", err)
	}
	if resp.Content != "recovered" || attempts.Load() != 3 {
		t.Errorf("期望第 3 次成功且内容为 recovered，实际 attempts=%d, resp=%+v", attempts.Load(), resp)
	}
}

func TestClientChat_DoesNotRetry400(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid request"}`))
	}))
	defer srv.Close()

	client := NewClient(
		config.ModelEndpoint{BaseURL: srv.URL, Model: "deepseek-chat", Timeout: 5 * time.Second},
		config.ModelEndpoint{},
		WithRetryPolicy(2, 10*time.Millisecond),
	)

	_, err := client.Chat(context.Background(), ChatRequest{
		Tier:     TierStrong,
		Messages: []Message{{Role: "user", Content: "bad"}},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("期望返回 400 APIError，实际: %v", err)
	}
	if attempts.Load() != 1 {
		t.Errorf("400 客户端错误不应重试，实际尝试=%d", attempts.Load())
	}
}

func TestClientChat_DeepSeekReasonerOmitsTempAndJSONMode(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{
			"model": "deepseek-reasoner",
			"choices": [{"message": {"content": "final answer", "reasoning_content": "step by step"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 20, "completion_tokens": 30}
		}`))
	}))
	defer srv.Close()

	client := NewClient(
		config.ModelEndpoint{BaseURL: srv.URL, Model: "deepseek-reasoner", Timeout: 5 * time.Second},
		config.ModelEndpoint{},
	)

	resp, err := client.Chat(context.Background(), ChatRequest{
		Tier:        TierStrong,
		Messages:    []Message{{Role: "user", Content: "think"}},
		Temperature: Float64Ptr(0.3),
		JSONMode:    true,
	})
	if err != nil {
		t.Fatalf("Chat 失败: %v", err)
	}
	if _, hasTemp := gotBody["temperature"]; hasTemp {
		t.Errorf("deepseek-reasoner 不应携带 temperature: %+v", gotBody)
	}
	if _, hasRF := gotBody["response_format"]; hasRF {
		t.Errorf("deepseek-reasoner 不应携带 response_format: %+v", gotBody)
	}
	if resp.ReasoningContent != "step by step" || resp.Content != "final answer" {
		t.Errorf("未正确解析 reasoning_content/content: %+v", resp)
	}
}
