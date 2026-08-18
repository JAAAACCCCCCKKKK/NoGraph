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
- **Not yet wired:** there is no golang-migrate dependency in `go.mod` and no embedded runner. A `migrate` CLI installed outside the repo works (`migrate -path migrations -database "$DATABASE_URL?sslmode=disable" up`) and `schema_migrations` tracks the applied version, but a fresh clone and CI have nothing. Wiring this up is an open task — ask before picking an approach.

## Auth conventions
- **Three-way split.** `internal/srv/auth` owns OAuth mechanics and token primitives with no HTTP dependencies; `internal/api/auth` owns routes, cookies, and the user lookup; `internal/api/authz` owns token *verification* and is imported by every package with protected routes. authz does not depend on the auth handlers, so the dependency runs one way only.
- **Import alias:** `internal/api/auth` imports `internal/srv/auth` as `srvauth`, since both are package `auth`.
- **`docs/API.md` is also served at `/docs`.** `docs/embed.go` embeds it — `go:embed` cannot reach outside its own package directory, so the embedder has to sit beside the file it embeds, which is why both live in `docs/` — and `internal/api/docs` renders it: HTML when `Accept` mentions `text/html`, the markdown source otherwise, with a content-derived `ETag` and `Vary: Accept`. Keep the page self-contained; a docs endpoint that breaks when a CDN is unreachable is worse than none.
- **`TestNoDanglingAnchors` checks every in-page link in `docs/API.md`** against the heading IDs goldmark actually generates, which is close to but not identical to GitHub's scheme (`### \`GET /\` — health` yields `get---health`, not `get--health`). Hand-written anchors in the contents and endpoint index are easy to get subtly wrong.
- **`docs/API.md` is the single source of truth for the HTTP surface** — every endpoint, request body, response shape and status code. Nothing else in the repo restates them, and `README.md` only links to it. `internal/api/routes_doc_test.go` walks the live router and fails if a mounted route is missing from `docs/API.md`, so a new endpoint cannot ship undocumented. That check verifies only that a route *appears*; keeping the documented DTOs true to the handlers is on you.
- **Routes:** `GET /auth/github/issue`, `GET /auth/github/callback`, `POST /auth/exchange`, `POST /auth/recovery/tokens`, and `POST /auth/recovery/tokens/{tokenID}/delete` are public. Behind `authz.RequireAuth(h.DB)`: `GET /auth/me`, `GET /auth/tokens`, and `DELETE /auth/tokens/{tokenID}`. Behind `authz.RequireUsable()` as well: `POST /auth/tokens/{tokenID}/rename`. Behind `authz.RequirePermission(models.PermTokensRevoke)` and `authz.RequireUsable()` as well: `POST /auth/tokens/{tokenID}/revoke`, `/suspend` and `/unsuspend`. `/auth/exchange` *must* stay public — the SPA has no token yet when it calls it.
- **There is no login, no logout, and no session.** GitHub is contacted for exactly one purpose: issuing a token. `GET /auth/github/issue` is the only entrance and the callback is the only place `issueToken` is ever called; there is deliberately **no** `POST /auth/tokens`. Holding a token must never be sufficient to mint another, so every credential traces back to one consent screen. Optional `?name=` and `?permissions=` (comma separated) ride in the state cookie as `state|base64(json)` — see `issueIntent` — so neither leaves this origin. Do not reintroduce login/session vocabulary; the callback path stays `/auth/github/callback` because it is registered with GitHub.
- **`max_tokens` is the only limit on how many credentials can exist**, so `issueToken` is the single choke point that enforces it. It counts and inserts inside one transaction that takes `SELECT … FOR UPDATE` on the user row first — without the lock, two concurrent logins both read `count == max_tokens-1` and both insert. Never move the check outside that transaction; `checkQuota` is advisory only and exists purely so the SPA flow can fail early with a clear message.
- **Moderation has to reach the auth cache, and the three calls are not interchangeable.** `Invalidate` writes a sticky `FALSE` tombstone (revoke, delete): the token stops authenticating. `Suspend` writes a sticky `usable:held` member, leaving the entry *valid* so the token still authenticates while losing its powers. `Forget` drops the entry outright, and is the only one that lifts a suspension — both sticky members are refused by `setScript`, so anything short of deleting the key would leave an unsuspended token powerless for a full TTL.
- **Revoked tokens keep consuming quota, and that is the whole moderation design.** A user may hard-`DELETE` their own *live* token to free a slot, but a revoked row is a tombstone they cannot remove. Revoking someone's tokens up to their `max_tokens` is therefore a durable ban, not a speed bump. If you ever make `countTokens` skip revoked rows, every ban silently becomes a brief inconvenience.
- **Ownership is enforced in the WHERE clause**, never by loading a row and comparing afterwards — see `handleDeleteToken`. Deleting someone else's token, or one already revoked, returns 404 rather than 403, since 403 would confirm the ID exists and let a caller enumerate other users' tokens. `handleRevokeToken` is the deliberate exception: it is *not* scoped by `user_id`, because acting across users is its purpose.
- **`RequireAuth` attaches an `authz.Principal`** — account, the token that authenticated, and that token's permissions — via `PrincipalFromContext`. `UserFromContext` still works for handlers that only need the account. Use `principal.Can(name)` for conditional logic and `authz.RequirePermission(name)` to gate a whole route.
- **Authorization is per *token*, not per user, and lives entirely in the database.** Three tables: `permissions` is the catalog, `user_permissions` is an account's *ceiling*, `token_permissions` is what one token actually got. Two tokens of the same account can carry different powers, so a token pasted into a script need not be able to do everything its owner can.
- **An empty permission set is not a lesser token.** Every token, with or without rows in `token_permissions`, may read `/auth/me` and manage its owner's tokens. Those general powers are not permissions and are never checked for one — `token_permissions` holds only what reaches *beyond* the token's own owner. `TestEmptyPermissionsStillCarryGeneralPowers` pins this.
- **The ceiling is what stops escalation.** `?permissions=` arrives in a cookie the user controls, so it is only ever a *request*. `grantablePermissions` intersects it with `user_permissions` in SQL, inside `issueToken`'s transaction — a name the account does not hold simply does not come back, so there is no branch that could be made to skip the check. Over-requesting is silently dropped, not refused, and the granted set is returned so the caller sees what it got.
- **Nothing in the request path writes `user_permissions` or `token_permissions`,** with exactly two exceptions: `issueToken` at mint time, and the `FIRST_SUPERUSER_GITHUB_EMAIL` bootstrap below. Otherwise privilege enters only through the database. Granting a moderator by hand is a SQL `INSERT`; see the Environment section.
- **The bootstrap is the one privilege grant a request can cause, and it is narrow by construction.** In `resolveUser`, *inside the branch that creates an account* and inside that same transaction, a new user whose provider reports `FIRST_SUPERUSER_GITHUB_EMAIL` among its **verified** addresses is granted the whole catalog, and the token being issued receives it. Four properties keep this safe, and each has a test:
  - **Verified only.** Anyone can add any address to a GitHub account; only control of the mailbox verifies it. `srv/auth` drops unverified addresses before they reach `resolveUser`, so an impostor's profile simply does not carry the address. Matching an unverified one would let a stranger claim the superuser by typing someone else's email into their own profile.
  - **Creation only.** An account that already exists is never re-privileged, so leaving the variable set is not a standing escalation.
  - **Same transaction.** The account comes into existence privileged or not at all; the concurrent-creation race cannot produce a half-granted account.
  - **Never stored.** The address is compared in memory. `TestBootstrapStoresNoEmail` sweeps every text column of every table for it.
- **The `user:email` scope is requested only while the bootstrap is configured.** `h.github()` passes `withEmails` from `Cfg.FirstSuperuserGitHubEmail != ""`. Unset the variable once the first superuser exists and the consent prompt narrows back to no scopes at all. Do not make this scope unconditional.
- **`tokens.immune` is checked on the *target* of a revocation, never on the caller.** It is the one permission that grants its holder nothing. There is deliberately no override — no permission pierces it. The consequence is real and intended: an immune token that leaks cannot be killed through the API by anyone but its owner, and clearing it otherwise means deleting the `token_permissions` row directly.
- **Go constants only name catalog rows; the database is the authority.** `models.PermTokensRevoke` / `PermTokensImmune` must each exist in `permissions`, seeded by migration. `TestPermissionConstantsExist` fails on drift, because a constant naming a row that was never seeded would fail closed and silently make a route unreachable.
- **A permission lookup failure is a rejection, not an empty set.** `RequireAuth` 401s if it cannot load a token's permissions. Failing open would silently promote a token to whatever the route requires.
- **`tokenSummary` in `tokens.go` is deliberately a separate type from `models.APIToken`.** Listing tokens must never risk serializing a hash, so the response type is built field by field rather than reflecting the model. Tests pin both that and the model's `json:"-"`.
- **Two callback outcomes, chosen by `SPA_REDIRECT_URL`.** Unset (curl/Postman): the callback returns the token as JSON. Set (SPA): it redirects to the SPA with a single-use handoff code. Neither sets a session cookie.
- **The handoff carries no secret.** No token exists when the redirect happens; `auth_handoffs` records only a user, a code hash, and the `token_name` label to apply, and the token is minted during the exchange. A token's plaintext still only ever appears in the one response that creates it.
- **Single use is enforced by a conditional UPDATE**, not a read-then-write: `WHERE code_hash = ? AND consumed_at IS NULL AND expires_at > ?` followed by a `RowsAffected == 1` check. Two concurrent exchanges both run it; exactly one wins. Never replace this with a SELECT-then-UPDATE.
- Handoff codes use the `ngh_` prefix, deliberately distinct from `ngp_`, so the two can never be confused in a log or a bug report.
- **CSRF state** is 32 random bytes stored in a short-lived `HttpOnly` cookie scoped to `/auth`, compared on callback with `subtle.ConstantTimeCompare`, and cleared on every callback regardless of outcome.
- **Credentials are personal access tokens, not JWTs.** A token is `ngp_` plus 32 random bytes. Only its SHA-256 hash is stored, in `api_tokens.token_hash`; the plaintext is transmitted exactly once, in the callback response that mints it, and cannot be recovered afterwards.
- **Hashing is SHA-256, deliberately not bcrypt/argon2.** Slow hashes exist to protect low-entropy secrets. A 256-bit random token has nothing to brute-force, and authentication needs a deterministic value to look up by unique index rather than a per-row comparison against every token in the table.
- **The callback returns the token instead of redirecting to `/home`.** A redirect could only carry the secret in a query string or fragment, and query strings land in access logs (chi's `middleware.Logger` writes full URLs), browser history, and `Referer` headers.
- **`Authorization: Bearer ngp_…` is the only transport.** There is deliberately no session cookie and no cookie fallback: tokens never expire and nothing logs one out, so an `HttpOnly` cookie would be a permanent credential neither the page nor the user could clear. A token the client holds explicitly is one it can stop sending. The only cookie left is the short-lived CSRF state scoped to `/auth`.
- **Identity comes from the token alone.** `RequireAuth` hashes the presented secret, looks the hash up, and takes the user from that row. Nothing client-supplied — an email, user ID, or username in the body or a header — is ever consulted, because the token already proves what such a field would claim, and trusting one would add a confused-deputy risk.
- **Tokens never expire,** and neither liveness question takes a clock. Do not reintroduce an `expires_at`; the quota, not a lifetime, is what bounds credentials here.
- **Two liveness predicates, and mixing them up is the easy bug.** `IsMutable()` is `RevokedAt == nil` and is the *authentication* gate — only revocation stops a token at the door. `IsUsable()` is `!Suspended && RevokedAt == nil` and gates the privileged routes behind `authz.RequireUsable()`. A suspended token authenticates, reads `/auth/me`, lists, and deletes its own tokens; what it loses is everything behind that middleware, with a 403 that names the reason. Gating authentication on `IsUsable` would turn every suspension into an opaque 401 and strand the user with no way to see why.
- **Suspension is not a ban, on purpose.** A suspended user may delete the token and mint a replacement, freeing the quota slot — `DELETE` is deliberately *outside* `RequireUsable`, and recovery-code deletion likewise. Suspension withdraws what a *token* may do; revocation is the hold nobody can shrug off. Revoking sets `suspended` too, so a revoked row is never merely un-usable, and `/unsuspend` refuses revoked rows so it cannot undo half a ban.
- **New privileged routes belong behind `authz.RequireUsable()`.** The line is not "does this touch my own account" — `/rename` is gated and `DELETE` is not. It is "is this more than seeing my situation and freeing my own quota": editing, exporting, moderating others, and acting on outside services are all gated; listing, reading `/auth/me`, and deleting are not.
- **Every *authentication* rejection is identical.** Unknown, revoked, and orphaned-user tokens all return the same opaque 401. Distinguishing them would hand an attacker an oracle. `RequirePermission`, `RequireUsable`, and revoking an immune token all answer 403 instead: in each case the caller has already proven who they are, and concealing the reason would only confuse a legitimate operator — a suspension nobody can see is one nobody can appeal.
- **Identity for OAuth is `(provider, provider_user_id)`**, never email or username — both are mutable at the provider. `resolveUser` creates the `User` and `OAuthIdentity` in one transaction and relies on the unique index to settle concurrent first-logins, retrying into the lookup path on SQLSTATE `23505`.
- **There is no logout.** Nothing may revoke a token merely by presenting it; ending one server-side is `DELETE /auth/tokens/{tokenID}`, and discarding the token is all a client otherwise does. Self-service deletion is a hard `DELETE` (it must free quota); moderator revocation is a soft delete (the tombstone must survive).
- **Recovery codes are the way out of a stuck account** — every live token lost *and* the quota full, so no new token can be issued. Ten are minted once, in `resolveUser`'s creation branch, and returned with the first token. They are never reissued, so that is the total number of times an account can be recovered.
- **They are stored as hashes, joined by `:` in `users.recovery_codes`.** A recovery code authorizes deleting a token, which makes it a credential, and credentials live here only as hashes — the same rule `api_tokens.token_hash` follows. `TestRecoveryCodesAreMintedOnAccountCreation` fails if a plaintext ever reaches the column. Lookup is `? = ANY(string_to_array(recovery_codes, ':'))`, exact rather than a `LIKE`, so one hash cannot match inside another.
- **Listing does not spend a code; deleting does.** A caller has to see their tokens before choosing one, and charging a code per look would strand someone with ten codes they cannot use. `handleRecoveryDeleteToken` locks the user row, removes the hash, and deletes the token in one transaction — so two concurrent uses cannot both delete, and a rejected target rolls back without costing a code.
- **Recovery cannot delete a *revoked* token,** only an unrevoked one. This is load-bearing, not an oversight: recovery codes are held by exactly the people a ban targets, so clearing a tombstone would hand back the quota slot the revocation took and undo the ban. `TestRecoveryCannotDeleteRevokedTokens` pins it.
- **Codes carry 256 bits, not the short human-typed string recovery codes usually are.** Short codes depend on rate limiting to stay safe and this service has none, while the recovery endpoints are unauthenticated by necessity. They use the `ngr_` prefix, distinct from `ngp_` and `ngh_`.
- **`auth_handoffs.recovery_codes` is the one place codes exist unhashed at rest.** The SPA flow creates the account at the callback but returns the readable response from the exchange, so the plaintexts have to cross that gap. The row lives at most `handoffTTL`, and `handleExchange` blanks the column as soon as it reads it. Do not widen this window, and do not add a second such carrier.
- **`users` holds nothing identifying — no name, no email — and must stay that way.** Who an account belongs to is knowable only through `oauth_identities`, and `srv/auth` decodes only the numeric `id` from GitHub's `/user`, requesting no OAuth scopes at all. `TestUsersTableHoldsNoPersonalData` fails on any new `users` column, so a migration that reintroduces PII trips a test rather than review.

## Environment variables
- Required at startup, validated in `config.Load()`: `APP_ENV`, `DATABASE_URL`, `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`. Startup fails with a named error if any is empty.
- Optional: `PORT` (defaults to `8080`), `PUBLIC_BASE_URL` (defaults to `http://127.0.0.1:8080`). `TOKEN_EXPIRE_SECONDS`/`JWT_EXPIRE_SECONDS` and `SUPERUSER_GITHUB_IDS` are **gone** — tokens no longer expire, and privilege now lives in `user_permissions` rather than the environment. Values left in a `.env` are ignored.
- `FIRST_SUPERUSER_GITHUB_EMAIL` bootstraps the first privileged account: the next **new** account whose GitHub profile carries this address, verified, is granted the entire permission catalog, and its first token receives those permissions without needing `?permissions=`. It fires only on account creation and never re-privileges an existing account, so it is safe to leave set — but unsetting it after the first superuser exists drops the `user:email` scope from the consent prompt, which is the tidier end state. The address is never written to the database.
- **Granting any later moderator** is a database operation, by design — there is no endpoint for it:
  ```sql
  INSERT INTO user_permissions (user_id, permission_id)
  SELECT u.id, p.id
  FROM users u
  JOIN oauth_identities oi ON oi.user_id = u.id
  CROSS JOIN permissions p
  WHERE oi.provider = 'github' AND oi.provider_user_id = '<github numeric id>'
    AND p.name = 'tokens.revoke';
  ```
  That only raises the ceiling. The account then has to request the permission when it asks for a token: `GET /auth/github/issue?permissions=tokens.revoke`. Existing tokens are unaffected — a token's powers are fixed when it is minted and never widen under it.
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
- **The harness applies the real `migrations/*.up.sql`,** not `AutoMigrate`. Tests therefore exercise the same DDL production gets, including the partial and composite indices struct tags cannot express. Schema is rebuilt once per test binary; tables are truncated per test — except those in `testdb.seededTables`, which hold reference data written by migrations. `permissions` is one: truncating it would empty a catalog nothing re-populates, since migrations run once per binary. Add any future seeded catalog there, and treat those tables as read-only from a test.
- Concurrency guarantees have tests that actually race: `TestResolveUserSurvivesConcurrentFirstLogin` and `TestHandoffExchangeIsSingleUse` run 8 goroutines each. Run with `-race`.
- These tests are mutation-checked. Removing `consumed_at IS NULL` from the handoff claim makes 8 concurrent exchanges all succeed; removing `user_id = ?` from revoke lets one user revoke another's token; removing it from `handleRenameToken` lets one user relabel another's. All fail loudly. If you change any of those queries, expect the test to catch you.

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
