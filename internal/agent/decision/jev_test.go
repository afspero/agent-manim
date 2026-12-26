package decision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

func TestJevDegradesWhenDisabledOrUnconfigured(t *testing.T) {
	c := NewClient(config.JevConfig{}, true)
	if c.IsActive() {
		t.Fatal("未配置 BaseURL 时 IsActive 应为 false")
	}

	choiceRes := c.Choice(context.Background(), "route", []string{"SIMPLE", "COMPLEX"}, "COMPLEX")
	if !choiceRes.Degraded || choiceRes.Choice != "COMPLEX" {
		t.Errorf("未配置时 Choice 应降级返回 COMPLEX，实际: %+v", choiceRes)
	}

	boolRes := c.Boolean(context.Background(), "clean?", "", false)
	if !boolRes.Degraded || boolRes.Value != false {
		t.Errorf("未配置时 Boolean 应降级返回 false，实际: %+v", boolRes)
	}

	scoreRes := c.Score(context.Background(), "relevance", 0.5)
	if !scoreRes.Degraded || scoreRes.Score != 0.5 {
		t.Errorf("未配置时 Score 应降级返回 0.5，实际: %+v", scoreRes)
	}
}

func TestJevAllPrimitivesSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/decisions/choice":
			_, _ = w.Write([]byte(`{"choice":"SIMPLE","confidence":0.93}`))
		case "/v1/decisions/score":
			_, _ = w.Write([]byte(`{"score":0.86,"confidence":0.91}`))
		case "/v1/decisions/boolean":
			_, _ = w.Write([]byte(`{"value":true,"confidence":0.95}`))
		case "/v1/decisions/box":
			_, _ = w.Write([]byte(`{"boxes":[{"x":0.1,"y":0.2,"width":0.3,"height":0.2,"label":"overlap"}],"confidence":0.88}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var hookCount int
	c := NewClient(
		config.JevConfig{BaseURL: srv.URL, APIKey: "jev-key", Timeout: 2 * time.Second},
		true,
		WithDecisionHook(func(_ context.Context, _ DecisionRecord) {
			hookCount++
		}),
	)

	ch := c.Choice(context.Background(), "difficulty", []string{"SIMPLE", "COMPLEX"}, "COMPLEX")
	if ch.Degraded || ch.Choice != "SIMPLE" || ch.Confidence < 0.9 {
		t.Fatalf("Choice 结果异常: %+v", ch)
	}

	sc := c.Score(context.Background(), "mem relevance", 0.0)
	if sc.Degraded || sc.Score != 0.86 {
		t.Fatalf("Score 结果异常: %+v", sc)
	}

	bo := c.Boolean(context.Background(), "frame clean?", "base64img", false)
	if bo.Degraded || !bo.Value || bo.Confidence < 0.9 {
		t.Fatalf("Boolean 结果异常: %+v", bo)
	}

	bx := c.Box(context.Background(), "find overlap", "base64img")
	if bx.Degraded || len(bx.Boxes) != 1 || bx.Boxes[0].Label != "overlap" {
		t.Fatalf("Box 结果异常: %+v", bx)
	}

	if hookCount != 4 {
		t.Errorf("期望触发 4 次 DecisionHook，实际=%d", hookCount)
	}
}

func TestJevDegradesOnTimeoutAndServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/decisions/boolean" {
			time.Sleep(250 * time.Millisecond)
			_, _ = w.Write([]byte(`{"value":true,"confidence":0.99}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`internal error`))
	}))
	defer srv.Close()

	c := NewClient(config.JevConfig{BaseURL: srv.URL, Timeout: 80 * time.Millisecond}, true)

	bo := c.Boolean(context.Background(), "visual gate", "img", false)
	if !bo.Degraded || bo.Value != false || bo.Err == nil {
		t.Fatalf("超时时 Boolean 应降级返回 fallback=false: %+v", bo)
	}

	ch := c.Choice(context.Background(), "route", []string{"SIMPLE", "COMPLEX"}, "COMPLEX")
	if !ch.Degraded || ch.Choice != "COMPLEX" || ch.Err == nil {
		t.Fatalf("500 时 Choice 应降级返回 fallback=COMPLEX: %+v", ch)
	}
}
