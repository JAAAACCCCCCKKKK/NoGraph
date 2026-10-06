-- Anonymous, quota-bound, non-expiring tokens.
--
-- Identity stops being a property of the user row and becomes purely the
-- (provider, provider_user_id) pair in oauth_identities. A user row is now a
-- quota and a moderation flag, nothing more.

-- Nothing about a person is stored any longer. Dropping these columns discards
-- the data; the down migration can restore the shape but not the contents.
ALTER TABLE users DROP COLUMN IF EXISTS name;
ALTER TABLE users DROP COLUMN IF EXISTS email;

-- max_tokens caps how many api_tokens rows a user may own. The count that it
-- caps deliberately includes revoked rows, which is what makes revocation a
-- durable ban rather than an inconvenience: a user whose tokens are all revoked
-- has a full quota and cannot mint a replacement. Setting max_tokens to 0 bans
-- outright.
ALTER TABLE users ADD COLUMN IF NOT EXISTS max_tokens INTEGER NOT NULL DEFAULT 5
    CONSTRAINT chk_users_max_tokens_non_negative CHECK (max_tokens >= 0);

-- Superusers may revoke any token, including other users'. Nothing grants this
-- flag from inside the application; see SUPERUSER_GITHUB_IDS.
ALTER TABLE users ADD COLUMN IF NOT EXISTS is_superuser BOOLEAN NOT NULL DEFAULT FALSE;

-- Tokens never expire. Revocation is now the only way one stops working, so a
-- lifetime column would be a second, redundant liveness rule.
ALTER TABLE api_tokens DROP COLUMN IF EXISTS expires_at;

-- Carries the token label chosen at /auth/{provider}/login across the SPA
-- handoff, so both login flows name tokens the same way. Handoffs themselves
-- still expire — they are one-page-load bridges, not credentials.
ALTER TABLE auth_handoffs ADD COLUMN IF NOT EXISTS token_name VARCHAR(255) NOT NULL DEFAULT 'API token';
