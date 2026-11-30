-- Actors whose tokens have been deleted, and the guard that keeps them gone.
--
-- When auth announces that a token was deleted, chat takes the token out of
-- its public and private rooms (chat.Handler.ForgetActor). On its own that
-- leaves two gaps:
--
-- * A request the token made just before it was deleted can still be in
--   flight: verified while the token was good, it reaches the database after
--   the cleanup has run, and joins or creates a room for an actor that no
--   longer exists. The cleanup cannot see a row that is not committed yet, and
--   the request cannot see a deletion that has not reached it.
-- * Chat cannot ask auth whether an actor ID exists, so anyone could add a
--   forgotten actor to a private room, or open a direct room with it, at any
--   time afterwards.
--
-- Two things close both together:
--
-- * forgotten_actors records every actor chat has forgotten, and a trigger
--   refuses to write a membership for one of them - in any kind of room, and
--   whoever asks. Direct-room memberships that existed before the token was
--   deleted are kept, as ForgetActor keeps them; no new one is made.
-- * The trigger and the cleanup both take a per-actor lock (lock_actor) and
--   hold it until their transaction ends, so the two cannot interleave. A
--   write already holding the lock commits before the cleanup starts, and the
--   cleanup then deletes what it wrote. A cleanup already holding it commits
--   its record before the write looks for one.
--
-- The trigger looks only after its lock is granted. Under READ COMMITTED -
-- the services' isolation level - each statement in a PL/pgSQL function takes
-- a fresh snapshot, so it sees a record committed while it waited.

CREATE TABLE IF NOT EXISTS forgotten_actors (
    actor_id     UUID        PRIMARY KEY,
    forgotten_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- lock_actor serialises, for one actor, every write that creates a row chat
-- removes on forgetting that actor, against forgetting it. The lock is
-- released when the transaction ends. The first key names this use of
-- advisory locks; the second is the actor, hashed to fit, so a collision only
-- makes two actors' writes wait for each other.
--
-- Opening a direct room locks both of its members. They are written in a
-- fixed order (see openDirect), so two such transactions cannot each hold the
-- lock the other wants.
CREATE OR REPLACE FUNCTION lock_actor(actor UUID) RETURNS void
LANGUAGE sql AS $$
    SELECT pg_advisory_xact_lock(hashtext('nograph.forgotten_actors'), hashtext(actor::text))
$$;

-- refuse_forgotten_actor is the trigger. Its SQLSTATE, NGFA1, is this
-- schema's own; the service recognises it, and DETAIL names the actor so it
-- can tell a caller whose own token is gone from one naming someone else's.
CREATE OR REPLACE FUNCTION refuse_forgotten_actor() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM lock_actor(NEW.actor_id);
    IF EXISTS (SELECT 1 FROM forgotten_actors WHERE actor_id = NEW.actor_id) THEN
        RAISE EXCEPTION 'actor % has been forgotten', NEW.actor_id
            USING ERRCODE = 'NGFA1', DETAIL = NEW.actor_id::text;
    END IF;
    RETURN NEW;
END
$$;

-- BEFORE INSERT, which also covers a join's INSERT ... ON CONFLICT DO
-- NOTHING: the trigger runs before the conflict is looked for.
DROP TRIGGER IF EXISTS room_members_refuse_forgotten_actor ON room_members;
CREATE TRIGGER room_members_refuse_forgotten_actor
    BEFORE INSERT ON room_members
    FOR EACH ROW EXECUTE FUNCTION refuse_forgotten_actor();
