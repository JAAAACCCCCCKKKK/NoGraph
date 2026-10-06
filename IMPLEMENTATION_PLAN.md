# NoGraph — global implementation plan

Forum and chat microservices (REST + WebSocket), and gRPC between all three
services.

> This plan was written when each service was a repository of its own, and is
> kept as it was. The repositories have since been merged into this one:
> `NoGraph_Auth`, `NoGraph_Forum` and `NoGraph_Chat` are now `services/auth`,
> `services/forum` and `services/chat`, and `NoGraph_AuthClient` is
> `authclient`. The [README](README.md#layout) describes the layout as it is.

## 1. Starting point

| Directory | State |
| --- | --- |
| `NoGraph_Auth/` | Complete HTTP service (chi, GORM, Postgres, Redis). Own git repo, own CI, own Dockerfile. No gRPC. |
| `NoGraph_AuthClient/` | Complete HTTP verify middleware. Own git repo. Zero dependencies. |
| Forum service | **Does not exist** — not here, not on GitHub. Built from scratch. |
| Chat service | **Does not exist.** Built from scratch. |

So "complete" means: create `NoGraph_Forum/` and `NoGraph_Chat/`, and add a
gRPC surface to `NoGraph_Auth/`.

Constraints inherited from auth, which the new services keep:

- An actor is a **token ID**, never a user ID. Records are keyed on it.
- Auth holds no personal data, so a display name has to be collected by a
  downstream service.
- The plaintext token stops at the service that received it; only its SHA-256
  digest travels onward.
- An auth outage is a 503, never a 401.
- Schema is owned by versioned SQL migrations; GORM never auto-migrates.
- Redis is required and shared across replicas; replicas are stateless.

## 2. Target layout

```
NoGraph/
├── IMPLEMENTATION_PLAN.md
├── README.md                 how to run the whole platform
├── docker-compose.yml        Postgres, Redis, 3 migrate jobs, 3 services
├── .env.example
├── deploy/postgres-init.sql  creates the three databases
├── proto/                    single source of truth for every gRPC contract
│   ├── buf.yaml
│   ├── buf.gen.{auth,forum,chat}.yaml
│   ├── generate.ps1
│   └── nograph/{auth,forum,chat}/v1/*.proto
├── NoGraph_Auth/             + internal/pb, internal/rpc, GRPC_PORT
├── NoGraph_AuthClient/       unchanged
├── NoGraph_Forum/            new
└── NoGraph_Chat/             new
```

### Decision: generated code is copied into each service, not shared as a module

`proto/` is the one place a contract is edited. `generate.ps1` writes the Go
stubs into each service's `internal/pb/`, and the output is committed.

The alternative — a shared `NoGraph_Proto` Go module — would make every service
depend on a sibling directory (`replace ../NoGraph_Proto`) or on a private
GitHub module. Either breaks what auth has today: a Dockerfile whose build
context is its own repo, and a CI job that builds from a plain checkout. Copied
stubs keep each service building standalone. The cost is that regenerating is
a deliberate step, which for a wire contract is appropriate.

### Decision: forum and chat verify tokens over gRPC, in their own `internal/authn`

`NoGraph_AuthClient` is HTTP-only and dependency-free, and stays that way for
callers that want HTTP. The new services call `AuthService.VerifyToken` over
gRPC instead, through an `internal/authn` package that reproduces
AuthClient's contract exactly: hash at the boundary, the same 401 / 403 / 503
classification, a per-attempt timeout, retries only for unavailability, and no
local caching of token state. It also exposes `Verify` directly, which the
WebSocket path needs and middleware alone cannot provide.

## 3. gRPC contracts

Three services, each a server; forum and chat are also clients.

```
            VerifyToken                 VerifyToken
   Forum ─────────────────▶ Auth ◀───────────────── Chat
     │                                                ▲ │
     │  Notify, GetPresence                           │ │
     └────────────────────────────────────────────────┘ │
     ▲                       GetThread, GetProfiles      │
     └───────────────────────────────────────────────────┘
```

| Service | RPC | Caller | Purpose |
| --- | --- | --- | --- |
| `nograph.auth.v1.AuthService` | `VerifyToken(hash)` | forum, chat | Resolve a token hash to `{id, usable, permissions}`. Same logic and cache as `POST /auth/verify`. |
| `nograph.forum.v1.ForumService` | `GetThread(id)` | chat | Validate and describe the thread a chat room is attached to. |
| | `GetProfiles(actor_ids)` | chat | Display names for room members and message authors. |
| `nograph.chat.v1.ChatService` | `Notify(actor_ids, event)` | forum | Push a realtime notification (e.g. "someone replied to your thread") to the recipients' open chat sockets. |
| | `GetPresence(actor_ids)` | forum | Online state shown on forum profiles. |

Status mapping for `VerifyToken`: `OK` with `usable=false` for a suspended or
revoked token (the actor is still named), `NOT_FOUND` for an unknown hash,
`INVALID_ARGUMENT` for a malformed one, `INTERNAL` otherwise.

Every server also registers the standard `grpc.health.v1.Health` service.

**Trust model.** gRPC ports are internal and are not published by the compose
file. `VerifyToken` is unauthenticated, exactly as its HTTP twin is, and for
the same reason. `ForumService` and `ChatService` additionally accept an
optional shared secret (`INTERNAL_GRPC_SECRET`, sent as `authorization`
metadata, compared in constant time), because `Notify` can put text on a
user's screen and must not be callable by anything that merely reaches the
port. Transport is plaintext h2c inside the network; TLS or a mesh is a
deployment concern.

**Degradation.** A cross-service call that only decorates a response
(`GetProfiles`, `GetPresence`, `Notify`) fails soft: the REST request still
succeeds without names, presence or the push. A call that guards a write
(`VerifyToken`, `GetThread` when attaching a room) fails closed with 503.

## 4. Auth service changes

1. Extract the body of `handleVerify` into `Handler.VerifyHash(ctx, hash)` so
   HTTP and gRPC share one implementation, miss cache and `Toucher` included.
2. `internal/rpc`: `AuthService` server over that method.
3. `GRPC_PORT` (default `9090`); `cmd/server` runs both listeners and drains
   both on `SIGTERM`.
4. Migration `000008`: seed `forum.moderate` and `chat.moderate` into the
   permission catalogue, with matching Go constants.
5. Dockerfile `EXPOSE`, compose, `.env.example`, README and `docs/API.md`.

No existing HTTP behaviour changes.

## 5. Forum service (`NoGraph_Forum`, HTTP 8081, gRPC 9091)

**Data** (database `nograph_forum`): `profiles(actor_id, display_name)`,
`boards(id, slug, name, description)`, `threads(id, board_id, author_id,
title, pinned, locked, post_count, last_post_at)`, `posts(id bigint,
thread_id, author_id, body, edited_at, deleted_at)`.

**REST.** Reads are public; writes need a usable token.

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/boards`, `/boards/{slug}` | |
| POST | `/boards` | `forum.moderate` |
| GET | `/boards/{slug}/threads` | keyset pagination, pinned first |
| POST | `/boards/{slug}/threads` | creates the thread and its first post |
| GET | `/threads/{id}` | |
| PATCH | `/threads/{id}` | author: title. Moderator: also `pinned`, `locked` |
| DELETE | `/threads/{id}` | author or moderator |
| GET | `/threads/{id}/posts` | keyset pagination, oldest first |
| POST | `/threads/{id}/posts` | refused on a locked thread |
| PATCH | `/posts/{id}` | author only — moderators remove, they do not rewrite |
| DELETE | `/posts/{id}` | author or moderator; soft, leaves a placeholder |
| GET / PUT | `/profiles/me` | display name |
| GET | `/profiles/{actorID}` | includes `online` from chat, when reachable |
| GET | `/healthz`, `/readyz`, `/` | same semantics as auth |

**WebSocket** `GET /ws`. Client subscribes to `board:{slug}` and
`thread:{id}` topics; server pushes `thread.created`, `thread.updated`,
`thread.deleted`, `post.created`, `post.updated`, `post.deleted`.

**gRPC out:** `VerifyToken`; `Notify` to the thread author on a new reply;
`GetPresence` on profile reads.

## 6. Chat service (`NoGraph_Chat`, HTTP 8082, gRPC 9092)

**Data** (database `nograph_chat`): `rooms(id, kind, name, thread_id,
dm_key, created_by)`, `room_members(room_id, actor_id, role)`,
`messages(id bigint, room_id, author_id, body, edited_at, deleted_at)`.
Room kinds: `public` (anyone may join), `private` (owner adds members),
`direct` (exactly two members, found-or-created).

**REST.** Everything needs a usable token.

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/rooms` | rooms the caller belongs to |
| POST | `/rooms` | optional `thread_id`, validated through forum |
| GET | `/rooms/public` | discoverable rooms |
| POST | `/dms` | find or create the direct room with another actor |
| GET | `/rooms/{id}` | members only (public rooms: anyone). A private or direct room the caller is not in is a 404, not a 403 |
| POST | `/rooms/{id}/join`, `/rooms/{id}/leave` | |
| GET | `/rooms/{id}/members` | decorated with forum display names and presence |
| POST | `/rooms/{id}/members` | owner adds an actor (private rooms) |
| DELETE | `/rooms/{id}/members/{actorID}` | owner or `chat.moderate` |
| GET | `/rooms/{id}/messages` | keyset pagination, newest first |
| POST | `/rooms/{id}/messages` | |
| PATCH / DELETE | `/messages/{id}` | author; delete also `chat.moderate` |

**WebSocket** `GET /ws`. On connect the socket is subscribed to every room
the actor belongs to. Client frames: `message.send`, `typing`. Server frames:
`message.created`, `message.updated`, `message.deleted`, `typing`,
`member.joined`, `member.left`, `presence`, `notification`, `ack`, `error`.
A message sent over the socket and one sent over REST go through the same
code path. Membership changes made over REST re-subscribe the affected
actor's open sockets on whichever replica holds them, so nothing needs a
reconnect.

**Presence** is a Redis key per actor with a short TTL, refreshed by the
socket's heartbeat, so it is correct across replicas and heals after a crash.

**gRPC out:** `VerifyToken`; `GetThread` when a room is attached to a thread;
`GetProfiles` to decorate members.

## 7. Shared realtime design

Both services use the same hub (`internal/realtime`):

- **Fan-out through Redis pub/sub.** A publish goes to Redis; every replica
  delivers to its own sockets. A REST write on one replica reaches a socket on
  another, and replicas stay stateless.
- **Authentication.** `Authorization: Bearer` on the upgrade request, or — for
  browsers, which cannot set headers on a WebSocket — an `auth` frame as the
  first message within five seconds. Never a query parameter: URLs are logged.
- **Revocation.** A socket outlives the request that authenticated it, so each
  connection re-verifies its token hash on an interval
  (`WS_REVERIFY_SECONDS`, default 30). A revoked or suspended token is
  disconnected; an auth outage is tolerated for three consecutive checks
  before the socket is closed with "try again later".
- **Backpressure.** Each socket has a bounded send queue. A consumer that
  cannot keep up is disconnected rather than allowed to grow the heap.
- **Origin.** Checked against `CORS_ALLOWED_ORIGINS`.

## 8. Service skeleton (both new services)

Mirrors auth so the three read alike: `cmd/server`, `internal/{config, db,
models, testdb, pb, rpc, authn, realtime, api/{httpx, health, ratelimit,
<feature>}}`, `migrations/`, distroless Dockerfile, `.env.example`. chi, GORM,
go-redis, `google.golang.org/grpc`, `github.com/coder/websocket`.

Rate limiting is the same Redis token bucket auth uses, keyed by actor when
authenticated and by IP otherwise.

## 9. Order of work

1. `proto/` contracts and code generation.
2. Auth: `VerifyHash` extraction, gRPC server, migration, config, docs.
3. Forum: skeleton → REST → WebSocket → gRPC server and clients.
4. Chat: skeleton → REST → WebSocket → gRPC server and clients.
5. Root compose, `.env.example`, README.
6. Verification (below).

## 10. Verification

- `gofmt`, `go vet`, `go build ./...` in all three services.
- Auth's existing suite still passes, including the database-backed tests,
  against a disposable Postgres container.
- New unit and integration tests: gRPC servers, `authn` error classification,
  the hub, and the REST handlers against real Postgres and `miniredis`.
- End to end on the compose stack: seed a token in auth's database, then drive
  REST and WebSocket on forum and chat and confirm each of the five RPCs fires.

## 11. Status

All six steps are done.

| Check | Result |
| --- | --- |
| `gofmt`, `go vet`, `go build ./...` | Clean in all three services |
| Auth suite, real Postgres, `-race` | 207 passed, 0 skipped |
| Forum suite, real Postgres, `-race` | 30 passed, 0 skipped |
| Chat suite, real Postgres, `-race` | 32 passed, 0 skipped |
| End to end on the compose stack | 20 of 20 checks; each of the five RPCs observed in the serving service's log; a token suspended through auth's API closed its open chat socket with 4403 |

Departures from the plan as first written:

- Forum and chat build with Go 1.26, not auth's 1.25: a dependency they
  resolve requires it. Their Dockerfiles pin `golang:1.26-alpine`.
- Each service's rate-limit keys carry a service prefix, and the root compose
  file gives each service its own Redis database, so the three cannot share a
  bucket when they share a Redis.
- One auth test hard-coded the permission catalogue's size as two. It now
  counts the catalogue, since migration `000008` grows it to four.

Added since: CI workflows for forum and chat, and an 80% coverage floor on
all four modules (see the root README's coverage policy).

Not done, and worth doing next: replacing the socket re-verify poll with a
revocation stream from auth if the 30-second window ever matters.

## 12. Out of scope

Attachments and uploads, full-text search, reactions, read receipts, email or
push delivery, mTLS between services, and a frontend. Nothing is committed or
pushed, and no GitHub repositories are created for the new services.
