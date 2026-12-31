ALTER TABLE users
    DROP COLUMN IF EXISTS mfa_last_totp_step,
    DROP COLUMN IF EXISTS mfa_enrolled_at,
    DROP COLUMN IF EXISTS mfa_recovery_code_hashes,
    DROP COLUMN IF EXISTS mfa_totp_pending_cipher,
    DROP COLUMN IF EXISTS mfa_totp_secret_cipher,
    DROP COLUMN IF EXISTS mfa_enabled;
