# Contributing to NoGraph-Auth

Thanks for taking the time. This is an authentication service, so the bar for
changes in the request path is higher than for most code — most of what follows
exists to make that bar explicit rather than something you discover in review.

- [Getting set up](#getting-set-up)
- [Running the tests](#running-the-tests)
- [Making a change](#making-a-change)
- [Rules that are not negotiable](#rules-that-are-not-negotiable)
- [Opening a pull request](#opening-a-pull-request)
- [Reporting bugs](#reporting-bugs)

## Getting set up

You need Go (the version in `go.mod`), Postgres 13+ and Redis 5+. The fastest
route to both dependencies is the compose stack:

```sh
cp .env.example .env          # fill in POSTGRES_PASSWORD and the GitHub OAuth pair
docker compose up postgres redis -d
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

## Running the tests

```sh
go test ./...          # everything that needs no database
go test ./... -race    # required if you touched a concurrent path
go vet ./...
gofmt -l .             # must print nothing
```

The suite has two tiers. Most tests need no database and cover routing,
serialization, CORS, token parsing, and every rejection that happens before a
query. The rest live in `*_db_test.go` and need a real Postgres:

```sh
TEST_DATABASE_URL=postgres://user:pass@127.0.0.1:5432/nograph_auth_test?sslmode=disable go test ./...
```

It is also read from `.env`, which is usually the more convenient place to put
it.

Three things about that tier are worth knowing before you fight it:

- **The database name must contain `test`.** The harness drops and recreates
  the `public` schema between runs and refuses to touch a database not marked
  disposable. Do not weaken that check.
- **It applies the real `migrations/*.up.sql`,** not `AutoMigrate`, so tests
  exercise the DDL production actually gets — including the partial and
  composite indices that struct tags cannot express.
- **Without `TEST_DATABASE_URL` those tests skip,** so `go test ./...` passes on
  a machine with no Postgres. CI treats a skip as a failure, because a skipped
  database test looks exactly like a passing one.
- **Packages take turns on the database.** Each package's tests are their own
  process and each rebuilds the schema, so `internal/testdb` holds a Postgres
  advisory lock for the life of the process. Plain `go test ./...` is safe; you
  do not need `-p 1`.

A third tier starts the whole service — real entrypoint, both listeners — and
lives in `cmd/server/run_test.go`. It needs a real Redis as well, because
startup checks the server's version and the in-memory stand-in the other
packages use does not report one:

```sh
TEST_REDIS_URL=redis://127.0.0.1:6379/15 TEST_DATABASE_URL=… go test ./cmd/server
```

It skips without `TEST_REDIS_URL`, and CI fails on that skip too.

The token-event tests - publishing in `internal/events`, and the one in
`cmd/server` that follows a revocation from the HTTP API to a subscriber -
need a real RabbitMQ, for the same reason: publisher confirms and
reconnection are the broker's behaviour, and a stand-in would only test the
stand-in.

```sh
docker run -d -p 5672:5672 rabbitmq:4
TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/ TEST_REDIS_URL=… TEST_DATABASE_URL=… go test ./...
```

They skip without `TEST_AMQP_URL`, and CI fails on that skip as well. The
outbox itself - that an event commits and rolls back with the change it
describes - needs only the database.

### Coverage

CI fails below **80% statement coverage**, the same floor every NoGraph module
holds. The policy is `.testcoverage.yml`, enforced by
[go-test-coverage](https://github.com/vladopajic/go-test-coverage); it excludes
generated gRPC stubs (`internal/pb`) and the test-only `internal/testdb`, and
nothing else. To check before pushing:

```sh
go test ./... -covermode=atomic -coverpkg=./... -coverprofile=coverage.out
go run github.com/vladopajic/go-test-coverage/v2@v2.20.0 --config=.testcoverage.yml
```

The output lists every file with its uncovered lines. `-coverpkg=./...` matters:
most of `authz` and `httpx` is exercised from the `auth` package's tests, and
per-package coverage would not count it. If a change drops the total, add the
test — do not add an exclusion. Widening the exclude list needs the same
justification the two existing entries carry.

CI runs the full suite with `-race` against Postgres 17 and Redis 7, enforces
the coverage floor, builds the container image, and fails on unformatted code.

## Making a change

**Adding an endpoint** means three things, in this order:

1. Put it in a feature package under `internal/api/<feature>/`, exposing
   `Handler`, `New(...)` and `Routes(r chi.Router)`. Mount it with one line in
   `NewRouter`. Handlers do not hang directly off the root router.
2. **Document it in `docs/API.md`.** This is not a courtesy —
   `internal/api/routes_doc_test.go` walks the live router and fails the build
   if a mounted route is missing from that file. Nothing else in the repo
   restates endpoint shapes, so API.md is the contract.
3. Test it. Each feature package tests its own routes against a local chi
   router; `internal/api/router_test.go` is the one place that asserts the
   packages compose.

**Changing the schema** means a new numbered pair in `migrations/`, up *and*
down. GORM never auto-migrates here — struct tags describe the schema, the
migrations own it. A migration without a working `.down.sql` will be sent back.

**Writing docs.** API.md explains *why* a behaviour is the way it is next to
the behaviour itself, because most of the surprising choices here are
deliberate. If you change one of those behaviours, change the reasoning with
it; if you find reasoning that no longer matches the code, that is a bug report
worth filing on its own.

## Rules that are not negotiable

These look like details and are load-bearing. Each has a test, so you will find
out — but it is cheaper to know first.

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
  comparing afterwards, and answer a mismatch with 404 rather than 403 — a 403
  confirms the ID exists.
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
- Run `gofmt -l .`, `go vet ./...` and the tests before pushing.
- Follow the existing commit style: [Conventional
  Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `refactor:`,
  `docs:`, `test:`, `chore:`), with a `!` and a `BREAKING CHANGE:` footer for
  anything that changes the wire contract.
- Fill in the PR template. The parts asking how you verified the change are the
  parts reviewers read first.
- Comments here explain *why*, not what. A comment that restates the code will
  be asked about; one that captures a trade-off will not.

## Reporting bugs

Use the [issue templates](https://github.com/JAAAACCCCCCKKKK/nograph-auth/issues/new/choose).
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
