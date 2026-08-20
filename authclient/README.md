# NoGraph_AuthClient

[![CI](https://github.com/JAAAACCCCCCKKKK/NoGraph_AuthClient/actions/workflows/ci.yml/badge.svg)](https://github.com/JAAAACCCCCCKKKK/NoGraph_AuthClient/actions/workflows/ci.yml)

Shared `authclient` authentication middleware for NoGraph business services
(forum, chat, and anything added later). It standardizes:

- Bearer token extraction from the `Authorization` header
- Remote calls to the auth service's `verify` endpoint
- Classification of invalid/revoked tokens vs. auth service failures
- Injection of the verified user identity into the request context
- Timeout and retry policy, so every service fails the same way

Auth tokens are opaque (not JWTs) and cannot be verified locally. This package
never caches or persists token state: auth stays the single source of truth.

## Quick Start

```go
mw, err := authclient.VerifyMiddleware(authclient.Config{
    VerifyURL:    "http://auth-service.internal/verify",
    Timeout:      300 * time.Millisecond,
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
    VerifyURL: "http://auth-service.internal/verify",
}))
```

Read the identity in downstream handlers:

```go
user, ok := authclient.UserFromContext(r.Context())
```

## Configuration

| Field | Default | Meaning |
| --- | --- | --- |
| `VerifyURL` | — (required) | Auth service verify endpoint |
| `Timeout` | `300ms` | Budget for **one** verify attempt |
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

With the defaults plus `RetryCount: 1`, that is roughly `300ms*2 + 50ms = 650ms`
added to a request in the worst case.

## Response contract

The middleware `POST`s `{"token": "..."}` to `VerifyURL` (also passing the
token as a `Bearer` header) and expects:

```json
{ "valid": true, "revoked": false, "user": { "id": "u-1", "email": "...", "name": "..." } }
```

Outcomes are mapped as follows:

| Auth response | Result | Retried |
| --- | --- | --- |
| `200` with `valid: true`, non-empty `user.id` | identity injected, request proceeds | — |
| `200` with `valid: false` or `revoked: true` | `401 unauthorized` | no |
| `401` / `403` | `401 unauthorized` | no |
| Any other status, unparsable body, missing `user.id` | `503 authentication service unavailable` | yes |
| Timeout or transport failure | `503 authentication service unavailable` | yes |

A malformed or missing `Authorization` header is rejected with `401` locally,
without spending an auth round trip. An auth outage never degrades into `401`:
an unhealthy dependency must not look like an unauthenticated user.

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

The vulnerability scan blocks a merge only on findings that are *reachable from
this code* and have a published fix, since those are the ones an author can
clear by bumping the toolchain or a dependency. A reachable vulnerability with
no patch available yet is reported as a warning instead of wedging unrelated
pull requests; a weekly scheduled run re-scans and promotes it to a failure as
soon as a fix ships. The rule lives in `.github/scripts/govulncheck_gate.py`.
