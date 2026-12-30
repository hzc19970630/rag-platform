-- B6-d department tree & organization principals:
-- 1. departments: tenant-scoped materialized-path org tree (depth 1..12) with
--    optional external_group_key binding to SCIM/OIDC/LDAP groups.
-- 2. department_members: many-to-many user membership with source attribution
--    so IdP group sync never clobbers manual department assignments.
-- 3. folder_acl_entries: backward-compatible evolution adding principal_type
--    ('user' | 'department' | 'group') and principal_id while preserving
--    user_id FK integrity for user principals.

CREATE TABLE IF NOT EXISTS departments (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    parent_id VARCHAR(64) NULL REFERENCES departments(id) ON DELETE RESTRICT,
    name VARCHAR(255) NOT NULL,
    path VARCHAR(4096) NOT NULL,
    depth INTEGER NOT NULL DEFAULT 1 CHECK (depth BETWEEN 1 AND 12),
    external_group_key VARCHAR(255) NOT NULL DEFAULT '',
    source VARCHAR(32) NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'scim', 'oidc', 'ldap')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS departments_sibling_name_uidx
    ON departments (tenant_id, COALESCE(parent_id, ''), lower(name));
CREATE UNIQUE INDEX IF NOT EXISTS departments_external_group_key_uidx
    ON departments (tenant_id, lower(external_group_key))
    WHERE external_group_key <> '';
CREATE INDEX IF NOT EXISTS departments_tenant_path_idx
    ON departments (tenant_id, path text_pattern_ops);
CREATE INDEX IF NOT EXISTS departments_tenant_parent_idx
    ON departments (tenant_id, parent_id);

ALTER TABLE departments ENABLE ROW LEVEL SECURITY;
ALTER TABLE departments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON departments;
DROP POLICY IF EXISTS tenant_isolation ON departments;
CREATE POLICY tenant_isolation ON departments FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON departments;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON departments
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE departments IS 'B6-d tenant department hierarchy using materialized path for O(1) subtree inheritance and IdP group binding.';

CREATE TABLE IF NOT EXISTS department_members (
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    department_id VARCHAR(64) NOT NULL REFERENCES departments(id) ON DELETE CASCADE,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source VARCHAR(32) NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'scim', 'oidc', 'ldap')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (department_id, user_id)
);

CREATE INDEX IF NOT EXISTS department_members_tenant_user_idx
    ON department_members (tenant_id, user_id);
CREATE INDEX IF NOT EXISTS department_members_tenant_source_idx
    ON department_members (tenant_id, user_id, source);

ALTER TABLE department_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE department_members FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON department_members;
DROP POLICY IF EXISTS tenant_isolation ON department_members;
CREATE POLICY tenant_isolation ON department_members FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON department_members;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON department_members
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE department_members IS 'B6-d many-to-many department membership with manual/SCIM/OIDC/LDAP source tracking.';

-- Evolve folder_acl_entries to support user, department, and group principals
-- while staying backward-compatible with B6-c user_id queries and FK cascades.
ALTER TABLE folder_acl_entries
    ADD COLUMN IF NOT EXISTS principal_type VARCHAR(32) NOT NULL DEFAULT 'user';
ALTER TABLE folder_acl_entries
    ADD COLUMN IF NOT EXISTS principal_id VARCHAR(64) NOT NULL DEFAULT '';

UPDATE folder_acl_entries
SET principal_id = COALESCE(user_id, '')
WHERE principal_id = '';

ALTER TABLE folder_acl_entries
    DROP CONSTRAINT IF EXISTS folder_acl_entries_pkey;
ALTER TABLE folder_acl_entries
    ALTER COLUMN user_id DROP NOT NULL;
ALTER TABLE folder_acl_entries
    ADD CONSTRAINT folder_acl_entries_pkey PRIMARY KEY (folder_id, principal_type, principal_id);

ALTER TABLE folder_acl_entries
    DROP CONSTRAINT IF EXISTS folder_acl_entries_principal_type_check;
ALTER TABLE folder_acl_entries
    ADD CONSTRAINT folder_acl_entries_principal_type_check
    CHECK (principal_type IN ('user', 'department', 'group'));

ALTER TABLE folder_acl_entries
    DROP CONSTRAINT IF EXISTS folder_acl_entries_principal_id_check;
ALTER TABLE folder_acl_entries
    ADD CONSTRAINT folder_acl_entries_principal_id_check
    CHECK (principal_id <> '');

CREATE OR REPLACE FUNCTION folder_acl_normalize_principal()
RETURNS TRIGGER AS $$
BEGIN
    IF NEW.principal_type IS NULL OR btrim(NEW.principal_type) = '' THEN
        NEW.principal_type := 'user';
    END IF;
    IF NEW.principal_type = 'user' THEN
        IF (NEW.principal_id IS NULL OR NEW.principal_id = '') AND NEW.user_id IS NOT NULL THEN
            NEW.principal_id := NEW.user_id;
        ELSIF NEW.user_id IS NULL OR NEW.user_id = '' THEN
            NEW.user_id := NEW.principal_id;
        END IF;
    ELSE
        NEW.user_id := NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS folder_acl_normalize_principal_trg ON folder_acl_entries;
CREATE TRIGGER folder_acl_normalize_principal_trg
    BEFORE INSERT OR UPDATE ON folder_acl_entries
    FOR EACH ROW EXECUTE FUNCTION folder_acl_normalize_principal();

CREATE INDEX IF NOT EXISTS folder_acl_entries_principal_idx
    ON folder_acl_entries (tenant_id, knowledge_base_id, principal_type, principal_id);
CREATE INDEX IF NOT EXISTS folder_acl_entries_tenant_principal_idx
    ON folder_acl_entries (tenant_id, principal_type, principal_id);
