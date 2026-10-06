-- Reverses 000005. Every grant is discarded: the boolean that comes back cannot
-- express per-token permissions, so nothing is carried over and every account
-- returns to non-superuser. Re-grant by hand after migrating down.

ALTER TABLE users ADD COLUMN IF NOT EXISTS is_superuser BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE auth_handoffs DROP COLUMN IF EXISTS requested_permissions;

DROP TABLE IF EXISTS token_permissions;
DROP TABLE IF EXISTS user_permissions;
DROP TABLE IF EXISTS permissions;
