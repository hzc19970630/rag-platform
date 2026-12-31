package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
)

func TestRemoteChatterVisionModelsAllowsOCRModelInCompleteAndStreamWhileBlockingTextModel(t *testing.T) {
	var seenModels []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenModels = append(seenModels, req.Model)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"model\":\"qwen-vl-max\",\"choices\":[{\"delta\":{\"content\":\"stream vision ok\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"qwen-vl-max","choices":[{"message":{"role":"assistant","content":"vision ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
	}))
	defer server.Close()

	chatter, err := NewRemoteChatter(RemoteChatterOptions{
		BaseURL:      server.URL,
		Model:        "qwen-max",
		Timeout:      2 * time.Second,
		VisionModels: []string{"qwen-vl-max"},
	})
	if err != nil {
		t.Fatalf("NewRemoteChatter: %v", err)
	}
	ctx := context.Background()

	// Default text model must NOT report vision support; configured OCR vision model MUST.
	if chatter.SupportsVision() {
		t.Fatal("default text model must not report SupportsVision=true")
	}
	if chatter.SupportsVisionModel(ctx, "qwen-max") || chatter.SupportsVisionModel(ctx, "") {
		t.Fatal("text model must not satisfy SupportsVisionModel")
	}
	if !chatter.SupportsVisionModel(ctx, "qwen-vl-max") {
		t.Fatal("configured VisionModels entry must satisfy SupportsVisionModel")
	}

	imgReq := model.ChatRequest{
		Query:  "transcribe",
		Images: []model.ImagePart{{MimeType: "image/png", Content: []byte("png")}},
	}
	// Images on text model must fail with ErrVisionUnsupported in both Complete and StreamComplete.
	imgReq.Model = "qwen-max"
	if _, err := chatter.Complete(ctx, imgReq); !errors.Is(err, model.ErrVisionUnsupported) {
		t.Fatalf("Complete on text model with images err = %v, want ErrVisionUnsupported", err)
	}
	if _, err := chatter.StreamComplete(ctx, imgReq, nil); !errors.Is(err, model.ErrVisionUnsupported) {
		t.Fatalf("StreamComplete on text model with images err = %v, want ErrVisionUnsupported", err)
	}

	// Images on OCR vision model must succeed in both Complete and StreamComplete.
	imgReq.Model = "qwen-vl-max"
	resp, err := chatter.Complete(ctx, imgReq)
	if err != nil || resp.Text != "vision ok" {
		t.Fatalf("Complete on vision model = (%+v, %v)", resp, err)
	}
	var streamed string
	sResp, err := chatter.StreamComplete(ctx, imgReq, func(delta string) error {
		streamed += delta
		return nil
	})
	if err != nil || sResp.Text != "stream vision ok" || streamed != "stream vision ok" {
		t.Fatalf("StreamComplete on vision model = (%+v, %q, %v)", sResp, streamed, err)
	}
	if len(seenModels) != 2 || seenModels[0] != "qwen-vl-max" || seenModels[1] != "qwen-vl-max" {
		t.Fatalf("unexpected upstream models: %v", seenModels)
	}
}

func TestIsReasoningModelMatchesOpenAIReasoningSeries(t *testing.T) {
	positive := []string{
		"o1", "o1-mini", "o1-preview", "o1-pro",
		"o3", "o3-mini", "o3-pro",
		"o4-mini", "o4-mini-high", "o4-mini-2025-04-16",
		"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5.1",
		"openai/o3-mini", "openrouter/openai/gpt-5@2025-08-07",
		"  O1-MINI@latest ",
	}
	for _, name := range positive {
		if !isReasoningModel(name) {
			t.Errorf("isReasoningModel(%q) = false, want true", name)
		}
	}
	negative := []string{
		"", "gpt-4o", "gpt-4o-mini", "gpt-4.1", "o2", "o10",
		"deepseek-r1", "qwen-max", "claude-3-5-sonnet", "openai/gpt-4o@2024-08-06",
	}
	for _, name := range negative {
		if isReasoningModel(name) {
			t.Errorf("isReasoningModel(%q) = true, want false", name)
		}
	}
}

func TestRemoteChatterReasoningModelsUseMaxCompletionTokensAndOmitTemperature(t *testing.T) {
	var rawPayloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rawPayloads = append(rawPayloads, raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"`+raw["model"].(string)+`","choices":[{"message":{"role":"assistant","content":"ok [1]"}}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
	}))
	defer server.Close()

	optTemp := 0.2
	chatter, err := NewRemoteChatter(RemoteChatterOptions{
		BaseURL:     server.URL,
		Model:       "gpt-4o",
		MaxTokens:   512,
		Temperature: &optTemp,
		Timeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteChatter: %v", err)
	}
	ctx := WithTemperature(context.Background(), 0.5)
	reqTemp := 0.7

	for _, m := range []string{"o1", "o3-mini", "openai/gpt-5@2025-08-07", "gpt-4o"} {
		if _, err := chatter.Complete(ctx, model.ChatRequest{
			Model:       m,
			Query:       "hello",
			MaxTokens:   1024,
			Temperature: &reqTemp,
		}); err != nil {
			t.Fatalf("Complete(%s): %v", m, err)
		}
	}
	if len(rawPayloads) != 4 {
		t.Fatalf("captured %d payloads, want 4", len(rawPayloads))
	}

	// First 3 are reasoning models: max_completion_tokens set, max_tokens & temperature omitted.
	for i, m := range []string{"o1", "o3-mini", "openai/gpt-5@2025-08-07"} {
		p := rawPayloads[i]
		if got, ok := p["max_completion_tokens"].(float64); !ok || int(got) != 1024 {
			t.Fatalf("model %s payload missing max_completion_tokens=1024: %#v", m, p)
		}
		if _, hasLegacy := p["max_tokens"]; hasLegacy {
			t.Fatalf("model %s payload must omit max_tokens: %#v", m, p)
		}
		if _, hasTemp := p["temperature"]; hasTemp {
			t.Fatalf("model %s payload must omit temperature: %#v", m, p)
		}
	}

	// 4th is gpt-4o: max_tokens and explicit temperature preserved, max_completion_tokens omitted.
	p4 := rawPayloads[3]
	if got, ok := p4["max_tokens"].(float64); !ok || int(got) != 1024 {
		t.Fatalf("gpt-4o payload missing max_tokens=1024: %#v", p4)
	}
	if _, hasMCT := p4["max_completion_tokens"]; hasMCT {
		t.Fatalf("gpt-4o payload must omit max_completion_tokens: %#v", p4)
	}
	if got, ok := p4["temperature"].(float64); !ok || got != 0.7 {
		t.Fatalf("gpt-4o payload missing temperature=0.7: %#v", p4)
	}
}

func TestRemoteChatterParsesReasoningContentInCompleteAndStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool   `json:"stream"`
			Model  string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"model\":\"deepseek-r1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"Step 1: analyze. \"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"deepseek-r1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"Step 2: verify.\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"deepseek-r1\",\"choices\":[{\"delta\":{\"content\":\"Final answer \"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"deepseek-r1\",\"choices\":[{\"delta\":{\"content\":\"[1].\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":15}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"deepseek-r1","choices":[{"message":{"role":"assistant","reasoning_content":"Internal chain of thought","content":"Grounded answer [1]."},"finish_reason":"stop"}],"usage":{"prompt_tokens":18,"completion_tokens":12}}`)
	}))
	defer server.Close()

	chatter, err := NewRemoteChatter(RemoteChatterOptions{
		BaseURL: server.URL, Model: "deepseek-r1", Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteChatter: %v", err)
	}

	// Non-streaming preserves clean final Content and captures ReasoningText separately.
	resp, err := chatter.Complete(context.Background(), model.ChatRequest{Query: "q"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Text != "Grounded answer [1]." || resp.ReasoningText != "Internal chain of thought" {
		t.Fatalf("Complete response = %+v", resp)
	}

	// Streaming forwards only Content deltas to onDelta (never leaking reasoning_content)
	// while recording aggregated ReasoningText cleanly.
	var streamed []string
	sResp, err := chatter.StreamComplete(context.Background(), model.ChatRequest{Query: "q"}, func(delta string) error {
		streamed = append(streamed, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if sResp.Text != "Final answer [1]." || strings.Join(streamed, "") != "Final answer [1]." {
		t.Fatalf("streamed content = (%q, %v), want Final answer [1].", sResp.Text, streamed)
	}
	if sResp.ReasoningText != "Step 1: analyze. Step 2: verify." {
		t.Fatalf("streamed ReasoningText = %q", sResp.ReasoningText)
	}
}

func TestRemoteChatterRejectsMidStreamEOFTruncationWithoutDoneOrFinishReason(t *testing.T) {
	t.Run("mid-stream EOF after content rejects without retrying", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			// Sends partial delta then closes connection with neither finish_reason nor [DONE].
			_, _ = io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"Half an answer\"}}]}\n\n")
		}))
		defer server.Close()

		chatter, err := NewRemoteChatter(RemoteChatterOptions{
			BaseURL: server.URL, Model: "m", Timeout: 2 * time.Second,
			Guard: resilience.New(resilience.Config{MaxAttempts: 3, BaseBackoff: time.Millisecond}),
		})
		if err != nil {
			t.Fatalf("NewRemoteChatter: %v", err)
		}
		var deltas []string
		_, err = chatter.StreamComplete(context.Background(), model.ChatRequest{Query: "q"}, func(d string) error {
			deltas = append(deltas, d)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "truncated") {
			t.Fatalf("expected truncated stream error, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("post-emission truncation must not retry (would duplicate deltas), calls=%d", calls.Load())
		}
		if len(deltas) != 1 || deltas[0] != "Half an answer" {
			t.Fatalf("unexpected deltas: %v", deltas)
		}
	})

	t.Run("EOF before any content delta is retried and succeeds on retry", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				// Reasoning-only chunk then abrupt EOF without finish_reason or [DONE].
				_, _ = io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking...\"}}]}\n\n")
				return
			}
			// Second attempt finishes cleanly with finish_reason="stop" (even without [DONE]).
			_, _ = io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"Recovered [1].\"},\"finish_reason\":\"stop\"}]}\n\n")
		}))
		defer server.Close()

		chatter, err := NewRemoteChatter(RemoteChatterOptions{
			BaseURL: server.URL, Model: "m", Timeout: 2 * time.Second,
			Guard: resilience.New(resilience.Config{MaxAttempts: 2, BaseBackoff: time.Millisecond}),
		})
		if err != nil {
			t.Fatalf("NewRemoteChatter: %v", err)
		}
		resp, err := chatter.StreamComplete(context.Background(), model.ChatRequest{Query: "q"}, nil)
		if err != nil {
			t.Fatalf("expected retry recovery after pre-content truncation: %v", err)
		}
		if calls.Load() != 2 || resp.Text != "Recovered [1]." {
			t.Fatalf("unexpected recovery: calls=%d resp=%+v", calls.Load(), resp)
		}
	})
}
