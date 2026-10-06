-- Chat schema.
--
-- Every *_id that names a person is a token ID from the auth service, not a
-- user ID: authorization hangs off the token, so two tokens of one person are
-- two actors here too. There is no foreign key on them, because the rows they
-- would point at live in another service's database.

CREATE TABLE IF NOT EXISTS rooms (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- public:  listed, and anyone may join.
    -- private: unlisted; the owner adds members.
    -- direct:  exactly two members, fixed for the life of the room.
    kind       VARCHAR(10) NOT NULL,
    -- Empty for direct rooms, which a client labels with the other member.
    name       VARCHAR(80) NOT NULL DEFAULT '',
    -- The forum thread this room discusses, if any. Validated against the
    -- forum service when the room is created; not a foreign key, because the
    -- thread lives in the forum's database.
    thread_id  UUID,
    -- "<lower actor id>:<higher actor id>" for direct rooms, NULL otherwise.
    -- Its uniqueness is what makes "the direct room between these two" a
    -- single row however many times, and however concurrently, it is asked for.
    dm_key     VARCHAR(73),
    created_by UUID        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_rooms_kind CHECK (kind IN ('public', 'private', 'direct')),
    CONSTRAINT chk_rooms_dm_key CHECK ((kind = 'direct') = (dm_key IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_rooms_dm_key ON rooms (dm_key) WHERE dm_key IS NOT NULL;

-- One room per thread, so "the room for this thread" is a single place rather
-- than a conversation split across several.
CREATE UNIQUE INDEX IF NOT EXISTS idx_rooms_thread_id ON rooms (thread_id) WHERE thread_id IS NOT NULL;

-- The public room listing: newest first.
CREATE INDEX IF NOT EXISTS idx_rooms_public ON rooms (created_at DESC, id DESC) WHERE kind = 'public';

CREATE TABLE IF NOT EXISTS room_members (
    room_id   UUID        NOT NULL REFERENCES rooms (id) ON DELETE CASCADE,
    actor_id  UUID        NOT NULL,
    role      VARCHAR(10) NOT NULL DEFAULT 'member',
    joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (room_id, actor_id),
    CONSTRAINT chk_room_members_role CHECK (role IN ('owner', 'member'))
);

-- "Which rooms am I in" is asked on every socket open and every room listing.
CREATE INDEX IF NOT EXISTS idx_room_members_actor_id ON room_members (actor_id);

CREATE TABLE IF NOT EXISTS messages (
    -- A sequence rather than a UUID: messages are read in the order they were
    -- written, and a monotonic id is both the sort key and the page cursor.
    id         BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    room_id    UUID        NOT NULL REFERENCES rooms (id) ON DELETE CASCADE,
    author_id  UUID        NOT NULL,
    body       TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    edited_at  TIMESTAMPTZ,
    -- Soft delete: a removed message leaves a placeholder so the conversation
    -- around it still reads in order.
    deleted_at TIMESTAMPTZ
);

-- History is read newest first, a page at a time.
CREATE INDEX IF NOT EXISTS idx_messages_room ON messages (room_id, id DESC);
