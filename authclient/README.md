# authclient

[![CI](https://github.com/JAAAACCCCCCKKKK/NoGraph/actions/workflows/ci.yml/badge.svg)](https://github.com/JAAAACCCCCCKKKK/NoGraph/actions/workflows/ci.yml)

Shared `authclient` authentication middleware for NoGraph business services
(forum, chat, and anything added later). It standardizes:

- Bearer token extraction from the `Authorization` header
- SHA-256 hashing of the token, so only the digest is sent to auth
- Remote calls to `POST /auth/verify`
- Classification of unknown vs. suspended tokens vs. auth service failures
- Injection of the verified token identity into the request context
- Timeout and retry policy, so every service fails the same way

Auth tokens are opaque (not JWTs) and cannot be verified locally. **The
plaintext token stops at this boundary:** it is hashed with SHA-256 and only the
digest crosses the wire, so a compromise of auth, or of the link to it, cannot
yield a usable credential.

This package never caches or persists token state. Auth stays the single source
of truth, and its own cache is invalidated by moderation immediately, so a
revocation takes effect on the very next call. A local TTL here would keep a
banned token working against your service after it had stopped working
everywhere else.

## Quick Start

The module lives in the `authclient/` directory of the NoGraph repository and
has no dependencies of its own:

```sh
go get github.com/JAAAACCCCCCKKKK/NoGraph/authclient
```

```go
import "github.com/JAAAACCCCCCKKKK/NoGraph/authclient"

mw, err := authclient.VerifyMiddleware(authclient.Config{
    VerifyURL:    "http://auth-service.internal/auth/verify",
    Timeout:      500 * time.Millisecond,
    RetryCount:   1,
    RetryBackoff: 50 * time.Millisecond,
})
if err != nil {
    panic(err)
}

router.Use(mw)
```

Or, for package-level wiring where a bad config should fail fast:

```go
router.Use(authclient.MustVerifyMiddleware(authclient.Config{
    VerifyURL: "http://auth-service.internal/auth/verify",
}))
```

Read the identity in downstream handlers:

```go
identity, ok := authclient.TokenFromContext(r.Context())
if identity.HasPermission("tokens.revoke") {
    // ...
}
```

`identity.ID` is the **token's** ID, not the user's, and it is what you key your
records on. Authorization hangs off the token rather than the account, so one
person's two tokens are two different actors with different powers; storing a
user ID instead would silently widen both to the union of their permissions.

Auth stores no personal data — no name, no email, not even from the OAuth
provider — so a service that needs a display name must obtain it from the user,
not from here.

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `VerifyURL` | — (required) | Auth service verify endpoint |
| `Timeout` | `500ms` | Budget for **one** verify attempt |
| `RetryCount` | `0` | Retries after the first attempt (clamped to 16) |
| `RetryBackoff` | `50ms` | Delay before the first retry, doubled each time |
| `HTTPClient` | `http.DefaultClient` | Override to tune transport/pooling |

`Timeout` is **per attempt**, not a budget shared across the whole retry
sequence. A shared deadline makes retries useless in exactly the case they
exist for: the first attempt burns the entire budget and every retry starts
already expired. Size the worst case accordingly:

```
Timeout*(RetryCount+1) + sum(RetryBackoff * 2^n)
```

With the defaults plus `RetryCount: 1`, that is roughly `500ms*2 + 50ms = 1.05s`
added to a request in the worst case.

The 500ms default is sized off measured auth latency: a warm cache hit answers
in single-digit milliseconds, but a cold lookup that reaches the database has
been observed at ~142ms. A 300ms default left too little headroom for that to be
safe with the default `RetryCount: 0`.

## Wire contract

The middleware `POST`s the SHA-256 digest of the presented token to `VerifyURL`:

```json
{ "hash": "970876b4...7417" }
```

**The plaintext token is never forwarded** — not in the body, and not as an
`Authorization` header. Verify needs no credential of its own: a caller must
already hold a hash to ask about one.

Auth answers `200` or `403` with:

```json
{ "id": "b7b29b57-d2b0-46e2-a99e-fbd58d4c5a1a", "usable": true, "permissions": [] }
```

Outcomes are mapped as follows:

| Auth response | Meaning | Result | Retried |
| --- | --- | --- | --- |
| `200`, `usable: true`, non-empty `id` | Live token | identity injected, request proceeds | — |
| `403` (or `200` with `usable: false`) | Real token, suspended or revoked | `403 this token is suspended or revoked` | no |
| `401` | No token has this hash | `401 unauthorized` | no |
| `400` | Malformed request — **our** bug, not the caller's | `500 internal server error` | no |
| `429` | Auth rate-limited this service | `503 authentication service unavailable` | no |
| Any other status, unparsable body, missing `id` | — | `503 authentication service unavailable` | yes |
| Timeout or transport failure | — | `503 authentication service unavailable` | yes |

The three refusals are kept distinct on purpose. Collapsing `403` into `401`
tells a moderated user they are unknown, which they cannot act on; "your access
is on hold" they can. Collapsing `400` into `503` hides a bug in this package
behind what looks like an auth outage.

A `429` is **not** retried: retrying a throttle is a feedback loop that spends
the very budget it is waiting on. It surfaces as `ErrAuthThrottled`, which wraps
`ErrAuthService`, so it still maps to `503`. Verify is rate-limited per IP and a
downstream service calling it once per inbound request is a single IP — seeing
this in volume means auth's budget for this service's egress address is too
small for the verify-per-request pattern, which is a change to make in auth.

`ErrInvalidToken`, `ErrTokenSuspended`, `ErrVerifyRequest`, `ErrAuthThrottled`
and `ErrAuthService` are exported for callers using `Client.Verify` directly. On `ErrTokenSuspended`
the returned `TokenIdentity` still names the actor, so a refusing service can
record who it turned away.

A malformed or missing `Authorization` header is rejected with `401` locally,
without spending an auth round trip; the response carries `WWW-Authenticate:
Bearer`. An auth outage never degrades into `401`: an unhealthy dependency must
not look like an unauthenticated user.

If the client disconnects mid-verify, the middleware stops retrying and writes
nothing.

## Development

```sh
go test ./... -race -shuffle=on -covermode=atomic -coverprofile=coverage.out
gofmt -l .
go vet ./...
golangci-lint run
```

CI runs the same checks on Go 1.22 and current stable, plus an 80% coverage
floor and a `govulncheck` scan.

The coverage floor is the one every NoGraph module holds. The policy is
`.testcoverage.yml`, enforced by
[go-test-coverage](https://github.com/vladopajic/go-test-coverage); to check it
before pushing:

```sh
go run github.com/vladopajic/go-test-coverage/v2@v2.20.0 --config=.testcoverage.yml
```

The vulnerability scan blocks a merge only on findings that are *reachable from
this code* and have a published fix, since those are the ones an author can
clear by bumping the toolchain or a dependency. A reachable vulnerability with
no patch available yet is reported as a warning instead of wedging unrelated
pull requests; a weekly scheduled run re-scans and promotes it to a failure as
soon as a fix ships. The rule lives in `.github/scripts/govulncheck_gate.py`
at the repository root.
