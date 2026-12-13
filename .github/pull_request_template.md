<!--
Thanks for the patch. Delete any section that genuinely does not apply -
an honest short PR beats a padded one.

Security fix? Do not open a PR first: a patch is a public disclosure of the
flaw it fixes. Start at https://github.com/JAAAACCCCCCKKKK/NoGraph/security/advisories/new
-->

## What this changes

<!-- One or two sentences. The commit body carries the detail. -->

## Why

<!-- The problem being solved. Link the issue if there is one: Fixes #123 -->

## Parts touched

- [ ] auth
- [ ] forum
- [ ] chat
- [ ] authclient
- [ ] The `nograph` client (`cli/`)
- [ ] gRPC or event contracts (`proto/`)
- [ ] Deployment (`deploy/`, compose, Dockerfiles) or CI

## How it was verified

<!--
Say what you actually ran, not what CI will run for you. If you exercised it
by hand, the requests and responses are the most convincing thing you can put
here. Run it against a stack of your own, never against nograph.cc.
-->

Each Go module touched, from its directory:

- [ ] `go test ./...`
- [ ] `go test ./... -race` (required if concurrency was touched)
- [ ] `go vet ./...` and `gofmt -l .` clean
- [ ] Tests needing real dependencies ran — `TEST_DATABASE_URL`, `TEST_AMQP_URL`, and `TEST_REDIS_URL` for auth; CI fails on a skip
- [ ] Coverage still at or above 80%
- [ ] authclient: `golangci-lint run` clean

The client:

- [ ] `uv run pytest`
- [ ] `uv run ruff check .` and `uv run ruff format --check .` clean

- [ ] Exercised by hand against a running instance of my own

## Contract

- [ ] **No change to any documented interface**, or:
- [ ] auth: `services/auth/docs/API.md` updated — new routes fail `routes_doc_test.go` without it
- [ ] forum, chat: the README updated — no test catches a route missing there
- [ ] Any rule a client must follow is written down next to the feature
- [ ] `.proto` changed: regenerated with `proto/generate.ps1`, every affected `internal/pb` committed with it, and fields only added — none renumbered or removed
- [ ] Documented status codes, frames and response shapes still match the code
- [ ] Breaking change: marked `!` in the commit subject with a `BREAKING CHANGE:` footer

## Schema

- [ ] **No schema change**, or:
- [ ] New numbered migration in the service's `migrations/`, up **and** down
- [ ] `.down.sql` was actually run and reverses cleanly
- [ ] auth: model struct tags describe the new shape (they document it; migrations own it)

## Client

- [ ] **No change to `cli/`**, or:
- [ ] It relies only on what the services' references document
- [ ] Text from the server still has control and bidirectional characters stripped before it is printed
- [ ] Version raised in `cli/pyproject.toml`, if this should reach users

## Security checklist

<!-- Only relevant if you touched a request path, a socket or the client.
Most lines have a test behind them; this is a prompt, not paperwork. -->

Across the platform:

- [ ] Still fails closed: with auth unreachable, forum and chat answer 503
- [ ] No token travels between services or appears in a URL
- [ ] Anything the caller may not see answers 404, not 403
- [ ] A socket still closes when its token is suspended, revoked or deleted
- [ ] No credential reaches a log, a URL, or a response body it should not

In auth:

- [ ] No path lets a token gain a permission beyond its account's ceiling
- [ ] No new way to mint a token outside the OAuth callback
- [ ] Authentication failures stay opaque and identical (401)
- [ ] Ownership is scoped in the `WHERE` clause
- [ ] Any path that removes or moderates a token notifies the auth cache
- [ ] Nothing identifying was added to `users`

## Anything reviewers should look at closely

<!-- A trade-off you were unsure about, an alternative you rejected, a
place you would like a second opinion. -->
