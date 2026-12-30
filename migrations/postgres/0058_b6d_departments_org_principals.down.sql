DROP INDEX IF EXISTS folder_acl_entries_tenant_principal_idx;
DROP INDEX IF EXISTS folder_acl_entries_principal_idx;
DROP TRIGGER IF EXISTS folder_acl_normalize_principal_trg ON folder_acl_entries;
DROP FUNCTION IF EXISTS folder_acl_normalize_principal();

DELETE FROM folder_acl_entries WHERE principal_type <> 'user' OR user_id IS NULL;

ALTER TABLE folder_acl_entries DROP CONSTRAINT IF EXISTS folder_acl_entries_principal_id_check;
ALTER TABLE folder_acl_entries DROP CONSTRAINT IF EXISTS folder_acl_entries_principal_type_check;
ALTER TABLE folder_acl_entries DROP CONSTRAINT IF EXISTS folder_acl_entries_pkey;
ALTER TABLE folder_acl_entries ALTER COLUMN user_id SET NOT NULL;
ALTER TABLE folder_acl_entries ADD CONSTRAINT folder_acl_entries_pkey PRIMARY KEY (folder_id, user_id);
ALTER TABLE folder_acl_entries DROP COLUMN IF EXISTS principal_id;
ALTER TABLE folder_acl_entries DROP COLUMN IF EXISTS principal_type;

DROP TABLE IF EXISTS department_members;
DROP TABLE IF EXISTS departments;
