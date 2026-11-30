-- The transactional outbox: events waiting to be announced through RabbitMQ.
--
-- The same table as the auth service's (its migration 000009). A handler
-- that does something others should hear of - today, a reply that should
-- notify the thread's author - inserts a row here in the same transaction as
-- that change, so the event exists exactly when the change does. A relay
-- (internal/outbox) then publishes each row and deletes it once the broker
-- has confirmed it.
--
-- So this table is a queue, not a log: in a healthy deployment it is empty,
-- and a row that lingers means the broker is unreachable or nothing is bound
-- to take the event yet. Nothing is written to it at all when AMQP_URL is
-- unset.
--
-- payload is the encoded nograph.events.v1 message and routing_key is where
-- it goes on the "nograph.forum" exchange. The relay never looks inside the
-- payload, so a new kind of event needs no migration.
CREATE TABLE IF NOT EXISTS outbox_events (
    id          UUID        PRIMARY KEY,
    routing_key TEXT        NOT NULL,
    payload     BYTEA       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The relay reads oldest first.
CREATE INDEX IF NOT EXISTS idx_outbox_events_created_at ON outbox_events (created_at, id);
