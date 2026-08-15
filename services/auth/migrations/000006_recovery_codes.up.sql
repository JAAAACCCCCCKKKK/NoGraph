-- Account recovery codes.
--
-- The failure they exist for: a user has lost every live token they hold, and
-- their quota is full, so they cannot be issued another. Without a way back in
-- that is not a token, the account is permanently stuck.

-- SHA-256 hashes of the codes, colon-separated in one column.
--
-- Hashes, not the codes themselves. A recovery code authorizes deleting a
-- token, which makes it a credential, and credentials are stored here only as
-- hashes so a leaked database yields nothing usable — the same rule
-- api_tokens.token_hash follows. The plaintexts exist once, in the response
-- that creates the account.
--
-- One column rather than a child table because the set is small, fixed at
-- account creation, and only ever read or rewritten whole. Lookup is a sequential
-- scan over users; at this scale that is cheaper than the join, and the query in
-- findUserByRecoveryCode is written to be exact rather than a LIKE.
ALTER TABLE users ADD COLUMN IF NOT EXISTS recovery_codes TEXT NOT NULL DEFAULT '';

-- Carries freshly minted codes across the SPA handoff, since the account is
-- created at the callback but the response the user can read comes from the
-- exchange. This is the one place recovery codes exist in the clear at rest:
-- the row lives at most handoffTTL, and handleExchange blanks this column as
-- soon as it has read it.
ALTER TABLE auth_handoffs ADD COLUMN IF NOT EXISTS recovery_codes TEXT NOT NULL DEFAULT '';
