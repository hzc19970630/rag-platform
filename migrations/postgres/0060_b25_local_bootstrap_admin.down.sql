DROP INDEX IF EXISTS users_local_email_uniq;

ALTER TABLE users
    DROP COLUMN IF EXISTS password_updated_at,
    DROP COLUMN IF EXISTS must_change_password,
    DROP COLUMN IF EXISTS password_hash,
    DROP COLUMN IF EXISTS auth_source;
