<!--
Thanks for the patch. Delete any section that genuinely does not apply -
an honest short PR beats a padded one.

Security fix? Do not open a PR first: a patch is a public disclosure of the
flaw it fixes. Start at https://github.com/JAAAACCCCCCKKKK/nograph-auth/security/advisories/new
-->

## What this changes

<!-- One or two sentences. The commit body carries the detail. -->

## Why

<!-- The problem being solved. Link the issue if there is one: Fixes #123 -->

## How it was verified

<!--
Say what you actually ran, not what CI will run for you. If you exercised
the endpoint by hand, the curl and its response are the most convincing
thing you can put here.
-->

- [ ] `go test ./...`
- [ ] `go test ./... -race` (required if concurrency was touched)
- [ ] `go vet ./...` and `gofmt -l .` clean
- [ ] Database-backed tests ran (`TEST_DATABASE_URL` set) — CI fails on a skip
- [ ] Exercised by hand against a running instance

## Contract

- [ ] **No change to the HTTP surface**, or:
- [ ] `docs/API.md` updated — new routes fail `routes_doc_test.go` without it
- [ ] Documented status codes and response shapes still match the handlers
- [ ] Breaking change: marked `!` in the commit subject with a `BREAKING CHANGE:` footer

## Schema

- [ ] **No schema change**, or:
- [ ] New numbered migration in `migrations/`, up **and** down
- [ ] `.down.sql` was actually run and reverses cleanly
- [ ] Model struct tags describe the new shape (they document it; migrations own it)

## Security checklist

<!-- Only relevant if you touched the request path. Each line has a test
behind it; this is a prompt, not paperwork. -->

- [ ] No path lets a token gain a permission beyond its account's ceiling
- [ ] No new way to mint a token outside the OAuth callback
- [ ] Authentication failures stay opaque and identical (401)
- [ ] Ownership is scoped in the `WHERE` clause; a mismatch answers 404, not 403
- [ ] Any path that removes or moderates a token notifies the auth cache
- [ ] No credential reaches a log, a URL, or a response body it should not
- [ ] Nothing identifying was added to `users`

## Anything reviewers should look at closely

<!-- A trade-off you were unsure about, an alternative you rejected, a
place you would like a second opinion. -->
