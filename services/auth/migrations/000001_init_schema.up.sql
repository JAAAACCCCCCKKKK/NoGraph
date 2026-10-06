-- Baseline schema: users and the external provider identities linked to them.
-- Requires PostgreSQL 13+ for the built-in gen_random_uuid().

CREATE TABLE IF NOT EXISTS users (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email      VARCHAR(255) NOT NULL,
    name       VARCHAR(255) NOT NULL,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS oauth_identities (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          UUID         NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    provider         VARCHAR(64)  NOT NULL,
    provider_user_id VARCHAR(255) NOT NULL,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),

    -- A provider account maps to at most one user. The constraint name matches
    -- the uniqueIndex tag on models.OAuthIdentity so GORM's migrator recognises
    -- it as already applied.
    CONSTRAINT idx_oauth_identities_provider_user UNIQUE (provider, provider_user_id)
);

-- Supports "list a user's linked identities" without scanning the table.
CREATE INDEX IF NOT EXISTS idx_oauth_identities_user_id
    ON oauth_identities (user_id);
