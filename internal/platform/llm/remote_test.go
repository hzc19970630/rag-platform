package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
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
