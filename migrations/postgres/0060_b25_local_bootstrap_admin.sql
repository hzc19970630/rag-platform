-- B25: break-glass local bootstrap administrator credentials on users.
-- Existing and IdP-provisioned users default to auth_source='external'.
-- Only cmd/adminctl creates auth_source='local' users with Argon2id hashes and
-- forced first-login password rotation. No new tables are added (RLS table
-- count remains unchanged).
ALTER TABLE users
    ADD COLUMN IF NOT EXISTS auth_source VARCHAR(32) NOT NULL DEFAULT 'external'
        CHECK (auth_source IN ('external', 'local')),
    ADD COLUMN IF NOT EXISTS password_hash TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS must_change_password BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS password_updated_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS users_local_email_uniq
    ON users (lower(email))
    WHERE auth_source = 'local';
