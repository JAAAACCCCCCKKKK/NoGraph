-- Each actor's inbox of notifications.
--
-- A notification used to be pushed to the recipient's open sockets and
-- forgotten, so anyone without a socket open at that moment never saw it.
-- Now it is stored here first and pushed after, and a client reads the inbox
-- over REST. It arrives two ways: from the forum through RabbitMQ (the
-- chat.notifications queue), or through the Notify RPC when the forum has no
-- broker. Both store it the same way (internal/inbox).
--
-- Like every *_id that names a person here, actor_id is a token ID, so a
-- person who replaces their token leaves this inbox behind with it.

CREATE TABLE IF NOT EXISTS notifications (
    -- A sequence rather than a UUID: an inbox is read newest first, and the
    -- order things arrived in is both the sort key and the page cursor. A
    -- notification delayed by an outage still lands at the top.
    id          BIGINT       GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor_id    UUID         NOT NULL,
    -- The event that brought it. Unique per recipient, which is what makes a
    -- redelivered event store nothing twice.
    event_id    UUID         NOT NULL,
    kind        VARCHAR(64)  NOT NULL,
    title       VARCHAR(200) NOT NULL,
    body        VARCHAR(500) NOT NULL DEFAULT '',
    link        VARCHAR(500) NOT NULL DEFAULT '',
    -- When what it announces happened, which an outage can put well before
    -- the row was written.
    occurred_at TIMESTAMPTZ  NOT NULL,
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT now(),
    read_at     TIMESTAMPTZ,

    CONSTRAINT uq_notifications_actor_event UNIQUE (actor_id, event_id)
);

-- The inbox, newest first, a page at a time.
CREATE INDEX IF NOT EXISTS idx_notifications_inbox ON notifications (actor_id, id DESC);

-- The unread part of it, and its count.
CREATE INDEX IF NOT EXISTS idx_notifications_unread ON notifications (actor_id, id DESC)
    WHERE read_at IS NULL;

-- The sweep that removes what has been read for long enough.
CREATE INDEX IF NOT EXISTS idx_notifications_read_at ON notifications (read_at)
    WHERE read_at IS NOT NULL;

-- A forgotten actor is sent nothing more (migration 000002): its inbox was
-- removed with it, and must not start filling again.
DROP TRIGGER IF EXISTS notifications_refuse_forgotten_actor ON notifications;
CREATE TRIGGER notifications_refuse_forgotten_actor
    BEFORE INSERT ON notifications
    FOR EACH ROW EXECUTE FUNCTION refuse_forgotten_actor();
