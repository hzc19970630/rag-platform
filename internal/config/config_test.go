package config

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

func lookupFrom(env map[string]string) Lookup {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

func TestLoadFromAppliesDefaults(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))
	if cfg.APIAddr != ":8080" {
		t.Fatalf("APIAddr default: %q", cfg.APIAddr)
	}
	if cfg.MetricsAddr != "" {
		t.Fatalf("MetricsAddr must default to disabled, got %q", cfg.MetricsAddr)
	}
	if cfg.AppEnv != "development" {
		t.Fatalf("AppEnv default: %q", cfg.AppEnv)
	}
	if cfg.Profile != "dev" {
		t.Fatalf("Profile default: %q", cfg.Profile)
	}
	if cfg.RedisAddr != "redis:6379" || cfg.DocreaderAddr != "docreader:50051" {
		t.Fatalf("service defaults: %+v", cfg)
	}
	if cfg.S3UseTLS {
		t.Fatalf("S3UseTLS should default to false")
	}
	if !cfg.ParserSandbox {
		t.Fatalf("ParserSandbox should default to true")
	}
	if cfg.MaxFileBytes != 150*1024*1024 {
		t.Fatalf("MaxFileBytes default: %d", cfg.MaxFileBytes)
	}
	if cfg.TaskTimeoutSeconds != 120 {
		t.Fatalf("TaskTimeoutSeconds default: %d", cfg.TaskTimeoutSeconds)
	}
	if cfg.RequestTimeoutSeconds != 60 {
		t.Fatalf("RequestTimeoutSeconds default: %d", cfg.RequestTimeoutSeconds)
	}
	if cfg.StreamChunkBytes != 2048*1024 || cfg.ParseTimeoutSeconds != 300 {
		t.Fatalf("stream/parse defaults: %d/%d", cfg.StreamChunkBytes, cfg.ParseTimeoutSeconds)
	}
	if cfg.ParserVersion != DefaultParserVersion {
		t.Fatalf("ParserVersion default: %q", cfg.ParserVersion)
	}
	if cfg.EmbeddingChunkWarningThreshold != 5000 || cfg.EmbeddingMaxChunksPerDocument != 0 {
		t.Fatalf("embedding budgets default: %d/%d", cfg.EmbeddingChunkWarningThreshold, cfg.EmbeddingMaxChunksPerDocument)
	}
	wantFormats := map[string]bool{"pdf-text": true, "docx": true, "xlsx": true, "csv": true, "pptx": true, "wps": true, "et": true, "dps": true, "markdown": true, "txt": true, "html": true, "image-png": true, "image-jpeg": true, "image-webp": true, "image-bmp": true}
	if len(cfg.SupportedFormats) != len(wantFormats) {
		t.Fatalf("SupportedFormats default: %v", cfg.SupportedFormats)
	}
	for _, format := range cfg.SupportedFormats {
		if !wantFormats[format] {
			t.Fatalf("unexpected supported format %q in %v", format, cfg.SupportedFormats)
		}
	}
}

func TestLoadFromUploadSessionDefaultsAndValidation(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))
	if cfg.S3PublicEndpoint != "" {
		t.Fatalf("S3PublicEndpoint must default to proxy mode, got %q", cfg.S3PublicEndpoint)
	}
	if cfg.UploadPartSizeBytes != 16*1024*1024 {
		t.Fatalf("UploadPartSizeBytes default: %d", cfg.UploadPartSizeBytes)
	}
	if cfg.UploadPresignTTLSeconds != 3600 || cfg.UploadSessionTTLSeconds != 86400 {
		t.Fatalf("upload TTL defaults: %d/%d", cfg.UploadPresignTTLSeconds, cfg.UploadSessionTTLSeconds)
	}
	if cfg.UploadMaxActivePerTenant != 20 || cfg.UploadMaxActivePerKB != 10 {
		t.Fatalf("active session defaults: %d/%d", cfg.UploadMaxActivePerTenant, cfg.UploadMaxActivePerKB)
	}
	if cfg.HTTPReadTimeoutSeconds != 900 {
		t.Fatalf("HTTPReadTimeoutSeconds default: %d", cfg.HTTPReadTimeoutSeconds)
	}
	if cfg.Chat.OCROfflineMode != "off" || cfg.Chat.OCROfflineEngine != "auto" || cfg.Chat.OCROfflineLanguages != "chi_sim+eng" {
		t.Fatalf("unexpected offline OCR defaults: %+v", cfg.Chat)
	}
	for _, bad := range []map[string]string{
		{"OCR_OFFLINE_MODE": "bogus"},
		{"OCR_OFFLINE_ENGINE": "paddle"},
		{"OCR_OFFLINE_LANGUAGES": "chi_sim;rm -rf /"},
	} {
		invalid := LoadFrom(lookupFrom(bad))
		if err := invalid.Chat.Validate("development"); err == nil {
			t.Fatalf("expected Chat.Validate error for %+v", bad)
		}
	}
	for _, good := range []map[string]string{
		{"OCR_OFFLINE_MODE": "fallback", "OCR_OFFLINE_ENGINE": "tesseract", "OCR_OFFLINE_LANGUAGES": "chi_sim+eng"},
		{"OCR_OFFLINE_MODE": "only", "OCR_OFFLINE_ENGINE": "rapidocr"},
	} {
		valid := LoadFrom(lookupFrom(good))
		if err := valid.Chat.Validate("development"); err != nil {
			t.Fatalf("unexpected Chat.Validate error for %+v: %v", good, err)
		}
	}

	overridden := LoadFrom(lookupFrom(map[string]string{
		"S3_PUBLIC_ENDPOINT":         "http://localhost:9000",
		"UPLOAD_PART_SIZE_MB":        "8",
		"UPLOAD_SESSION_TTL_SECONDS": "7200",
		"UPLOAD_MAX_ACTIVE_PER_KB":   "3",
		"HTTP_READ_TIMEOUT_SECONDS":  "1200",
	}))
	if overridden.S3PublicEndpoint != "http://localhost:9000" || overridden.UploadPartSizeBytes != 8*1024*1024 ||
		overridden.UploadSessionTTLSeconds != 7200 || overridden.UploadMaxActivePerKB != 3 || overridden.HTTPReadTimeoutSeconds != 1200 {
		t.Fatalf("upload overrides = %+v", overridden)
	}

	tooSmall := LoadFrom(lookupFrom(map[string]string{"UPLOAD_PART_SIZE_MB": "4"}))
	if err := tooSmall.Validate("api"); err == nil || !strings.Contains(err.Error(), "UPLOAD_PART_SIZE_MB") {
		t.Fatalf("expected UPLOAD_PART_SIZE_MB validation error, got %v", err)
	}
	badEndpoint := LoadFrom(lookupFrom(map[string]string{"S3_PUBLIC_ENDPOINT": "minio:9000"}))
	if err := badEndpoint.Validate("api"); err == nil || !strings.Contains(err.Error(), "S3_PUBLIC_ENDPOINT") {
		t.Fatalf("expected S3_PUBLIC_ENDPOINT validation error, got %v", err)
	}
}

func TestLoadFromReadsOverridesAndIgnoresEmpty(t *testing.T) {
	env := map[string]string{
		"API_ADDR":                       ":9090",
		"APP_LOG_LEVEL":                  "debug",
		"S3_USE_TLS":                     "TRUE",
		"DOCREADER_MAX_FILE_MB":          "20",
		"DOCREADER_TASK_TIMEOUT_SECONDS": "45",
		"REDIS_ADDR":                     "",
	}
	cfg := LoadFrom(lookupFrom(env))
	if cfg.APIAddr != ":9090" || cfg.LogLevel != "debug" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if !cfg.S3UseTLS {
		t.Fatalf("S3_USE_TLS should be case-insensitive")
	}
	if cfg.MaxFileBytes != 20*1024*1024 || cfg.TaskTimeoutSeconds != 45 {
		t.Fatalf("numeric overrides not applied: %+v", cfg)
	}
	if cfg.RedisAddr != "redis:6379" {
		t.Fatalf("empty value must fall back to default, got %q", cfg.RedisAddr)
	}
}

// productionAPIEnv satisfies every production guard so a test can mutate one
// value and assert the specific rejection.
func productionAPIEnv() map[string]string {
	return map[string]string{
		"APP_ENV":                  "production",
		"DATABASE_URL":             "postgres://rag_app:app-secret@localhost:5432/rag",
		"MAINTENANCE_DATABASE_URL": "postgres://rag_maintenance:maintenance-secret@localhost:5432/rag",
		"ADMIN_DATABASE_URL":       "postgres://rag_platform:owner-secret@localhost:5432/rag",
		"TENANT_RLS_MODE":          "enforce",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "prod-access-key",
		"S3_SECRET_KEY":            "prod-secret-key",
		"CONNECTOR_ENCRYPTION_KEY": "cHJvZC1jb25uZWN0b3Ita2V5LTAxMjM0NTY3ODlhYmM=",
		"EMBEDDING_SOURCE":         "remote",
		"LLM_EMBEDDING_MODEL":      "bge-m3",
		"EMBEDDING_BASE_URL":       "https://api.example.com/v1",
		"CHAT_SOURCE":              "remote",
		"CHAT_BASE_URL":            "https://api.example.com/v1",
		"LLM_CHAT_MODEL":           "gpt-4o-mini",
		"JWT_SIGNING_KEYS":         "prod:0123456789abcdef0123456789abcdef",
		"API_KEY_PEPPER":           "production-api-key-pepper",
		"OIDC_ENABLED":             "true",
		"OIDC_ISSUER":              "https://idp.example.com",
		"OIDC_CLIENT_ID":           "rag-platform",
		"OIDC_CLIENT_SECRET":       "client-secret",
		"OIDC_REDIRECT_URL":        "https://rag.example.com/api/auth/callback",
	}
}

func TestValidateRequiresInfrastructureForAPI(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{"DATABASE_URL": ""}))
	if err := cfg.Validate("api"); err == nil {
		t.Fatalf("expected api validation to fail without DATABASE_URL")
	}

	valid := map[string]string{
		"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}
	cfg = LoadFrom(lookupFrom(valid))
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("expected api validation to pass, got %v", err)
	}
}

func TestValidateEnforceRequiresSplitRoles(t *testing.T) {
	base := map[string]string{
		"DATABASE_URL":             "postgres://rag_app:app@localhost:5432/rag",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"TENANT_RLS_MODE":          "enforce",
	}
	with := func(key, value string) Config {
		env := make(map[string]string, len(base)+1)
		for k, v := range base {
			env[k] = v
		}
		env[key] = value
		return LoadFrom(lookupFrom(env))
	}

	if err := with("REDIS_ADDR", "redis:6379").Validate("api"); err == nil || !strings.Contains(err.Error(), "MAINTENANCE_DATABASE_URL") {
		t.Fatalf("expected a missing maintenance URL to be rejected, got %v", err)
	}
	maintenance := "postgres://rag_maintenance:maintenance@localhost:5432/rag"
	if err := with("MAINTENANCE_DATABASE_URL", maintenance).Validate("api"); err != nil {
		t.Fatalf("expected enforce api config to pass, got %v", err)
	}
	if err := with("MAINTENANCE_DATABASE_URL", maintenance).Validate("worker"); err != nil {
		t.Fatalf("expected enforce worker config to pass, got %v", err)
	}
	// P0-4: S3_USE_WORKLOAD_IDENTITY=true allows production api/worker without static S3 keys.
	irsaEnv := productionAPIEnv()
	delete(irsaEnv, "S3_ACCESS_KEY")
	delete(irsaEnv, "S3_SECRET_KEY")
	irsaEnv["S3_ENDPOINT"] = "s3.us-east-1.amazonaws.com"
	irsaEnv["S3_USE_WORKLOAD_IDENTITY"] = "true"
	irsaCfg := LoadFrom(lookupFrom(irsaEnv))
	if !irsaCfg.S3UseWorkloadIdentity || irsaCfg.S3AccessKey != "" || irsaCfg.S3SecretKey != "" {
		t.Fatalf("expected workload identity to omit static defaults, got wi=%v ak=%q sk=%q", irsaCfg.S3UseWorkloadIdentity, irsaCfg.S3AccessKey, irsaCfg.S3SecretKey)
	}
	if err := irsaCfg.Validate("api"); err != nil {
		t.Fatalf("expected workload-identity production api config to pass, got %v", err)
	}
	if err := irsaCfg.Validate("worker"); err != nil {
		t.Fatalf("expected workload-identity production worker config to pass, got %v", err)
	}
	// Migrate component must reject invalid SEARCH_BACKEND typos instead of silently skipping BM25.
	badMigrate := with("ADMIN_DATABASE_URL", "postgres://rag_platform:owner@localhost:5432/rag")
	badMigrate.Search.Backend = "parade_db"
	if err := badMigrate.Validate("migrate"); err == nil {
		t.Fatal("expected invalid SEARCH_BACKEND typo to fail migrate validation")
	}
	sameRole := with("MAINTENANCE_DATABASE_URL", "postgres://rag_app:maintenance@localhost:5432/rag")
	if err := sameRole.Validate("api"); err == nil || !strings.Contains(err.Error(), "different role") {
		t.Fatalf("expected the maintenance role to differ from rag_app, got %v", err)
	}
	owner := with("MAINTENANCE_DATABASE_URL", maintenance)
	owner.DatabaseURL = "postgres://rag_platform:owner@localhost:5432/rag"
	if err := owner.Validate("api"); err == nil || !strings.Contains(err.Error(), "rag_app") {
		t.Fatalf("expected an owner runtime role to be rejected, got %v", err)
	}
	if err := with("MAINTENANCE_DATABASE_URL", maintenance).Validate("migrate"); err == nil || !strings.Contains(err.Error(), "ADMIN_DATABASE_URL") {
		t.Fatalf("expected a missing admin URL to be rejected, got %v", err)
	}
	admin := "postgres://rag_platform:owner@localhost:5432/rag"
	if err := with("ADMIN_DATABASE_URL", admin).Validate("migrate"); err != nil {
		t.Fatalf("expected enforce migrate config to pass, got %v", err)
	}
	shadow := LoadFrom(lookupFrom(map[string]string{"DATABASE_URL": "postgres://user:pass@localhost:5432/rag"}))
	if shadow.AdminDBURL() != shadow.DatabaseURL {
		t.Fatalf("shadow AdminDBURL must fall back to DATABASE_URL, got %q", shadow.AdminDBURL())
	}
}

func TestValidateRejectsUnknownAppEnv(t *testing.T) {
	for _, appEnv := range []string{"staging", "prod", "productionx"} {
		cfg := LoadFrom(lookupFrom(map[string]string{"APP_ENV": appEnv}))
		err := cfg.Validate("api")
		if err == nil || !strings.Contains(err.Error(), "APP_ENV") {
			t.Fatalf("APP_ENV %q: expected APP_ENV validation error, got %v", appEnv, err)
		}
	}
	cfg := LoadFrom(lookupFrom(map[string]string{"APP_ENV": " Production "}))
	if cfg.AppEnv != "production" {
		t.Fatalf("APP_ENV normalization = %q, want production", cfg.AppEnv)
	}
}

func TestConfigProfilesApplyDefaultsOnlyWhenEnvUnset(t *testing.T) {
	eval := LoadFrom(lookupFrom(map[string]string{"CONFIG_PROFILE": "eval"}))
	if eval.Profile != "eval" || eval.Chat.Source != "local" || eval.Embedding.Source != "local" || eval.TenantRLSMode != "off" || eval.Answer.AsyncEnabled {
		t.Fatalf("eval profile = %+v", eval)
	}
	explicit := LoadFrom(lookupFrom(map[string]string{
		"CONFIG_PROFILE":       "eval",
		"CHAT_SOURCE":          "remote",
		"EMBEDDING_SOURCE":     "remote",
		"TENANT_RLS_MODE":      "shadow",
		"ANSWER_ASYNC_ENABLED": "true",
		"CHAT_BASE_URL":        "https://example.invalid",
		"EMBEDDING_BASE_URL":   "https://example.invalid",
		"LLM_CHAT_MODEL":       "m",
		"LLM_EMBEDDING_MODEL":  "e",
		"EMBEDDING_DIMENSION":  "4",
	}))
	if explicit.Chat.Source != "remote" || explicit.Embedding.Source != "remote" || explicit.TenantRLSMode != "shadow" || !explicit.Answer.AsyncEnabled {
		t.Fatalf("explicit env must win over eval profile: %+v", explicit)
	}
	onPrem := LoadFrom(lookupFrom(map[string]string{"CONFIG_PROFILE": "on-prem"}))
	if onPrem.TenantRLSMode != "enforce" || onPrem.Auth.DevAuthEnabled || !onPrem.Answer.AsyncEnabled {
		t.Fatalf("on-prem profile = %+v", onPrem)
	}
	saas := LoadFrom(lookupFrom(map[string]string{"CONFIG_PROFILE": "saas"}))
	if saas.TenantRLSMode != "enforce" || saas.Auth.DevAuthEnabled || !saas.Auth.CookieSecure || !saas.Answer.AsyncEnabled {
		t.Fatalf("saas profile = %+v", saas)
	}
	unknown := LoadFrom(lookupFrom(map[string]string{"CONFIG_PROFILE": "staging"}))
	if err := unknown.Validate("api"); err == nil || !strings.Contains(err.Error(), "CONFIG_PROFILE") {
		t.Fatalf("unknown profile error = %v", err)
	}
}

func TestProductionMetricsAddrMustBeLoopbackOrPrivate(t *testing.T) {
	accepted := []string{"127.0.0.1:9091", "localhost:9091", "192.168.1.10:9091", "[::1]:9091", "[fd00::1]:9091"}
	for _, address := range accepted {
		env := productionAPIEnv()
		env["METRICS_ADDR"] = address
		if err := LoadFrom(lookupFrom(env)).Validate("api"); err != nil {
			t.Fatalf("production METRICS_ADDR %q rejected: %v", address, err)
		}
	}
	rejected := []string{":9091", "0.0.0.0:9091", "[::]:9091", "203.0.113.10:9091", "metrics.example.com:9091"}
	for _, address := range rejected {
		env := productionAPIEnv()
		env["METRICS_ADDR"] = address
		if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil {
			t.Fatalf("production METRICS_ADDR %q accepted", address)
		}
	}
}

func TestValidateMetricsAddr(t *testing.T) {
	valid := map[string]string{
		"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}

	withMetrics := func(address string) Config {
		env := make(map[string]string, len(valid)+1)
		for key, value := range valid {
			env[key] = value
		}
		env["METRICS_ADDR"] = address
		return LoadFrom(lookupFrom(env))
	}

	if err := withMetrics("127.0.0.1:9091").Validate("api"); err != nil {
		t.Fatalf("valid METRICS_ADDR rejected: %v", err)
	}
	for _, address := range []string{"9091", "127.0.0.1", "127.0.0.1:not-a-port"} {
		if err := withMetrics(address).Validate("api"); err == nil {
			t.Fatalf("expected METRICS_ADDR %q to be rejected", address)
		}
	}

	env := make(map[string]string, len(valid)+2)
	for key, value := range valid {
		env[key] = value
	}
	env["API_ADDR"] = ":9091"
	env["METRICS_ADDR"] = ":9091"
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil {
		t.Fatalf("METRICS_ADDR must not reuse API_ADDR")
	}
}

func TestValidateRejectsBadDatabaseURL(t *testing.T) {
	valid := map[string]string{
		"DATABASE_URL":             "not-a-url",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}
	cfg := LoadFrom(lookupFrom(valid))
	if err := cfg.Validate("api"); err == nil {
		t.Fatalf("expected invalid DATABASE_URL to be rejected")
	}
}

func TestValidateProductionGuards(t *testing.T) {
	base := productionAPIEnv()

	noSandbox := map[string]string{}
	for key, value := range base {
		noSandbox[key] = value
	}
	noSandbox["PARSER_SANDBOX_ENABLED"] = "false"
	if err := LoadFrom(lookupFrom(noSandbox)).Validate("api"); err == nil {
		t.Fatalf("production must require parser sandbox")
	}

	localEmbedding := map[string]string{}
	for key, value := range base {
		localEmbedding[key] = value
	}
	localEmbedding["EMBEDDING_SOURCE"] = "local"
	if err := LoadFrom(lookupFrom(localEmbedding)).Validate("api"); err == nil {
		t.Fatalf("production must reject local embedding adapter")
	}

	if err := LoadFrom(lookupFrom(base)).Validate("api"); err != nil {
		t.Fatalf("valid production config must pass: %v", err)
	}
}

func TestProductionRejectsRepositoryDefaultSecrets(t *testing.T) {
	cases := []struct {
		name         string
		key          string
		value        string
		extra        map[string]string
		deleteKeys   []string
		want         string
		wantContains string
	}{
		{name: "jwt-example-placeholder", key: "JWT_SIGNING_KEYS", value: "prod:replace-with-a-random-secret-at-least-32-bytes", want: "JWT_SIGNING_KEYS"},
		{name: "pepper-compiled-default", key: "API_KEY_PEPPER", value: "local-api-key-pepper-change-me", want: "API_KEY_PEPPER"},
		{name: "pepper-example-placeholder", key: "API_KEY_PEPPER", value: "replace-with-a-random-api-key-pepper", want: "API_KEY_PEPPER"},
		{name: "s3-access-default", key: "S3_ACCESS_KEY", value: "rag-local", want: "S3_ACCESS_KEY", wantContains: "repository default"},
		{name: "s3-secret-default", key: "S3_SECRET_KEY", value: "change-me-local-only", want: "S3_SECRET_KEY", wantContains: "repository default"},
		{name: "database-password-default", key: "DATABASE_URL", value: "postgres://rag_app:change-me-local-only@localhost:5432/rag", want: "DATABASE_URL", wantContains: "repository default"},
		{name: "maintenance-password-default", key: "MAINTENANCE_DATABASE_URL", value: "postgres://rag_maintenance:change-me-maintenance@localhost:5432/rag", want: "MAINTENANCE_DATABASE_URL", wantContains: "repository default"},
		{name: "admin-password-default", key: "ADMIN_DATABASE_URL", value: "postgres://rag_platform:change-me-local-only@localhost:5432/rag", want: "ADMIN_DATABASE_URL", wantContains: "repository default"},
		{name: "connector-key-example-default", key: "CONNECTOR_ENCRYPTION_KEY", value: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", want: "CONNECTOR_ENCRYPTION_KEY", wantContains: "repository default"},
		{name: "connector-key-example-hex-default", key: "CONNECTOR_ENCRYPTION_KEY", value: "3031323334353637383961626364656630313233343536373839616263646566", want: "CONNECTOR_ENCRYPTION_KEY", wantContains: "repository default"},
		{
			name:         "connector-keyring-example-default",
			key:          "CONNECTOR_ENCRYPTION_KEYS",
			value:        "k1:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			extra:        map[string]string{"CONNECTOR_ENCRYPTION_ACTIVE_KID": "k1"},
			deleteKeys:   []string{"CONNECTOR_ENCRYPTION_KEY"},
			want:         "CONNECTOR_ENCRYPTION_KEYS",
			wantContains: "repository default",
		},
		{
			name:         "connector-keyring-example-hex-default",
			key:          "CONNECTOR_ENCRYPTION_KEYS",
			value:        "k1:3031323334353637383961626364656630313233343536373839616263646566",
			extra:        map[string]string{"CONNECTOR_ENCRYPTION_ACTIVE_KID": "k1"},
			deleteKeys:   []string{"CONNECTOR_ENCRYPTION_KEY"},
			want:         "CONNECTOR_ENCRYPTION_KEYS",
			wantContains: "repository default",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := productionAPIEnv()
			for _, delKey := range tc.deleteKeys {
				delete(env, delKey)
			}
			for extraKey, extraVal := range tc.extra {
				env[extraKey] = extraVal
			}
			env[tc.key] = tc.value
			err := LoadFrom(lookupFrom(env)).Validate("api")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s rejection, got %v", tc.want, err)
			}
			if tc.wantContains != "" && !strings.Contains(err.Error(), tc.wantContains) {
				t.Fatalf("expected error containing %q, got %v", tc.wantContains, err)
			}
		})
	}
}

func TestProductionRequiresExplicitSigningKeys(t *testing.T) {
	env := productionAPIEnv()
	delete(env, "JWT_SIGNING_KEYS")
	err := LoadFrom(lookupFrom(env)).Validate("api")
	if err == nil || !strings.Contains(err.Error(), "JWT_SIGNING_KEYS must be set explicitly") {
		t.Fatalf("expected the development JWT fallback to be rejected, got %v", err)
	}

	env = productionAPIEnv()
	cfg := LoadFrom(lookupFrom(env))
	if !cfg.Auth.SigningKeysExplicit {
		t.Fatalf("explicit JWT_SIGNING_KEYS must be recorded")
	}
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("explicit production signing keys must pass, got %v", err)
	}
}

func TestDevelopmentAllowsRepositoryDefaultSecrets(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{
		"DATABASE_URL":             "postgres://user:change-me-local-only@localhost:5432/rag",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}))
	if cfg.Auth.SigningKeysExplicit {
		t.Fatalf("development fallback must not be recorded as explicit")
	}
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("development defaults must keep working, got %v", err)
	}
}

func TestProductionRequiresEnforceRLS(t *testing.T) {
	for _, mode := range []string{"", "shadow", "off"} {
		env := productionAPIEnv()
		if mode == "" {
			delete(env, "TENANT_RLS_MODE")
		} else {
			env["TENANT_RLS_MODE"] = mode
		}
		err := LoadFrom(lookupFrom(env)).Validate("api")
		if err == nil || !strings.Contains(err.Error(), "TENANT_RLS_MODE must be enforce") {
			t.Fatalf("production mode %q must require enforce, got %v", mode, err)
		}
	}

	env := productionAPIEnv()
	delete(env, "MAINTENANCE_DATABASE_URL")
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil || !strings.Contains(err.Error(), "MAINTENANCE_DATABASE_URL") {
		t.Fatalf("production enforce must require the maintenance URL, got %v", err)
	}

	env = productionAPIEnv()
	env["MAINTENANCE_DATABASE_URL"] = env["DATABASE_URL"]
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil || !strings.Contains(err.Error(), "different role") {
		t.Fatalf("production enforce must reject a shared runtime/maintenance role, got %v", err)
	}

	if err := LoadFrom(lookupFrom(productionAPIEnv())).Validate("api"); err != nil {
		t.Fatalf("valid production enforce config must pass, got %v", err)
	}
}

func TestModelRegistryConfig(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{
		"CHAT_MODELS":                      " chat-a , chat-b@2025-01 ",
		"RERANK_MODELS":                    "rerank-a@v2",
		"TENANT_MODEL_REQUESTS_PER_MINUTE": "30",
	}))
	if len(cfg.Chat.Models) != 2 || cfg.Chat.Models[0] != "chat-a" || cfg.Chat.Models[1] != "chat-b@2025-01" {
		t.Fatalf("CHAT_MODELS parsed as %v", cfg.Chat.Models)
	}
	if len(cfg.Rerank.Models) != 1 || cfg.Rerank.Models[0] != "rerank-a@v2" {
		t.Fatalf("RERANK_MODELS parsed as %v", cfg.Rerank.Models)
	}
	if cfg.Limits.TenantModelRequestsPerMinute != 30 {
		t.Fatalf("per-tenant model budget = %d", cfg.Limits.TenantModelRequestsPerMinute)
	}
	if err := cfg.Chat.Validate("test"); err != nil {
		t.Fatalf("valid chat model config must pass: %v", err)
	}
	if err := cfg.Rerank.Validate(); err != nil {
		t.Fatalf("valid rerank model config must pass: %v", err)
	}

	// A version separator without a version is a configuration error, not a
	// model literally named "chat-a@".
	broken := LoadFrom(lookupFrom(map[string]string{"CHAT_MODELS": "chat-a@"}))
	if err := broken.Chat.Validate("test"); err == nil || !strings.Contains(err.Error(), "CHAT_MODELS") {
		t.Fatalf("expected CHAT_MODELS validation error, got %v", err)
	}
	brokenRerank := LoadFrom(lookupFrom(map[string]string{"RERANK_MODELS": "@v1"}))
	if err := brokenRerank.Rerank.Validate(); err == nil || !strings.Contains(err.Error(), "RERANK_MODELS") {
		t.Fatalf("expected RERANK_MODELS validation error, got %v", err)
	}

	negative := LoadFrom(lookupFrom(map[string]string{"TENANT_MODEL_REQUESTS_PER_MINUTE": "-1"}))
	if negative.ConfigError == nil || !strings.Contains(negative.ConfigError.Error(), "TENANT_MODEL_REQUESTS_PER_MINUTE") {
		t.Fatalf("expected negative model budget rejection, got %v", negative.ConfigError)
	}
}

func TestProjectionIncrementalKillSwitch(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))
	if !cfg.Projection.IncrementalEnabled {
		t.Fatalf("incremental projection must default to enabled")
	}
	cfg = LoadFrom(lookupFrom(map[string]string{"PROJECTION_INCREMENTAL_ENABLED": "false"}))
	if cfg.Projection.IncrementalEnabled {
		t.Fatalf("PROJECTION_INCREMENTAL_ENABLED=false must disable the cache")
	}
}

func TestConnectorConfigDefaultsAndOverrides(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))
	if cfg.Connector.EncryptionKey != "" {
		t.Fatalf("connector key must have no default")
	}
	if cfg.Connector.AllowPrivateNetworks {
		t.Fatalf("private networks must default to false")
	}
	if cfg.Connector.RequestTimeoutSec != 30 || cfg.Connector.MaxManifestBytes != 2*1024*1024 || cfg.Connector.DefaultRatePerSecond != 2 {
		t.Fatalf("unexpected connector defaults: %+v", cfg.Connector)
	}

	overrides := map[string]string{
		"CONNECTOR_ENCRYPTION_KEY":          "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"CONNECTOR_ALLOW_PRIVATE_NETWORKS":  "true",
		"CONNECTOR_REQUEST_TIMEOUT_SECONDS": "5",
		"CONNECTOR_MAX_MANIFEST_BYTES":      "1048576",
		"CONNECTOR_REQUESTS_PER_SECOND":     "10",
	}
	cfg = LoadFrom(lookupFrom(overrides))
	if !cfg.Connector.AllowPrivateNetworks || cfg.Connector.RequestTimeoutSec != 5 ||
		cfg.Connector.MaxManifestBytes != 1048576 || cfg.Connector.DefaultRatePerSecond != 10 {
		t.Fatalf("connector overrides not applied: %+v", cfg.Connector)
	}
}

func TestConnectorConfigValidation(t *testing.T) {
	valid := ConnectorConfig{
		EncryptionKey:     "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		RequestTimeoutSec: 30, MaxManifestBytes: 1 << 20, DefaultRatePerSecond: 2,
	}
	if err := valid.Validate("development"); err != nil {
		t.Fatalf("valid connector config rejected: %v", err)
	}

	missingKey := valid
	missingKey.EncryptionKey = " "
	if err := missingKey.Validate("development"); err == nil {
		t.Fatalf("connector key must be required")
	}

	productionPrivate := valid
	productionPrivate.AllowPrivateNetworks = true
	if err := productionPrivate.Validate("production"); err == nil {
		t.Fatalf("production must reject private connector networks")
	}
	if err := productionPrivate.Validate("development"); err != nil {
		t.Fatalf("development must allow private connector networks: %v", err)
	}

	badTimeout := valid
	badTimeout.RequestTimeoutSec = 0
	if err := badTimeout.Validate("development"); err == nil {
		t.Fatalf("timeout must be positive")
	}

	badManifest := valid
	badManifest.MaxManifestBytes = 0
	if err := badManifest.Validate("development"); err == nil {
		t.Fatalf("manifest size limit must be positive")
	}

	for _, rate := range []float64{0, 51, -1} {
		badRate := valid
		badRate.DefaultRatePerSecond = rate
		if err := badRate.Validate("development"); err == nil {
			t.Fatalf("rate %v must be rejected", rate)
		}
	}

	keyring := valid
	keyring.EncryptionKey = ""
	keyring.EncryptionKeys = "k1:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	if err := keyring.Validate("development"); err == nil || !strings.Contains(err.Error(), "CONNECTOR_ENCRYPTION_ACTIVE_KID") {
		t.Fatalf("keyring without an active kid must be rejected, got %v", err)
	}
	keyring.ActiveKeyID = "k1"
	if err := keyring.Validate("development"); err != nil {
		t.Fatalf("keyring with an active kid must pass: %v", err)
	}
	noKeys := valid
	noKeys.EncryptionKey = ""
	if err := noKeys.Validate("development"); err == nil || !strings.Contains(err.Error(), "CONNECTOR_ENCRYPTION_KEYS") {
		t.Fatalf("missing connector keys must be rejected, got %v", err)
	}
}

func TestValidateEmbedctlRequiresDatabaseAndEmbedding(t *testing.T) {
	if err := LoadFrom(lookupFrom(map[string]string{"EMBEDDING_DIMENSION": "768"})).Validate("embedctl"); err == nil {
		t.Fatalf("embedctl must require DATABASE_URL")
	}

	// The rebuild command validates the same embedding contract as the worker,
	// so a remote source without an endpoint is rejected here too.
	remoteWithoutEndpoint := map[string]string{
		"DATABASE_URL":        "postgres://user:pass@localhost:5432/rag",
		"EMBEDDING_SOURCE":    "remote",
		"LLM_EMBEDDING_MODEL": "bge-m3",
	}
	if err := LoadFrom(lookupFrom(remoteWithoutEndpoint)).Validate("embedctl"); err == nil {
		t.Fatalf("embedctl must reject a remote source without EMBEDDING_BASE_URL")
	}

	valid := map[string]string{
		"DATABASE_URL":        "postgres://user:pass@localhost:5432/rag",
		"EMBEDDING_DIMENSION": "768",
	}
	if err := LoadFrom(lookupFrom(valid)).Validate("embedctl"); err != nil {
		t.Fatalf("valid embedctl config must pass, got %v", err)
	}
}

func TestValidateUnknownComponent(t *testing.T) {
	if err := LoadFrom(lookupFrom(map[string]string{})).Validate("unknown"); err == nil {
		t.Fatalf("expected unknown component error")
	}
}

func TestValidateWorkerChecksEmbeddingAndChunk(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{"EMBEDDING_SOURCE": "remote", "EMBEDDING_DIMENSION": "0"}))
	if err := cfg.Validate("worker"); err == nil {
		t.Fatalf("worker validation must reject non-positive embedding dimension")
	}

	cfg = LoadFrom(lookupFrom(map[string]string{"CHUNK_SIZE": "100", "CHUNK_OVERLAP": "200"}))
	if err := cfg.Validate("worker"); err == nil {
		t.Fatalf("worker validation must reject overlap larger than size")
	}
}

func TestChunkConfigDefaults(t *testing.T) {
	cfg := LoadFrom(func(string) (string, bool) { return "", false })
	if cfg.Chunk.Size != 900 || cfg.Chunk.Overlap != 120 || cfg.Chunk.Strategy != "token_aware" {
		t.Fatalf("unexpected defaults: %+v", cfg.Chunk)
	}
	if len(cfg.Chunk.Markers) == 0 {
		t.Fatalf("expected default split markers")
	}
	if err := cfg.Chunk.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}

	legacy := LoadFrom(lookupFrom(map[string]string{"CHUNK_STRATEGY": "marker_aware_window"}))
	if legacy.Chunk.Strategy != "marker_aware_window" {
		t.Fatalf("explicit marker_aware_window override = %q, want marker_aware_window", legacy.Chunk.Strategy)
	}
	if !legacy.ChunkingTier().Explicit["strategy"] {
		t.Fatalf("expected explicit CHUNK_STRATEGY=marker_aware_window to be recorded in ChunkingTier")
	}
	if err := legacy.Chunk.Validate(); err != nil {
		t.Fatalf("marker_aware_window must still validate: %v", err)
	}
}

func TestChunkConfigReadsOverrides(t *testing.T) {
	env := map[string]string{
		"CHUNK_STRATEGY": "token_aware",
		"CHUNK_SIZE":     "512",
		"CHUNK_OVERLAP":  "50",
		"CHUNK_MIN_SIZE": "20",
		// A single backslash is what an operator writes in .env; the loader
		// unescapes it into a real newline marker.
		"CHUNK_SPLIT_MARKERS": `\n\n,\n,。`,
	}
	cfg := LoadFrom(func(key string) (string, bool) { value, ok := env[key]; return value, ok })
	if cfg.Chunk.Strategy != "token_aware" || cfg.Chunk.Size != 512 || cfg.Chunk.Overlap != 50 || cfg.Chunk.MinSize != 20 {
		t.Fatalf("unexpected overrides: %+v", cfg.Chunk)
	}
	if !cfg.ChunkingTier().Explicit["strategy"] {
		t.Fatalf("expected strategy to be marked explicit in ChunkingTier")
	}
	if len(cfg.Chunk.Markers) != 3 {
		t.Fatalf("expected 3 markers, got %v", cfg.Chunk.Markers)
	}
	if cfg.Chunk.Markers[0] != "\n\n" || cfg.Chunk.Markers[1] != "\n" || cfg.Chunk.Markers[2] != "。" {
		t.Fatalf("markers not unescaped: %q", cfg.Chunk.Markers)
	}
}

func TestChunkConfigAllowsZeroOverlap(t *testing.T) {
	env := map[string]string{"CHUNK_OVERLAP": "0"}
	cfg := LoadFrom(func(key string) (string, bool) { value, ok := env[key]; return value, ok })
	if cfg.Chunk.Overlap != 0 {
		t.Fatalf("explicit zero overlap must be preserved, got %d", cfg.Chunk.Overlap)
	}
}

func TestChunkConfigRejectsInvalidRanges(t *testing.T) {
	cases := []map[string]string{
		{"CHUNK_STRATEGY": "invalid_strategy"},
		{"CHUNK_SIZE": "0"},
		{"CHUNK_SIZE": "100", "CHUNK_OVERLAP": "100"},
		{"CHUNK_SIZE": "100", "CHUNK_MIN_SIZE": "150"},
	}
	for _, env := range cases {
		current := map[string]string{}
		for key, value := range env {
			current[key] = value
		}
		cfg := LoadFrom(func(key string) (string, bool) { value, ok := current[key]; return value, ok })
		if err := cfg.Chunk.Validate(); err == nil {
			t.Fatalf("expected validation error for %v", env)
		}
	}
}

func TestWorkerRejectsLocalAdaptersInProduction(t *testing.T) {
	base := map[string]string{
		"DATABASE_URL":             "postgres://rag_app:app-secret@localhost:5432/rag",
		"MAINTENANCE_DATABASE_URL": "postgres://rag_maintenance:maintenance-secret@localhost:5432/rag",
		"ADMIN_DATABASE_URL":       "postgres://rag_platform:owner-secret@localhost:5432/rag",
		"TENANT_RLS_MODE":          "enforce",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "prod-access-key",
		"S3_SECRET_KEY":            "prod-secret-key",
		"CONNECTOR_ENCRYPTION_KEY": "cHJvZC1jb25uZWN0b3Ita2V5LTAxMjM0NTY3ODlhYmM=",
		"JWT_SIGNING_KEYS":         "prod:0123456789abcdef0123456789abcdef",
		"APP_ENV":                  "production",
		"EMBEDDING_SOURCE":         "remote",
		"LLM_EMBEDDING_MODEL":      "bge-m3",
		"EMBEDDING_BASE_URL":       "https://api.example.com/v1",
		"CHAT_SOURCE":              "remote",
		"CHAT_BASE_URL":            "https://api.example.com/v1",
		"LLM_CHAT_MODEL":           "gpt-4o-mini",
	}
	if err := LoadFrom(lookupFrom(base)).Validate("worker"); err != nil {
		t.Fatalf("valid production worker config must pass: %v", err)
	}
	for _, key := range []string{"EMBEDDING_SOURCE", "CHAT_SOURCE"} {
		env := make(map[string]string, len(base))
		for name, value := range base {
			env[name] = value
		}
		env[key] = "local"
		if err := LoadFrom(lookupFrom(env)).Validate("worker"); err == nil {
			t.Fatalf("production worker must reject %s=local", key)
		}
	}
}

func TestInvalidTypedSettingsSurfaceAsConfigError(t *testing.T) {
	cases := map[string]string{
		"OUTBOX_BATCH_SIZE":             "abc",
		"AUDIT_RETENTION_DAYS":          "-1",
		"OIDC_ENABLED":                  "ture",
		"CONNECTOR_REQUESTS_PER_SECOND": "fast",
		"DATABASE_MAX_OPEN_CONNS":       "0",
	}
	for key, raw := range cases {
		cfg := LoadFrom(lookupFrom(map[string]string{key: raw}))
		if cfg.ConfigError == nil {
			t.Fatalf("%s=%q must be reported instead of silently using the default", key, raw)
		}
		if !strings.Contains(cfg.ConfigError.Error(), key) {
			t.Fatalf("error %q must name %s", cfg.ConfigError, key)
		}
	}

	// Explicit zero stays meaningful for settings where zero is documented.
	zero := LoadFrom(lookupFrom(map[string]string{
		"AUDIT_RETENTION_DAYS":        "0",
		"STREAM_EVENT_RETENTION_DAYS": "0",
		"CHUNK_OVERLAP":               "0",
		"RATE_LIMIT_PER_MINUTE":       "0",
	}))
	if zero.ConfigError != nil {
		t.Fatalf("documented zero values must be accepted: %v", zero.ConfigError)
	}
	if zero.Limits.AuditRetentionDays != 0 || zero.Limits.StreamEventRetentionDays != 0 ||
		zero.Limits.RateLimitPerMinute != 0 || zero.Chunk.Overlap != 0 {
		t.Fatalf("zero values were not preserved: %+v", zero)
	}
}

func TestTaskHistoryRetentionConfig(t *testing.T) {
	defaults := LoadFrom(lookupFrom(map[string]string{}))
	if defaults.Limits.TaskHistoryRetentionDays != 90 {
		t.Fatalf("default task history retention = %d, want 90 days", defaults.Limits.TaskHistoryRetentionDays)
	}
	disabled := LoadFrom(lookupFrom(map[string]string{"TASK_HISTORY_RETENTION_DAYS": "0"}))
	if disabled.ConfigError != nil {
		t.Fatalf("zero must disable retention: %v", disabled.ConfigError)
	}
	if disabled.Limits.TaskHistoryRetentionDays != 0 {
		t.Fatalf("retention = %d, want 0", disabled.Limits.TaskHistoryRetentionDays)
	}
	negative := LoadFrom(lookupFrom(map[string]string{"TASK_HISTORY_RETENTION_DAYS": "-1"}))
	if negative.ConfigError == nil || !strings.Contains(negative.ConfigError.Error(), "TASK_HISTORY_RETENTION_DAYS") {
		t.Fatalf("negative retention error = %v", negative.ConfigError)
	}
}

func TestDatabasePoolDefaultsAndValidation(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{}))
	if cfg.DatabaseMaxOpenConns != 20 || cfg.DatabaseMaxIdleConns != 10 || cfg.DatabaseConnMaxLifetimeSeconds != 1800 {
		t.Fatalf("unexpected pool defaults: %d/%d/%d",
			cfg.DatabaseMaxOpenConns, cfg.DatabaseMaxIdleConns, cfg.DatabaseConnMaxLifetimeSeconds)
	}

	base := map[string]string{"DATABASE_URL": "postgres://user:pass@localhost:5432/rag"}
	withPool := func(open, idle string) Config {
		env := map[string]string{
			"DATABASE_URL":            base["DATABASE_URL"],
			"DATABASE_MAX_OPEN_CONNS": open,
			"DATABASE_MAX_IDLE_CONNS": idle,
		}
		return LoadFrom(lookupFrom(env))
	}
	if err := withPool("5", "5").Validate("migrate"); err != nil {
		t.Fatalf("valid pool config rejected: %v", err)
	}
	if err := withPool("5", "6").Validate("migrate"); err == nil {
		t.Fatalf("idle connections must not exceed open connections")
	}
}

func TestValidateMetricsAddrForWorker(t *testing.T) {
	base := map[string]string{
		"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}
	withMetrics := func(address string) Config {
		env := make(map[string]string, len(base)+1)
		for key, value := range base {
			env[key] = value
		}
		env["METRICS_ADDR"] = address
		return LoadFrom(lookupFrom(env))
	}
	if err := withMetrics("0.0.0.0:9091").Validate("worker"); err != nil {
		t.Fatalf("worker must accept a valid METRICS_ADDR: %v", err)
	}
	if err := withMetrics("9091").Validate("worker"); err == nil {
		t.Fatalf("worker must reject a METRICS_ADDR without a host:port")
	}
}

func TestLoadFromReadsRedisPasswordAndS3PathStyle(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{
		"REDIS_PASSWORD":      "s3cret",
		"S3_FORCE_PATH_STYLE": "true",
	}))
	if cfg.RedisPassword != "s3cret" {
		t.Fatalf("REDIS_PASSWORD was not applied: %q", cfg.RedisPassword)
	}
	if !cfg.S3ForcePathStyle {
		t.Fatalf("S3_FORCE_PATH_STYLE was not applied")
	}

	// Unset values stay permissive: no Redis auth, and the storage client keeps
	// its own endpoint detection instead of being forced to path style.
	unset := LoadFrom(lookupFrom(map[string]string{}))
	if unset.RedisPassword != "" {
		t.Fatalf("expected an empty Redis password by default, got %q", unset.RedisPassword)
	}
	if unset.S3ForcePathStyle {
		t.Fatalf("path style must not be forced unless asked for")
	}
}

func TestLoadFromReadsTrustedProxies(t *testing.T) {
	cfg := LoadFrom(lookupFrom(map[string]string{
		"HTTP_TRUSTED_PROXIES": "10.0.0.0/8, 192.0.2.10",
	}))
	want := []string{"10.0.0.0/8", "192.0.2.10"}
	if len(cfg.TrustedProxies) != len(want) {
		t.Fatalf("HTTP_TRUSTED_PROXIES was not applied: %v", cfg.TrustedProxies)
	}
	for index := range want {
		if cfg.TrustedProxies[index] != want[index] {
			t.Fatalf("HTTP_TRUSTED_PROXIES[%d] = %q, want %q", index, cfg.TrustedProxies[index], want[index])
		}
	}

	if unset := LoadFrom(lookupFrom(map[string]string{})); unset.TrustedProxies != nil {
		t.Fatalf("no proxy may be trusted by default, got %v", unset.TrustedProxies)
	}
}

func TestValidateRejectsMalformedTrustedProxies(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":             "postgres://user:pass@localhost:5432/rag",
		"REDIS_ADDR":               "redis:6379",
		"DOCREADER_GRPC_ADDR":      "docreader:50051",
		"S3_ENDPOINT":              "minio:9000",
		"S3_BUCKET":                "bucket",
		"S3_ACCESS_KEY":            "key",
		"S3_SECRET_KEY":            "secret",
		"CONNECTOR_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}
	for _, proxy := range []string{"not-an-ip", "10.0.0.0/99", "0.0.0.0/0"} {
		env["HTTP_TRUSTED_PROXIES"] = proxy
		if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil {
			t.Fatalf("expected HTTP_TRUSTED_PROXIES %q to be rejected", proxy)
		}
	}
}

func TestAnswerConfigDefaultsAndValidation(t *testing.T) {
	defaults := LoadFrom(lookupFrom(map[string]string{}))
	if !defaults.Answer.AsyncEnabled || defaults.Answer.TailTimeoutSec != 180 ||
		defaults.Answer.PollIntervalMS != 250 || defaults.Answer.LeaseSeconds != 300 {
		t.Fatalf("answer defaults: %+v", defaults.Answer)
	}

	overrides := LoadFrom(lookupFrom(map[string]string{
		"ANSWER_ASYNC_ENABLED":          "false",
		"ANSWER_TAIL_TIMEOUT_SECONDS":   "60",
		"ANSWER_ASYNC_POLL_INTERVAL_MS": "100",
		"ANSWER_ASYNC_LEASE_SECONDS":    "120",
	}))
	if overrides.Answer.AsyncEnabled || overrides.Answer.TailTimeoutSec != 60 ||
		overrides.Answer.PollIntervalMS != 100 || overrides.Answer.LeaseSeconds != 120 {
		t.Fatalf("answer overrides: %+v", overrides.Answer)
	}

	if err := (AnswerConfig{}).Validate(); err != nil {
		t.Fatalf("a disabled async path must not require tail settings: %v", err)
	}
	if err := (AnswerConfig{AsyncEnabled: true}).Validate(); err == nil {
		t.Fatalf("an enabled async path with zero bounds must fail startup")
	}
	if err := (AnswerConfig{AsyncEnabled: true, TailTimeoutSec: 1, PollIntervalMS: 1, LeaseSeconds: 1}).Validate(); err != nil {
		t.Fatalf("valid async settings rejected: %v", err)
	}
}

func TestRateLimitBackendConfig(t *testing.T) {
	defaults := LoadFrom(lookupFrom(map[string]string{}))
	if defaults.Limits.RateLimitBackend != "memory" {
		t.Fatalf("default RATE_LIMIT_BACKEND = %q, want memory", defaults.Limits.RateLimitBackend)
	}
	if err := defaults.Limits.Validate(); err != nil {
		t.Fatalf("default limits rejected: %v", err)
	}

	redisCfg := LoadFrom(lookupFrom(map[string]string{
		"RATE_LIMIT_BACKEND":    "REDIS",
		"RATE_LIMIT_PER_MINUTE": "100",
		"REDIS_ADDR":            "valkey:6379",
		"DATABASE_URL":          "postgres://u:p@localhost:5432/db?sslmode=disable",
		"S3_ENDPOINT":           "http://localhost:9000",
		"S3_ACCESS_KEY":         "k",
		"S3_SECRET_KEY":         "s",
		"AUTH_SECRET":           "secret",
		"DOCREADER_ADDR":        "localhost:50051",
		"PROMPT_TEMPLATE_DIR":   "/tmp",
	}))
	if redisCfg.Limits.RateLimitBackend != "redis" {
		t.Fatalf("normalized RATE_LIMIT_BACKEND = %q, want redis", redisCfg.Limits.RateLimitBackend)
	}
	if err := redisCfg.Limits.Validate(); err != nil {
		t.Fatalf("redis rate limit backend rejected: %v", err)
	}

	badBackend := LoadFrom(lookupFrom(map[string]string{"RATE_LIMIT_BACKEND": "etcd"}))
	if err := badBackend.Limits.Validate(); err == nil {
		t.Fatalf("unsupported RATE_LIMIT_BACKEND must fail validation")
	}

	noRedis := redisCfg
	noRedis.RedisAddr = ""
	if err := noRedis.Validate("api"); err == nil {
		t.Fatalf("RATE_LIMIT_BACKEND=redis without REDIS_ADDR must fail API validation")
	}
}

func TestOCRTimeoutDefaultsAllowUnlimitedDocumentBudget(t *testing.T) {
	defaults := LoadFrom(lookupFrom(map[string]string{}))
	if defaults.Chat.OCRPageTimeoutSec != 30 {
		t.Fatalf("default OCR_PAGE_TIMEOUT_SECONDS = %d, want 30", defaults.Chat.OCRPageTimeoutSec)
	}
	if defaults.Chat.OCRDocumentTimeoutSec != 0 {
		t.Fatalf("default OCR_DOCUMENT_TIMEOUT_SECONDS = %d, want 0 (unlimited)", defaults.Chat.OCRDocumentTimeoutSec)
	}

	emptyAndZero := LoadFrom(lookupFrom(map[string]string{
		"DATABASE_URL":                 "postgres://u:p@localhost:5432/db?sslmode=disable",
		"S3_ENDPOINT":                  "http://localhost:9000",
		"S3_ACCESS_KEY":                "k",
		"S3_SECRET_KEY":                "s",
		"AUTH_SECRET":                  "secret",
		"CONNECTOR_ENCRYPTION_KEY":     "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"DOCREADER_ADDR":               "localhost:50051",
		"PROMPT_TEMPLATE_DIR":          "/tmp",
		"OCR_PAGE_TIMEOUT_SECONDS":     "0",
		"OCR_DOCUMENT_TIMEOUT_SECONDS": "",
	}))
	if emptyAndZero.Chat.OCRPageTimeoutSec != 0 || emptyAndZero.Chat.OCRDocumentTimeoutSec != 0 {
		t.Fatalf("zero/empty OCR timeouts = %d/%d, want 0/0", emptyAndZero.Chat.OCRPageTimeoutSec, emptyAndZero.Chat.OCRDocumentTimeoutSec)
	}
	if err := emptyAndZero.Validate("worker"); err != nil {
		t.Fatalf("worker config with empty/zero OCR timeouts rejected: %v", err)
	}

	positive := LoadFrom(lookupFrom(map[string]string{
		"OCR_PAGE_TIMEOUT_SECONDS":     "45",
		"OCR_DOCUMENT_TIMEOUT_SECONDS": "180",
	}))
	if positive.Chat.OCRPageTimeoutSec != 45 || positive.Chat.OCRDocumentTimeoutSec != 180 {
		t.Fatalf("positive OCR timeouts = %d/%d, want 45/180", positive.Chat.OCRPageTimeoutSec, positive.Chat.OCRDocumentTimeoutSec)
	}
}

func TestRedisSentinelAndMultiHostPostgresValidation(t *testing.T) {
	baseEnv := productionAPIEnv()
	baseEnv["DATABASE_URL"] = "postgres://rag_app:app-secret@pg-primary:5432,pg-standby:5432/rag?sslmode=disable&target_session_attrs=read-write"
	delete(baseEnv, "REDIS_ADDR")
	baseEnv["REDIS_SENTINEL_ADDRS"] = "valkey-sentinel-1:26379, valkey-sentinel-2:26379, valkey-sentinel-3:26379"
	baseEnv["REDIS_SENTINEL_MASTER"] = "rag-primary"
	baseEnv["RATE_LIMIT_BACKEND"] = "redis"

	cfg := LoadFrom(lookupFrom(baseEnv))
	cfg.RedisAddr = ""
	if !cfg.HasRedisSentinel() {
		t.Fatalf("expected HasRedisSentinel=true")
	}
	if !cfg.RedisTargetConfigured() {
		t.Fatalf("expected RedisTargetConfigured=true")
	}
	if got := cfg.RedisProbeAddrs(); len(got) != 3 || got[0] != "valkey-sentinel-1:26379" || got[2] != "valkey-sentinel-3:26379" {
		t.Fatalf("unexpected RedisProbeAddrs: %#v", got)
	}
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("Validate(api) with Sentinel + multi-host PG DSN failed: %v", err)
	}

	halfSentinel := LoadFrom(lookupFrom(map[string]string{
		"REDIS_SENTINEL_ADDRS": "valkey-sentinel-1:26379",
	}))
	if err := halfSentinel.Validate("api"); err == nil {
		t.Fatalf("expected half-configured Sentinel without master name to fail validation")
	}

	badAddrSentinel := LoadFrom(lookupFrom(map[string]string{
		"REDIS_SENTINEL_ADDRS":  "valkey-sentinel-1",
		"REDIS_SENTINEL_MASTER": "rag-primary",
	}))
	if err := badAddrSentinel.Validate("worker"); err == nil {
		t.Fatalf("expected Sentinel address without port to fail validation")
	}
}

func TestConfigBlankSentinelAddrsIgnored(t *testing.T) {
	baseEnv := productionAPIEnv()
	delete(baseEnv, "REDIS_ADDR")
	cfg := LoadFrom(lookupFrom(baseEnv))
	cfg.RedisAddr = ""
	cfg.RedisSentinelAddrs = []string{"  ", "\t", ""}
	cfg.RedisSentinelMaster = "rag-primary"

	if cfg.HasRedisSentinel() {
		t.Fatalf("expected whitespace-only Sentinel addresses not to report HasRedisSentinel=true")
	}
	if addrs := cfg.RedisProbeAddrs(); len(addrs) != 0 {
		t.Fatalf("expected empty RedisProbeAddrs for blank Sentinel entries, got %#v", addrs)
	}
	if err := cfg.Validate("api"); err == nil {
		t.Fatalf("expected Validate(api) to reject Sentinel master with only blank addresses")
	}
}

func TestOIDCGroupRoleMappingConfigAndValidation(t *testing.T) {
	defaults := LoadFrom(lookupFrom(map[string]string{}))
	if len(defaults.Auth.OIDC.GroupClaims) != 3 ||
		defaults.Auth.OIDC.GroupClaims[0] != "groups" ||
		defaults.Auth.OIDC.GroupClaims[1] != "roles" ||
		defaults.Auth.OIDC.GroupClaims[2] != "realm_access.roles" {
		t.Fatalf("unexpected default OIDC_GROUP_CLAIMS: %#v", defaults.Auth.OIDC.GroupClaims)
	}

	env := productionAPIEnv()
	env["OIDC_GROUP_CLAIMS"] = "groups, resource_access.rag-platform.roles"
	env["OIDC_GROUP_ROLE_MAP"] = "rag-admins=admin;rag-viewers=viewer"
	env["OIDC_DEFAULT_ROLE"] = "member"
	valid := LoadFrom(lookupFrom(env))
	if err := valid.Validate("api"); err != nil {
		t.Fatalf("Validate(api) with valid OIDC group mapping failed: %v", err)
	}
	if len(valid.Auth.OIDC.GroupClaims) != 2 || valid.Auth.OIDC.GroupClaims[1] != "resource_access.rag-platform.roles" {
		t.Fatalf("parsed OIDC_GROUP_CLAIMS = %#v", valid.Auth.OIDC.GroupClaims)
	}
	if valid.Auth.OIDC.DefaultRole != "member" || valid.Auth.OIDC.GroupRoleMap != "rag-admins=admin;rag-viewers=viewer" {
		t.Fatalf("parsed OIDC role config = %+v", valid.Auth.OIDC)
	}

	for _, tc := range []struct {
		name string
		key  string
		val  string
		want string
	}{
		{name: "invalid default role", key: "OIDC_DEFAULT_ROLE", val: "superadmin", want: "OIDC_DEFAULT_ROLE"},
		{name: "missing equals in map", key: "OIDC_GROUP_ROLE_MAP", val: "rag-admins", want: "OIDC_GROUP_ROLE_MAP"},
		{name: "empty group in map", key: "OIDC_GROUP_ROLE_MAP", val: "=admin", want: "OIDC_GROUP_ROLE_MAP"},
		{name: "invalid role in map", key: "OIDC_GROUP_ROLE_MAP", val: "rag-admins=superuser", want: "OIDC_GROUP_ROLE_MAP"},
	} {
		badEnv := productionAPIEnv()
		badEnv[tc.key] = tc.val
		err := LoadFrom(lookupFrom(badEnv)).Validate("api")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: Validate(api) = %v, want error naming %s", tc.name, err, tc.want)
		}
	}
}

func TestWorkerHealthAddrValidation(t *testing.T) {
	base := productionAPIEnv()
	base["WORKER_HEALTH_ADDR"] = "10.244.0.12:8081"
	base["METRICS_ADDR"] = "10.244.0.12:9091"
	if err := LoadFrom(lookupFrom(base)).Validate("worker"); err != nil {
		t.Fatalf("valid private WORKER_HEALTH_ADDR rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		addr string
	}{
		{name: "missing port", addr: "10.244.0.12"},
		{name: "invalid port", addr: "10.244.0.12:70000"},
		{name: "conflicts with metrics", addr: "10.244.0.12:9091"},
		{name: "wildcard in production", addr: "0.0.0.0:8081"},
		{name: "public IP in production", addr: "8.8.8.8:8081"},
	} {
		env := productionAPIEnv()
		env["METRICS_ADDR"] = "10.244.0.12:9091"
		env["WORKER_HEALTH_ADDR"] = tc.addr
		if err := LoadFrom(lookupFrom(env)).Validate("worker"); err == nil {
			t.Fatalf("%s (%q): expected worker validation failure", tc.name, tc.addr)
		}
	}

	devEnv := map[string]string{
		"APP_ENV":                  "development",
		"DATABASE_URL":             "postgres://u:p@localhost:5432/rag",
		"CONNECTOR_ENCRYPTION_KEY": "dev-connector-key",
		"WORKER_HEALTH_ADDR":       ":8081",
	}
	if err := LoadFrom(lookupFrom(devEnv)).Validate("worker"); err != nil {
		t.Fatalf("development wildcard WORKER_HEALTH_ADDR should pass, got: %v", err)
	}
}

func TestSCIMConfigLoadAndValidation(t *testing.T) {
	base := productionAPIEnv()
	base["SCIM_ENABLED"] = "true"
	base["SCIM_GROUP_ROLE_MAP"] = "Eng-Admins=admin;All-Staff=member;Auditors=viewer"
	base["SCIM_DEFAULT_ROLE"] = "viewer"
	cfg := LoadFrom(lookupFrom(base))
	if !cfg.Auth.SCIM.Enabled || cfg.Auth.SCIM.DefaultRole != "viewer" || cfg.Auth.SCIM.GroupRoleMap == "" {
		t.Fatalf("SCIM config not loaded: %+v", cfg.Auth.SCIM)
	}
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("valid SCIM config rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		key  string
		val  string
		want string
	}{
		{"invalid default role", "SCIM_DEFAULT_ROLE", "superadmin", "SCIM_DEFAULT_ROLE"},
		{"invalid group role", "SCIM_GROUP_ROLE_MAP", "Eng=superadmin", "SCIM_GROUP_ROLE_MAP"},
		{"malformed pair", "SCIM_GROUP_ROLE_MAP", "missing-equals", "SCIM_GROUP_ROLE_MAP"},
	} {
		bad := productionAPIEnv()
		bad["SCIM_ENABLED"] = "true"
		bad[tc.key] = tc.val
		err := LoadFrom(lookupFrom(bad)).Validate("api")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: Validate(api) = %v, want error containing %s", tc.name, err, tc.want)
		}
	}

	// Disabled SCIM ignores malformed map/default settings so toggling off never blocks boot.
	disabled := productionAPIEnv()
	disabled["SCIM_ENABLED"] = "false"
	disabled["SCIM_GROUP_ROLE_MAP"] = "not-valid"
	if err := LoadFrom(lookupFrom(disabled)).Validate("api"); err != nil {
		t.Fatalf("disabled SCIM should not fail validation: %v", err)
	}
}

func TestLocalAdminConfigLoadAndValidation(t *testing.T) {
	// Default off everywhere.
	def := LoadFrom(lookupFrom(map[string]string{}))
	if def.Auth.LocalAdmin.Enabled {
		t.Fatal("LOCAL_ADMIN_LOGIN_ENABLED must default to false")
	}
	if def.Auth.LocalAdmin.RateLimitPerMinute != 5 || def.Auth.LocalAdmin.PasswordMinLength != 12 {
		t.Fatalf("unexpected local admin defaults: %+v", def.Auth.LocalAdmin)
	}

	// Production allows LOCAL_ADMIN_LOGIN_ENABLED=true when OIDC & LDAP are disabled.
	prodLocal := productionAPIEnv()
	prodLocal["OIDC_ENABLED"] = "false"
	prodLocal["LDAP_ENABLED"] = "false"
	prodLocal["LOCAL_ADMIN_LOGIN_ENABLED"] = "true"
	if err := LoadFrom(lookupFrom(prodLocal)).Validate("api"); err != nil {
		t.Fatalf("production with LOCAL_ADMIN_LOGIN_ENABLED=true should pass: %v", err)
	}

	// Production still fails closed when OIDC, LDAP, and LocalAdmin are all false.
	prodNone := productionAPIEnv()
	prodNone["OIDC_ENABLED"] = "false"
	prodNone["LDAP_ENABLED"] = "false"
	prodNone["LOCAL_ADMIN_LOGIN_ENABLED"] = "false"
	if err := LoadFrom(lookupFrom(prodNone)).Validate("api"); err == nil || !strings.Contains(err.Error(), "LOCAL_ADMIN_LOGIN_ENABLED") {
		t.Fatalf("expected production auth fail-closed error, got: %v", err)
	}

	// Invalid bounds rejected.
	badRate := productionAPIEnv()
	badRate["LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE"] = "61"
	if err := LoadFrom(lookupFrom(badRate)).Validate("api"); err == nil || !strings.Contains(err.Error(), "LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE") {
		t.Fatalf("expected rate limit error, got: %v", err)
	}
	badMinLen := productionAPIEnv()
	badMinLen["LOCAL_ADMIN_PASSWORD_MIN_LENGTH"] = "8"
	if err := LoadFrom(lookupFrom(badMinLen)).Validate("api"); err == nil || !strings.Contains(err.Error(), "LOCAL_ADMIN_PASSWORD_MIN_LENGTH") {
		t.Fatalf("expected min length error, got: %v", err)
	}

	// adminctl component validates DB, enforce RLS admin URL, compliance settings,
	// and fails closed in production when AUDIT_HMAC_KEY is not set.
	adminNoAuditKey := productionAPIEnv()
	if err := LoadFrom(lookupFrom(adminNoAuditKey)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "AUDIT_HMAC_KEY") {
		t.Fatalf("production adminctl without AUDIT_HMAC_KEY must fail closed, got: %v", err)
	}
	adminEnv := productionAPIEnv()
	adminEnv["AUDIT_HMAC_KEY"] = "prod-adminctl-audit-hmac-secret-2026"
	if err := LoadFrom(lookupFrom(adminEnv)).Validate("adminctl"); err != nil {
		t.Fatalf("valid adminctl config with AUDIT_HMAC_KEY rejected: %v", err)
	}
	// Production adminctl rejects repository-default AUDIT_HMAC_KEY and invalid compliance settings.
	adminDefaultHMAC := productionAPIEnv()
	adminDefaultHMAC["AUDIT_HMAC_KEY"] = "change-me-local-only"
	if err := LoadFrom(lookupFrom(adminDefaultHMAC)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "AUDIT_HMAC_KEY") {
		t.Fatalf("production adminctl with default AUDIT_HMAC_KEY must fail, got: %v", err)
	}
	// Production adminctl must NOT allow CRYPTO_SM2_PRIVATE_KEY alone to bypass AUDIT_HMAC_KEY
	// (under either standard or sm profile), because per-row audit sealing requires AUDIT_HMAC_KEY.
	_, sm2PrivHex, sm2PubHex, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	for _, profile := range []string{"standard", "sm"} {
		adminSM2Only := productionAPIEnv()
		adminSM2Only["CRYPTO_PROFILE"] = profile
		adminSM2Only["CRYPTO_SM2_PRIVATE_KEY"] = sm2PrivHex
		adminSM2Only["CRYPTO_SM2_PUBLIC_KEY"] = sm2PubHex
		if err := LoadFrom(lookupFrom(adminSM2Only)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "AUDIT_HMAC_KEY") {
			t.Fatalf("production adminctl (%s profile) with only CRYPTO_SM2_PRIVATE_KEY must require AUDIT_HMAC_KEY, got: %v", profile, err)
		}
	}
	// Production adminctl with SM profile + valid SM2 key + AUDIT_HMAC_KEY passes.
	adminSMWithHMAC := productionAPIEnv()
	adminSMWithHMAC["CRYPTO_PROFILE"] = "sm"
	adminSMWithHMAC["CRYPTO_SM2_PRIVATE_KEY"] = sm2PrivHex
	adminSMWithHMAC["CRYPTO_SM2_PUBLIC_KEY"] = sm2PubHex
	adminSMWithHMAC["AUDIT_HMAC_KEY"] = "prod-adminctl-sm3-hmac-secret-2026"
	if err := LoadFrom(lookupFrom(adminSMWithHMAC)).Validate("adminctl"); err != nil {
		t.Fatalf("valid SM production adminctl config with AUDIT_HMAC_KEY rejected: %v", err)
	}
	// Development adminctl still passes without AUDIT_HMAC_KEY.
	devAdmin := map[string]string{
		"APP_ENV":      "development",
		"DATABASE_URL": "postgres://user:pass@localhost:5432/rag",
	}
	if err := LoadFrom(lookupFrom(devAdmin)).Validate("adminctl"); err != nil {
		t.Fatalf("development adminctl config rejected: %v", err)
	}
	delete(adminEnv, "ADMIN_DATABASE_URL")
	if err := LoadFrom(lookupFrom(adminEnv)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "ADMIN_DATABASE_URL") {
		t.Fatalf("expected ADMIN_DATABASE_URL error for adminctl in enforce mode, got: %v", err)
	}
}

func TestMFARecoveryPepperConfigLoadAndValidation(t *testing.T) {
	def := LoadFrom(lookupFrom(map[string]string{}))
	if def.Auth.MFARecoveryPepper != "" || len(def.Auth.MFARecoveryPreviousPeppers) != 0 {
		t.Fatalf("MFA recovery peppers must default to empty for backwards compatibility: %+v", def.Auth)
	}

	env := productionAPIEnv()
	env["MFA_RECOVERY_PEPPER"] = "prod-mfa-recovery-pepper-v2"
	env["MFA_RECOVERY_PREVIOUS_PEPPERS"] = "prod-mfa-recovery-pepper-v1, prod-legacy-pepper"
	cfg := LoadFrom(lookupFrom(env))
	if cfg.Auth.MFARecoveryPepper != "prod-mfa-recovery-pepper-v2" {
		t.Fatalf("MFARecoveryPepper = %q", cfg.Auth.MFARecoveryPepper)
	}
	if len(cfg.Auth.MFARecoveryPreviousPeppers) != 2 ||
		cfg.Auth.MFARecoveryPreviousPeppers[0] != "prod-mfa-recovery-pepper-v1" ||
		cfg.Auth.MFARecoveryPreviousPeppers[1] != "prod-legacy-pepper" {
		t.Fatalf("MFARecoveryPreviousPeppers = %#v", cfg.Auth.MFARecoveryPreviousPeppers)
	}
	if err := cfg.Validate("api"); err != nil {
		t.Fatalf("valid MFA recovery pepper production config rejected: %v", err)
	}

	badActive := productionAPIEnv()
	badActive["MFA_RECOVERY_PEPPER"] = "local-api-key-pepper-change-me"
	if err := LoadFrom(lookupFrom(badActive)).Validate("api"); err == nil || !strings.Contains(err.Error(), "MFA_RECOVERY_PEPPER") {
		t.Fatalf("expected repository default MFA_RECOVERY_PEPPER rejection, got %v", err)
	}
	badPrev := productionAPIEnv()
	badPrev["MFA_RECOVERY_PREVIOUS_PEPPERS"] = "ok-old-pepper,change-me-local-only"
	if err := LoadFrom(lookupFrom(badPrev)).Validate("api"); err == nil || !strings.Contains(err.Error(), "MFA_RECOVERY_PREVIOUS_PEPPERS") {
		t.Fatalf("expected repository default MFA_RECOVERY_PREVIOUS_PEPPERS rejection, got %v", err)
	}
}

func TestConnectorConfigAllowsEmptyLocalKeysWithExternalKMS(t *testing.T) {
	noLocalKey := ConnectorConfig{
		RequestTimeoutSec: 30, MaxManifestBytes: 1 << 20, DefaultRatePerSecond: 2,
	}
	for _, provider := range []string{"vault", "http", "sm2"} {
		if err := noLocalKey.ValidateWithKMS("production", provider); err != nil {
			t.Fatalf("ValidateWithKMS(%q) rejected empty local keys: %v", provider, err)
		}
	}
	for _, provider := range []string{"", "local"} {
		if err := noLocalKey.ValidateWithKMS("production", provider); err == nil {
			t.Fatalf("ValidateWithKMS(%q) must still require local keys", provider)
		}
	}

	// Full production API + worker validation with KMS-only Vault config (no CONNECTOR_ENCRYPTION_KEY).
	vaultProd := productionAPIEnv()
	delete(vaultProd, "CONNECTOR_ENCRYPTION_KEY")
	vaultProd["KMS_PROVIDER"] = "vault"
	vaultProd["KMS_VAULT_ADDR"] = "https://vault.internal:8200"
	vaultProd["KMS_VAULT_TOKEN"] = "s.prod-token"
	vaultProd["KMS_VAULT_KEY"] = "rag-kek"
	if err := LoadFrom(lookupFrom(vaultProd)).Validate("api"); err != nil {
		t.Fatalf("production vault KMS-only api config rejected: %v", err)
	}
	if err := LoadFrom(lookupFrom(vaultProd)).Validate("worker"); err != nil {
		t.Fatalf("production vault KMS-only worker config rejected: %v", err)
	}

	// Full production validation with KMS-only HTTP config.
	httpProd := productionAPIEnv()
	delete(httpProd, "CONNECTOR_ENCRYPTION_KEY")
	httpProd["KMS_PROVIDER"] = "http"
	httpProd["KMS_HTTP_ENDPOINT"] = "https://kms.internal:8443"
	if err := LoadFrom(lookupFrom(httpProd)).Validate("api"); err != nil {
		t.Fatalf("production http KMS-only api config rejected: %v", err)
	}

	// Production worker also rejects repository default CONNECTOR_ENCRYPTION_KEY.
	defaultWorker := productionAPIEnv()
	defaultWorker["CONNECTOR_ENCRYPTION_KEY"] = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	if err := LoadFrom(lookupFrom(defaultWorker)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "CONNECTOR_ENCRYPTION_KEY") {
		t.Fatalf("expected worker rejection for default connector key, got %v", err)
	}
}

func TestProjectionConfigValidationAndComponentChecks(t *testing.T) {
	// Projection quiet window exceeding max wait fails for both api and worker.
	for _, component := range []string{"api", "worker"} {
		env := productionAPIEnv()
		env["PROJECTION_BATCH_QUIET_SECONDS"] = "120"
		env["PROJECTION_BATCH_MAX_WAIT_SECONDS"] = "60"
		if err := LoadFrom(lookupFrom(env)).Validate(component); err == nil || !strings.Contains(err.Error(), "PROJECTION_BATCH_QUIET_SECONDS") {
			t.Fatalf("%s: expected projection quiet>maxWait error, got %v", component, err)
		}
	}

	// Equal quiet and max wait (or zero quiet) is valid.
	validProj := ProjectionConfig{
		UnitTimeoutSec:       600,
		UnitChunks:           32,
		RelationCharsPerCall: 1500,
		BatchQuietSeconds:    60,
		BatchMaxWaitSeconds:  60,
	}
	if err := validProj.Validate(); err != nil {
		t.Fatalf("equal quiet and maxWait should validate: %v", err)
	}
	validProj.BatchQuietSeconds = 0
	if err := validProj.Validate(); err != nil {
		t.Fatalf("zero quiet window should validate: %v", err)
	}

	// adminctl validates Auth.validateLocalAdmin().
	badAdmin := productionAPIEnv()
	badAdmin["LOCAL_ADMIN_PASSWORD_MIN_LENGTH"] = "8"
	if err := LoadFrom(lookupFrom(badAdmin)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "LOCAL_ADMIN_PASSWORD_MIN_LENGTH") {
		t.Fatalf("adminctl must validate LOCAL_ADMIN_PASSWORD_MIN_LENGTH, got %v", err)
	}
	badAdminRate := productionAPIEnv()
	badAdminRate["LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE"] = "61"
	if err := LoadFrom(lookupFrom(badAdminRate)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE") {
		t.Fatalf("adminctl must validate LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE, got %v", err)
	}

	// worker validates LDAP settings when LDAP_ENABLED=true.
	badWorkerLDAP := productionAPIEnv()
	badWorkerLDAP["LDAP_ENABLED"] = "true"
	badWorkerLDAP["LDAP_URL"] = "ldap://ldap.internal:389"
	badWorkerLDAP["LDAP_BIND_DN"] = "cn=bind,dc=example,dc=com"
	badWorkerLDAP["LDAP_BIND_PASSWORD"] = "secret"
	badWorkerLDAP["LDAP_BASE_DN"] = "dc=example,dc=com"
	badWorkerLDAP["LDAP_TENANT_ID"] = "tenant-1"
	if err := LoadFrom(lookupFrom(badWorkerLDAP)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "LDAP") {
		t.Fatalf("worker must reject insecure production LDAP config, got %v", err)
	}
	badWorkerLDAP["LDAP_START_TLS"] = "true"
	if err := LoadFrom(lookupFrom(badWorkerLDAP)).Validate("worker"); err != nil {
		t.Fatalf("worker with valid StartTLS LDAP config rejected: %v", err)
	}

	// migrate validates SEARCH_BACKEND without requiring OPENSEARCH_ENDPOINTS.
	osMigrateEnv := map[string]string{
		"DATABASE_URL":   "postgres://user:pass@localhost:5432/rag",
		"SEARCH_BACKEND": "opensearch",
	}
	if err := LoadFrom(lookupFrom(osMigrateEnv)).Validate("migrate"); err != nil {
		t.Fatalf("migrate with SEARCH_BACKEND=opensearch without endpoints should succeed: %v", err)
	}

	// Explicit S3_USE_WORKLOAD_IDENTITY=false is not overridden by AWS_ROLE_ARN,
	// whereas AWS_CONTAINER_CREDENTIALS_RELATIVE_URI auto-enables it when unset.
	explicitFalse := map[string]string{
		"S3_USE_WORKLOAD_IDENTITY": "false",
		"AWS_ROLE_ARN":             "arn:aws:iam::123456789012:role/test",
	}
	if cfg := LoadFrom(lookupFrom(explicitFalse)); cfg.S3UseWorkloadIdentity {
		t.Fatalf("explicit S3_USE_WORKLOAD_IDENTITY=false was overridden by AWS_ROLE_ARN")
	}
	ecsAuto := map[string]string{
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/v2/credentials/abc",
	}
	if cfg := LoadFrom(lookupFrom(ecsAuto)); !cfg.S3UseWorkloadIdentity {
		t.Fatalf("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI did not auto-enable S3UseWorkloadIdentity")
	}
}

func TestWorkerJWTSigningKeysValidation(t *testing.T) {
	// Production worker must reject omitted JWT_SIGNING_KEYS.
	omitted := productionAPIEnv()
	delete(omitted, "JWT_SIGNING_KEYS")
	if err := LoadFrom(lookupFrom(omitted)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "JWT_SIGNING_KEYS must be set explicitly") {
		t.Fatalf("production worker with omitted JWT_SIGNING_KEYS = %v, want explicit signing key error", err)
	}

	// Production worker must reject repository default JWT signing secret.
	defaultSecret := productionAPIEnv()
	defaultSecret["JWT_SIGNING_KEYS"] = "prod:local-development-signing-key-change-me"
	if err := LoadFrom(lookupFrom(defaultSecret)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "repository default secret") {
		t.Fatalf("production worker with default JWT_SIGNING_KEYS = %v, want repository default error", err)
	}

	// Production worker must reject short (<32 byte) JWT signing secrets.
	shortSecret := productionAPIEnv()
	shortSecret["JWT_SIGNING_KEYS"] = "prod:short-secret-20bytes"
	if err := LoadFrom(lookupFrom(shortSecret)).Validate("worker"); err == nil || !strings.Contains(err.Error(), "at least 32 characters") {
		t.Fatalf("production worker with short JWT_SIGNING_KEYS = %v, want 32-char error", err)
	}

	// Production worker accepts valid explicit >=32-byte JWT signing key.
	validProd := productionAPIEnv()
	if err := LoadFrom(lookupFrom(validProd)).Validate("worker"); err != nil {
		t.Fatalf("valid production worker config rejected: %v", err)
	}

	// Development worker still allows omitted JWT_SIGNING_KEYS.
	devWorker := map[string]string{
		"APP_ENV":                  "development",
		"DATABASE_URL":             "postgres://u:p@localhost:5432/rag",
		"CONNECTOR_ENCRYPTION_KEY": "dev-connector-key",
	}
	if err := LoadFrom(lookupFrom(devWorker)).Validate("worker"); err != nil {
		t.Fatalf("development worker without JWT_SIGNING_KEYS rejected: %v", err)
	}
}
