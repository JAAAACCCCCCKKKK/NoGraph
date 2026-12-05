# NoGraph-Forum

The forum service for the NoGraph platform: boards, threads, posts and display
names over REST, live updates over WebSocket, and a small gRPC surface for the
other services.

It holds no credentials. Callers present the `ngp_…` token the
[auth service](../auth) issued; this service hashes it and asks auth,
over gRPC, who it belongs to.

- [Concepts](#concepts)
- [REST API](#rest-api)
- [WebSocket](#websocket)
- [gRPC](#grpc)
- [Running](#running)
- [Development](#development)

## Concepts

**An actor is a token, not a person.** Every `author` and `actor_id` here is
the ID of an auth *token*. Two tokens belonging to one person are two actors,
with separate profiles — the same rule auth applies to permissions.

**Display names live here.** Auth stores no personal data, so the only name an
actor has is the one they set with `PUT /profiles/me`. Until they do,
`author.display_name` is `null`.

**Reads are public, writes are not.** Any `GET` except `/profiles/me` works
without a token. Everything else needs `Authorization: Bearer ngp_…`.

**One permission.** `forum.moderate`, granted by auth, lets a token create
boards, pin and lock threads, and delete any thread or post.

## REST API

Errors are always `{"error": "…"}`.

| Status | Meaning |
| --- | --- |
| 400 | Malformed body, unknown field, or a value outside its limits. |
| 401 | No token, or one auth does not know. |
| 403 | Suspended or revoked token; or a valid one that may not do this. |
| 404 | No such board, thread, post or profile — including deleted ones. |
| 409 | Slug or display name already taken. |
| 429 | Rate limited; `Retry-After` says for how long. |
| 503 | Auth could not be reached. Never reported as a 401. |

### Boards

| | | |
| --- | --- | --- |
| `GET` | `/boards` | `{"boards": [Board]}` |
| `GET` | `/boards/{slug}` | `Board` |
| `POST` | `/boards` | `forum.moderate`. Body `{slug, name, description?}` → `201 Board` |

`slug` is 1–40 lowercase letters, digits or hyphens.

### Threads

| | | |
| --- | --- | --- |
| `GET` | `/boards/{slug}/threads` | `{"threads": [Thread], "next_cursor": string\|null}` |
| `POST` | `/boards/{slug}/threads` | Body `{title, body}` → `201 {"thread": Thread, "post": Post}` |
| `GET` | `/threads/{id}` | `Thread` |
| `PATCH` | `/threads/{id}` | Body `{title?, pinned?, locked?}` → `Thread` |
| `DELETE` | `/threads/{id}` | `204` |

Listings are pinned first, then most recently active. Page with
`?limit=` (default 30, max 100) and `?cursor=` set to the previous
`next_cursor`; `null` means the last page.

The author may change `title` and delete the thread. `pinned` and `locked`
need `forum.moderate`. A locked thread accepts replies only from moderators.

```json
{
  "id": "0b9c…", "board_slug": "general", "title": "Hello",
  "author": {"id": "24eb…", "display_name": "Alice"},
  "pinned": false, "locked": false, "post_count": 3,
  "last_post_at": "2026-10-03T09:12:44.118Z", "created_at": "2026-10-03T08:00:01.501Z"
}
```

### Posts

| | | |
| --- | --- | --- |
| `GET` | `/threads/{id}/posts` | `{"posts": [Post], "next_after": number\|null}` |
| `POST` | `/threads/{id}/posts` | Body `{body}` → `201 Post` |
| `PATCH` | `/posts/{id}` | Body `{body}` → `Post`. Author only. |
| `DELETE` | `/posts/{id}` | `204`. Author or `forum.moderate`. |

Posts are oldest first. Page with `?limit=` and `?after=` set to the previous
`next_after`.

Moderators delete but never edit: rewriting someone's post would put words in
their mouth. A deleted post stays in the listing as a placeholder with
`"deleted": true` and an empty `body`, so the replies around it still make
sense.

```json
{
  "id": 42, "thread_id": "0b9c…",
  "author": {"id": "24eb…", "display_name": null},
  "body": "hi", "deleted": false,
  "created_at": "2026-10-03T09:12:44.118Z", "edited_at": null
}
```

### Profiles

| | | |
| --- | --- | --- |
| `GET` | `/profiles/me` | `Profile`, or `404` until one is set |
| `PUT` | `/profiles/me` | Body `{display_name}` → `Profile` |
| `GET` | `/profiles/{actorID}` | `Profile` with `online` |

`display_name` is 2–40 letters or digits, optionally separated by single
spaces, dots, hyphens or underscores, and unique ignoring case.

`online` comes from the chat service. It is omitted when chat is not
configured or did not answer — that means *unknown*, not *offline*.

### Service

`GET /healthz` (liveness, touches nothing), `GET /readyz` (checks Postgres and
Redis), `GET /` (service card). Same semantics as auth.

## WebSocket

`GET /ws`. Frames are JSON text, in both directions:

```json
{"type": "post.created", "topic": "thread:0b9c…", "ref": "…", "data": {…}}
```

**Authenticating.** Either send `Authorization: Bearer ngp_…` on the upgrade
request, or — from a browser, which cannot set that header — connect bare and
send this as the first frame within five seconds:

```json
{"type": "auth", "token": "ngp_…"}
```

The token is never accepted in the URL. Once authenticated the server sends
`{"type": "ready", "data": {"actor_id": "…"}}`, and that is always the first
frame on the socket.

**Client frames**

| Frame | Effect |
| --- | --- |
| `{"type":"subscribe","topic":"board:<slug>"}` | Follow a board's listing. |
| `{"type":"subscribe","topic":"thread:<id>"}` | Follow a thread. |
| `{"type":"unsubscribe","topic":"…"}` | Stop. |
| `{"type":"ping"}` | Answered with `pong`. |

Any frame may carry a `ref`; the `subscribed`, `unsubscribed`, `pong` or
`error` that answers it echoes it. A socket may hold 50 subscriptions.

**Server events**

| Type | Topic | `data` |
| --- | --- | --- |
| `thread.created` | board | `Thread` |
| `thread.updated` | board, thread | `Thread` — retitled, pinned, locked, or bumped by a reply |
| `thread.deleted` | board, thread | `{id, board_slug}` |
| `post.created` | thread | `Post` |
| `post.updated` | thread | `Post` |
| `post.deleted` | thread | `{id, thread_id}` |

The socket is read-only: posting goes through REST. Delivery is best effort —
after a reconnect, re-fetch over REST rather than assuming nothing was missed.

**Close codes**

| Code | Meaning |
| --- | --- |
| `4401` | No valid token. |
| `4403` | The token is suspended or revoked. |
| `1013` | Auth has been unreachable; try again later. |
| `1008` | The client is not reading fast enough. |

A token that is suspended, revoked or deleted mid-session loses its sockets
in two ways. With `AMQP_URL` set, the service listens for the token events
auth publishes through RabbitMQ and closes the token's sockets at once, with
`4403` for a suspension or revocation and `4401` for a deletion. And every
open socket's token is re-verified every `WS_REVERIFY_SECONDS` regardless, so
the connection is gone within that interval even if no event arrives - the
broker is down, or was never configured. A replica that was cut off from the
broker missed what was sent meanwhile, so each time it subscribes again it has
every open socket re-verify within a few seconds instead of waiting for the
interval.

For a suspension or revocation, an event only ever closes sockets. It is not
trusted as a statement about the token: the next connection is verified
against auth like any other, so an event that arrives late or twice costs a
reconnect and nothing else.

## Deleted tokens

With `AMQP_URL` set, a `token.deleted` event also removes the token's
profile, which frees its display name for someone else. Its threads and posts
stay, since other people replied to them, and show no name from then on - as
for an author who never set one.

Deletion is final - auth keeps no row, and the ID is never issued again - which
is why this one event is acted on beyond the sockets. The work is done once per
service rather than once per replica, so it comes from the durable quorum
queue `forum.auth-events`, which every replica consumes. An event waits there
while no replica is running, and leaves it only once the work is committed. A
failure, such as the database being down, is retried after a pause that grows
from a second to a minute; after 20 deliveries the event is moved to
`forum.auth-events.dead` for someone to look at. The work is safe to repeat,
since delivery is at least once.

A forgotten token cannot get its profile back. The forum records every actor
it has forgotten (`forgotten_actors`), and a trigger on `profiles` refuses to
write one for them. That matters for a request the token made just before it
was deleted: verified while the token was good, it can reach the database
after the cleanup, and it is answered `401`, as auth would now answer it,
instead of leaving a profile behind. The trigger and the cleanup take the same
per-actor lock first, so a write that is already under way finishes before the
cleanup removes it. Migration `000002_forgotten_actors` has the details.

## gRPC

`nograph.forum.v1.ForumService` on `GRPC_PORT`, for other NoGraph services.
The contract is `proto/nograph/forum/v1/forum.proto` in the workspace root.

| RPC | Purpose |
| --- | --- |
| `GetThread(id)` | Describe a live thread. `NOT_FOUND` if missing or deleted. |
| `GetProfiles(actor_ids)` | Display names for up to 200 actors. Actors with no profile are absent. |

When `INTERNAL_GRPC_SECRET` is set, callers must send it as
`authorization: Bearer <secret>` metadata. `grpc.health.v1.Health` is
registered alongside and needs no secret.

This service is also a client:

| Calls | When | If it fails |
| --- | --- | --- |
| `AuthService.VerifyToken` | Every authenticated request; every socket, on an interval | The request is refused with 503 |
| `ChatService.Notify` | Someone replies to another actor's thread, and `AMQP_URL` is unset | Logged; the reply still succeeds, and the notification is lost |
| `ChatService.GetPresence` | `GET /profiles/{actorID}` | `online` is omitted |

With `AMQP_URL` set, a reply's notification does not use `Notify`. It is
written to the `outbox_events` table in the reply's own transaction, so it
exists exactly when the reply does, and a relay publishes it to the
`nograph.forum` exchange as `notification.forum.reply`, for chat to store in
the thread author's inbox. Neither chat being down nor this service stopping
right after the reply loses it. It is published as mandatory: until chat has
declared the queue that takes it, the broker returns it and it stays in the
outbox, rather than being confirmed and dropped. A row that lingers in
`outbox_events` means exactly that, or that the broker is unreachable.

Deleting a thread is announced the same way: recorded in the deletion's
transaction - by the one request that actually deleted it, however many
arrive - and published to `nograph.forum` as `thread.deleted` (the contract
is `ThreadDeletedEvent` in `proto/nograph/events/v1/thread.proto`). Chat
detaches the room attached to the thread and tells its members; the room
itself stays. Deploy chat before this service: the relay sends in order, so a
`thread.deleted` that the broker returns because chat has not declared its
queue yet holds back the notifications recorded after it. Without a broker
nothing is announced, and the room keeps pointing at the thread.

## Running

The whole platform, from the workspace root:

```sh
docker compose up --build
```

This service alone needs Postgres, Redis and a reachable auth service, and
optionally the RabbitMQ broker auth publishes token events to:

```sh
cp .env.example .env
migrate -path migrations -database "$DATABASE_URL" up
go run ./cmd/server
```

Configuration is documented in [`.env.example`](.env.example).

Replicas are stateless: rate-limit budgets and socket fan-out both go through
Redis, so an event published by one replica reaches sockets held by another.
Each replica also listens for token events on a RabbitMQ queue of its own, so
whichever replica holds a revoked token's sockets hears about it, and all of
them share `forum.auth-events`, so a deleted token is forgotten once.

## Development

```sh
go test ./...                    # database tests skip
TEST_DATABASE_URL=postgres://…/nograph_forum_test?sslmode=disable go test -race ./...
```

Database-backed tests run the real migrations against a real Postgres. The
database name must contain `test`, because the schema is dropped and rebuilt.

The token-event tests in `internal/events` need a real RabbitMQ and skip
without one:

```sh
docker run -d -p 5672:5672 rabbitmq:4
TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/ go test -race ./internal/events
```
Packages take turns on it through an advisory lock, so plain `go test ./...`
is safe without `-p 1`.

The suite has three layers:

| Layer | Where | Needs |
| --- | --- | --- |
| Unit | `config`, `httpx`, `authn`, `ratelimit`, `realtime`, `health` | Nothing; Redis is in-memory |
| Integration | `internal/api/forum`, `internal/rpc` | Postgres. The real router, hub and gRPC server on real listeners, with auth and the chat service faked at the client boundary |
| Boot | `cmd/server` | Postgres. The real entrypoint, started and shut down |

### Coverage

CI fails below **80% statement coverage**, the same floor every NoGraph module
holds. The policy is [`.testcoverage.yml`](.testcoverage.yml), enforced by
[go-test-coverage](https://github.com/vladopajic/go-test-coverage). It excludes
generated gRPC stubs and test-support packages, and nothing else.

```sh
go test ./... -covermode=atomic -coverpkg=./... -coverprofile=coverage.out
go run github.com/vladopajic/go-test-coverage/v2@v2.20.0 --config=.testcoverage.yml
```

CI (`.github/workflows/ci.yml` at the repository root) checks formatting and
`go mod tidy`, runs the suite with `-race` against Postgres 17, fails if any
test was skipped, enforces the coverage floor, and builds and smoke-tests the
container image.

After editing a `.proto`, regenerate the stubs from the repository root with
`proto/generate.ps1`.
