# NoGraph

Three services, each with its own database, talking to each other over gRPC.

| Service | Directory | HTTP | What it does |
| --- | --- | --- | --- |
| Auth | [`services/auth`](services/auth) | 8080 | Issues API tokens and says who holds them. |
| Forum | [`services/forum`](services/forum) | 8081 | Boards, threads, posts, display names. REST + WebSocket. |
| Chat | [`services/chat`](services/chat) | 8082 | Rooms, direct messages, presence. REST + WebSocket. |

[`authclient`](authclient) is the HTTP verify middleware for services that
would rather not speak gRPC. Forum and chat do not use it.

Each service's README is its API reference.
[`IMPLEMENTATION_PLAN.md`](IMPLEMENTATION_PLAN.md) records how the platform is
put together and why.

## Layout

One repository, four Go modules. The modules do not import one another: each
has its own `go.mod`, and is built, tested and containerised from its own
directory. What the repository holds once, for all of them, is everything
around the code.

```
.
├── services/
│   ├── auth/             module nograph-auth
│   ├── forum/            module nograph-forum
│   └── chat/             module nograph-chat
├── authclient/           module github.com/JAAAACCCCCCKKKK/NoGraph/authclient
├── proto/                every gRPC contract, and the script that generates from them
├── deploy/               what the compose file mounts
├── docker-compose.yml    the whole platform on one machine
├── go.work               the four modules as one workspace, for editors
└── .github/              one CI workflow, one Dependabot policy, the templates
```

`go.work` is there so an editor and `go` commands run from the root see all
four modules. It also makes the go command pick one version of each dependency
across them, which is not what a Dockerfile building a single service gets, so
CI sets `GOWORK=off`. Do the same when a result has to match what ships.

## How the services talk

```
            VerifyToken                 VerifyToken
   Forum ─────────────────▶ Auth ◀───────────────── Chat
     │                                                ▲ │
     │  Notify, GetPresence                           │ │
     └────────────────────────────────────────────────┘ │
     ▲                       GetThread, GetProfiles      │
     └───────────────────────────────────────────────────┘
```

| RPC | Caller → server | Why |
| --- | --- | --- |
| `AuthService.VerifyToken` | forum, chat → auth | Who holds this token, and what may it do? On every authenticated request, and periodically for every open socket. |
| `ChatService.Notify` | forum → chat | Someone replied to your thread: push it to your open chat sockets. |
| `ChatService.GetPresence` | forum → chat | Is this person online? Shown on forum profiles. |
| `ForumService.GetThread` | chat → forum | Does the thread this room is being attached to exist? |
| `ForumService.GetProfiles` | chat → forum | What do these room members call themselves? |

A call that guards a write fails closed: if auth cannot be reached the request
is refused with 503, never treated as unauthenticated. A call that only
decorates a response fails soft: the forum still serves a profile without
presence, and chat still lists members without names.

A user's token never travels between services. Whichever service receives it
hashes it and sends auth the digest.

## Running everything

```sh
cp .env.example .env    # POSTGRES_PASSWORD, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET, INTERNAL_GRPC_SECRET
docker compose up --build
```

```sh
curl http://127.0.0.1:8080/readyz   # auth
curl http://127.0.0.1:8081/readyz   # forum
curl http://127.0.0.1:8082/readyz   # chat
```

Then, with a token from `http://127.0.0.1:8080/auth/github/issue?name=laptop`
(open it in a browser):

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

Creating a forum board needs the `forum.moderate` permission. The simplest way
to get a token that has it is to set `FIRST_SUPERUSER_GITHUB_EMAIL` to your
GitHub address before your account is first created, then request the token
with `?permissions=forum.moderate,chat.moderate`. See
[Granting a moderator](services/auth/README.md#granting-a-moderator) for an
account that already exists.

Only the HTTP ports are published. The gRPC ports stay on the compose network:
auth's is unauthenticated, and none of them is rate limited.

## Changing a gRPC contract

The contracts live in [`proto/`](proto) and nowhere else. Each service keeps a
generated copy of the ones it serves or calls under `internal/pb/`, committed,
so that it builds from its own directory alone.

```powershell
go install github.com/bufbuild/buf/cmd/buf@latest
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest

proto/generate.ps1
```

Edit the `.proto`, run the script, and commit the regenerated files together
with it. Adding a field is safe; renumbering or removing one is not
— the services deploy independently and will briefly disagree.

## Testing

Each module is tested on its own, from its own directory:

```sh
cd services/forum
go test ./...                                    # database tests skip
TEST_DATABASE_URL=postgres://…/nograph_forum_test?sslmode=disable go test -race ./...
```

The database-backed tests run the real migrations against a real Postgres and
drop the schema first, so the database name must contain `test`. Auth's boot
test also needs `TEST_REDIS_URL`.

### Coverage policy

All four modules hold the same floor: **80% statement coverage**, enforced in
CI by [go-test-coverage](https://github.com/vladopajic/go-test-coverage)
from a `.testcoverage.yml` at each module's root. The only exclusions are
generated gRPC stubs (`internal/pb`) and test-support packages.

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

One workflow, [`.github/workflows/ci.yml`](.github/workflows/ci.yml), covers
all four. The services run as a matrix against a real Postgres, fail if any
test was skipped, and build the container image. `authclient` is additionally
tested on the oldest Go it supports, linted, and scanned with `govulncheck`.
