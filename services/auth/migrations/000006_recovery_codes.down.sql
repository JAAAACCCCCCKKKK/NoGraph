-- Reverses 000006. Every account's recovery codes are discarded; a user who has
-- lost their tokens has no way back after this.

ALTER TABLE auth_handoffs DROP COLUMN IF EXISTS recovery_codes;
ALTER TABLE users DROP COLUMN IF EXISTS recovery_codes;
