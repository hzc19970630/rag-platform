package config

import "fmt"

// MCPConfig governs the hosted remote MCP endpoints (/api/v1/mcp and
// /api/v1/mcp/sse) and the deployment-wide opt-in gate for MCP write tools.
// Write tools stay disabled by default so existing API keys and read-only
// deployments cannot mutate workspace state through MCP.
type MCPConfig struct {
	RemoteEnabled               bool
	RemoteStateless             bool
	RemoteSessionTimeoutSeconds int
	RemoteMaxSessions           int
	RemoteMaxSessionsPerTenant  int
	RemoteToolTimeoutSeconds    int
	WriteToolsEnabled           bool
	WriteMaxUploadBytes         int64
}

const maxMCPWriteUploadBytes = 4 * 1024 * 1024

func (m MCPConfig) Validate() error {
	if m.RemoteSessionTimeoutSeconds <= 0 {
		return fmt.Errorf("MCP_REMOTE_SESSION_TIMEOUT_SECONDS must be positive")
	}
	if m.RemoteMaxSessions <= 0 {
		return fmt.Errorf("MCP_REMOTE_MAX_SESSIONS must be positive")
	}
	if m.RemoteMaxSessionsPerTenant <= 0 {
		return fmt.Errorf("MCP_REMOTE_MAX_SESSIONS_PER_TENANT must be positive")
	}
	if m.RemoteMaxSessionsPerTenant > m.RemoteMaxSessions {
		return fmt.Errorf("MCP_REMOTE_MAX_SESSIONS_PER_TENANT must not exceed MCP_REMOTE_MAX_SESSIONS")
	}
	if m.RemoteToolTimeoutSeconds <= 0 {
		return fmt.Errorf("MCP_REMOTE_TOOL_TIMEOUT_SECONDS must be positive")
	}
	if m.WriteMaxUploadBytes <= 0 || m.WriteMaxUploadBytes > maxMCPWriteUploadBytes {
		return fmt.Errorf("MCP_WRITE_MAX_UPLOAD_KB must be between 1 and %d", maxMCPWriteUploadBytes/1024)
	}
	return nil
}
