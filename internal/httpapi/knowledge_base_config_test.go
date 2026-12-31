package httpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/config"
)

func TestReadOnlySystemConfigurationFallsBackToDefaultParserVersion(t *testing.T) {
	for _, raw := range []string{"", "   "} {
		view := readOnlySystemConfiguration(config.Config{ParserVersion: raw})
		if view.Parser.Version != config.DefaultParserVersion {
			t.Fatalf("ParserVersion(%q) = %q, want %q", raw, view.Parser.Version, config.DefaultParserVersion)
		}
	}
}

func TestReadOnlySystemConfigurationProjectsFieldsWithoutSecrets(t *testing.T) {
	formats := []string{"pdf-text", "markdown"}
	cfg := config.Config{
		ParserVersion:    "  docreader-custom  ",
		SupportedFormats: formats,
		Embedding: config.EmbeddingConfig{
			Source: "remote", Model: "embed-v3", Dimension: 1024,
			APIKey: "embed-secret-token", BaseURL: "https://internal-embed.local",
		},
		Chunk: config.ChunkConfig{
			Size: 800, Overlap: 120, Markers: []string{"\n\n", "."}, MinSize: 10,
		},
		Chat: config.ChatConfig{
			Source: "remote", Model: "chat-v2",
			APIKey: "chat-secret-token", BaseURL: "https://internal-chat.local",
		},
		Rerank: config.RerankConfig{
			Source: "remote", Model: "rerank-v1",
			APIKey: "rerank-secret-token", BaseURL: "https://internal-rerank.local",
		},
	}

	view := readOnlySystemConfiguration(cfg)
	formats[0] = "mutated"

	if view.Embedding.Source != "remote" || view.Embedding.Model != "embed-v3" || view.Embedding.Dimension != 1024 {
		t.Fatalf("unexpected embedding projection: %+v", view.Embedding)
	}
	if view.Chunking.Size != 800 || view.Chunking.Overlap != 120 || view.Chunking.SplitMarkers != "\n\n,." || view.Chunking.MinSize != 10 {
		t.Fatalf("unexpected chunking projection: %+v", view.Chunking)
	}
	if view.Chat.Source != "remote" || view.Chat.Model != "chat-v2" {
		t.Fatalf("unexpected chat projection: %+v", view.Chat)
	}
	if view.Rerank.Source != "remote" || view.Rerank.Model != "rerank-v1" {
		t.Fatalf("unexpected rerank projection: %+v", view.Rerank)
	}
	if view.Parser.Version != "docreader-custom" || len(view.Parser.SupportedFormats) != 2 || view.Parser.SupportedFormats[0] != "pdf-text" {
		t.Fatalf("unexpected parser projection (slice must be copied): %+v", view.Parser)
	}

	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	raw := string(encoded)
	for _, secret := range []string{"embed-secret-token", "chat-secret-token", "rerank-secret-token", "internal-embed.local", "internal-chat.local", "internal-rerank.local"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("read-only configuration leaked secret %q: %s", secret, raw)
		}
	}
}
