# AGENTS.md

## Project snapshot
- `NoGraph` is a Go HTTP service for anonymous social media. The codebase is early: only the healthcheck endpoint and the database/config plumbing are implemented.
- Module path is `github.com/JAAAACCCCCCKKKK/nograph` (Go 1.25). Stack is `chi/v5` for routing, GORM over Postgres for persistence, and `godotenv` for local env loading.
- The request path starts in `cmd/server/main.go`: it loads config, opens the GORM connection, builds the router, and runs an HTTP server with graceful shutdown on `SIGINT`/`SIGTERM`.

> **Status note:** GitHub OAuth is *designed but not implemented*. `internal/config` already requires `JWT_SECRET`, `GITHUB_CLIENT_ID`, and `GITHUB_CLIENT_SECRET`, and `internal/models` defines `User` and `OAuthIdentity`, but there are no auth routes, no JWT helper, and no auth middleware yet. Don't assume they exist.

## Architecture you should preserve
- **Dependency injection through `api.Server`.** `internal/api/router.go` defines `Server` with a `DB *gorm.DB` field. Handlers are methods on `*Server`. Add new shared dependencies as fields there rather than package-level globals.
- **Sub-routers per feature area.** `NewRouter` registers global middleware, then delegates to one registration method per area — currently `s.healthRoutes(r)`. A new feature adds `internal/api/<feature>.go` with a `func (s *Server) <feature>Routes(r chi.Router)` that calls `r.Route(...)`, and one line in `NewRouter`. Do not hang handlers directly off `NewRouter`.
- **JSON responses go through `writeJSON(w, status, payload)`** in `router.go`. It sets the content type and encodes in one step.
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

## Environment variables
- Required at startup, validated in `config.Load()`: `APP_ENV`, `DATABASE_URL`, `JWT_SECRET`, `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`. Startup fails with a named error if any is empty.
- Optional: `PORT` (defaults to `8080`).
- `.env` loading is best-effort — real deployments inject variables directly, so a missing `.env` is not an error.
- Read config through the `*config.Config` value, not `os.Getenv`, in application code.

## Developer workflow
- Run: `go run ./cmd/server`
- Build: `go build ./...`
- Test: `go test ./...`
- Vet: `go vet ./...`
- Tests are standard-library `testing` plus `net/http/httptest`; see `internal/api/router_test.go` for the handler-level pattern (`NewRouter(&Server{})` with no database).

## Repo boundaries
- `cmd/server/` — entrypoint and process lifecycle only.
- `internal/api/` — routing, handlers, request/response types.
- `internal/config/` — environment loading and validation.
- `internal/db/` — connection lifecycle.
- `internal/models/` — GORM entities.
- `migrations/` — versioned SQL.
- `README.md` is a short project description only; treat the code as the source of truth for behavior.

## Task and planning directory
- `.ai/` contains task specifications and design documents in markdown, prefixed `task_NNN_` (e.g. `task_001_channel_management.md`).
- Review the relevant task file before implementing: it documents expected behavior, request/response contracts, authorization rules, and schema shape without prescribing code.
- After completing a task, append an implementation summary or checklist to that task file noting what was built and what was deferred.
