-- Single-use codes bridging the OAuth callback to a single-page app. Rows are
-- short-lived by design; see the note below about reaping them.

CREATE TABLE IF NOT EXISTS auth_handoffs (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash   CHAR(64)    NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT idx_auth_handoffs_code_hash UNIQUE (code_hash)
);

CREATE INDEX IF NOT EXISTS idx_auth_handoffs_user_id
    ON auth_handoffs (user_id);

-- Consumed and expired rows are never read again. Nothing prunes them yet, so
-- this table grows by one row per SPA login; add a periodic
--   DELETE FROM auth_handoffs WHERE expires_at < now() - INTERVAL '1 day'
-- when login volume makes that worth doing.
CREATE INDEX IF NOT EXISTS idx_auth_handoffs_expires_at
    ON auth_handoffs (expires_at);
