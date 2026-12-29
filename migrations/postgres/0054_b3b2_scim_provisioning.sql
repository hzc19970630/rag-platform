-- B3-B2: SCIM 2.0 provisioning tables (tokens, users, groups, group members)
-- with tenant row-level security and shadow audit triggers.

CREATE TABLE IF NOT EXISTS scim_tokens (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    created_by VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    token_prefix VARCHAR(32) NOT NULL UNIQUE,
    token_hash VARCHAR(128) NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS scim_tokens_tenant_idx
    ON scim_tokens (tenant_id, created_at DESC);

ALTER TABLE scim_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE scim_tokens FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON scim_tokens;
DROP POLICY IF EXISTS tenant_isolation ON scim_tokens;
CREATE POLICY tenant_isolation ON scim_tokens FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON scim_tokens;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON scim_tokens
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE scim_tokens IS 'B3-B2 tenant-scoped SCIM 2.0 bearer tokens (stored as salted SHA-256 hashes).';

CREATE TABLE IF NOT EXISTS scim_users (
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    external_id VARCHAR(255) NOT NULL DEFAULT '',
    user_name VARCHAR(255) NOT NULL,
    email VARCHAR(255) NOT NULL,
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    given_name VARCHAR(255) NOT NULL DEFAULT '',
    family_name VARCHAR(255) NOT NULL DEFAULT '',
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, user_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS scim_users_tenant_username_unique
    ON scim_users (tenant_id, LOWER(user_name));
CREATE UNIQUE INDEX IF NOT EXISTS scim_users_tenant_external_id_unique
    ON scim_users (tenant_id, external_id) WHERE external_id <> '';
CREATE INDEX IF NOT EXISTS scim_users_tenant_email_idx
    ON scim_users (tenant_id, LOWER(email));

ALTER TABLE scim_users ENABLE ROW LEVEL SECURITY;
ALTER TABLE scim_users FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON scim_users;
DROP POLICY IF EXISTS tenant_isolation ON scim_users;
CREATE POLICY tenant_isolation ON scim_users FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON scim_users;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON scim_users
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE scim_users IS 'B3-B2 tenant-scoped SCIM 2.0 user provisioning bindings and lifecycle state.';

CREATE TABLE IF NOT EXISTS scim_groups (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    external_id VARCHAR(255) NOT NULL DEFAULT '',
    display_name VARCHAR(255) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS scim_groups_tenant_display_name_unique
    ON scim_groups (tenant_id, LOWER(display_name));
CREATE UNIQUE INDEX IF NOT EXISTS scim_groups_tenant_external_id_unique
    ON scim_groups (tenant_id, external_id) WHERE external_id <> '';

ALTER TABLE scim_groups ENABLE ROW LEVEL SECURITY;
ALTER TABLE scim_groups FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON scim_groups;
DROP POLICY IF EXISTS tenant_isolation ON scim_groups;
CREATE POLICY tenant_isolation ON scim_groups FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON scim_groups;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON scim_groups
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE scim_groups IS 'B3-B2 tenant-scoped SCIM 2.0 groups mapped to tenant roles.';

CREATE TABLE IF NOT EXISTS scim_group_members (
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    group_id VARCHAR(64) NOT NULL REFERENCES scim_groups(id) ON DELETE CASCADE,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (group_id, user_id)
);

CREATE INDEX IF NOT EXISTS scim_group_members_tenant_user_idx
    ON scim_group_members (tenant_id, user_id);

ALTER TABLE scim_group_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE scim_group_members FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON scim_group_members;
DROP POLICY IF EXISTS tenant_isolation ON scim_group_members;
CREATE POLICY tenant_isolation ON scim_group_members FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON scim_group_members;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON scim_group_members
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE scim_group_members IS 'B3-B2 SCIM 2.0 group membership rows.';
