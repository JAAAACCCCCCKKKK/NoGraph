# Contributing to NoGraph

Thanks for taking the time. NoGraph is an authentication service and two
services that trust it, so the bar for changes in a request path is higher than
for most code — most of what follows exists to make that bar explicit rather
than something you discover in review.

- [The repository](#the-repository)
- [Getting set up](#getting-set-up)
- [Running the tests](#running-the-tests)
- [Making a change](#making-a-change)
- [Rules that are not negotiable](#rules-that-are-not-negotiable)
- [Opening a pull request](#opening-a-pull-request)
- [Reporting bugs](#reporting-bugs)

## The repository

One repository, four Go modules and a Python client. The modules do not import
one another: each has its own `go.mod`, and is built, tested and containerised
from its own directory. **Commands below run from the directory of the module
you are working on** unless they say otherwise.

| Directory | What it is | Its reference |
| --- | --- | --- |
| `services/auth` | Issues tokens and answers who holds one | [API.md](../services/auth/docs/API.md), also served at `/docs` |
| `services/forum` | Boards, threads, posts and display names | [README](../services/forum/README.md) |
| `services/chat` | Rooms, messages and the notification inbox | [README](../services/chat/README.md) |
| `authclient` | HTTP middleware for services that verify tokens without gRPC | [README](../authclient/README.md) |
| `cli` | `nograph`, the default client | [README](../cli/README.md) |
| `proto` | Every gRPC and event contract | The `.proto` files |
| `deploy` | What compose mounts, and the K3s manifests | [K3s README](../deploy/k3s/README.md) |

Each module's README stays beside it. Documents about the repository as a
whole — this one and [SECURITY.md](SECURITY.md) — live in `docs/` at the root.

The root `go.work` lets an editor see all four Go modules at once. It also
picks one version of each dependency across them, which is not what a
Dockerfile building a single service gets, so CI sets `GOWORK=off`. Do the
same when a result has to match what ships.

## Getting set up

The whole platform runs from the repository root with Docker Compose:

```sh
cp .env.example .env          # the secrets, and your GitHub OAuth pair
docker compose up --build
```

To work on a Go module from source you need Go (the version in its `go.mod`),
Postgres 13+ and Redis 5+, and RabbitMQ 4 for the token-event code. A service
runs from its own directory against its own `.env`; forum and chat also need a
reachable auth:

```sh
cd services/forum
cp .env.example .env
migrate -path migrations -database "$DATABASE_URL" up
go run ./cmd/server
```

For the OAuth flow to work end to end you need your own
[GitHub OAuth app](https://github.com/settings/developers) with the callback
URL set to `http://127.0.0.1:8080/auth/github/callback`. Use `127.0.0.1`, never
`localhost` — cookies are host-scoped, and mixing the two produces a confusing
"session expired" that is not a bug.

Google is optional and off by default. If your change touches provider logic,
you likely want a [Google OAuth client](https://console.cloud.google.com/apis/credentials)
too, with its authorized redirect URI set to
`http://127.0.0.1:8080/auth/google/callback`, and `GOOGLE_CLIENT_ID`/
`GOOGLE_CLIENT_SECRET` filled in alongside the GitHub pair.

Test against a stack of your own, never against nograph.cc — see
[SECURITY.md](SECURITY.md#testing).

The client needs Python 3.11+ and [uv](https://docs.astral.sh/uv/). It talks to
the public deployment unless told otherwise, so point it at your stack:

```sh
cd cli
uv sync
NOGRAPH_AUTH_URL=http://127.0.0.1:8080 NOGRAPH_FORUM_URL=http://127.0.0.1:8081 \
NOGRAPH_CHAT_URL=http://127.0.0.1:8082 uv run nograph status
```

## Running the tests

### The Go modules

```sh
go test ./...          # everything that needs no outside service
go test ./... -race    # required if you touched a concurrent path
go vet ./...
gofmt -l .             # must print nothing
```

In the three services, most tests need nothing and cover routing,
serialization, CORS, token parsing and every rejection that happens before a
query. The rest need a real dependency, and skip without the variable that
names it:

| Variable | What it enables |
| --- | --- |
| `TEST_DATABASE_URL` | The database-backed tests, in all three services |
| `TEST_REDIS_URL` | Auth's boot test, which starts the real entrypoint: startup checks the Redis server's version, which the in-memory stand-in the other tests use does not report |
| `TEST_AMQP_URL` | The token-event tests, in all three services |

```sh
docker run -d -p 5672:5672 rabbitmq:4
TEST_DATABASE_URL=postgres://user:pass@127.0.0.1:5432/nograph_forum_test?sslmode=disable \
TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/ \
go test -race ./...
```

`TEST_DATABASE_URL` is also read from the module's `.env`, which is usually the
more convenient place to put it.

Things worth knowing before you fight them:

- **The database name must contain `test`.** The harness drops and recreates
  the `public` schema between runs and refuses to touch a database not marked
  disposable. Do not weaken that check.
- **The real `migrations/*.up.sql` are applied,** not a schema derived from
  the models, so tests exercise the DDL production actually gets — indices and
  constraints included.
- **A skip fails CI.** Without the variables those tests skip, so
  `go test ./...` passes on a machine with nothing installed. CI fails on any
  skipped test, because a skipped database test looks exactly like a passing
  one.
- **Packages take turns on the database.** Each package's tests are their own
  process and each rebuilds the schema, so `internal/testdb` holds a Postgres
  advisory lock for the life of the process. Plain `go test ./...` is safe; you
  do not need `-p 1`.
- **Run one module's suite at a time against a shared broker.** All three
  services bind their test queues to auth's `nograph.auth` exchange, so two
  suites running at once on one RabbitMQ receive each other's token events and
  fail in confusing ways. CI gives each module a broker of its own. Packages
  within one module do run at once, so a new broker test should publish to an
  exchange of its own, or use routing keys no other test uses.

Where each tier lives:

- **auth**: the database-backed tests are the `*_db_test.go` files. The boot
  test in `cmd/server/run_test.go` needs `TEST_REDIS_URL` as well. The
  token-event tests are the publishing ones in `internal/events` and the one in
  `cmd/server` that follows a revocation from the HTTP API to a subscriber; the
  outbox itself — that an event commits and rolls back with the change it
  describes — needs only the database.
- **forum** and **chat**: their READMEs list the layers under "Development".

### authclient

```sh
go test ./... -race -shuffle=on
golangci-lint run
```

CI runs it on the oldest Go its `go.mod` allows and on current stable, and
scans it with `govulncheck`; its README explains when a finding blocks a merge.

### The client

```sh
cd cli
uv sync                      # the dev tools, into .venv
uv run pytest
uv run ruff check . && uv run ruff format --check .
```

The tests need no running services: HTTP goes to an in-process fake, and the
live commands talk to a WebSocket server the tests start.

### Coverage

CI fails any Go module below **80% statement coverage**. Each module's policy
is its `.testcoverage.yml`, enforced by
[go-test-coverage](https://github.com/vladopajic/go-test-coverage); it excludes
generated gRPC stubs (`internal/pb`) and test-support packages, and nothing
else. To check before pushing:

```sh
go test ./... -covermode=atomic -coverpkg=./... -coverprofile=coverage.out
go run github.com/vladopajic/go-test-coverage/v2@v2.20.0 --config=.testcoverage.yml
```

The output lists every file with its uncovered lines. `-coverpkg=./...`
matters: code is often exercised from another package's tests — in auth, most
of `authz` and `httpx` from the `auth` package's — and per-package coverage
would not count it. If a change drops the total, add the test — do not add an
exclusion. Widening an exclude list needs the same justification the existing
entries carry.

### Continuous integration

One workflow, [`.github/workflows/ci.yml`](../.github/workflows/ci.yml), checks
every module on each push to `main` and each pull request. The services are
checked for formatting and a tidy `go.mod`, tested with `-race` against
Postgres 17, Redis 7 and RabbitMQ 4, failed on any skip, held to the coverage
floor, and their container images built and smoke-tested. authclient is tested
on two Go versions, linted and scanned. The client is linted, tested on Python
3.11 and 3.13, and its package built. A secret scan runs over every pushed
commit.

Nothing a pull request runs can publish or deploy. Once CI has passed on a
push to `main`, `.github/workflows/images.yml` builds the six server images
for linux/arm64 and pushes them to GHCR, if `services/` changed;
`release-cli.yml` publishes the client only for a `cli-v*` tag; and
`deploy.yml` deploys `main` to nograph.cc only when the maintainer runs it.

## Making a change

**Adding or changing an endpoint, a WebSocket frame or a gRPC method.** What a
service documents is its contract. NoGraph ships interfaces rather than a user
interface, and people write their own clients against those documents, so a
behaviour that is not written down does not exist for them. Update the
reference in the same pull request:

- **auth**: put the route in a feature package under `internal/api/<feature>/`,
  exposing `Handler`, `New(...)` and `Routes(r chi.Router)`, and mount it with
  one line in `NewRouter`; handlers do not hang directly off the root router.
  Then **document it in `docs/API.md`.** This is not a courtesy —
  `internal/api/routes_doc_test.go` walks the live router and fails the build
  if a mounted route is missing from that file. Each feature package tests its
  own routes against a local chi router; `internal/api/router_test.go` is the
  one place that asserts the packages compose.
- **forum** and **chat**: the README is the reference — REST routes, WebSocket
  frames and gRPC methods. No test holds it to the router, so review does.
- **Rules a client must follow belong in the reference too.** If a client has
  to do something to stay correct — follow a version, catch up after a
  reconnect — write the rule next to the feature, as chat's README does under
  "Keeping clients in step". The client in `cli/` relies on nothing the READMEs
  do not promise, which makes it a check: if it needs more, the README is
  missing something.

**Changing a schema** means a new numbered pair in the service's
`migrations/`, up *and* down. Nothing auto-migrates: the migrations own the
schema, and in auth, GORM struct tags only describe it. A migration without a
working `.down.sql` will be sent back. CI checks that every migration ends up
in the service's migrations image.

**Changing a gRPC or event contract.** The contracts live in `proto/` and
nowhere else. Each service commits a generated copy of the ones it serves or
calls under `internal/pb/`, so that it builds from its own directory alone.
Edit the `.proto`, run `proto/generate.ps1` from the repository root (the root
README lists the generators it needs), and commit the regenerated files with
it. Adding a field is safe; renumbering or removing one is not — the services
deploy independently and will briefly disagree.

**Changing the client.** Raise the version in `cli/pyproject.toml` when a
change should reach users. A release is a `cli-v<version>` tag, as
`cli/README.md` describes under "Releasing".

**Writing docs.** The references explain *why* a behaviour is the way it is
next to the behaviour itself, because most of the surprising choices here are
deliberate. If you change one of those behaviours, change the reasoning with
it; if you find reasoning that no longer matches the code, that is a bug report
worth filing on its own.

## Rules that are not negotiable

These look like details and are load-bearing. Most have a test, so you will
find out — but it is cheaper to know first.

Across the platform:

- **Fail closed.** If auth cannot be reached, forum and chat answer 503 —
  never an unauthenticated pass.
- **A user's token never travels between services, and never in a URL.** The
  service that receives one sends auth its SHA-256 digest. WebSocket tokens are
  accepted in the header or the first frame only.
- **What the caller may not see answers 404, not 403** — a 403 confirms the ID
  exists. That covers another account's token in auth as much as a private or
  direct chat room you are not in.
- **A socket does not outlive its token.** A suspended, revoked or deleted
  token loses its open sockets through the token events, and re-verification
  every `WS_REVERIFY_SECONDS` bounds the damage when an event is lost. A new
  kind of long-lived connection takes part in both.
- **Text from other people is shown inert.** The client strips control and
  bidirectional formatting characters from anything a person typed before
  printing it, because a terminal acts on them. Only `--json` output is exact.

In auth:

- **Nothing but a provider's own callback may mint a token.** There is
  deliberately no authenticated "create another token" route. Holding a token
  must never be sufficient to produce another one, whichever provider issued
  it.
- **Never widen a permission outside the database.** `?permissions=` is a
  request that gets intersected with the account's ceiling in SQL. The only
  exception in the entire codebase is the first-superuser bootstrap, and it
  fires only at account creation.
- **Authentication failures are opaque and identical.** Unknown, revoked and
  orphaned tokens all get the same 401. Do not add a message that lets a caller
  tell them apart. `POST /auth/verify` is the one deliberate exception, and the
  reasoning is documented there.
- **Scope ownership in the `WHERE` clause,** never by loading a row and
  comparing afterwards.
- **Credentials are stored only as hashes,** and a token's plaintext appears in
  exactly one response, the one that creates it. If you add a code path that
  writes a credential, it hashes it first.
- **Any path that removes or moderates a token must tell the auth cache.**
  Revoke, delete and unsuspend each need a *different* cache call; skipping one
  leaves a dead credential working for a full TTL.
- **`users` holds nothing identifying.** No name, no email. A test sweeps every
  text column and another fails on any new `users` column, so a migration that
  reintroduces personal data trips a test rather than review.

If a change genuinely needs to break one of these, say so explicitly in the PR
and explain the replacement. The rule is the default, not a wall.

## Opening a pull request

- Branch from `main`. Keep one concern per PR — a rename and a behaviour
  change in the same diff are hard to review and harder to revert.
- Before pushing, run the checks above for every module you touched.
- Follow the existing commit style: [Conventional
  Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `refactor:`,
  `docs:`, `test:`, `chore:`), with a `!` and a `BREAKING CHANGE:` footer for
  anything that changes the wire contract.
- Fill in the PR template. The parts asking how you verified the change are the
  parts reviewers read first.
- Comments here explain *why*, not what. A comment that restates the code will
  be asked about; one that captures a trade-off will not.

## Reporting bugs

Use the [issue templates](https://github.com/JAAAACCCCCCKKKK/NoGraph/issues/new/choose).
The bug form asks for the endpoint, the status you got and the status you
expected, because that trio resolves most reports on its own.

**Never paste a real token, handoff code or recovery code into an issue.**
Anything starting `ngp_`, `ngh_` or `ngr_` is a live credential. The `prefix`
from `GET /auth/tokens` is not secret and is usually enough to identify a
token. If you have already pasted one, delete it via
`DELETE /auth/tokens/{id}` — that revokes it permanently — and then edit the
issue.

**Security vulnerabilities do not go in issues at all.** See
[SECURITY.md](SECURITY.md) for the private route.
