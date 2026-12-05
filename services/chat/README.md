# NoGraph-Chat

The chat service for the NoGraph platform: rooms, direct messages and history
over REST, the live conversation over WebSocket, and a small gRPC surface that
lets the rest of the platform reach a person in real time.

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

**An actor is a token, not a person.** Every `actor_id` and `author_id` is the
ID of an auth *token*. Two tokens belonging to one person are two actors.

**Nothing is public.** Every route needs `Authorization: Bearer ngp_…`, and
what a caller can see is decided by which rooms they are in.

**Three kinds of room.**

| Kind | Listed | How you get in | Readable by |
| --- | --- | --- | --- |
| `public` | Yes | `POST /rooms/{id}/join` | Anyone signed in |
| `private` | No | The owner adds you | Members |
| `direct` | No | `POST /dms` — exactly two members, fixed | The two members |

A private or direct room you are not in answers `404`, never `403`: a 403
would confirm the room exists, which for a direct room is the fact that two
particular people are talking.

**Names come from the forum.** Messages carry only `author_id`. A room's
member list is decorated with the display name each member set in the
[forum service](../forum), and that is where a client turns IDs into
names — once per room, not once per message.

**One permission.** `chat.moderate`, granted by auth, lets a token read any
room, delete any message and remove any member.

## REST API

Errors are always `{"error": "…"}`.

| Status | Meaning |
| --- | --- |
| 400 | Malformed body, unknown field, or a value outside its limits. |
| 401 | No token, or one auth does not know. |
| 403 | Suspended or revoked token; or a valid one that may not do this. |
| 404 | No such room or message — or one you are not allowed to know about. |
| 409 | The thread already has a room. |
| 429 | Rate limited; `Retry-After` says for how long. |
| 503 | Auth could not be reached (never reported as a 401), or the forum could not confirm a thread. |

### Rooms

| | | |
| --- | --- | --- |
| `GET` | `/rooms` | Rooms you are in → `{"rooms": [Room]}` |
| `POST` | `/rooms` | Body `{name, kind?, thread_id?}` → `201 Room`. You become its owner. |
| `GET` | `/rooms/public` | Public rooms, newest first. `?thread_id=` finds the room for a forum thread. |
| `POST` | `/dms` | Body `{actor_id}` → the direct room with that actor: `201` if new, `200` if it existed. If none existed, `400` if no token has that ID (never issued, or deleted), and `503` if auth cannot say. |
| `GET` | `/rooms/{id}` | `Room` |
| `POST` | `/rooms/{id}/join` | Public rooms only → `Room` |
| `POST` | `/rooms/{id}/leave` | `204` |

`kind` is `public` (default) or `private`. `thread_id` attaches the room to a
forum thread; the forum is asked whether the thread exists, and a thread may
have only one room. If the thread is deleted later, the room stays and is
detached from it - see [Deleted threads](#deleted-threads).

```json
{
  "id": "5d0c…", "kind": "direct", "name": "", "thread_id": null,
  "created_by": "24eb…", "created_at": "2026-10-03T09:12:44.118Z",
  "role": "member", "peer_id": "9f1c…"
}
```

`role` is your role (`owner`, `member`, or `null` if you are not in the room).
`peer_id` appears on direct rooms only, and is the other person.

### Members

| | | |
| --- | --- | --- |
| `GET` | `/rooms/{id}/members` | `{"members": [Member]}` |
| `POST` | `/rooms/{id}/members` | Owner only. Body `{actor_id}` → `204`; `400` if no token has that ID (never issued, or deleted); `503` if auth cannot say |
| `DELETE` | `/rooms/{id}/members/{actorID}` | Yourself, or anyone if you are the owner or hold `chat.moderate` → `204` |

```json
{"actor_id": "24eb…", "role": "owner", "joined_at": "…", "display_name": "Alice", "online": true}
```

`display_name` is `null` if the member has not set one, or if the forum could
not be asked. `online` is omitted if presence could not be read.

### Notifications

| | | |
| --- | --- | --- |
| `GET` | `/notifications` | Your inbox, newest first → `{"notifications": [Notification], "next_before": int\|null, "unread_count": int, "version": int}` |
| `POST` | `/notifications/{id}/read` | `{"unread_count": int, "version": int}` afterwards; `404` if it is not yours |
| `POST` | `/notifications/read-all` | `{"unread_count": int, "version": int}` afterwards |

`?unread=1` lists only the unread ones; `?before=` is the previous page's
`next_before`, and `?limit=` is 50 by default, 100 at most. `unread_count` and
`version` describe the whole inbox, not the page, and are read in the same
snapshot as the entries. Marking a notification that is already read changes
nothing and keeps the time it was first read.

```json
{"id": 7, "kind": "forum.reply", "title": "Bob replied to Hello", "body": "hi alice",
 "link": "/threads/1f2e…", "occurred_at": "…", "read_at": null}
```

`occurred_at` is when the thing happened, which an outage can put well before
the notification arrived; the inbox is ordered by arrival, so a late one still
shows at the top. An inbox keeps its newest 200 notifications, read or not,
and those read more than 30 days ago are swept every hour.

Notifications arrive from the forum through RabbitMQ when `AMQP_URL` is set:
the durable quorum queue `chat.notifications`, which every replica consumes,
bound to `notification.#` on the forum's `nograph.forum` exchange. Each one is
stored once per recipient, keyed on its event ID, so a redelivery stores
nothing twice; a failure is retried, and one that fails 20 times or can never
be stored goes to `chat.notifications.dead`. Without a broker they arrive
through the `Notify` RPC and are stored the same way.

Chat writes one kind of its own, `chat.thread_deleted`: see
[Deleted threads](#deleted-threads).

#### Keeping clients in step

An inbox belongs to an actor - a token - and one token may be in use by
several clients at once: each terminal window, each browser tab is a client
of its own. Marking a notification read in one must show it read in all of
them. (Two different tokens are two actors with two inboxes; nothing is
shared between them.)

Each inbox has a **version**: it starts at 0 and rises by exactly 1 with every
change a client must hear of - a notification arriving, notifications being
marked read - and with nothing else. Every listing, every answer to marking
read, and every socket frame about the inbox carries the version together
with `unread_count` as of that version. Versions are numbered in the order
the changes commit, whichever replica made them.

Pushes reach every socket the actor has open, on whichever replicas hold
them, but a push can be late, can overtake an earlier one (two replicas
publish independently), or can be lost (a socket that was reconnecting). A
client that follows these rules ends up agreeing with every other client of
the actor regardless:

1. On connecting, read `GET /notifications` and remember its `version` as the
   last one applied.
2. On a `notification` frame, add the entry; on a `notifications.read` frame,
   set `read_at` on the listed entries. Both are safe to apply twice and in
   any order.
3. Take a frame's `unread_count` only if its `version` is greater than the
   last one applied, and remember that version. A frame at or below it is
   old news for the count.
4. If a frame's `version` is more than one above the last applied, a push was
   missed: read `GET /notifications` again.

A client with no socket - a command that runs and exits - needs none of
this: it reads the inbox when it runs, and a long-running one without a
socket can poll `GET /notifications?limit=1` and look again only when
`version` has changed.

### Messages

| | | |
| --- | --- | --- |
| `GET` | `/rooms/{id}/messages` | `{"messages": [Message], "next_before": number\|null}` |
| `POST` | `/rooms/{id}/messages` | Members only. Body `{body}` → `201 Message` |
| `PATCH` | `/messages/{id}` | Author only. Body `{body}` → `Message` |
| `DELETE` | `/messages/{id}` | Author or `chat.moderate` → `204` |

History is newest first. Page backwards with `?limit=` (default 50, max 100)
and `?before=` set to the previous `next_before`. `body` is 1–4000 characters.

Moderators delete but never edit. A deleted message stays in history as a
placeholder with `"deleted": true` and an empty `body`.

```json
{
  "id": 42, "room_id": "5d0c…", "author_id": "24eb…",
  "body": "hi", "deleted": false,
  "created_at": "2026-10-03T09:12:44.118Z", "edited_at": null
}
```

### Service

`GET /healthz` (liveness, touches nothing), `GET /readyz` (checks Postgres and
Redis), `GET /` (service card). Same semantics as auth.

## WebSocket

`GET /ws`. Frames are JSON text, in both directions:

```json
{"type": "message.created", "topic": "room:5d0c…", "ref": "…", "data": {…}}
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

**There is nothing to subscribe to.** A socket follows every room its actor is
in, and keeps following as that changes: join a room over REST and the open
socket starts receiving it; leave, and it stops.

**Client frames**

| Frame | Effect |
| --- | --- |
| `{"type":"message.send","room_id":"…","body":"…","ref":"…"}` | Send a message. Answered with `ack` carrying the stored `Message`. |
| `{"type":"typing","room_id":"…"}` | Tell the room you are typing. |
| `{"type":"ping"}` | Answered with `pong`. |

`ref` is optional and echoed on the `ack`, `pong` or `error` that answers the
frame. On the sender's own socket the `ack` always arrives before the
`message.created` for the same message. A message sent here and one sent with `POST /rooms/{id}/messages` take
the same path and produce the same event.

**Server events**

| Type | Sent to | `data` |
| --- | --- | --- |
| `message.created` | The room | `Message` |
| `message.updated` | The room | `Message` |
| `message.deleted` | The room | `{id, room_id}` |
| `typing` | The room | `{room_id, actor_id}` |
| `member.joined` | The room, including the newcomer | `{room_id, actor_id, role}` |
| `member.left` | The room, including the one who left | `{room_id, actor_id}` |
| `room.thread_deleted` | The room | `{room_id, thread_id, title}` - the forum thread the room was attached to was deleted; the room stays, now with no `thread_id` |
| `presence` | Everyone sharing a room with the actor, once | `{actor_id, online}` |
| `notification` | Every socket of the actor | `{"notification": Notification, "unread_count", "version"}` - the entry just stored, and the inbox's state with it |
| `notifications.read` | Every socket of the actor | `{"ids": [int], "read_at", "unread_count", "version"}` - entries just marked read, by any of the actor's clients |
| `error` | The sender | `{code, message}` |

A `member.joined` naming *you* is how an open client learns of a new room.
Events sent to the room include the sender, so your own messages, typing and
presence come back to you.

`presence` fires when an actor's first socket opens and when their last one
closes, not per socket. `notification` comes from other services — today, the
forum telling you someone replied to your thread. It is stored in your inbox
before it is pushed, so a client that was offline finds it there.

Error codes: `bad_frame`, `unknown_type`, `rate_limited`, `bad_room`,
`bad_body`, `not_member`, `internal`.

Delivery is best effort: after a reconnect, re-fetch history over REST rather
than assuming nothing was missed.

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

With `AMQP_URL` set, a `token.deleted` event also takes the token out of
every public and private room it belonged to, exactly as if it had left: the
other members are sent `member.left`, and a private room it owned is left
without an owner. Its direct rooms are kept, because a direct room's two
members are fixed for its life. Messages stay everywhere, since they are part
of other people's conversations.

Deletion is final - auth keeps no row, and the ID is never issued again - which
is why this one event is acted on beyond the sockets. The work is done once per
service rather than once per replica, so it comes from the durable quorum
queue `chat.auth-events`, which every replica consumes. An event waits there
while no replica is running, and leaves it only once the work is committed. A
failure, such as the database being down, is retried after a pause that grows
from a second to a minute; after 20 deliveries the event is moved to
`chat.auth-events.dead` for someone to look at. The work is safe to repeat,
since delivery is at least once.

A forgotten token gets no new membership, in any kind of room. Chat records
every actor it has forgotten (`forgotten_actors`), and a trigger on
`room_members` refuses to write one for them. A request the token made just
before it was deleted, verified while the token was good, can reach the
database after the cleanup: it is answered `401`, as auth would now answer it,
instead of leaving a membership behind. Anyone else naming the actor - adding
it to a private room, opening a direct room with it - gets `400`. The trigger
and the cleanup take the same per-actor lock first, so a write that is already
under way finishes before the cleanup removes it. Migration
`000002_forgotten_actors` has the details.

## Deleted threads

A room attached to a forum thread outlives it. With `AMQP_URL` set, the forum
announces each deleted thread as a `thread.deleted` event (the contract is
`ThreadDeletedEvent` in `proto/nograph/events/v1/thread.proto`), and the room
attached to it, if there is one, keeps its kind, owner, members and messages
but is detached: it reports no `thread_id`, and `GET /rooms/public?thread_id=`
no longer finds it.

Its members are told twice over. Each gets a notification in their inbox, so
it reaches them whether or not they are online:

```json
{
  "kind": "chat.thread_deleted",
  "title": "The thread \"Hello\" was deleted",
  "body": "Room \"about Hello\" was attached to it. The room stays, with its members and messages; it is no longer attached to a thread.",
  "link": "/rooms/5d0c…"
}
```

and anyone in the room live is sent `room.thread_deleted`. Its `occurred_at`
is when the forum deleted the thread. A title longer than fits is cut short
with `…`; a room bigger than one notification may name is told in batches.

The events come from the durable quorum queue `chat.thread-events`, bound to
`thread.deleted` on the forum's `nograph.forum` exchange and consumed by every
replica, with the same retries and the same dead-letter queue
(`chat.thread-events.dead`) as deleted tokens. A repeat is harmless: the
members are told first, keyed on the event's ID, and the room is detached
after, so a redelivery stores nothing twice and, once the room is detached,
finds nothing to do.

Deploy chat before the forum. The forum publishes the event as mandatory, so
until chat has declared `chat.thread-events` the broker returns it and it
waits in the forum's outbox - holding back the notifications recorded after
it, since the relay sends in order. Without a broker nothing is announced,
and a room keeps pointing at a thread that is gone.

## gRPC

`nograph.chat.v1.ChatService` on `GRPC_PORT`, for other NoGraph services. The
contract is `proto/nograph/chat/v1/chat.proto` in the workspace root.

| RPC | Purpose |
| --- | --- |
| `Notify(actor_ids, notification)` | Store a notification in up to 200 actors' inboxes and push it to their open sockets, on whichever replicas hold them; the response says how many recipients were online. The forum's path when it has no broker - with one, notifications arrive through RabbitMQ instead. A retried call stores the notification again: unlike an event, a call carries no ID to recognise a retry by. |
| `GetPresence(actor_ids)` | Which of up to 200 actors have a socket open. |

When `INTERNAL_GRPC_SECRET` is set, callers must send it as
`authorization: Bearer <secret>` metadata. Set it: `Notify` puts text on a
person's screen. `grpc.health.v1.Health` is registered alongside and needs no
secret.

This service is also a client:

| Calls | When | If it fails |
| --- | --- | --- |
| `AuthService.VerifyToken` | Every request; every socket, on an interval | The request is refused with 503 |
| `AuthService.TokenExists` | Adding a member; opening a new direct room | Nothing is stored: 503 |
| `ForumService.GetThread` | Creating a room with a `thread_id` | The room is not created: 404 or 503 |
| `ForumService.GetProfiles` | `GET /rooms/{id}/members` | Members are listed without names |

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

Replicas are stateless. Socket fan-out, presence and rate-limit budgets all
live in Redis: a message posted to one replica reaches sockets held by
another, and presence is the same answer whichever replica is asked. A replica
that dies takes its sockets' presence with it within a minute, with nothing
needing to notice the crash. Each replica also listens for token events on a
RabbitMQ queue of its own, so whichever replica holds a revoked token's
sockets hears about it, and all of them share `chat.auth-events`, so a deleted
token is forgotten once - and `chat.notifications` and `chat.thread-events`,
so each notification is stored once and each deleted thread is handled once.

## Development

```sh
go test ./...                    # database tests skip
TEST_DATABASE_URL=postgres://…/nograph_chat_test?sslmode=disable go test -race ./...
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
| Unit | `config`, `httpx`, `authn`, `ratelimit`, `realtime`, `presence`, `health` | Nothing; Redis is in-memory |
| Integration | `internal/api/chat`, `internal/rpc` | Postgres. The real router, hub and gRPC server on real listeners, with auth and the forum service faked at the client boundary. One test runs two replicas against one database and Redis |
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
