-- B41: model cost/token budget policies, durable model usage ledger,
-- optional per-model cost estimation hints, and per-KB Chat/OCR fallback chains.
--
-- Non-billing guardrail: cost hints and budget policies exist solely for
-- internal cost governance, alerting, and optional hard caps (never commercial
-- billing or subscription plans).

ALTER TABLE model_catalog_entries
    ADD COLUMN IF NOT EXISTS input_cost_per_million_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS output_cost_per_million_usd DOUBLE PRECISION NOT NULL DEFAULT 0;

ALTER TABLE knowledge_bases
    ADD COLUMN IF NOT EXISTS chat_fallback_models JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS ocr_fallback_models JSONB NOT NULL DEFAULT '[]'::jsonb;

CREATE TABLE IF NOT EXISTS model_budget_policies (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    daily_token_warn BIGINT NOT NULL DEFAULT 0,
    daily_token_limit BIGINT NOT NULL DEFAULT 0,
    monthly_token_warn BIGINT NOT NULL DEFAULT 0,
    monthly_token_limit BIGINT NOT NULL DEFAULT 0,
    daily_cost_warn_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    daily_cost_limit_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    monthly_cost_warn_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    monthly_cost_limit_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT model_budget_policies_scope_unique UNIQUE (tenant_id, knowledge_base_id)
);

CREATE INDEX IF NOT EXISTS model_budget_policies_tenant_idx
    ON model_budget_policies (tenant_id);

ALTER TABLE model_budget_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_budget_policies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON model_budget_policies;
DROP POLICY IF EXISTS tenant_isolation ON model_budget_policies;
CREATE POLICY tenant_isolation ON model_budget_policies FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON model_budget_policies;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON model_budget_policies
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE model_budget_policies IS 'B41 tenant and knowledge-base model token/cost alert thresholds and optional hard caps.';

CREATE TABLE IF NOT EXISTS model_usage_events (
    id BIGSERIAL PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    operation VARCHAR(32) NOT NULL,
    model VARCHAR(128) NOT NULL,
    provider VARCHAR(128) NOT NULL DEFAULT '',
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    estimated_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    fallback_used BOOLEAN NOT NULL DEFAULT FALSE,
    primary_model VARCHAR(128) NOT NULL DEFAULT '',
    request_id VARCHAR(128) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS model_usage_events_tenant_created_idx
    ON model_usage_events (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS model_usage_events_tenant_kb_created_idx
    ON model_usage_events (tenant_id, knowledge_base_id, created_at DESC);
CREATE INDEX IF NOT EXISTS model_usage_events_tenant_model_created_idx
    ON model_usage_events (tenant_id, model, created_at DESC);
CREATE INDEX IF NOT EXISTS model_usage_events_created_id_idx
    ON model_usage_events (created_at, id);

ALTER TABLE model_usage_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_usage_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON model_usage_events;
DROP POLICY IF EXISTS tenant_isolation ON model_usage_events;
CREATE POLICY tenant_isolation ON model_usage_events FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON model_usage_events;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON model_usage_events
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE model_usage_events IS 'B41 durable tenant-scoped model token and estimated cost ledger across chat, OCR, table QA, and eval.';
