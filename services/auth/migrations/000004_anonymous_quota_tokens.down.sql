-- Reverses 000004. The columns come back, but the names and email addresses
-- that were dropped are gone for good — they are re-created empty.

ALTER TABLE auth_handoffs DROP COLUMN IF EXISTS token_name;

ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;

ALTER TABLE users DROP COLUMN IF EXISTS is_superuser;
ALTER TABLE users DROP COLUMN IF EXISTS max_tokens;

ALTER TABLE users ADD COLUMN IF NOT EXISTS email VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS name VARCHAR(255) NOT NULL DEFAULT '';
