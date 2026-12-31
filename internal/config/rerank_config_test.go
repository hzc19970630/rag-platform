package config

import (
	"strings"
	"testing"
)

func TestRerankConfigValidateProtocol(t *testing.T) {
	for _, proto := range []string{"", "auto", "AUTO", "standard", "cohere_v2", "cohere_v1", "tei", "dashscope"} {
		cfg := RerankConfig{
			Source:   "remote",
			BaseURL:  "https://rerank.example.com/v1",
			Model:    "bge-reranker",
			Protocol: proto,
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("RerankConfig.Validate() rejected valid protocol %q: %v", proto, err)
		}
	}

	invalid := RerankConfig{
		Source:   "remote",
		BaseURL:  "https://rerank.example.com/v1",
		Model:    "bge-reranker",
		Protocol: "invalid-proto",
	}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "RERANK_PROTOCOL") {
		t.Fatalf("expected RERANK_PROTOCOL validation error, got %v", err)
	}
}

func TestLoadFromRerankProtocolValidatedAtStartup(t *testing.T) {
	baseEnv := func(extra map[string]string) map[string]string {
		env := map[string]string{
			"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
			"REDIS_ADDR":               "redis:6379",
			"DOCREADER_GRPC_ADDR":      "docreader:50051",
			"S3_ENDPOINT":              "minio:9000",
			"S3_BUCKET":                "bucket",
			"S3_ACCESS_KEY":            "key",
			"S3_SECRET_KEY":            "secret",
			"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			"RERANK_SOURCE":            "remote",
			"RERANK_BASE_URL":          "https://rerank.example.com/v1",
			"LLM_RERANK_MODEL":         "bge-reranker",
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}

	// Default unset RERANK_PROTOCOL loads empty and passes both api and worker validation.
	defaultCfg := LoadFrom(lookupFrom(baseEnv(nil)))
	if defaultCfg.Rerank.Protocol != "" {
		t.Fatalf("default Rerank.Protocol = %q, want empty", defaultCfg.Rerank.Protocol)
	}
	for _, component := range []string{"api", "worker"} {
		if err := defaultCfg.Validate(component); err != nil {
			t.Fatalf("Validate(%s) with default RERANK_PROTOCOL failed: %v", component, err)
		}
	}

	// Valid RERANK_PROTOCOL normalizes whitespace/case and passes api + worker validation.
	validCfg := LoadFrom(lookupFrom(baseEnv(map[string]string{"RERANK_PROTOCOL": "  Cohere_V2  "})))
	if validCfg.Rerank.Protocol != "cohere_v2" {
		t.Fatalf("normalized Rerank.Protocol = %q, want cohere_v2", validCfg.Rerank.Protocol)
	}
	for _, component := range []string{"api", "worker"} {
		if err := validCfg.Validate(component); err != nil {
			t.Fatalf("Validate(%s) with valid RERANK_PROTOCOL failed: %v", component, err)
		}
	}

	// Invalid RERANK_PROTOCOL from env MUST fail startup validation for BOTH api and worker.
	badCfg := LoadFrom(lookupFrom(baseEnv(map[string]string{"RERANK_PROTOCOL": "bogus_protocol"})))
	if badCfg.Rerank.Protocol != "bogus_protocol" {
		t.Fatalf("loaded Rerank.Protocol = %q, want bogus_protocol", badCfg.Rerank.Protocol)
	}
	for _, component := range []string{"api", "worker"} {
		err := badCfg.Validate(component)
		if err == nil || !strings.Contains(err.Error(), "RERANK_PROTOCOL") {
			t.Fatalf("Validate(%s) with invalid RERANK_PROTOCOL = %v, want RERANK_PROTOCOL error", component, err)
		}
	}
}
