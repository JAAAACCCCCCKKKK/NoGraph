# NoGraph

## Project Overview
A Go platform of three independent services — authentication, forum and chat — each with its own database, talking to each other over gRPC. Users sign in once through GitHub or Google and receive a long-lived API token; the forum and chat services hold no credentials and ask auth who each token belongs to. Every service is stateless, so replicas can be added behind a load balancer without coordination.

| Service | Directory | HTTP | What it does |
| --- | --- | --- | --- |
| Auth | [`services/auth`](services/auth) | 8080 | Issues API tokens and says who holds them. |
| Forum | [`services/forum`](services/forum) | 8081 | Boards, threads, posts, display names. REST + WebSocket. |
| Chat | [`services/chat`](services/chat) | 8082 | Rooms, direct messages, presence. REST + WebSocket. |

[`authclient`](authclient) is the HTTP verify middleware for services that would rather not speak gRPC. Forum and chat do not use it.

## Core Features

### 🔑 Token Authentication (Auth)
- **OAuth Sign-in**: GitHub by default, Google when a deployment configures it
- **Non-expiring Tokens**: No passwords, sessions or logout; a per-account quota (five by default) limits how many tokens you hold
- **Per-token Permissions**: `tokens.revoke`, `tokens.immune`, `forum.moderate`, `chat.moderate`, fixed when the token is minted
- **Recovery Codes**: Ten single-use codes, shown once, to free a slot when every token is lost
- **Moderation**: Tokens can be suspended (reversible) or revoked (permanent)
- **Minimal Data**: An account is a UUID, a token count and recovery code hashes; no name or email is stored

### 💬 Forum
- **Boards, Threads and Posts**: Cursor-paginated listings, pinned threads first
- **Public Reads**: Every `GET` except `/profiles/me` works without a token
- **Profiles**: Display names live here, unique ignoring case
- **Moderation**: `forum.moderate` creates boards, pins and locks threads, deletes any thread or post; moderators delete but never edit
- **Live Updates**: Subscribe to `board:<slug>` and `thread:<id>` topics over WebSocket

### 📡 Chat
- **Three Room Kinds**: `public`, `private` and `direct` (exactly two members)
- **Message History**: Newest first, paged backwards
- **Live Conversation**: Send, typing indicators and membership events over WebSocket; a socket follows every room its actor is in
- **Presence**: Fires on an actor's first socket opening and last one closing
- **Notification Inbox**: A reply to your thread is stored in your inbox and pushed to your open sockets, so it reaches you even if you were offline. Read it over REST, page by page, with an unread count; mark one or all read. An inbox keeps its newest 200, and what was read more than 30 days ago is swept
- **In Step Across Clients**: One token may be open in several clients at once - terminal windows, browser tabs. Reading in one shows as read in all of them: every change is pushed to each of the actor's sockets, and carries the inbox's version, which rises by one per change, so a client can tell an old push from a new one and notice one it missed. See the chat service's README for the rules a client follows

### 🔗 Service-to-Service gRPC
- **One Contract Directory**: Every `.proto` lives in [`proto/`](proto); each service commits its generated stubs
- **Fail Closed on Writes**: If auth cannot be reached the request is refused with 503, never treated as unauthenticated
- **Fail Soft on Decoration**: The forum still serves a profile without presence, and chat still lists members without names
- **Shared Secret**: Forum and chat require `INTERNAL_GRPC_SECRET` on each other's calls

### 📨 Token Events (RabbitMQ)
- **Instant Disconnect**: When a token is suspended, revoked or deleted, auth announces it and forum and chat close that token's open sockets at once, on whichever replicas hold them
- **Outbox on the Publishing Side**: Auth writes each event to an outbox table in the same transaction as the change, and relays it once the broker confirms; while RabbitMQ is down events wait in Postgres instead of being dropped
- **Catching Up After an Outage**: A forum or chat replica that was disconnected from the broker when an event went out misses it, so each time it subscribes again it has every open socket re-verify within a few seconds; the periodic re-verify below remains the backstop
- **Deleted Tokens Are Forgotten**: A deleted token's forum profile is removed, freeing its display name, and it is taken out of its public and private chat rooms. Posts and messages stay. This runs once per service, from a durable queue every replica shares, with retries and a dead-letter queue. A forgotten token can never get a profile or a membership back: a database trigger and a per-actor lock refuse it, including a request the token made just before it was deleted
- **A Prompt, Not an Authority**: No request is admitted or refused because of an event; whether a token is good is still decided by asking auth
- **Optional**: Without `AMQP_URL` nothing is published or consumed and everything else works as before

### ⚡ Stateless Scaling
- **Redis-backed State**: Rate-limit budgets, auth's token cache, socket fan-out and presence all live in Redis
- **Cross-replica Delivery**: An event published by one replica reaches sockets held by another
- **Immediate Revocation**: A revocation takes effect on every replica at once, without waiting for the cache TTL
- **Graceful Shutdown**: In-flight requests drain on `SIGTERM`

## Tech Stack
- **Language**: Go 1.26
- **HTTP Router**: chi
- **RPC**: gRPC + Protocol Buffers, generated with buf
- **WebSocket**: coder/websocket
- **Database**: PostgreSQL (pgx), one database per service, golang-migrate migrations
- **Cache / Pub-Sub**: Redis (go-redis)
- **Events**: RabbitMQ (amqp091-go), optional
- **Deployment**: Docker (distroless images), Docker Compose

## Quick Start

### Requirements
- Docker with Docker Compose
- A [GitHub OAuth app](https://github.com/settings/developers) whose callback URL is exactly `<PUBLIC_BASE_URL>/auth/github/callback`
- Go 1.26, PostgreSQL 13+ and Redis 5.0+ (only when running a service from source); RabbitMQ as well if you want token events (tested with 4.x)

### Docker Compose Deployment
```sh
# 1. Clone the repository
git clone https://github.com/JAAAACCCCCCKKKK/NoGraph.git
cd NoGraph

# 2. Fill in POSTGRES_PASSWORD, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET, INTERNAL_GRPC_SECRET, RABBITMQ_PASSWORD
cp .env.example .env

# 3. Start Postgres, Redis, RabbitMQ, the migrations and the three services
docker compose up --build

# 4. Check each service is ready
curl http://127.0.0.1:8080/readyz   # auth
curl http://127.0.0.1:8081/readyz   # forum
curl http://127.0.0.1:8082/readyz   # chat
```

### Using the CLI
The default frontend is a command-line client in [`cli/`](cli/README.md), published on PyPI as `nograph-cli`. NoGraph itself ships interfaces only; the CLI uses the same public REST and WebSocket APIs any client would. It talks to the public deployment at nograph.cc unless told otherwise, so point it at the stack you just started:

```bash
uv tool install nograph-cli    # or ./cli, for the code in this checkout
nograph config set auth-url http://127.0.0.1:8080
nograph config set forum-url http://127.0.0.1:8081
nograph config set chat-url http://127.0.0.1:8082
nograph status                 # are the three services up?
nograph login                  # get a token in your browser, paste it back
nograph forum threads general  # read; post, reply, chat, inbox...
nograph inbox watch            # follow your notifications live
```

### First Requests
Without the CLI: get a token by opening `http://127.0.0.1:8080/auth/github/issue?name=laptop` in a browser, then:

```sh
TOKEN=ngp_...

# Who you are, on the forum
curl -X PUT http://127.0.0.1:8081/profiles/me \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"display_name":"Alice"}'

# A chat room
curl -X POST http://127.0.0.1:8082/rooms \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"Lobby"}'
```

Creating a forum board needs the `forum.moderate` permission. The simplest way to get a token that has it is to set `FIRST_SUPERUSER_GITHUB_EMAIL` to your GitHub address before your account is first created, then request the token with `?permissions=forum.moderate,chat.moderate`. See [Granting a moderator](services/auth/README.md#granting-a-moderator) for an account that already exists.

### Running One Service from Source
```sh
cd services/forum
cp .env.example .env
migrate -path migrations -database "$DATABASE_URL" up
go run ./cmd/server
```

Forum and chat also need a reachable auth service.

## Configuration

### Environment Variables
These configure the root `docker-compose.yml`. Each service has its own `.env.example` describing every variable it understands.

| Variable | Description | Default |
|----------|-------------|---------|
| `POSTGRES_PASSWORD` | Password for the Postgres role that owns all three databases (required) | _(unset)_ |
| `GITHUB_CLIENT_ID` | GitHub OAuth app client ID (required) | _(unset)_ |
| `GITHUB_CLIENT_SECRET` | GitHub OAuth app client secret (required) | _(unset)_ |
| `INTERNAL_GRPC_SECRET` | Shared secret forum and chat require on each other's gRPC calls (required) | _(unset)_ |
| `RABBITMQ_PASSWORD` | Password for the RabbitMQ broker that carries token events; letters and digits only, since it goes into a URL (required) | _(unset)_ |
| `POSTGRES_USER` | Postgres role name | `nograph` |
| `RABBITMQ_USER` | RabbitMQ user name | `nograph` |
| `APP_ENV` | Environment name | `development` |
| `AUTH_PORT` | Host port for the auth HTTP API | `8080` |
| `FORUM_PORT` | Host port for the forum HTTP API | `8081` |
| `CHAT_PORT` | Host port for the chat HTTP API | `8082` |
| `PUBLIC_BASE_URL` | Externally reachable origin of auth; use `127.0.0.1`, not `localhost` | `http://127.0.0.1:8080` |
| `GOOGLE_CLIENT_ID` | Google OAuth client ID; both Google variables must be set for `/auth/google/*` to exist | _(unset)_ |
| `GOOGLE_CLIENT_SECRET` | Google OAuth client secret | _(unset)_ |
| `FIRST_SUPERUSER_GITHUB_EMAIL` | Grants the whole permission catalogue to the next new account created with this verified address | _(unset)_ |
| `FIRST_SUPERUSER_GOOGLE_EMAIL` | Google's counterpart to the above | _(unset)_ |
| `SPA_REDIRECT_URL` | Where auth's OAuth callback sends a browser; empty returns the token as JSON | _(unset)_ |
| `CORS_ALLOWED_ORIGINS` | Comma-separated exact origins allowed to call the APIs and open WebSockets | _(unset)_ |
| `TRUSTED_PROXIES` | Comma-separated addresses and CIDR prefixes of the reverse proxies whose `X-Forwarded-For` is believed; empty believes none | _(unset)_ |
| `WS_REVERIFY_SECONDS` | How often forum and chat re-verify the token behind an open WebSocket; the backstop for a token event that never arrived | `30` |
| `VERSION` | Stamped into each binary and reported by `/healthz` | `dev` |

Compose refuses to start, naming the variable, if any required value is unset.

## API Documentation

Each service's README is its API reference. The summary below lists the main routes.

### 1. Authentication (port 8080)
```bash
# Request a token (browser navigation only)
GET /auth/{provider}/issue?name={label}&permissions={list}

# Who this token is
GET /auth/me

# List, rename and delete your tokens
GET /auth/tokens
POST /auth/tokens/{id}/rename
DELETE /auth/tokens/{id}

# Recover with a recovery code
POST /auth/recovery/tokens
POST /auth/recovery/tokens/{id}/delete

# Trade a single-page app handoff code for the token
POST /auth/exchange

# Downstream services: look up a token by SHA-256 hash
POST /auth/verify
```

**Response Example** (`GET /auth/me`):
```json
{
  "id": "24ebefaf-beac-45d4-b694-4f4500ef72f1",
  "created_at": "2026-08-15T06:37:55.498Z",
  "max_tokens": 5,
  "tokens_used": 1,
  "token_permissions": [],
  "account_permissions": []
}
```

Full reference: [services/auth/README.md](services/auth/README.md) and [services/auth/docs/API.md](services/auth/docs/API.md), also served by a running instance at `/docs`.

### 2. Forum (port 8081)
```bash
# Boards
GET /boards
GET /boards/{slug}
POST /boards                      # forum.moderate

# Threads
GET /boards/{slug}/threads
POST /boards/{slug}/threads
GET /threads/{id}
PATCH /threads/{id}
DELETE /threads/{id}

# Posts
GET /threads/{id}/posts
POST /threads/{id}/posts
PATCH /posts/{id}
DELETE /posts/{id}

# Profiles
GET /profiles/me
PUT /profiles/me
GET /profiles/{actorID}
```

**Response Example** (`Thread`):
```json
{
  "id": "0b9c…", "board_slug": "general", "title": "Hello",
  "author": {"id": "24eb…", "display_name": "Alice"},
  "pinned": false, "locked": false, "post_count": 3,
  "last_post_at": "2026-10-03T09:12:44.118Z", "created_at": "2026-10-03T08:00:01.501Z"
}
```

Full reference: [services/forum/README.md](services/forum/README.md).

### 3. Chat (port 8082)
```bash
# Rooms
GET /rooms
POST /rooms
GET /rooms/public
POST /dms
GET /rooms/{id}
POST /rooms/{id}/join
POST /rooms/{id}/leave

# Members
GET /rooms/{id}/members
POST /rooms/{id}/members
DELETE /rooms/{id}/members/{actorID}

# Messages
GET /rooms/{id}/messages
POST /rooms/{id}/messages
PATCH /messages/{id}
DELETE /messages/{id}

# Notifications
GET /notifications                # ?unread=1, ?before=<id>, ?limit=
POST /notifications/{id}/read
POST /notifications/read-all
```

**Response Example** (`Message`):
```json
{
  "id": 42, "room_id": "5d0c…", "author_id": "24eb…",
  "body": "hi", "deleted": false,
  "created_at": "2026-10-03T09:12:44.118Z", "edited_at": null
}
```

Full reference: [services/chat/README.md](services/chat/README.md).

### 4. WebSocket
```bash
# Forum (8081) and chat (8082)
GET /ws
```

Authenticate with `Authorization: Bearer ngp_…` on the upgrade request, or connect bare and send this as the first frame within five seconds:

```json
{"type": "auth", "token": "ngp_…"}
```

The forum socket is read-only and topic-based (`subscribe` to `board:<slug>` or `thread:<id>`). The chat socket follows every room its actor is in and accepts `message.send` and `typing` frames.

### 5. Internal gRPC
| RPC | Caller → server | Why |
| --- | --- | --- |
| `AuthService.VerifyToken` | forum, chat → auth | Who holds this token, and what may it do? On every authenticated request, and periodically for every open socket. |
| `AuthService.TokenExists` | chat → auth | Is this actor ID anybody? Before adding it to a room or opening a direct room with it, so a mistyped ID is refused instead of stored. |
| `ChatService.Notify` | forum → chat | Someone replied to your thread: store it in your inbox and push it to your open sockets. Used only when the forum has no broker; with one, the notification travels through RabbitMQ instead (see Events). |
| `ChatService.GetPresence` | forum → chat | Is this person online? Shown on forum profiles. |
| `ForumService.GetThread` | chat → forum | Does the thread this room is being attached to exist? |
| `ForumService.GetProfiles` | chat → forum | What do these room members call themselves? |

```
            VerifyToken         VerifyToken, TokenExists
   Forum ─────────────────▶ Auth ◀───────────────── Chat
     │                                                ▲ │
     │  Notify, GetPresence                           │ │
     └────────────────────────────────────────────────┘ │
     ▲                       GetThread, GetProfiles      │
     └───────────────────────────────────────────────────┘
```

### 6. Events
What a service announces to whoever is listening, through RabbitMQ, rather than asks of one peer.

| Event | Exchange / routing key | Publisher → subscribers | Why |
| --- | --- | --- | --- |
| `TokenEvent` (suspended) | `nograph.auth` / `token.suspended` | auth → forum, chat | The token may no longer act: close its sockets with `4403`. |
| `TokenEvent` (revoked) | `nograph.auth` / `token.revoked` | auth → forum, chat | The token is dead for good: close its sockets with `4403`. |
| `TokenEvent` (deleted) | `nograph.auth` / `token.deleted` | auth → forum, chat | The token no longer exists: close its sockets with `4401`, remove its forum profile, take it out of its public and private chat rooms, and delete its inbox. |
| `NotificationEvent` | `nograph.forum` / `notification.<kind>`, e.g. `notification.forum.reply` | forum → chat | Store it in each recipient's inbox, then push it to their sockets. |
| `ThreadDeletedEvent` | `nograph.forum` / `thread.deleted` | forum → chat | Keep the room attached to the thread but detach it, tell each of its members in their inbox, and send `room.thread_deleted` to the room. Deploy chat before forum: until chat's queue exists the event waits in forum's outbox, holding back the notifications after it. |

```
   tokens.go ──┐ one transaction
               ▼
   api_tokens + outbox_events ──relay, publisher confirms──▶ nograph.auth (topic exchange)
                                                                  │
                       token.* ┌──────────────────────────────────┼──────────────────────┐ token.deleted
                               ▼                                  ▼                      ▼
                   one temporary queue per          forum.auth-events          chat.auth-events
                   forum and chat replica           (durable, shared)          (durable, shared)
                   close that token's sockets       remove the profile         leave its rooms
```

```
   forum createPost, deleteThread ──┐ one transaction
                                    ▼
   posts / threads + outbox_events ──relay, publisher confirms, mandatory──▶ nograph.forum (topic exchange)
                                                                                  │
                                              notification.# ┌────────────────────┴──────┐ thread.deleted
                                                             ▼                           ▼
                                        chat.notifications (durable, shared)   chat.thread-events (durable, shared)
                                        store in the inbox, then push          tell the room's members, detach the room
```

The message body is the protobuf in [`proto/nograph/events/v1`](proto/nograph/events/v1). Delivery is at least once and unordered, so a subscriber must tolerate a repeat and an event that is no longer current.

Two kinds of queue, for two kinds of work:

- **Closing sockets** has to happen on every replica, because any of them may hold the token's sockets, and only on replicas that are running. So each replica binds a temporary queue of its own. Closing a socket needlessly costs a reconnect. A replica that was cut off from the broker missed what was sent meanwhile, so on resubscribing it re-verifies every open socket.
- **Forgetting a deleted token** has to happen once per service, and must not be lost to a deploy. So each service has one durable quorum queue that all its replicas consume. An event leaves it only once the rows are gone. A failure is retried after a pause that grows from a second to a minute, and after 20 deliveries the event moves to `<queue>.dead` for someone to inspect. Deletion is final, which is what makes acting on the event safe without asking auth again. Each service also records the actors it has forgotten, and a trigger refuses any new profile, membership or notification for them. The trigger and the cleanup serialise on a per-actor lock, so a request verified just before the deletion cannot slip a row in after the cleanup.
- **Storing a notification** is the same kind of work as forgetting a token, on the same kind of queue: once per service, durable, retried, dead-lettered. The forum records a reply's notification in the reply's own transaction, so it exists exactly when the reply does, and survives chat being down or the forum stopping. It publishes notifications as *mandatory*: until chat has declared its queue, the broker returns them and they stay in the forum's outbox rather than being confirmed and dropped. Chat keys each stored notification on (recipient, event ID), so a redelivery stores nothing twice. Without a broker the forum falls back to the `Notify` RPC, which stores the notification the same way but is lost if chat is down at that moment.

### 7. Service Monitoring
```bash
# Liveness: touches nothing, stays 200 through a database outage
GET /healthz

# Readiness: checks Postgres and Redis; 503 means drain this replica
GET /readyz

# Service card
GET /
```

Available on all three services.

## Security Features

### Token Handling
- **Hashed at Rest**: A token is shown once and stored as a hash; nobody can read it back
- **Hashed in Transit**: A user's token never travels between services; whichever service receives it sends auth the SHA-256 digest
- **Never in a URL**: WebSocket tokens are accepted in the header or the first frame only
- **No Self-promotion**: An account's permission ceiling is raised only in the database; no endpoint widens it

### Access Control
- **Fail Closed**: An unreachable auth service yields 503, never an unauthenticated pass
- **Socket Revocation**: A token that is suspended, revoked or deleted loses its open sockets at once when token events are enabled
- **Socket Re-verification**: An open socket's token is also re-checked every `WS_REVERIFY_SECONDS`, so a revoked token loses its connection within that interval even if the event never arrives
- **Hidden Rooms**: A private or direct chat room you are not in answers `404`, never `403`
- **CORS Policy**: Exact-origin allowlist; empty disables CORS
- **Rate Limiting**: Redis-backed, keyed on the caller's identity when authenticated (user in auth, token in forum and chat) and on IP otherwise

### Network Exposure
- **HTTP Only**: The compose file publishes only the HTTP ports
- **Internal gRPC**: The gRPC ports stay on the compose network; auth's is unauthenticated, and none of them is rate limited

Found a security problem? Do not open a public issue; see [docs/SECURITY.md](docs/SECURITY.md).

## Deployment Recommendations

### Production Environment
- **TLS**: Run the services behind something that terminates TLS and appends the client's address to `X-Forwarded-For`, and list it in `TRUSTED_PROXIES`. Rate limiting keys anonymous requests on the client's address, and only a trusted proxy's word for it counts
- **Shared State**: Point every replica of a service at the same Postgres and Redis
- **Probes**: Use `/healthz` for liveness and `/readyz` for readiness
- **gRPC Ports**: Keep them off the public network and set `INTERNAL_GRPC_SECRET`
- **RabbitMQ**: Point every service at the same broker with `AMQP_URL`, and keep it off the public network. Give it persistent storage and a stable node name: `forum.auth-events` and `chat.auth-events` hold deletions not yet cleaned up after, and `chat.notifications` holds notifications not yet stored. A lingering row in auth's or the forum's `outbox_events` table means the broker is unreachable - or, for the forum, that chat has not yet declared `chat.notifications`, which happens when chat first starts with `AMQP_URL` set. A message in a `*.dead` queue failed 20 times, or could never be processed, and needs a look
- **Superuser Variables**: Unset `FIRST_SUPERUSER_*_EMAIL` once that account exists

### Building an Image
Each service builds from its own directory into a static binary in a distroless image:

```sh
cd services/auth
docker build --build-arg VERSION="$(git rev-parse --short HEAD)" -t nograph-auth .
```

The same `Dockerfile` builds the service's migrations into an image of their own with `--target migrations`: what compose runs before each service, and what Kubernetes runs as an init container. Both images run as a numeric, non-root user.

To build all six images for a server, tagged with the last commit that changed `services/` (the only thing they are built from; `--list` prints the names without building):

```sh
deploy/build-images.sh --platform linux/arm64             # the server's architecture; default linux/amd64
deploy/build-images.sh --registry ghcr.io/<owner> --push  # or push them to a registry
deploy/build-images.sh --save dist/                       # or write them to one file, for: sudo k3s ctr images import <file>
```

It refuses to tag uncommitted changes in `services/` with the commit, unless given `--allow-dirty`.

You rarely need to push them yourself: once CI has passed on a push to `main`, [`.github/workflows/images.yml`](.github/workflows/images.yml) runs the same script for linux/arm64 and pushes to `ghcr.io/jaaaacccccckkkk` whatever images that tag does not have there yet. A push that leaves `services/` alone builds nothing.

## Development Guide

### Project Structure
One repository, four Go modules and a Python command-line client. The modules do not import one another: each has its own `go.mod`, and is built, tested and containerised from its own directory.

```
├── cli/                  # nograph, the default client (Python, uv)
├── services/
│   ├── auth/             # module nograph-auth
│   ├── forum/            # module nograph-forum
│   └── chat/             # module nograph-chat
├── authclient/           # module github.com/JAAAACCCCCCKKKK/NoGraph/authclient
├── proto/                # Every gRPC and event contract, and the script that generates from them
├── deploy/               # What the compose file mounts
├── docs/                 # Contributing guide and security policy; each module's README stays with it
├── docker-compose.yml    # The whole platform on one machine
├── go.work               # The four modules as one workspace, for editors
└── .github/              # CI, the publishing and deployment workflows, Dependabot, the templates
```

`go.work` lets an editor and `go` commands run from the root see all four modules. It also makes the go command pick one version of each dependency across them, which is not what a Dockerfile building a single service gets, so CI sets `GOWORK=off`. Do the same when a result has to match what ships.

### Changing a gRPC Contract
The contracts live in [`proto/`](proto) and nowhere else. Each service keeps a generated copy of the ones it serves or calls under `internal/pb/`, committed, so that it builds from its own directory alone.

```powershell
go install github.com/bufbuild/buf/cmd/buf@latest
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest

proto/generate.ps1
```

1. Edit the `.proto`
2. Run the script
3. Commit the regenerated files together with it

Adding a field is safe; renumbering or removing one is not — the services deploy independently and will briefly disagree.

### Testing
Each module is tested on its own, from its own directory:

```sh
cd services/forum
go test ./...                                    # database tests skip
TEST_DATABASE_URL=postgres://…/nograph_forum_test?sslmode=disable go test -race ./...
```

The database-backed tests run the real migrations against a real Postgres and drop the schema first, so the database name must contain `test`. Auth's boot test also needs `TEST_REDIS_URL`, and the token-event tests in all three services need `TEST_AMQP_URL` (`docker run -p 5672:5672 rabbitmq:4`, then `amqp://guest:guest@127.0.0.1:5672/`).

### Coverage Policy
All four modules hold the same floor: **80% statement coverage**, enforced in CI by [go-test-coverage](https://github.com/vladopajic/go-test-coverage) from a `.testcoverage.yml` at each module's root. The only exclusions are generated gRPC stubs (`internal/pb`) and test-support packages.

```sh
go test ./... -covermode=atomic -coverpkg=./... -coverprofile=coverage.out
go run github.com/vladopajic/go-test-coverage/v2@v2.20.0 --config=.testcoverage.yml
```

| Module | Coverage |
| --- | --- |
| `services/auth` | 85.6% |
| `authclient` | 93.8% |
| `services/forum` | 91.9% |
| `services/chat` | 93.0% |

### Continuous Integration
One workflow, [`.github/workflows/ci.yml`](.github/workflows/ci.yml), covers all four modules. The services run as a matrix against a real Postgres, Redis and RabbitMQ, fail if any test was skipped, and build the container image. `authclient` is additionally tested on the oldest Go it supports, linted, and scanned with `govulncheck`; the client is linted, tested and its package built.

Two more workflows publish. [`images.yml`](.github/workflows/images.yml) pushes the six linux/arm64 images to GHCR once CI has passed on a push to `main` that changed `services/`. [`release-cli.yml`](.github/workflows/release-cli.yml) uploads the client to PyPI when a repository admin pushes a `cli-v*` tag.

[`deploy.yml`](.github/workflows/deploy.yml) deploys what `main` says to the K3s server behind nograph.cc, and goes back to the old version if that fails. Only the repository's owner can run it, by hand; [`deploy/k3s/README.md`](deploy/k3s/README.md#upgrading) has the details.

### Contributing
1. Fork this repository
2. Create feature branch (`git checkout -b feature/amazing-feature`)
3. Commit changes (`git commit -m 'Add amazing feature'`)
4. Push branch (`git push origin feature/amazing-feature`)
5. Create Pull Request

See [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md) for local setup and how the tests are split.

## FAQ

**Q: Why does the token request fail from curl?**  
A: `/auth/{provider}/issue` leads to the provider's consent screen, so it has to be a real browser navigation.

**Q: Why `127.0.0.1` rather than `localhost`?**  
A: The OAuth state cookie is host-scoped, and `PUBLIC_BASE_URL` must match the callback URL registered on the OAuth app. Mixing the two drops the login state mid-flow.

**Q: I was granted a new permission. Why can't my token use it?**  
A: A token's permissions are fixed when it is created. Mint a new token and request the permission.

**Q: Why did I get a 503 instead of a 401?**  
A: Auth could not be reached. Forum and chat refuse the request rather than treat it as unauthenticated.

**Q: My WebSocket closed with 4403 or 4401 out of nowhere. Why?**
A: The token behind it was suspended or revoked (`4403`), or deleted (`4401`). Auth announces that and the socket is closed at once.

**Q: Did I miss events while my WebSocket was disconnected?**  
A: Possibly. Delivery is best effort; after a reconnect, re-fetch over REST.

**Q: Why do my local results differ from CI?**  
A: `go.work` resolves one version of each dependency across all modules. Set `GOWORK=off` to match what CI and the Dockerfiles build.

## License
This project is licensed under the MIT License. See the [LICENSE](LICENSE) file for details.

## Contact
- GitHub Issues: [Report issues or feature requests](https://github.com/JAAAACCCCCCKKKK/NoGraph/issues)
- Security: [docs/SECURITY.md](docs/SECURITY.md)
