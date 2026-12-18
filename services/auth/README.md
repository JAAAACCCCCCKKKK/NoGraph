# NoGraph-Auth

The authentication service for the NoGraph platform. It hands out API tokens
and tells the rest of the platform who is holding them.

**What you get as a user:** one token, from one consent screen, that never
expires. No password to choose, no session to keep alive, no logout. You can
carry several tokens at once — one per laptop, script, or bot — see them all,
name them, and throw any of them away.

**What it knows about you:** almost nothing. Your account is a UUID, a token
count, and ten recovery code hashes. No name, no email, not even from the
provider you signed in with — GitHub by default, or Google when a deployment
configures it. Both go through the exact same logic below; swap `github` for
`google` in any URL if that is what your deployment offers.

- [Quickstart](#quickstart)
- [Understanding your tokens](#understanding-your-tokens)
- [Managing your tokens](#managing-your-tokens)
- [When something goes wrong](#when-something-goes-wrong)
- [Using it from an app](#using-it-from-an-app)
- [Running the service](#running-the-service)
- [Contributing](#contributing)

The complete endpoint reference is **[docs/API.md](docs/API.md)**, also served
by any running instance at `/docs`.

---

## Quickstart

Three steps, about two minutes. Replace `127.0.0.1:8080` with whichever host
you are talking to.

### 1. Ask for a token

**Open this in a browser.** Not `curl` — the next thing that happens is
GitHub's consent screen, which only a browser can render.

```
http://127.0.0.1:8080/auth/github/issue?name=laptop
```

`name` is a label for your own benefit, so you can tell this token apart from
the others later. Approve on GitHub, and you land back on a JSON response:

If the deployment you're talking to also offers Google, `/auth/google/issue`
works identically — same query params, same response shape, same everything
except which consent screen you land on. Ask whoever runs the instance which
providers are enabled; an unconfigured one answers 404 rather than a
confusing error.

```json
{
  "token": "ngp_kJ8xQ2vN...",
  "token_type": "Bearer",
  "prefix": "ngp_kJ8xQ2vN",
  "permissions": [],
  "recovery_codes": ["ngr_...", "ngr_...", "…ten of them…"],
  "warning": "Save this token now. It cannot be retrieved again."
}
```

### 2. Save both things now

| What | Why |
| --- | --- |
| `token` | This is the **only** time it is ever shown. It is stored as a hash — nobody, including whoever runs the server, can read it back to you. |
| `recovery_codes` | Only present the very first time you sign in. Ten codes, shown once, never reissued. They are your way back if you lose every token. |

Lost the token before saving it? No harm done — delete it and request another.
Lost the recovery codes? Those do not come back.

### 3. Use it

Put it in the `Authorization` header. That is the whole authentication scheme.

```sh
curl -H "Authorization: Bearer ngp_kJ8xQ2vN..." http://127.0.0.1:8080/auth/me
```

```json
{
  "id": "24ebefaf-beac-45d4-b694-4f4500ef72f1",
  "created_at": "2026-08-15T06:37:55.498Z",
  "max_tokens": 5,
  "tokens_used": 1,
  "token_permissions": [],
  "account_permissions": []
}
```

That response is also the quickest way to check a token still works.

---

## Understanding your tokens

### They do not expire — but you only get a few

There is no clock on a token. What is limited is *how many* you may hold:
`max_tokens`, five by default. `tokens_used` tells you where you stand.

Hit the limit and the next issuance is refused. The fix is to delete a token
you no longer need, which frees the slot immediately.

### Permissions are decided when the token is minted

Most tokens carry an empty permission set, and that is **not** a lesser token —
it can read your account and manage all of your tokens. Permissions only cover
things that reach *beyond your own account*:

| Permission | What it allows |
| --- | --- |
| `tokens.revoke` | Revoke, suspend and unsuspend **anyone's** token. Moderator power. |
| `tokens.immune` | Nothing, for you. It marks the token so no moderator can revoke or suspend it. |
| `forum.moderate` | Forum moderation: create boards, pin and lock threads, edit or delete anyone's posts. Enforced by the forum service. |
| `chat.moderate` | Chat moderation: delete anyone's message, remove anyone from a room. Enforced by the chat service. |

You request them when you ask for the token:

```
http://127.0.0.1:8080/auth/github/issue?name=modbot&permissions=tokens.revoke
```

Two things worth knowing:

- **You cannot request more than your account is allowed.** Anything above your
  ceiling is quietly dropped rather than refused — check `permissions` in the
  response to see what you actually got.
- **A token's powers are fixed the moment it is created.** Being granted a new
  permission later does not upgrade the tokens you already hold; mint a new one.

Your ceiling lives in the database and is raised by an administrator. There is
deliberately no endpoint that widens it, so no token can ever promote itself.

### One token, one identity

Each token is its own actor. Two tokens of yours can carry different
permissions, so the one pasted into a script need not be able to do everything
you can. Services you use key their records on the *token*, not on you.

---

## Managing your tokens

Every command below needs `-H "Authorization: Bearer ngp_..."`; it is written
as `$TOKEN` for brevity.

```sh
TOKEN=ngp_kJ8xQ2vN...
```

### See everything you hold

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/auth/tokens
```

```json
{
  "tokens": [
    {
      "id": "9f1c2b3a-...",
      "name": "laptop",
      "prefix": "ngp_kJ8xQ2vN",
      "created_at": "2026-08-15T06:37:55.498Z",
      "last_used_at": "2026-08-20T11:02:14.883Z",
      "suspended": false,
      "revoked_at": null,
      "permissions": []
    }
  ],
  "max_tokens": 5
}
```

Only the `prefix` is shown, never the secret. `last_used_at` is how you spot a
token you have forgotten about — and how you notice one being used when it
should be idle.

### Rename one

```sh
curl -X POST http://127.0.0.1:8080/auth/tokens/9f1c2b3a-.../rename \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"new_name":"work laptop"}'
```

Purely a label. The token keeps working, and its secret, permissions and age
are untouched.

### Delete one, and free a slot

```sh
curl -X DELETE http://127.0.0.1:8080/auth/tokens/9f1c2b3a-... \
  -H "Authorization: Bearer $TOKEN"
```

Gone for good, and your quota drops by one straight away. You can delete the
token you are currently using — you will just need a new one to do anything
afterwards.

**This is the closest thing to logging out.** Nothing else ends a token, and a
token cannot cancel itself merely by being presented.

---

## When something goes wrong

### "I've lost every token and my quota is full"

This is exactly what the recovery codes are for: you cannot be issued a new
token while every slot is occupied by one you no longer have.

**First, look at what you're holding.** This does *not* spend a code:

```sh
curl -X POST http://127.0.0.1:8080/auth/recovery/tokens \
  -H 'Content-Type: application/json' \
  -d '{"recovery_code":"ngr_..."}'
```

**Then spend one code to free a slot:**

```sh
curl -X POST http://127.0.0.1:8080/auth/recovery/tokens/9f1c2b3a-.../delete \
  -H 'Content-Type: application/json' \
  -d '{"recovery_code":"ngr_..."}'
```

The response tells you how many codes remain. Now go back to
[step 1](#1-ask-for-a-token) and request a fresh token.

Ten codes is the lifetime total — they are never reissued, so spend them only
when genuinely locked out.

### "My token suddenly gets 403 on some things"

Your token has been **suspended** by a moderator. It still authenticates, and
you can still read `/auth/me`, list your tokens, and delete them — that is
deliberate, so you can see the hold rather than being locked out with no
explanation. Look for `"suspended": true` in your token listing.

A suspension is reversible and is not a ban: delete the suspended token, mint a
replacement, and you are back.

### "My token gets 401 and I know it's correct"

It has been **revoked**, which is permanent and cannot be undone through the
API. The row keeps occupying one of your quota slots and you cannot delete it —
that is what makes a revocation stick. `GET /auth/me` with any working token
shows `tokens_used` still counting it, which is how you tell this apart from
having simply mistyped something.

### Common errors

| Status | Message | What it means |
| --- | --- | --- |
| **400** | `Open this URL in a browser…` | You called `/auth/{provider}/issue` with curl or fetch. It has to be a real browser navigation. |
| **401** | `a valid API token is required` | Unknown, malformed, or revoked token. The message is identical for all three on purpose. |
| **403** | `token quota reached…` | Delete a token to free a slot. |
| **403** | `this token is suspended…` | See above. |
| **404** | `token not found` | Wrong ID, not your token, or already revoked — deliberately indistinguishable. |
| **429** | `rate limit exceeded, retry later` | Slow down; a `Retry-After` header says by how much. |

---

## Using it from an app

### A single-page app

The browser flow can hand off to your frontend instead of returning JSON. With
`SPA_REDIRECT_URL` configured, the consent screen returns to
`<your-app>?handoff=ngh_...`, and your app trades that code for the token:

```js
const res = await fetch("http://127.0.0.1:8080/auth/exchange", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ handoff: new URLSearchParams(location.search).get("handoff") }),
});
const { token } = await res.json();
```

The handoff code is single-use and expires in a minute, and carries no secret
itself — which is why it is safe in a URL when the token would not be.

### Another backend service

If your service receives `ngp_…` tokens from *its* users, it asks this service
who they belong to. Send the **SHA-256 hash**, never the token:

```sh
curl -X POST http://127.0.0.1:8080/auth/verify \
  -H 'Content-Type: application/json' \
  -d '{"hash":"<hex sha256 of the token>"}'
```

```json
{ "id": "9f1c2b3a-...", "usable": true, "permissions": [] }
```

The full recipe — how to treat the 401 vs 403 answers, and why you should not
cache them yourself — is in
[Integrating a downstream service](docs/API.md#integrating-a-downstream-service).

The same question can be asked over gRPC, which is what the forum and chat
services do: `nograph.auth.v1.AuthService/VerifyToken` on `GRPC_PORT`, backed
by the same lookup and the same cache. Beside it, `TokenExists` tells chat
whether an actor ID it is about to store names any token. See
[Verifying over gRPC](docs/API.md#verifying-over-grpc).

---

## Running the service

### With Docker Compose

Postgres, Redis, migrations and the service, in one command:

```sh
cp .env.example .env    # fill in POSTGRES_PASSWORD, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET
docker compose up --build
curl http://127.0.0.1:8080/readyz
```

None of those three values has a default, so Compose stops and names the
missing one rather than starting with a guessable database password.

You will need a [GitHub OAuth app](https://github.com/settings/developers) with
its callback URL set to `<PUBLIC_BASE_URL>/auth/github/callback` — exactly, or
GitHub refuses the redirect.

Google is optional. To offer it too, add a
[Google OAuth client](https://console.cloud.google.com/apis/credentials) with
its authorized redirect URI set to `<PUBLIC_BASE_URL>/auth/google/callback`,
and set `GOOGLE_CLIENT_ID`/`GOOGLE_CLIENT_SECRET` below. Leaving either unset
leaves `/auth/google/*` unmounted entirely, so an existing GitHub-only
deployment is unaffected by their absence.

### From source

```sh
go run ./cmd/server
```

Configuration comes from the environment, with `.env` read at startup if
present. A missing required variable fails startup by name.

| Variable | Required | Default | Notes |
| --- | --- | --- | --- |
| `APP_ENV` | yes | — | |
| `DATABASE_URL` | yes | — | Postgres 13+. |
| `REDIS_URL` | yes | — | Redis 5.0+. Backs rate limiting and the token cache; there is no in-process fallback, so startup fails without it. |
| `GITHUB_CLIENT_ID` | yes | — | From your GitHub OAuth app. |
| `GITHUB_CLIENT_SECRET` | yes | — | |
| `GOOGLE_CLIENT_ID` | no | — | From your Google OAuth client. Both this and `GOOGLE_CLIENT_SECRET` must be set for `/auth/google/*` to be mounted at all. |
| `GOOGLE_CLIENT_SECRET` | no | — | |
| `PORT` | no | `8080` | |
| `GRPC_PORT` | no | `9090` | Internal gRPC surface (`AuthService.VerifyToken`, `AuthService.TokenExists`). Unauthenticated and not rate limited — do not publish it beyond the service network. |
| `METRICS_PORT` | no | _(unset)_ | Where Prometheus reads `/metrics`: requests by route, gRPC calls, rate limiting, the outbox and the token caches (see `internal/metrics`), and Go's own. Unset, no metrics are served. Like `GRPC_PORT`, keep it off any public interface; it must differ from both other ports. |
| `PUBLIC_BASE_URL` | no | `http://127.0.0.1:8080` | Every provider's callback URL is derived from this and must match that provider's OAuth app exactly. Use `127.0.0.1`, not `localhost` — cookies are host-scoped, and mixing the two drops the login state mid-flow. |
| `FIRST_SUPERUSER_GITHUB_EMAIL` | no | — | Grants the whole permission catalogue to the next **new** GitHub-created account with this verified address. Fires once, at account creation. |
| `FIRST_SUPERUSER_GOOGLE_EMAIL` | no | — | Google's counterpart, for accounts created through the Google flow. Independent of the GitHub variable. |
| `SPA_REDIRECT_URL` | no | — | Empty returns the token as JSON. Set it for the handoff flow above. |
| `CORS_ALLOWED_ORIGINS` | no | — | Comma-separated exact origins. Empty disables CORS. |
| `TRUSTED_PROXIES` | no | — | Comma-separated IP addresses and CIDR prefixes of the reverse proxies whose `X-Forwarded-For` is believed. Empty believes no forwarding header, which is right when clients connect directly; behind a proxy it rate limits every anonymous client as one. `X-Real-IP` and `True-Client-IP` are never read. Unlike the numbers here, an entry that cannot be read stops startup. |
| `RATE_LIMIT_RPS` | no | `5` | Per-key budget: per user when authenticated, per IP otherwise. Covers every route except the two probes and `/auth/verify`. |
| `RATE_LIMIT_BURST` | no | `20` | Instantaneous allowance. |
| `VERIFY_RATE_LIMIT_RPS` | no | `2000` | `/auth/verify`'s own budget, independent of the two above. It is unauthenticated by design so it always keys on IP — and that IP is a whole downstream service calling once per inbound request, not one person. Sized as an abuse backstop, not a capacity limit. |
| `VERIFY_RATE_LIMIT_BURST` | no | `4000` | Instantaneous allowance for the same. |
| `AUTH_CACHE_TTL_SECONDS` | no | `60` | How long a token lookup is cached. Revocation does not wait for it. |
| `AMQP_URL` | no | _(unset)_ | RabbitMQ broker to announce token events on, so forum and chat can close a suspended, revoked or deleted token's sockets at once. Unset, nothing is published. An unreachable broker does not stop the service: events wait in the `outbox_events` table. |

Optional variables fall back to their default when unset **or unparsable**, so
a typo in a number is silently the default. `TRUSTED_PROXIES` is the
exception: no default is safe to fall back to, so a typo there stops startup.

### Deploying

The `Dockerfile` produces a static binary in a distroless image (~37 MB,
`nonroot`, no shell). Stamp it so replicas can report their build:

```sh
docker build --build-arg VERSION="$(git rev-parse --short HEAD)" -t nograph-auth .
```

The same `Dockerfile` has a `migrations` stage: the schema migrations in a
`migrate/migrate` image, for a runtime that cannot mount this directory, such
as Kubernetes running it as an init container. Both images run as a numeric,
non-root user, which is what lets Kubernetes' `runAsNonRoot` check them.

```sh
docker build --target migrations -t nograph-auth-migrations .
docker run --rm nograph-auth-migrations -path=/migrations -database "$DATABASE_URL" up
```

[`deploy/build-images.sh`](../../deploy/build-images.sh) builds all six
images (each service and its migrations) for a given architecture, tagged
with the commit they come from.

| Probe | Path | Behaviour |
| --- | --- | --- |
| Liveness | `GET /healthz` | Touches nothing. Stays 200 through a database outage — restarting a replica for that would not help. |
| Readiness | `GET /readyz` | Checks Postgres and Redis separately. 503 means drain this replica, not restart it. |

Replicas are stateless and interchangeable: rate-limit budgets and the token
cache live in Redis, so point every replica at the same Redis and Postgres and
a revocation takes effect everywhere at once. Shutdown drains in-flight
requests on `SIGTERM`. Run it behind something that terminates TLS and appends
the client's address to `X-Forwarded-For`, and list that proxy in
`TRUSTED_PROXIES`: rate limiting keys anonymous requests on the client's
address, and only a trusted proxy's word for it counts.

With `AMQP_URL` set, a suspension, revocation or deletion is also announced
through RabbitMQ, on the `nograph.auth` exchange, so that the forum and chat
services can close the token's open sockets at once instead of on their next
periodic check. The event is written to the `outbox_events` table in the same
transaction as the change and deleted once the broker confirms it, so the
table is normally empty and a broker outage delays events rather than losing
them. Rows that linger there mean the broker is unreachable. Every replica
relays, and they do not send the same event twice at once. The contract is
`proto/nograph/events/v1/token.proto` in the workspace root.

### Granting a moderator

Privilege enters only through the database — there is no endpoint for it:

```sql
INSERT INTO user_permissions (user_id, permission_id)
SELECT u.id, p.id
FROM users u
JOIN oauth_identities oi ON oi.user_id = u.id
CROSS JOIN permissions p
WHERE oi.provider = 'github' AND oi.provider_user_id = '<github numeric id>'
  AND p.name = 'tokens.revoke';
```

That raises the account's ceiling. They must then request the permission when
asking for a token, and their existing tokens are unaffected.

For a Google-created account, the same query works with `oi.provider =
'google'` and the account's Google `sub` claim in place of the GitHub numeric
ID — `oauth_identities` holds both providers side by side.

---

## Contributing

Bug reports, integration questions and patches are all welcome. Start with
**[CONTRIBUTING.md](../../docs/CONTRIBUTING.md)** — it covers the local setup, how the
tests are split, and the few rules that keep this codebase reviewable.

Found a security problem? Please **do not** open a public issue; see
[SECURITY.md](../../docs/SECURITY.md).

## License

[MIT](../../LICENSE).
