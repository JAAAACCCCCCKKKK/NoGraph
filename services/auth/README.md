# NoGraph-Auth

The authentication microservice for the NoGraph platform.

It answers one question for the rest of the platform — **who is calling, and
what may they do?** — and owns nothing else. A Go HTTP service (chi + GORM +
Postgres + Redis) that issues credentials through GitHub OAuth, manages their
lifecycle, and resolves them for other services over
[`POST /auth/verify`](docs/API.md#post-authverify--resolve-a-token-hash-for-another-service).

**It stores no personal data.** An account is a UUID, a token quota, and a set
of recovery code hashes. There is no name and no email in the database, not
even from the OAuth provider — who an account belongs to is knowable only
through its linked provider identity. There is no profile, no content, and no
social graph here; those belong to services that call this one.

| | |
| --- | --- |
| **Owns** | Token issuance · token lifecycle · permission grants · token resolution for other services |
| **Does not own** | Users' names, content, product data, sessions — there are none |
| **Depends on** | Postgres 13+ · Redis 5+ · a GitHub OAuth app |
| **Speaks** | HTTP/JSON. Bearer tokens in, JSON out |

## API

**[docs/API.md](docs/API.md)** is the single source of truth for the HTTP
surface — every endpoint, request body, response shape, and status code. It is
kept honest by `internal/api/routes_doc_test.go`, which walks the live router
and fails if a mounted route is missing from it.

A running server serves that same file at **`/docs`** — embedded in the binary,
so it always matches the version you are actually talking to. Browsers get a
rendered page; `curl` gets the markdown source.

In short: authentication is a bearer token and nothing else. There is no login,
no logout, and no session — GitHub is contacted for exactly one purpose,
issuing a token.

```sh
# Request a token: open this in a browser, copy the token from the response.
open http://127.0.0.1:8080/auth/github/issue?name=laptop

# Then use it.
curl -H "Authorization: Bearer ngp_..." http://127.0.0.1:8080/auth/me
```

### Integrating another service

A service that receives `ngp_…` credentials from its own users calls
`POST /auth/verify` with the **SHA-256 hash** of the token — never the token
itself — and gets back the token's ID, whether it is usable, and what it may
do.

```sh
curl -X POST http://127.0.0.1:8080/auth/verify \
  -H 'Content-Type: application/json' \
  -d '{"hash":"<hex sha256 of the token>"}'
```

The full recipe, including how to map its 200/401/403 answers and why you must
not cache them yourself, is in
[Integrating a downstream service](docs/API.md#integrating-a-downstream-service).

## Running it

### With Docker Compose

Brings up Postgres, Redis, the migrations and the service together:

```sh
cp .env.example .env    # fill in POSTGRES_PASSWORD, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET
docker compose up --build
curl http://127.0.0.1:8080/readyz
```

Compose supplies `DATABASE_URL` and `REDIS_URL` itself, since inside the
network those hosts are service names rather than localhost; everything else
comes from your `.env`. None of the three values above has a default — Compose
fails naming the missing one rather than provisioning a database with a
guessable password. Migrations run to completion in their own container
before the service starts.

### From source

```sh
go run ./cmd/server
```

Configuration comes from the environment, with a `.env` file read on startup if
present. Startup fails with a named error if a required variable is empty.

| Variable | Required | Default | Notes |
| --- | --- | --- | --- |
| `APP_ENV` | yes | — | |
| `DATABASE_URL` | yes | — | Postgres 13+. |
| `REDIS_URL` | yes | — | Redis 5.0+. Below that, the rate limiter's Lua script (which calls `TIME` before writing) fails with "Write commands not allowed after non deterministic commands". Backs both rate limiting and the auth cache; neither has an in-process fallback, so startup fails without it. See `internal/api/ratelimit` and `internal/api/authcache`. |
| `GITHUB_CLIENT_ID` | yes | — | |
| `GITHUB_CLIENT_SECRET` | yes | — | |
| `PORT` | no | `8080` | |
| `PUBLIC_BASE_URL` | no | `http://127.0.0.1:8080` | The GitHub callback URL is derived from this and must match the OAuth app registration exactly. Use `127.0.0.1`, not `localhost` — cookies are host-scoped. |
| `FIRST_SUPERUSER_GITHUB_EMAIL` | no | — | Bootstraps the first privileged account. Also adds the `user:email` OAuth scope while set. |
| `SPA_REDIRECT_URL` | no | — | Empty means the OAuth callback returns JSON. Set it to redirect to a single-page app with a handoff code instead. |
| `CORS_ALLOWED_ORIGINS` | no | — | Comma-separated exact origins. Empty disables CORS. |
| `RATE_LIMIT_RPS` | no | `5` | Sustained per-key budget. The key is the authenticated user where one is known, the client IP otherwise. |
| `RATE_LIMIT_BURST` | no | `20` | Instantaneous allowance before throttling. |
| `AUTH_CACHE_TTL_SECONDS` | no | `60` | How long a cached token lookup is trusted. Revocation does not wait on it. |

Optional variables fall back to their default when unset **or unparsable**, so
a typo in a numeric value is silently the default rather than a startup error.
Required variables are only checked for emptiness.

## Deploying it

The `Dockerfile` builds a static binary into a distroless image (~37 MB, runs
as `nonroot`, no shell). Stamp the build so a replica can report which version
it is running:

```sh
docker build --build-arg VERSION="$(git rev-parse --short HEAD)" -t nograph-auth .
```

**Probes.** Point liveness and readiness at different endpoints — they answer
different questions, and pointing both at the same one is the classic way to
turn an outage into a crash loop:

| Probe | Path | Behaviour |
| --- | --- | --- |
| Liveness | `GET /healthz` | Touches no dependency. 200 whenever the process is serving, including during a database outage — restarting a replica for that would not fix it. |
| Readiness | `GET /readyz` | Checks Postgres and Redis, reporting each separately. 503 means take this replica out of the load balancer, not restart it. |

Both are deliberately exempt from the rate limiter: a throttled probe is
indistinguishable from a dead replica. `/readyz` caches its verdict for a
second so the exemption cannot be turned into an unmetered flood of database
pings.

**Scaling.** The service is stateless — every replica is interchangeable and
holds nothing in memory that another needs. Rate-limit buckets and the auth
cache both live in Redis, so budgets and revocations are shared: adding
replicas does not multiply what one caller may spend, and a revocation takes
effect everywhere at once. Point all replicas at the same Redis and Postgres.

**Shutdown** is graceful on `SIGINT`/`SIGTERM`, draining in-flight requests
with a 10-second timeout, so a rolling deploy drops no connections.

**TLS terminates in front of this service.** It speaks plain HTTP; run it
behind a proxy or ingress that terminates TLS and sets `X-Forwarded-For`, which
`middleware.RealIP` reads to key rate limiting on the true client address.

## Database

Migrations are versioned SQL in `migrations/` (golang-migrate naming). GORM
never auto-migrates — every schema change needs a migration file, and every
migration needs a working `.down.sql`.

```sh
migrate -path migrations -database "$DATABASE_URL?sslmode=disable" up
```

Docker Compose runs this for you in a `migrate` container that must exit
successfully before the service starts.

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
go test ./...                 # unit tier; no database needed
go test ./... -race           # when touching concurrent paths
go vet ./...
```

Database-backed tests (`*_db_test.go`) need `TEST_DATABASE_URL` pointing at a
database with `test` in its name — the harness drops and recreates its schema,
and refuses to run against a database not marked disposable. It applies the
real `migrations/*.up.sql` rather than `AutoMigrate`, so tests exercise the DDL
production gets. Tests needing it skip when it is unset, so `go test ./...`
still passes without a database.

CI runs a real Postgres 17 so those tests execute rather than skip, and **fails
the build if any test was skipped** — a skipped database test looks identical
to a passing one and would quietly hide the coverage the suite exists to
provide.

## Design invariants

These look incidental and are not. Each has a test; changing one changes the
security model.

- **Issuance has exactly one entrance.** `GET /auth/github/issue` → callback is
  the only path that mints a token. There is no authenticated "create another
  token" route, so holding a token is never sufficient to mint one and every
  credential traces back to a consent screen.
- **A token's permissions are fixed at mint time.** `?permissions=` is a
  *request*, intersected in SQL with the account's ceiling in `user_permissions`.
  Over-requesting is silently dropped, never refused, and the granted set is
  reported back.
- **Authorization is per token, not per user.** Two tokens of one account are
  two actors with different powers, which is why `/auth/verify` returns a token
  ID rather than a user ID.
- **Revoked tokens keep consuming quota.** That is what makes revocation a
  durable ban rather than a speed bump: a user can hard-delete a live token to
  free a slot, but not a revoked one. Suspension is the reversible sibling — a
  suspended token still authenticates and can still be deleted by its owner.
- **Every authentication rejection is identical.** Unknown, revoked, and
  orphaned tokens all return the same opaque 401; distinguishing them would be
  an oracle. `/auth/verify` is the one deliberate exception, because there the
  caller is asking about someone else's credential.
- **Ownership is enforced in the `WHERE` clause**, never by loading a row and
  comparing afterwards, and a mismatch is a 404 rather than a 403 — a 403 would
  confirm the ID exists.
- **Credentials are stored only as SHA-256 hashes**, and a token's plaintext is
  transmitted exactly once, in the response that creates it. Not bcrypt: a
  256-bit random token has nothing to brute-force, and authentication needs a
  deterministic value to look up by unique index.
- **`users` holds nothing identifying, and must stay that way.** A test sweeps
  every text column for the bootstrap email, and another fails on any new
  `users` column.
- **Moderation reaches the auth cache immediately** — revoke, suspend and
  delete each write a different kind of cache entry, and only dropping the key
  lifts a suspension. A moderation action that skipped the cache would leave a
  banned credential working for a full TTL.

`docs/API.md` carries the rest, endpoint by endpoint, with the reasoning
attached to the behaviour it explains.

## License

[MIT](LICENSE).
