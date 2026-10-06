-- Personal access tokens. Only the SHA-256 hash of a token is stored; the
-- plaintext exists once, in the response that mints it.

CREATE TABLE IF NOT EXISTS api_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID         NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         VARCHAR(255) NOT NULL,
    prefix       VARCHAR(16)  NOT NULL,
    token_hash   CHAR(64)     NOT NULL,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,

    -- Authentication looks a token up by hash, so this index is on the hot
    -- path as well as being a correctness constraint.
    CONSTRAINT idx_api_tokens_token_hash UNIQUE (token_hash)
);

-- Supports "list my tokens" and cascade cleanup.
CREATE INDEX IF NOT EXISTS idx_api_tokens_user_id
    ON api_tokens (user_id);
