package config

import "testing"

func TestMCPConfigDefaultsAndValidation(t *testing.T) {
	cfg := LoadFrom(func(string) (string, bool) { return "", false })
	if !cfg.MCP.RemoteEnabled {
		t.Fatal("MCP_REMOTE_ENABLED should default to true")
	}
	if cfg.MCP.RemoteStateless {
		t.Fatal("MCP_REMOTE_STATELESS should default to false")
	}
	if cfg.MCP.WriteToolsEnabled {
		t.Fatal("MCP_WRITE_TOOLS_ENABLED must default to false")
	}
	if cfg.MCP.RemoteMaxSessions != 256 || cfg.MCP.RemoteMaxSessionsPerTenant != 32 {
		t.Fatalf("unexpected session caps: global=%d tenant=%d", cfg.MCP.RemoteMaxSessions, cfg.MCP.RemoteMaxSessionsPerTenant)
	}
	if cfg.MCP.WriteMaxUploadBytes != 512*1024 {
		t.Fatalf("WriteMaxUploadBytes = %d, want 524288", cfg.MCP.WriteMaxUploadBytes)
	}
	if err := cfg.MCP.Validate(); err != nil {
		t.Fatalf("default MCP config should validate: %v", err)
	}

	env := map[string]string{
		"MCP_REMOTE_ENABLED":                 "false",
		"MCP_REMOTE_STATELESS":               "true",
		"MCP_REMOTE_SESSION_TIMEOUT_SECONDS": "600",
		"MCP_REMOTE_MAX_SESSIONS":            "100",
		"MCP_REMOTE_MAX_SESSIONS_PER_TENANT": "10",
		"MCP_REMOTE_TOOL_TIMEOUT_SECONDS":    "90",
		"MCP_WRITE_TOOLS_ENABLED":            "true",
		"MCP_WRITE_MAX_UPLOAD_KB":            "1024",
	}
	loaded := LoadFrom(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if loaded.ConfigError != nil {
		t.Fatalf("LoadFrom error: %v", loaded.ConfigError)
	}
	if loaded.MCP.RemoteEnabled || !loaded.MCP.RemoteStateless || !loaded.MCP.WriteToolsEnabled || loaded.MCP.WriteMaxUploadBytes != 1024*1024 {
		t.Fatalf("loaded MCP config mismatch: %+v", loaded.MCP)
	}
	if err := loaded.MCP.Validate(); err != nil {
		t.Fatalf("valid custom MCP config failed: %v", err)
	}

	badPerTenant := loaded.MCP
	badPerTenant.RemoteMaxSessionsPerTenant = 101
	if err := badPerTenant.Validate(); err == nil {
		t.Fatal("expected error when per-tenant sessions exceed global max")
	}

	badUpload := loaded.MCP
	badUpload.WriteMaxUploadBytes = 5 * 1024 * 1024
	if err := badUpload.Validate(); err == nil {
		t.Fatal("expected error when write upload exceeds 4 MiB cap")
	}
}
