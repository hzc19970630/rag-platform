-- Section 6.5-5: RFC 6238 TOTP MFA credentials on users.
-- Secrets are encrypted at rest via the active credential cipher (AES-256-GCM /
-- SM4-GCM / KMS envelope) and recovery codes are stored only as salted HMAC
-- digests. No new tables are added (RLS table count remains unchanged).
ALTER TABLE users
    ADD COLUMN IF NOT EXISTS mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS mfa_totp_secret_cipher TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS mfa_totp_pending_cipher TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS mfa_recovery_code_hashes JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS mfa_enrolled_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS mfa_last_totp_step BIGINT NOT NULL DEFAULT 0;
