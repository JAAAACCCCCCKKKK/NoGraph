-- The version of each actor's inbox.
--
-- One actor - one token - may have several clients open at once: terminal
-- windows, browser tabs, each its own client. Reading a notification in one
-- must show it read in the others. Each change is pushed to every socket the
-- actor has open, but a push can arrive late, out of order (two replicas
-- publish independently), or not at all (a socket that was reconnecting),
-- so a push alone cannot be trusted to leave every client agreeing.
--
-- The version is what can be trusted. It rises by exactly one with every
-- change a client must hear of - a notification arriving, notifications
-- being marked read - and every push and every listing carries it, with the
-- unread count as of that version. A client keeps the highest version it has
-- applied: a push at or below it is old news, one above it is applied, and
-- one more than one above it means a push was missed, so the client reads the
-- inbox again. A client with no socket compares versions between polls.
--
-- A change takes the actor's lock (lock_actor, migration 000002) before it
-- bumps the version, and holds it to the commit, so an inbox's versions are
-- numbered in the order its changes commit. An actor with no row is at
-- version 0.
CREATE TABLE IF NOT EXISTS inbox_versions (
    actor_id UUID   PRIMARY KEY,
    version  BIGINT NOT NULL
);

-- A forgotten actor's inbox is gone, and its version with it.
DROP TRIGGER IF EXISTS inbox_versions_refuse_forgotten_actor ON inbox_versions;
CREATE TRIGGER inbox_versions_refuse_forgotten_actor
    BEFORE INSERT ON inbox_versions
    FOR EACH ROW EXECUTE FUNCTION refuse_forgotten_actor();
