-- The transactional outbox: events waiting to be announced through RabbitMQ.
--
-- A handler that suspends, revokes or deletes a token inserts a row here in
-- the same transaction as that change, so the event exists exactly when the
-- change does - never one without the other, which is what publishing to the
-- broker from the handler could not promise. A relay (internal/events) then
-- publishes each row and deletes it once the broker has confirmed it.
--
-- So this table is a queue, not a log: in a healthy deployment it is empty,
-- and a row that lingers means the broker is unreachable. Nothing is written
-- to it at all when AMQP_URL is unset.
--
-- payload is the encoded nograph.events.v1 message and routing_key is where
-- it goes on the "nograph.auth" exchange. The relay never looks inside the
-- payload, so a new kind of event needs no migration.
CREATE TABLE IF NOT EXISTS outbox_events (
    id          UUID        PRIMARY KEY,
    routing_key TEXT        NOT NULL,
    payload     BYTEA       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The relay reads oldest first.
CREATE INDEX IF NOT EXISTS idx_outbox_events_created_at ON outbox_events (created_at, id);
