-- Forum schema.
--
-- Every *_id that names a person is a token ID from the auth service, not a
-- user ID: authorization hangs off the token, so two tokens of one person are
-- two actors here too. There is no foreign key on them, because the rows they
-- would point at live in another service's database.

-- What an actor chooses to be called. Auth stores no personal data at all, so
-- a display name has to be collected here, from the person.
CREATE TABLE IF NOT EXISTS profiles (
    actor_id     UUID        PRIMARY KEY,
    display_name VARCHAR(40) NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Unique ignoring case, so "Alice" cannot be impersonated by "alice".
CREATE UNIQUE INDEX IF NOT EXISTS idx_profiles_display_name_lower
    ON profiles (lower(display_name));

CREATE TABLE IF NOT EXISTS boards (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    slug        VARCHAR(40) NOT NULL,
    name        VARCHAR(80) NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_by  UUID        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT idx_boards_slug UNIQUE (slug)
);

CREATE TABLE IF NOT EXISTS threads (
    id           UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    board_id     UUID         NOT NULL REFERENCES boards (id) ON DELETE CASCADE,
    author_id    UUID         NOT NULL,
    title        VARCHAR(200) NOT NULL,
    pinned       BOOLEAN      NOT NULL DEFAULT FALSE,
    locked       BOOLEAN      NOT NULL DEFAULT FALSE,
    -- Denormalised so a board listing never has to count or scan posts.
    -- Maintained in the same transaction that writes the post.
    post_count   INTEGER      NOT NULL DEFAULT 0,
    last_post_at TIMESTAMPTZ  NOT NULL DEFAULT now(),
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- Soft delete: the row stays so its posts keep a parent and a moderator
    -- can see what was removed.
    deleted_at   TIMESTAMPTZ
);

-- The board listing, exactly: pinned first, then most recently active, with
-- the id as a tiebreak so keyset pagination has a total order to walk.
CREATE INDEX IF NOT EXISTS idx_threads_board_listing
    ON threads (board_id, pinned DESC, last_post_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS posts (
    -- A sequence rather than a UUID: posts are read in the order they were
    -- written, and a monotonic id is both the sort key and the page cursor.
    id         BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    thread_id  UUID        NOT NULL REFERENCES threads (id) ON DELETE CASCADE,
    author_id  UUID        NOT NULL,
    body       TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    edited_at  TIMESTAMPTZ,
    -- Soft delete: a removed post leaves a placeholder so the replies around
    -- it still make sense.
    deleted_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_posts_thread ON posts (thread_id, id);
