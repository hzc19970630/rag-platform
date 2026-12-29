-- B43: optional per-API-key MCP tool allowlist (`allowed_mcp_tools`).
--
-- Empty array `[]` preserves backward-compatible unrestricted behavior for
-- existing keys and unrestricted MCP keys. When non-empty, both cmd/mcp and
-- HTTP API key execution enforce the allowlist and record denial audits.

ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS allowed_mcp_tools JSONB NOT NULL DEFAULT '[]'::jsonb;
