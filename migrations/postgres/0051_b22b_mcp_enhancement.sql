-- B22-B: per-API-key rate limits and durable MCP tool invocation telemetry.
--
-- API keys gain an optional per-minute ceiling (`rate_limit_per_minute`) enforced
-- alongside the tenant limiter. MCP tool calls authenticated via an API key are
-- recorded in tenant-isolated `mcp_tool_invocations` for `/ops` connection
-- aggregation and audit.

ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS rate_limit_per_minute INTEGER;

CREATE TABLE IF NOT EXISTS mcp_tool_invocations (
    id BIGSERIAL PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    api_key_id VARCHAR(64) NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    actor_id VARCHAR(64) NOT NULL,
    tool_name VARCHAR(64) NOT NULL,
    client_name VARCHAR(128) NOT NULL DEFAULT '',
    method VARCHAR(16) NOT NULL,
    path VARCHAR(255) NOT NULL,
    status_code INTEGER NOT NULL,
    outcome VARCHAR(32) NOT NULL,
    error_code VARCHAR(64) NOT NULL DEFAULT '',
    duration_ms BIGINT NOT NULL DEFAULT 0,
    request_id VARCHAR(128) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS mcp_tool_invocations_tenant_key_created_idx
    ON mcp_tool_invocations (tenant_id, api_key_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS mcp_tool_invocations_created_idx
    ON mcp_tool_invocations (created_at, id);

ALTER TABLE mcp_tool_invocations ENABLE ROW LEVEL SECURITY;
ALTER TABLE mcp_tool_invocations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON mcp_tool_invocations;
DROP POLICY IF EXISTS tenant_isolation ON mcp_tool_invocations;
CREATE POLICY tenant_isolation ON mcp_tool_invocations FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON mcp_tool_invocations;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON mcp_tool_invocations
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE mcp_tool_invocations IS 'B22-B MCP tool invocation telemetry and audit rows scoped to tenant and API key.';
