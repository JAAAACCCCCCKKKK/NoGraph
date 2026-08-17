# NoGraph

Open-source anonymous social media service.

A Go HTTP service (chi + GORM + Postgres). Accounts hold no personal data: a
user row is a UUID, a token quota, and a set of recovery code hashes. Who an
account belongs to is knowable only through its linked provider identity.

## API

**[docs/API.md](docs/API.md)** is the single source of truth for the HTTP surface — every
endpoint, request body, response shape, and status code. It is kept honest by
`internal/api/routes_doc_test.go`, which walks the live router and fails if a
mounted route is missing from it.

A running server serves that same file at **`/docs`** — embedded in the binary,
so it always matches the version you are actually talking to. Browsers get a
rendered page; `curl` gets the markdown source.

In short: authentication is a bearer token and nothing else. There is no login,
no logout, and no session — GitHub is contacted for exactly one purpose, issuing
a token.

```sh
# Request a token: open this in a browser, copy the token from the response.
open http://127.0.0.1:8080/auth/github/issue?name=laptop

# Then use it.
curl -H "Authorization: Bearer ngp_..." http://127.0.0.1:8080/auth/me
```

## Running it

```sh
go run ./cmd/server
```

Configuration comes from the environment, with a `.env` file read on startup if
present. Startup fails with a named error if a required variable is empty.

| Variable | Required | Default | Notes |
| --- | --- | --- | --- |
| `APP_ENV` | yes | — | |
| `DATABASE_URL` | yes | — | Postgres 13+. |
| `GITHUB_CLIENT_ID` | yes | — | |
| `GITHUB_CLIENT_SECRET` | yes | — | |
| `PORT` | no | `8080` | |
| `PUBLIC_BASE_URL` | no | `http://127.0.0.1:8080` | The GitHub callback URL is derived from this and must match the OAuth app registration exactly. Use `127.0.0.1`, not `localhost` — cookies are host-scoped. |
| `FIRST_SUPERUSER_GITHUB_EMAIL` | no | — | Bootstraps the first privileged account. Also adds the `user:email` OAuth scope while set. |
| `SPA_REDIRECT_URL` | no | — | Empty means the OAuth callback returns JSON. Set it to redirect to a single-page app with a handoff code instead. |
| `CORS_ALLOWED_ORIGINS` | no | — | Comma-separated exact origins. Empty disables CORS. |
| `REDIS_URL` | yes | — | Redis 5.0+. Below that, the rate limiter's Lua script (which calls `TIME` before writing) fails with "Write commands not allowed after non deterministic commands". Backs both rate limiting and the auth cache; neither has an in-process fallback, so startup fails without it. See `internal/api/ratelimit` and `internal/api/authcache`. |

## Database

Migrations are versioned SQL in `migrations/` (golang-migrate naming). GORM
never auto-migrates — every schema change needs a migration file, and every
migration needs a working `.down.sql`.

```sh
migrate -path migrations -database "$DATABASE_URL?sslmode=disable" up
```

### Granting a moderator

Privilege enters the system only through the database; there is deliberately no
endpoint that widens an account's permissions.

```sql
INSERT INTO user_permissions (user_id, permission_id)
SELECT u.id, p.id
FROM users u
JOIN oauth_identities oi ON oi.user_id = u.id
CROSS JOIN permissions p
WHERE oi.provider = 'github' AND oi.provider_user_id = '<github numeric id>'
  AND p.name = 'tokens.revoke';
```

That raises the account's ceiling only. The account must then request the
permission when it asks for a token:

```
GET /auth/github/issue?permissions=tokens.revoke
```

Existing tokens are unaffected — a token's powers are fixed when it is minted
and never widen under it.

## Tests

```sh
go test ./...
```

Database-backed tests need `TEST_DATABASE_URL` pointing at a database with
`test` in its name — the harness drops and recreates its schema, and refuses to
run against a database not marked disposable. Tests needing it skip when it is
unset, so `go test ./...` still passes without a database.

## Contributing

`AGENTS.md` documents the architecture and the invariants worth preserving —
particularly around auth, where several behaviours that look incidental are
load-bearing.
