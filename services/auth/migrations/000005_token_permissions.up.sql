-- Per-token permissions, replacing the users.is_superuser flag.
--
-- Authorization is now a property of the credential, not the account: two
-- tokens belonging to the same person can carry different powers, so a token
-- pasted into a script need not be able to do everything its owner can.

-- The catalog of permissions that exist. The database is the authority on this
-- list; Go constants only name rows that must already be here, and
-- TestPermissionConstantsExist fails if a constant drifts from the catalog.
CREATE TABLE IF NOT EXISTS permissions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        VARCHAR(64) NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT idx_permissions_name UNIQUE (name)
);

-- The ceiling: what an account may ever hold. Granting here does not by itself
-- give any token a power; it only permits a token to request one at login.
-- There is no API that writes this table — privilege enters the system only
-- through whoever can reach the database.
CREATE TABLE IF NOT EXISTS user_permissions (
    user_id       UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    permission_id UUID        NOT NULL REFERENCES permissions (id) ON DELETE CASCADE,
    granted_at    TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (user_id, permission_id)
);

-- The actual grant. A token's row set here is fixed when it is minted and is
-- never widened afterwards, so a token's powers cannot grow under it.
-- ON DELETE CASCADE means deleting a token takes its permissions with it.
CREATE TABLE IF NOT EXISTS token_permissions (
    token_id      UUID        NOT NULL REFERENCES api_tokens (id) ON DELETE CASCADE,
    permission_id UUID        NOT NULL REFERENCES permissions (id) ON DELETE CASCADE,
    granted_at    TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (token_id, permission_id)
);

-- Authentication loads a token's permissions on every request, keyed by token.
CREATE INDEX IF NOT EXISTS idx_token_permissions_token_id
    ON token_permissions (token_id);

-- Seed the catalog. An empty permission set is not a lesser state: it still
-- carries the general powers every token has — reading its own account and
-- managing its owner's tokens — so these two rows are only the powers that
-- reach beyond the token's own owner.
INSERT INTO permissions (name, description) VALUES
    ('tokens.revoke',
     'Revoke any user''s token. Does not apply to tokens holding tokens.immune.'),
    ('tokens.immune',
     'This token cannot be revoked by anyone else. Its owner can still delete it.')
ON CONFLICT (name) DO NOTHING;

-- Carries the ?permissions= request across the SPA handoff, comma separated, so
-- both issuance flows honour the same intent. These are *requested* names, not
-- granted ones: the exchange still intersects them with the account's ceiling.
ALTER TABLE auth_handoffs ADD COLUMN IF NOT EXISTS requested_permissions TEXT NOT NULL DEFAULT '';

-- Superuser was a single boolean granting exactly one power to a whole account.
-- Everything it did is now tokens.revoke on a specific token.
ALTER TABLE users DROP COLUMN IF EXISTS is_superuser;
