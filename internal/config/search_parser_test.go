package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/configschema"
)

func TestSearchAndExternalParserDefaults(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))

	if cfg.Search.Backend != "paradedb" {
		t.Fatalf("Search.Backend default = %q, want paradedb", cfg.Search.Backend)
	}
	if cfg.Search.OpenSearchIndexPrefix != "rag_platform" {
		t.Fatalf("Search.OpenSearchIndexPrefix default = %q, want rag_platform", cfg.Search.OpenSearchIndexPrefix)
	}
	if cfg.Search.OpenSearchTimeoutSec != 10 {
		t.Fatalf("Search.OpenSearchTimeoutSec default = %d, want 10", cfg.Search.OpenSearchTimeoutSec)
	}
	if len(cfg.Search.OpenSearchEndpoints) != 0 {
		t.Fatalf("Search.OpenSearchEndpoints default = %v, want empty", cfg.Search.OpenSearchEndpoints)
	}
	if err := cfg.Search.Validate(); err != nil {
		t.Fatalf("default SearchConfig must validate: %v", err)
	}

	if cfg.ExternalParser.Provider != "none" {
		t.Fatalf("ExternalParser.Provider default = %q, want none", cfg.ExternalParser.Provider)
	}
	wantExts := []string{".pdf", ".png", ".jpg", ".jpeg", ".webp", ".bmp"}
	if !reflect.DeepEqual(cfg.ExternalParser.Extensions, wantExts) {
		t.Fatalf("ExternalParser.Extensions default = %v, want %v", cfg.ExternalParser.Extensions, wantExts)
	}
	if cfg.ExternalParser.TimeoutSec != 120 {
		t.Fatalf("ExternalParser.TimeoutSec default = %d, want 120", cfg.ExternalParser.TimeoutSec)
	}
	if cfg.ExternalParser.MaxResponseMB != 32 {
		t.Fatalf("ExternalParser.MaxResponseMB default = %d, want 32", cfg.ExternalParser.MaxResponseMB)
	}
	if !cfg.ExternalParser.FallbackToLocal {
		t.Fatalf("ExternalParser.FallbackToLocal must default to true")
	}
	if err := cfg.ExternalParser.Validate(); err != nil {
		t.Fatalf("default ExternalParserConfig must validate: %v", err)
	}
}

func TestSearchConfigValidation(t *testing.T) {
	validCases := []SearchConfig{
		{},
		{Backend: "paradedb"},
		{Backend: "ParadeDB"},
		{Backend: "postgres_fts"},
		{Backend: "POSTGRES_FTS"},
		{
			Backend:               "opensearch",
			OpenSearchEndpoints:   []string{"http://os-1:9200", "https://os-2.example.com:9200"},
			OpenSearchIndexPrefix: "rag_prod",
			OpenSearchUsername:    "admin",
			OpenSearchPassword:    "secret",
			OpenSearchTimeoutSec:  15,
		},
		{
			Backend:               "opensearch",
			OpenSearchEndpoints:   []string{"https://os.example.com:9200"},
			OpenSearchIndexPrefix: "rag_platform",
			OpenSearchAPIKey:      "my-api-key",
			OpenSearchTimeoutSec:  10,
		},
	}
	for i, tc := range validCases {
		if err := tc.Validate(); err != nil {
			t.Fatalf("valid case %d (%+v) rejected: %v", i, tc, err)
		}
	}

	invalidCases := []struct {
		name string
		cfg  SearchConfig
		want string
	}{
		{
			name: "invalid backend",
			cfg:  SearchConfig{Backend: "solr"},
			want: "SEARCH_BACKEND",
		},
		{
			name: "opensearch missing endpoints",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_ENDPOINTS",
		},
		{
			name: "opensearch whitespace endpoints",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"  "}, OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_ENDPOINTS",
		},
		{
			name: "opensearch bad scheme",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"ftp://os:9200"}, OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_ENDPOINTS",
		},
		{
			name: "opensearch embedded credentials",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://user:pass@os:9200"}, OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_ENDPOINTS",
		},
		{
			name: "opensearch query params",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200?foo=bar"}, OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_ENDPOINTS",
		},
		{
			name: "opensearch empty index prefix",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200"}, OpenSearchIndexPrefix: "", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_INDEX_PREFIX",
		},
		{
			name: "opensearch uppercase index prefix",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200"}, OpenSearchIndexPrefix: "RAG_Bad", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_INDEX_PREFIX",
		},
		{
			name: "opensearch path traversal index prefix",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200"}, OpenSearchIndexPrefix: "../evil", OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_INDEX_PREFIX",
		},
		{
			name: "opensearch overly long index prefix",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200"}, OpenSearchIndexPrefix: strings.Repeat("a", 56), OpenSearchTimeoutSec: 10},
			want: "OPENSEARCH_INDEX_PREFIX",
		},
		{
			name: "opensearch zero timeout",
			cfg:  SearchConfig{Backend: "opensearch", OpenSearchEndpoints: []string{"https://os:9200"}, OpenSearchIndexPrefix: "rag_platform", OpenSearchTimeoutSec: 0},
			want: "OPENSEARCH_TIMEOUT_SECONDS",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestExternalParserConfigValidation(t *testing.T) {
	validCases := []ExternalParserConfig{
		{},
		{Provider: "none"},
		{Provider: "mineru", Endpoint: "http://mineru:8000", TimeoutSec: 120, MaxResponseMB: 32, FallbackToLocal: true},
		{Provider: "docling", Endpoint: "https://docling.example.com", AuthHeader: "X-API-Key", APIKey: "tok", TimeoutSec: 60, MaxResponseMB: 16},
		{Provider: "generic_layout", Endpoint: "https://paddle.example.com/v1/layout", TimeoutSec: 90, MaxResponseMB: 64},
	}
	for i, tc := range validCases {
		if err := tc.Validate(); err != nil {
			t.Fatalf("valid case %d (%+v) rejected: %v", i, tc, err)
		}
	}

	invalidCases := []struct {
		name string
		cfg  ExternalParserConfig
		want string
	}{
		{
			name: "unknown provider",
			cfg:  ExternalParserConfig{Provider: "tika", Endpoint: "http://tika:9998", TimeoutSec: 30, MaxResponseMB: 16},
			want: "EXTERNAL_PARSER_PROVIDER",
		},
		{
			name: "missing endpoint",
			cfg:  ExternalParserConfig{Provider: "mineru", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_ENDPOINT",
		},
		{
			name: "invalid scheme",
			cfg:  ExternalParserConfig{Provider: "docling", Endpoint: "grpc://docling:5001", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_ENDPOINT",
		},
		{
			name: "embedded credentials in endpoint",
			cfg:  ExternalParserConfig{Provider: "mineru", Endpoint: "https://user:pass@mineru.example.com", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_ENDPOINT",
		},
		{
			name: "query params in endpoint",
			cfg:  ExternalParserConfig{Provider: "generic_layout", Endpoint: "https://layout.example.com/parse?mode=fast", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_ENDPOINT",
		},
		{
			name: "reserved auth header",
			cfg:  ExternalParserConfig{Provider: "mineru", Endpoint: "https://mineru.example.com", AuthHeader: "Host", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_AUTH_HEADER",
		},
		{
			name: "malformed auth header",
			cfg:  ExternalParserConfig{Provider: "mineru", Endpoint: "https://mineru.example.com", AuthHeader: "X-Bad:Name", TimeoutSec: 120, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_AUTH_HEADER",
		},
		{
			name: "non-positive timeout",
			cfg:  ExternalParserConfig{Provider: "mineru", Endpoint: "https://mineru.example.com", TimeoutSec: 0, MaxResponseMB: 32},
			want: "EXTERNAL_PARSER_TIMEOUT_SECONDS",
		},
		{
			name: "non-positive max response",
			cfg:  ExternalParserConfig{Provider: "docling", Endpoint: "https://docling.example.com", TimeoutSec: 60, MaxResponseMB: 0},
			want: "EXTERNAL_PARSER_MAX_RESPONSE_MB",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestConfigValidateAppliesSearchAndParserForAPIAndWorker(t *testing.T) {
	baseEnv := func() map[string]string {
		return map[string]string{
			"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
			"REDIS_ADDR":               "redis:6379",
			"DOCREADER_GRPC_ADDR":      "docreader:50051",
			"S3_ENDPOINT":              "minio:9000",
			"S3_BUCKET":                "bucket",
			"S3_ACCESS_KEY":            "key",
			"S3_SECRET_KEY":            "secret",
			"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		}
	}

	for _, component := range []string{"api", "worker"} {
		t.Run(component+"_valid_opensearch_and_mineru", func(t *testing.T) {
			env := baseEnv()
			env["SEARCH_BACKEND"] = "opensearch"
			env["OPENSEARCH_ENDPOINTS"] = "https://os-1.example.com:9200, https://os-2.example.com:9200"
			env["OPENSEARCH_INDEX_PREFIX"] = "rag_test"
			env["OPENSEARCH_TIMEOUT_SECONDS"] = "15"
			env["EXTERNAL_PARSER_PROVIDER"] = "mineru"
			env["EXTERNAL_PARSER_ENDPOINT"] = "https://mineru.example.com"
			env["EXTERNAL_PARSER_EXTENSIONS"] = ".pdf,.png"
			env["EXTERNAL_PARSER_FALLBACK_TO_LOCAL"] = "false"

			cfg := LoadFrom(lookupFrom(env))
			if err := cfg.Validate(component); err != nil {
				t.Fatalf("Validate(%s) failed: %v", component, err)
			}
			if len(cfg.Search.OpenSearchEndpoints) != 2 || cfg.ExternalParser.FallbackToLocal {
				t.Fatalf("loaded overrides mismatch: search=%+v parser=%+v", cfg.Search, cfg.ExternalParser)
			}
		})

		t.Run(component+"_rejects_bad_search_backend", func(t *testing.T) {
			env := baseEnv()
			env["SEARCH_BACKEND"] = "invalid_engine"
			err := LoadFrom(lookupFrom(env)).Validate(component)
			if err == nil || !strings.Contains(err.Error(), "SEARCH_BACKEND") {
				t.Fatalf("Validate(%s) expected SEARCH_BACKEND error, got %v", component, err)
			}
		})

		t.Run(component+"_rejects_bad_external_parser", func(t *testing.T) {
			env := baseEnv()
			env["EXTERNAL_PARSER_PROVIDER"] = "docling"
			err := LoadFrom(lookupFrom(env)).Validate(component)
			if err == nil || !strings.Contains(err.Error(), "EXTERNAL_PARSER_ENDPOINT") {
				t.Fatalf("Validate(%s) expected EXTERNAL_PARSER_ENDPOINT error, got %v", component, err)
			}
		})
	}
}

func TestModelEgressEnforceValidatesOpenSearchAndExternalParserEndpoints(t *testing.T) {
	baseEnv := func() map[string]string {
		return map[string]string{
			"DATABASE_URL":               "postgres://user:pass@localhost:5432/rag",
			"REDIS_ADDR":                 "redis:6379",
			"DOCREADER_GRPC_ADDR":        "docreader:50051",
			"S3_ENDPOINT":                "minio:9000",
			"S3_BUCKET":                  "bucket",
			"S3_ACCESS_KEY":              "key",
			"S3_SECRET_KEY":              "secret",
			"CONNECTOR_ENCRYPTION_KEY":   "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			"MODEL_EGRESS_MODE":          "enforce",
			"MODEL_EGRESS_ALLOWLIST":     "allowed.example.com",
			"MODEL_EGRESS_REQUIRE_HTTPS": "true",
		}
	}

	env := baseEnv()
	env["SEARCH_BACKEND"] = "opensearch"
	env["OPENSEARCH_ENDPOINTS"] = "https://disallowed.example.net:9200"
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil || !strings.Contains(err.Error(), "OPENSEARCH_ENDPOINTS") {
		t.Fatalf("expected MODEL_EGRESS_MODE=enforce rejection for disallowed OpenSearch host, got %v", err)
	}

	env["OPENSEARCH_ENDPOINTS"] = "http://allowed.example.com:9200"
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil || !strings.Contains(err.Error(), "OPENSEARCH_ENDPOINTS") {
		t.Fatalf("expected MODEL_EGRESS_REQUIRE_HTTPS rejection for plain HTTP OpenSearch URL, got %v", err)
	}

	env["OPENSEARCH_ENDPOINTS"] = "https://allowed.example.com:9200"
	env["EXTERNAL_PARSER_PROVIDER"] = "docling"
	env["EXTERNAL_PARSER_ENDPOINT"] = "https://evil.example.net"
	if err := LoadFrom(lookupFrom(env)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "EXTERNAL_PARSER_ENDPOINT") {
		t.Fatalf("expected MODEL_EGRESS_MODE=enforce rejection for disallowed external parser host, got %v", err)
	}

	env["EXTERNAL_PARSER_ENDPOINT"] = "https://allowed.example.com/docling"
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err != nil {
		t.Fatalf("allowlisted HTTPS OpenSearch + external parser should pass: %v", err)
	}
	if err := LoadFrom(lookupFrom(env)).Validate("worker"); err != nil {
		t.Fatalf("allowlisted HTTPS OpenSearch + external parser should pass for worker: %v", err)
	}
}

func TestRetrievalDefaultsConvergeWithConfigSchema(t *testing.T) {
	defaults := defaultRetrievalConfig()
	if !reflect.DeepEqual(configschema.RetrievalParams(defaults), configschema.DefaultRetrievalParams()) {
		t.Fatalf("configschema.RetrievalParams(defaultRetrievalConfig()) = %+v, want %+v", configschema.RetrievalParams(defaults), configschema.DefaultRetrievalParams())
	}
	if !reflect.DeepEqual(RetrievalValues(defaults), configschema.DefaultRetrievalValues()) {
		t.Fatalf("RetrievalValues(defaultRetrievalConfig()) = %+v, want %+v", RetrievalValues(defaults), configschema.DefaultRetrievalValues())
	}
}
