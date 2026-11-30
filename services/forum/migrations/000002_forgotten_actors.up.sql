-- Actors whose tokens have been deleted, and the guard that keeps them gone.
--
-- When auth announces that a token was deleted, the forum removes the token's
-- profile (forum.Handler.ForgetActor). On its own that leaves a gap. A request
-- the token made just before it was deleted can still be in flight: verified
-- while the token was good, it reaches the database after the cleanup has run,
-- and writes a profile for an actor that no longer exists. The cleanup cannot
-- see a row that is not committed yet, and the request cannot see a deletion
-- that has not reached it.
--
-- Two things close the gap together:
--
-- * forgotten_actors records every actor the forum has forgotten, and a
--   trigger refuses to write a profile for one of them. A write that arrives
--   after the cleanup is turned away - however late it is, and whoever sent
--   it.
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

-- lock_actor serialises, for one actor, every write that creates a row the
-- forum removes on forgetting that actor, against forgetting it. The lock is
-- released when the transaction ends. The first key names this use of
-- advisory locks; the second is the actor, hashed to fit, so a collision only
-- makes two actors' writes wait for each other.
CREATE OR REPLACE FUNCTION lock_actor(actor UUID) RETURNS void
LANGUAGE sql AS $$
    SELECT pg_advisory_xact_lock(hashtext('nograph.forgotten_actors'), hashtext(actor::text))
$$;

-- refuse_forgotten_actor is the trigger. Its SQLSTATE, NGFA1, is this
-- schema's own; the service recognises it and answers as auth would for the
-- deleted token, and DETAIL names the actor so it can tell whose it was.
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

-- BEFORE INSERT, which also covers the upsert that writes a profile: the
-- trigger runs before ON CONFLICT decides between inserting and updating.
DROP TRIGGER IF EXISTS profiles_refuse_forgotten_actor ON profiles;
CREATE TRIGGER profiles_refuse_forgotten_actor
    BEFORE INSERT ON profiles
    FOR EACH ROW EXECUTE FUNCTION refuse_forgotten_actor();
