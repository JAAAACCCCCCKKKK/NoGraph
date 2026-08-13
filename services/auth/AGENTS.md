# AGENTS.md

## Project snapshot
- `NoGraph` is a Go HTTP service for anonymous social media. The codebase is early: only the healthcheck endpoint and the database/config plumbing are implemented.
- Module path is `github.com/JAAAACCCCCCKKKK/nograph` (Go 1.25). Stack is `chi/v5` for routing, GORM over Postgres for persistence, and `godotenv` for local env loading.
- The request path starts in `cmd/server/main.go`: it loads config, opens the GORM connection, builds the router, and runs an HTTP server with graceful shutdown on `SIGINT`/`SIGTERM`.

> **Status note:** GitHub OAuth login and token authentication are implemented (`internal/srv/auth`, `internal/api/auth`, `internal/api/authz`). Protect a new route by putting it in a `r.Group` with `r.Use(authz.RequireAuth(db))`.

## Architecture you should preserve
- **One package per feature area, under `internal/api/`.** Each exposes a `Handler` struct holding only the dependencies it needs, a `New(...)` constructor, and a `Routes(r chi.Router)` method. Handlers are methods on `*Handler`. `internal/api` itself owns only the root router and cross-cutting middleware.
- **Adding a feature area:** create `internal/api/<feature>/`, give it `Handler` + `New(...)` + `Routes(r chi.Router)` calling `r.Route(...)`, then construct and mount it with one line in `NewRouter`. Do not hang handlers directly off `NewRouter`.
- **`api.Server` is the composition root**, carrying `DB` and `Cfg`. `NewRouter` reads it to construct each feature Handler. It is not passed into feature packages, so a package cannot reach a dependency it did not declare.
- **JSON responses go through `httpx.WriteJSON(w, status, payload)`** and errors through `httpx.WriteError(w, status, message)`, so every failure has the same `{"error": "..."}` shape.
- **Middleware order in `NewRouter`** is `RequestID` → `RealIP` → `Logger` → `Recoverer`. Keep `Recoverer` last so it wraps the handlers.
- **Graceful shutdown.** `main.go` runs `ListenAndServe` in a goroutine and selects on a server-error channel vs. `ctx.Done()`, then calls `Shutdown` with a 10s timeout. Preserve this when adding background workers.

## Data/model conventions
- Models live in `internal/models/`, one file per aggregate (`user.go` holds `User` and `OAuthIdentity`).
- Every model carries **both** `json` and `gorm` struct tags. The `json` tags are the API contract; the `gorm` tags describe the schema.
- Primary keys are `uuid.UUID` with `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"` (Postgres 13+ builtin — no `pgcrypto` extension needed).
- Timestamps are `time.Time` mapped to `TIMESTAMPTZ`, with `gorm:"not null;default:now()"`. Nullable timestamps use `*time.Time`.
- **Composite indices are declared by sharing an index name across fields.** `OAuthIdentity` is the canonical example: `Provider` and `ProviderUserID` both carry `uniqueIndex:idx_oauth_identities_provider_user`, which yields one `UNIQUE (provider, provider_user_id)` — not two single-column indices. Use `priority:N` when column order matters.
- **Pin `TableName()` when GORM's naming strategy would guess wrong.** `OAuthIdentity` would otherwise become `o_auth_identities` and silently miss its table. Names like `Channel` → `channels` are fine by default, but an explicit `TableName()` is cheap insurance.
- `internal/models/user_test.go` shows how to assert schema invariants without a database, by parsing the struct with `gorm/schema.Parse`. Mirror it for any constraint that matters.

## Database and migrations
- `internal/db/db.go` owns connection setup. `db.New(ctx, url)` opens GORM, applies pool limits (25 open / 5 idle / 1h lifetime), and pings with a 5s timeout. `db.Close(gormDB)` releases the pool — `*gorm.DB` has no `Close()` of its own.
- Do not open ad-hoc connections in request code; take `*gorm.DB` off the `Server`.
- GORM is configured with `SkipDefaultTransaction: true`. Handlers that need atomicity must open their own transaction explicitly via `db.Transaction(...)`.
- **Migrations own the schema; GORM never auto-migrates.** Struct tags *describe* the schema for readers and tests, but `AutoMigrate` is deliberately not called. Every schema change needs a migration file.
- Migrations are versioned SQL in `migrations/`, named `NNNNNN_description.up.sql` and `.down.sql` (golang-migrate convention). Keep every migration reversible.
- Name SQL constraints to match the GORM index name in the struct tag, so GORM's migrator recognises them as already applied.
- **Not yet wired:** there is no golang-migrate CLI dependency or embedded runner checked in. Migrations currently have to be applied by hand (`psql -f`). Wiring this up is an open task — ask before picking an approach.

## Auth conventions
- **Three-way split.** `internal/srv/auth` owns OAuth mechanics and token primitives with no HTTP dependencies; `internal/api/auth` owns routes, cookies, and the user lookup; `internal/api/authz` owns token *verification* and is imported by every package with protected routes. authz does not depend on the auth handlers, so the dependency runs one way only.
- **Import alias:** `internal/api/auth` imports `internal/srv/auth` as `srvauth`, since both are package `auth`.
- **Routes:** `GET /auth/github/login`, `GET /auth/github/callback`, and `POST /auth/exchange` are public. Behind `authz.RequireAuth(h.DB)`: `GET /auth/me`, `POST /auth/logout`, and the token management group `GET|POST /auth/tokens` and `DELETE /auth/tokens/{tokenID}`. `/auth/exchange` *must* stay public — the SPA has no token yet when it calls it.
- **Token management is bootstrap-only-by-OAuth.** Every `/auth/tokens` route requires an existing token, so a user's first credential must come from the browser login flow. That is intentional: it is what stops the endpoints from being a token-minting oracle.
- **Ownership is enforced in the WHERE clause**, never by loading a row and comparing afterwards — see `handleRevokeToken`. Revoking someone else's token returns 404 rather than 403, since 403 would confirm the ID exists and let a caller enumerate other users' tokens.
- **`tokenSummary` in `tokens.go` is deliberately a separate type from `models.APIToken`.** Listing tokens must never risk serializing a hash, so the response type is built field by field rather than reflecting the model. Tests pin both that and the model's `json:"-"`.
- **Two callback outcomes, chosen by `SPA_REDIRECT_URL`.** Unset (curl/Postman): the callback returns the token as JSON and sets the session cookie. Set (SPA): it redirects to the SPA with a single-use handoff code, and sets no cookie.
- **The handoff carries no secret.** No token exists when the redirect happens; `auth_handoffs` records only a user and a code hash, and the token is minted during the exchange. A token's plaintext still only ever appears in the one response that creates it.
- **Single use is enforced by a conditional UPDATE**, not a read-then-write: `WHERE code_hash = ? AND consumed_at IS NULL AND expires_at > ?` followed by a `RowsAffected == 1` check. Two concurrent exchanges both run it; exactly one wins. Never replace this with a SELECT-then-UPDATE.
- Handoff codes use the `ngh_` prefix, deliberately distinct from `ngp_`, so the two can never be confused in a log or a bug report.
- **CSRF state** is 32 random bytes stored in a short-lived `HttpOnly` cookie scoped to `/auth`, compared on callback with `subtle.ConstantTimeCompare`, and cleared on every callback regardless of outcome.
- **Credentials are personal access tokens, not JWTs.** A token is `ngp_` plus 32 random bytes. Only its SHA-256 hash is stored, in `api_tokens.token_hash`; the plaintext is transmitted exactly once, in the callback response that mints it, and cannot be recovered afterwards.
- **Hashing is SHA-256, deliberately not bcrypt/argon2.** Slow hashes exist to protect low-entropy secrets. A 256-bit random token has nothing to brute-force, and authentication needs a deterministic value to look up by unique index rather than a per-row comparison against every token in the table.
- **The callback returns the token instead of redirecting to `/home`.** A redirect could only carry the secret in a query string or fragment, and query strings land in access logs (chi's `middleware.Logger` writes full URLs), browser history, and `Referer` headers.
- **Both transports carry the same token.** `Authorization: Bearer ngp_…` is checked first, for curl/Postman/apifox; the `HttpOnly` `nograph_session` cookie is the browser fallback. `Secure` is set automatically whenever `PUBLIC_BASE_URL` is `https://`.
- **Identity comes from the token alone.** `RequireAuth` hashes the presented secret, looks the hash up, and takes the user from that row. Nothing client-supplied — an email, user ID, or username in the body or a header — is ever consulted, because the token already proves what such a field would claim, and trusting one would add a confused-deputy risk.
- **Every rejection is identical.** Unknown, revoked, expired, and orphaned-user tokens all return the same opaque 401. Distinguishing them would hand an attacker an oracle.
- **Identity for OAuth is `(provider, provider_user_id)`**, never email or username — both are mutable at the provider. `resolveUser` creates the `User` and `OAuthIdentity` in one transaction and relies on the unique index to settle concurrent first-logins, retrying into the lookup path on SQLSTATE `23505`.
- Logout is real: `POST /auth/logout` sets `revoked_at` on the presenting token, so it stops working immediately. Revocation is a soft delete to preserve an audit trail.

## Environment variables
- Required at startup, validated in `config.Load()`: `APP_ENV`, `DATABASE_URL`, `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`. Startup fails with a named error if any is empty.
- Optional: `PORT` (defaults to `8080`), `PUBLIC_BASE_URL` (defaults to `http://127.0.0.1:8080`), `TOKEN_EXPIRE_SECONDS` (defaults to 24 hours; the older `JWT_EXPIRE_SECONDS` name is still read as a fallback).
- Optional, SPA-related: `SPA_REDIRECT_URL` (empty = callback returns JSON), `CORS_ALLOWED_ORIGINS` (comma-separated exact origins; empty disables CORS).
- `JWT_SECRET` is no longer used — tokens are random, not signed, so there is nothing to sign them with. An existing line in `.env` is harmless.
- `PUBLIC_BASE_URL` must match the GitHub OAuth app's registered callback URL, since the redirect URI is derived from it as `<base>/auth/github/callback`.
- **Use `127.0.0.1` everywhere, never `localhost`.** Cookies are host-scoped, so mixing the two silently drops the state cookie mid-flow and surfaces as a bogus "login session expired". This is why `PUBLIC_BASE_URL` defaults to `http://127.0.0.1:8080`.

## CORS
- `internal/api/cors.go` is a small hand-rolled middleware, registered globally in `NewRouter`. It emits headers only for origins on the exact-match allowlist.
- **Origin matching is exact — no wildcards, prefixes, or suffixes.** Suffix matching is the classic CORS bypass, since `evil-example.com` suffix-matches `example.com`. `cors_test.go` pins several hostile origins that a looser rule would admit.
- **`Access-Control-Allow-Credentials` is deliberately never sent.** The SPA authenticates with an `Authorization` header, not a cookie, so the browser never needs credentials cross-origin. Leaving it off means a hostile page cannot ride a logged-in user's cookies even if the origin check is later loosened. There is a test asserting its absence; do not add it without revisiting the whole auth model.
- Malformed optional values are a startup error rather than a silent fallback — see `getenvInt`. A typo in `JWT_EXPIRE_SECONDS` should not quietly become a default.
- `.env` loading is best-effort — real deployments inject variables directly, so a missing `.env` is not an error.
- Read config through the `*config.Config` value, not `os.Getenv`, in application code.

## Testing
- Two tiers. Most tests need no database: they cover routing, serialization, CORS, token parsing, and every rejection path that fails before a query. Database-backed tests live in `*_db_test.go` and use `internal/testdb`.
- **Enable the database tier with `TEST_DATABASE_URL`.** It is read from the environment, falling back to the repo's `.env`. Without it those tests skip, so `go test ./...` still passes on a machine with no Postgres.
- **`internal/testdb` drops and recreates the `public` schema**, so it refuses any database whose name lacks "test". Do not weaken that guard.
- **The harness applies the real `migrations/*.up.sql`,** not `AutoMigrate`. Tests therefore exercise the same DDL production gets, including the partial and composite indices struct tags cannot express. Schema is rebuilt once per test binary; tables are truncated per test.
- Concurrency guarantees have tests that actually race: `TestResolveUserSurvivesConcurrentFirstLogin` and `TestHandoffExchangeIsSingleUse` run 8 goroutines each. Run with `-race`.
- These tests are mutation-checked. Removing `consumed_at IS NULL` from the handoff claim makes 8 concurrent exchanges all succeed; removing `user_id = ?` from revoke lets one user revoke another's token. Both fail loudly. If you change either query, expect the test to catch you.

## Developer workflow
- Run: `go run ./cmd/server`
- Build: `go build ./...`
- Test: `go test ./...` (add `-race` when touching concurrent paths)
- Coverage, the way CI measures it: `go test ./... -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out && go tool cover -func=coverage.out | tail -1`
- Vet: `go vet ./...`
- Tests are standard-library `testing` plus `net/http/httptest`. Each feature package tests its own routes against a local `chi` router; `internal/api/router_test.go` is the one place that asserts the packages compose on the real router.

## CI
- `.github/workflows/ci.yml` runs on pushes to `master` and every pull request: gofmt check, `go build`, `go vet`, then the full suite with `-race` and coverage.
- **CI runs a real Postgres 17 service container**, with `TEST_DATABASE_URL` pointed at a `nograph_test` database, so the database-backed tests execute rather than skip.
- **A skipped test fails the build.** If `TEST_DATABASE_URL` ever stops reaching the suite, the database tests would skip and CI would still go green while covering far less — the skip check exists to make that loud.
- **`-coverpkg=./...` is deliberate.** The auth tests exercise `authz` and `httpx`, which per-package coverage would not attribute. Total is currently ~56%.
- Coverage is uploaded as a build artifact and summarised on the job page. There is no external coverage service, so no token is needed.

## Dependency updates
- `renovate.json` configures Renovate for `gomod` and `github-actions`, weekly, with `gomodTidy` after each update.
- Minor and patch bumps are grouped into one PR and automerge once CI passes; **major bumps land alone and stay manual**, since that is where behavioural changes hide.
- `gorm.io/gorm` and `gorm.io/driver/postgres` are grouped: a version mismatch between them fails in confusing ways.
- The `go` directive in `go.mod` is pinned — Renovate will not bump the toolchain, because CI derives its Go version from that line.
- Renovate requires the GitHub App to be installed on the repository; the config file alone does nothing.

## Repo boundaries
- `cmd/server/` — entrypoint and process lifecycle only.
- `internal/api/` — root router and cross-cutting middleware (CORS) only.
- `internal/api/httpx/` — shared JSON response helpers; no business logic.
- `internal/api/authz/` — token verification middleware and the authenticated-user context.
- `internal/api/health/` — healthcheck.
- `internal/api/auth/` — login, handoff exchange, and token management routes.
- `internal/srv/auth/` — OAuth2 providers and session tokens; no HTTP routing.
- `internal/config/` — environment loading and validation.
- `internal/db/` — connection lifecycle.
- `internal/models/` — GORM entities.
- `migrations/` — versioned SQL.
- `README.md` is a short project description only; treat the code as the source of truth for behavior.

## Task and planning directory
- `.ai/` contains task specifications and design documents in markdown, prefixed `task_NNN_` (e.g. `task_001_channel_management.md`).
- Review the relevant task file before implementing: it documents expected behavior, request/response contracts, authorization rules, and schema shape without prescribing code.
- After completing a task, append an implementation summary or checklist to that task file noting what was built and what was deferred.
