# NoGraph-Auth API reference

The single source of truth for the HTTP surface of **NoGraph-Auth**, the
authentication microservice for the NoGraph platform. Every endpoint, request
body, and response shape lives here; nothing else in the repo restates them.

Base URL defaults to `PUBLIC_BASE_URL`. See [README.md](../README.md) for
configuration, deployment and operations.

`internal/api/routes_doc_test.go` walks the live router and fails if a mounted
route is missing from this file, so a new endpoint cannot ship undocumented.

---

## Contents

- [What this service does](#what-this-service-does)
- [Conventions](#conventions)
- [Shared response objects](#shared-response-objects)
- [Suspension](#suspension)
- [Endpoints](#endpoints)
- [Integrating a downstream service](#integrating-a-downstream-service)
- [Verifying over gRPC](#verifying-over-grpc)
- [Rules worth knowing before integrating](#rules-worth-knowing-before-integrating)

---

## What this service does

NoGraph-Auth issues and manages credentials, and answers one question for the
rest of the platform: **who is calling, and what may they do?**

It owns three things and nothing else:

1. **Issuing tokens** through an OAuth flow against a configured identity
   provider — GitHub, and optionally Google; see
   [`GET /auth/github/issue`](#get-authgithubissue--request-a-token) and
   [`GET /auth/google/issue`](#get-authgoogleissue--request-a-token-via-google). That
   flow is the only way a token is ever created, whichever provider handles
   it.
2. **Token lifecycle** — listing, renaming, deleting, revoking, suspending, and
   recovery when every credential is lost.
3. **Resolving a token for another service**, via
   [`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service).

It deliberately owns **no** product data. There is no profile, no content, no
social graph. An account here is a UUID, a token quota, and a set of recovery
code hashes — who it belongs to is knowable only through its linked provider
identity. Anything a user *does* belongs to a different service, which calls
`/auth/verify` to find out whose request it is holding.

Two audiences use this API, and they use different halves of it:

| You are | You want |
| --- | --- |
| A **user** or their client (SPA, CLI, script) | Get a token, then manage your own tokens |
| Another **service** in the platform | [`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service), and nothing else |

---

## Conventions

**Authentication** is a bearer token, and only that — there is no session, no
cookie, and no login. Tokens never expire; revocation is the only thing that
stops one working.

```
Authorization: Bearer ngp_<43 url-safe base64 chars>
```

There is no cookie fallback. If an `Authorization` header is present it is
parsed and a failure is final — an empty or malformed header will not fall
through to anything else.

**Errors** all share one shape, whatever the status:

```json
{ "error": "a valid API token is required" }
```

**401 is deliberately opaque.** Unknown, revoked, and orphaned-user tokens all
return the same body, with a `WWW-Authenticate: Bearer realm="nograph-auth"`
header. Do not parse it to distinguish cases; the distinction is withheld on
purpose.

[`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service)
is the one deliberate exception, and it is not a contradiction: there the
caller is a service asking about *somebody else's* credential rather than
presenting its own, so it needs to tell "no such token" from "on hold".

**403 vs 404.** A 403 means "you are authenticated and this is refused"
(missing permission, **suspended token**, protected token, quota exhausted). A
404 on a token route means "not found, not yours, or not in a deletable state"
— deliberately indistinguishable, so token IDs cannot be enumerated.

**Rate limiting.** Every route except the two probes and `/auth/verify` shares
a token-bucket budget, keyed by authenticated user where one is known and by IP
otherwise. Exceeding it is a **429** with a `Retry-After` header. Budgets come
from `RATE_LIMIT_RPS` and `RATE_LIMIT_BURST` and the state lives in Redis, so
scaling out does not multiply what one caller may spend.

[`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service)
has a **separate budget of its own**, `VERIFY_RATE_LIMIT_RPS` /
`VERIFY_RATE_LIMIT_BURST`, defaulting to **2000 rps with a burst of 4000**. It
is the one route serving other services rather than people: it is
unauthenticated by design, so it always keys on IP — and that IP is a whole
downstream service, one address fronting every end user it has. Metering it
against a human-sized budget would throttle a service by how popular it is
rather than by anything any caller did. The two budgets are independent in both
directions, so verify traffic cannot exhaust the user-facing routes on the same
address either.

**Credential prefixes** are distinct so the three can never be confused:

| Prefix | What it is | Where it appears |
| --- | --- | --- |
| `ngp_` | API token | `Authorization` header |
| `ngh_` | Single-use SPA handoff code | `POST /auth/exchange` |
| `ngr_` | Single-use recovery code | `POST /auth/recovery/*` |

They are `ng…` rather than `nga…` because they name the NoGraph platform whose
credentials they are, not the service that mints them. They are a wire format
and do not change when this service is renamed.

---

## Shared response objects

### `TokenResponse`

The only time a token's plaintext is ever transmitted.

| Field | Type | Notes |
| --- | --- | --- |
| `token` | string | Full secret, `ngp_…`. Stored only as a hash — never retrievable again. |
| `token_type` | string | Always `"Bearer"`. |
| `prefix` | string | First 12 chars, non-secret, for display. |
| `permissions` | string[] | What the token **actually** got. May be shorter than requested. |
| `recovery_codes` | string[] | Present **only** in the response that creates an account. Omitted otherwise. |
| `warning` | string | Human-readable "save this now" caveat. |

### `TokenSummary`

Non-secret metadata. Deliberately a separate type from the token model so a
hash can never leak through it.

| Field | Type | Notes |
| --- | --- | --- |
| `id` | uuid | Use this in delete/revoke paths. |
| `name` | string | User-chosen label, changeable via [`/rename`](#post-authtokenstokenidrename--rename-your-own-token). Untrusted text — escape on display. |
| `prefix` | string | e.g. `ngp_A1b2C3d4`. |
| `created_at` | timestamp | |
| `last_used_at` | timestamp \| null | Best-effort; null until first use. Advanced by any authenticated request and by a successful [`/auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service). Written off the request path in batches, so it lags real use by up to a second and is not a precise clock. |
| `suspended` | bool | `true` means the token still authenticates but is refused on privileged routes. Revoking also sets it. |
| `revoked_at` | timestamp \| null | Non-null means revoked. Still consumes quota. |
| `permissions` | string[] | `[]` for an ordinary token. |

### Permissions

| Name | Effect |
| --- | --- |
| *(empty set)* | Not a lesser token. Reads its own account and manages its owner's tokens. |
| `tokens.revoke` | May revoke, suspend, and unsuspend **any** user's token. |
| `tokens.immune` | Grants its holder nothing. Marks the token as unrevokable and unsuspendable by anyone else. |
| `forum.moderate` | Not checked here. The forum service reads it from verify and lets the token create boards, pin and lock threads, and edit or delete any post. |
| `chat.moderate` | Not checked here. The chat service reads it from verify and lets the token delete any message and remove any room member. |

A **suspended** token keeps every permission listed above but may not exercise
any of them: suspension is checked separately, after the permission is. See
[Suspension](#suspension).

---

## Suspension

Two levels of moderation exist, and they are not the same tool.

**Revocation** is the door: a revoked token does not authenticate at all, and
every request with it gets the opaque 401. It is permanent, the row keeps
consuming its owner's quota, and it cannot be deleted or unsuspended through
the API.

**Suspension** is narrower and reversible. A suspended token **still
authenticates**. Its owner can still:

- `GET /auth/me`
- `GET /auth/tokens`
- `DELETE /auth/tokens/{tokenID}` — including the suspended token itself

What it loses is every privileged route, which answers **403**
`this token is suspended and may not be used for this`: the moderation group
(`/revoke`, `/suspend`, `/unsuspend`) and `/rename`. Any future route that is
more than reading or tidying up one's own account — exporting, acting on other
services — belongs behind the same gate.

Note where `/rename` falls and why. Deleting a token is housekeeping and stays
open; editing one is a power and does not. The dividing line is not "does this
touch my own account" but "is this more than seeing my situation and freeing my
own quota".

The routes a suspended caller keeps are deliberate: someone who is held has to
be able to see *that* they are held, and `suspended` in their token listing is
where they find out. Being locked out with no visible reason is the failure
mode this avoids.

**Suspension is not a ban.** A suspended user can delete the token and mint a
replacement, which frees the quota slot and lifts the hold. That is intended —
suspension withdraws what a *token* may do, not a user's ability to manage
their own account. Revocation is the tool for a hold nobody can shrug off, and
revoking sets `suspended` as well, so a revoked token is never merely
un-usable.

---

## Endpoints

| Method & path | Auth | Purpose |
| --- | --- | --- |
| [`GET /`](#get---service-card) | — | Service card |
| [`GET /healthz`](#get-healthz--liveness) | — | Liveness probe |
| [`GET /readyz`](#get-readyz--readiness) | — | Readiness probe |
| [`GET /docs`](#get-docs--this-document) | — | This document |
| [`GET /auth/github/issue`](#get-authgithubissue--request-a-token) | — | Request a token via GitHub |
| [`GET /auth/github/callback`](#get-authgithubcallback--issuance-completes) | — | GitHub issuance completes |
| [`GET /auth/google/issue`](#get-authgoogleissue--request-a-token-via-google) | — | Request a token via Google, if configured |
| [`GET /auth/google/callback`](#get-authgooglecallback--issuance-completes) | — | Google issuance completes, if configured |
| [`POST /auth/exchange`](#post-authexchange--trade-a-handoff-code-for-a-token) | — | Trade a handoff code |
| [`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service) | — | Resolve a token hash |
| [`GET /auth/me`](#get-authme--this-account-and-this-token) | token | Account + this token |
| [`GET /auth/tokens`](#get-authtokens--list-your-own-tokens) | token | List your own |
| [`DELETE /auth/tokens/{tokenID}`](#delete-authtokenstokenid--delete-your-own-token) | token | Delete your own |
| [`POST /auth/tokens/{tokenID}/rename`](#post-authtokenstokenidrename--rename-your-own-token) | token | Rename your own |
| [`POST /auth/tokens/{tokenID}/revoke`](#post-authtokenstokenidrevoke--revoke-any-users-token) | `tokens.revoke` | Revoke anyone's |
| [`POST /auth/tokens/{tokenID}/suspend`](#post-authtokenstokenidsuspend--suspend-any-users-token) | `tokens.revoke` | Suspend anyone's |
| [`POST /auth/tokens/{tokenID}/unsuspend`](#post-authtokenstokenidunsuspend--lift-a-suspension) | `tokens.revoke` | Lift a suspension |
| [`POST /auth/recovery/tokens`](#post-authrecoverytokens--list-tokens-with-a-recovery-code) | recovery code | List when locked out |
| [`POST /auth/recovery/tokens/{tokenID}/delete`](#post-authrecoverytokenstokeniddelete--spend-a-code-to-free-a-slot) | recovery code | Free a quota slot |

---

### `GET /` — service card

Names the service and points at the two things a newcomer needs. Touches no
dependency.

**200**
```json
{
  "status": "ok",
  "name": "nograph-auth",
  "version": "1a2b3c4",
  "auth": "/auth/{provider}/issue",
  "doc": "/docs"
}
```

`version` is stamped at build time and reads `"dev"` in an unstamped build. It
is the same value the two probes report.

---

### `GET /healthz` — liveness

Is this process serving? Performs **no I/O**: it does not touch Postgres or
Redis, and answers during a dependency outage exactly as it does normally.

That is the point. Liveness failure means "restart me", and restarting a
replica because its database is unreachable turns a recoverable outage into a
crash loop across every replica at once. Point your orchestrator's *liveness*
probe here and its *readiness* probe at [`/readyz`](#get-readyz--readiness).

**Not rate limited.** A throttled probe is indistinguishable from a dead
process, so a traffic spike could otherwise get healthy replicas restarted.

**200**
```json
{ "status": "ok", "version": "1a2b3c4" }
```

---

### `GET /readyz` — readiness

Can this replica do useful work right now? Checks Postgres and Redis, each with
a 2-second timeout, and reports them separately — the two have entirely
different fixes, and one boolean would not say which broke.

A **503** means take this replica out of the load balancer, not restart it.

| Status | Meaning |
| --- | --- |
| **200** | `"status": "ready"`, every check `"ok"` |
| **503** | `"status": "not ready"`, at least one check `"failed"` |

```json
{
  "status": "ready",
  "version": "1a2b3c4",
  "checks": { "database": "ok", "redis": "ok" }
}
```

Checks report only `ok` or `failed`. The underlying error goes to the service
log and never into this body: the endpoint is unauthenticated, and driver
errors name hosts, ports and sometimes credentials.

**Not rate limited**, for the same reason as `/healthz`. Results are cached for
one second so that exemption cannot be turned into an unmetered flood of
database pings; a probe interval of a second or more still gets a fresh answer
essentially every time.

---

### `GET /docs` — this document

Serves this reference. The content is embedded in the binary at build time, so
it matches the running version exactly and cannot be missing at runtime.

The representation is negotiated on `Accept`:

| `Accept` contains | Response |
| --- | --- |
| `text/html` | Rendered HTML page, self-contained (no external CSS, fonts, or scripts) |
| anything else | `text/markdown; charset=utf-8` — byte-identical to `docs/API.md` |

```sh
curl http://127.0.0.1:8080/docs                          # markdown source
curl -H 'Accept: text/html' http://127.0.0.1:8080/docs   # rendered page
```

Responses carry a content-derived `ETag` and honour `If-None-Match` with a
**304**. `Vary: Accept` is set, so a cache in front of this cannot serve one
representation to a client that asked for the other.

| Status | Body |
| --- | --- |
| **200** | The document, in the negotiated form |
| **304** | Empty, when `If-None-Match` matches |

---

### `GET /auth/github/issue` — request a token

Public. **This is the only way a token is ever created** — there is no
authenticated "create another token" endpoint, so holding a token is never
sufficient to mint one. Redirects the browser to GitHub.

This is one of potentially several identity providers mounted at
`/auth/{provider}/issue` and `/auth/{provider}/callback` — GitHub is always
available; [Google](#get-authgoogleissue--request-a-token-via-google) is
mounted alongside it when configured. Every provider goes through the exact
same anonymous-token logic below: one round trip, no session, and nothing
persisted beyond a stable per-provider identifier. A route for a provider
that is not configured does not exist — **404**, not an error naming the
missing configuration.

**Must be opened as a top-level browser navigation.** The response is a redirect
to a consent page only a browser can render, so a `fetch`/XHR call or an API
client is refused with a 400 explaining why, rather than being left with an
opaque redirect or a CORS error. The check is on fetch metadata — it needs
`Sec-Fetch-Mode: navigate` with `Sec-Fetch-Dest: document`, and a request
sending no fetch metadata at all is refused too. It is a usability guard, not a
security control: CSRF protection is the state cookie verified at the callback.

| Query param | Required | Notes |
| --- | --- | --- |
| `name` | no | Token label, ≤255 chars. Defaults to `"API token"`. |
| `permissions` | no | Comma-separated names to **request**, e.g. `tokens.revoke`. Silently capped by the account's ceiling. |

Both are stored in a short-lived `HttpOnly` state cookie scoped to `/auth`, so
neither leaves this origin.

| Status | Body |
| --- | --- |
| **307** | Redirect to `github.com/login/oauth/authorize`. |
| **400** | `name is too long` · `This endpoint starts an OAuth redirect flow and cannot be called via fetch/XHR.` · `Open this URL in a browser. The flow redirects to the provider's consent page, which an API client cannot render.` |
| **500** | `could not start token issuance` |

---

### `GET /auth/github/callback` — issuance completes

Public. GitHub redirects here; not called directly. Requires the state cookie
set by `/auth/github/issue`, which is consumed whatever the outcome.

Query params are supplied by GitHub: `code`, `state`, and `error` when consent
was declined.

Two outcomes, selected by whether `SPA_REDIRECT_URL` is configured:

- **Unset** (curl / Postman / apifox) → **200** with a `TokenResponse`.
- **Set** (SPA) → **302** to `<SPA_REDIRECT_URL>?handoff=ngh_…`. No secret is in
  that URL; the handoff is traded at `POST /auth/exchange`.

The token is returned in a body rather than a redirect on purpose: a redirect
could only carry the secret in a query string or fragment, and those land in
access logs, browser history, and `Referer` headers.

| Status | Body |
| --- | --- |
| **200** | `TokenResponse` |
| **302** | Redirect to the SPA, carrying a handoff code |
| **400** | `token request expired, please try again` · `invalid OAuth state` · `GitHub authorization was denied` · `missing authorization code` |
| **403** | `token quota reached: delete an existing token, or contact an administrator if yours were revoked` |
| **502** | `could not reach GitHub to issue a token` |
| **500** | `could not issue a token` |

---

### `GET /auth/google/issue` — request a token via Google

Public, and **only mounted when `GOOGLE_CLIENT_ID` and `GOOGLE_CLIENT_SECRET`
are both set** — otherwise this path is a plain 404, as if the route did not
exist. Where present, it behaves exactly like
[`GET /auth/github/issue`](#get-authgithubissue--request-a-token): same query
params (`name`, `permissions`), same state-cookie mechanism, same
browser-navigation requirement, same response shape at the callback. The only
differences are provider-specific:

- Redirects to `accounts.google.com` rather than `github.com`.
- Requests the `openid` scope unconditionally — Google's stable account
  identifier is only available through its OpenID Connect userinfo endpoint,
  which requires it — plus `email` when `FIRST_SUPERUSER_GOOGLE_EMAIL` is
  configured.

| Status | Body |
| --- | --- |
| **307** | Redirect to `accounts.google.com/o/oauth2/auth` |
| **400** | Same messages as the GitHub route, see above |
| **404** | Not mounted: Google credentials are not configured |
| **500** | `could not start token issuance` |

---

### `GET /auth/google/callback` — issuance completes

Public, mounted only alongside `/auth/google/issue`. Behaves exactly like
[`GET /auth/github/callback`](#get-authgithubcallback--issuance-completes):
same two outcomes depending on `SPA_REDIRECT_URL`, same reasoning for
returning the token in a body rather than a redirect. The only differences are
the messages that name the provider:

| Status | Body |
| --- | --- |
| **200** | `TokenResponse` |
| **302** | Redirect to the SPA, carrying a handoff code |
| **400** | `token request expired, please try again` · `invalid OAuth state` · `Google authorization was denied` · `missing authorization code` |
| **403** | `token quota reached: delete an existing token, or contact an administrator if yours were revoked` |
| **404** | Not mounted: Google credentials are not configured |
| **502** | `could not reach Google to issue a token` |
| **500** | `could not issue a token` |

---

### `POST /auth/exchange` — trade a handoff code for a token

Public, and **must stay public** — the SPA has no token yet when it calls this.

**Request**
```json
{ "handoff": "ngh_..." }
```

Single use, enforced by a conditional `UPDATE`: two concurrent exchanges of one
code both run it, and exactly one wins. Codes expire after one minute.

| Status | Body |
| --- | --- |
| **200** | `TokenResponse` |
| **400** | `invalid request body` |
| **401** | `invalid or expired handoff code` — same body for unknown, already used, and expired |
| **403** | quota exhausted (see above) |
| **500** | `could not issue a token` |

---

### `POST /auth/verify` — resolve a token hash for another service

Public. Answers whether a token hash names a real token, and what that token
may do. **This is the endpoint the rest of the platform integrates against** —
see [Integrating a downstream service](#integrating-a-downstream-service) for
the full recipe.

```json
{ "hash": "<hex sha256 of the token>" }
```

**Send the hash, never the token.** The calling service hashes what it was
presented with and asks about the digest, so the secret stops at that service's
boundary. Case is normalised, so either casing of the hex is accepted.

**`id` is the token's ID, not the user's**, and it is the identifier to key
your own records on. Authorization here hangs off the token rather than the
account, so two tokens belonging to one person are two different actors with
different powers — collapsing them to a user ID would silently widen both.

Unlike every other endpoint, the three failure modes are distinguished on
purpose: a service needs to tell "no such token" from "this one is on hold" to
decide whether to reject a request outright or tell its user their access is
suspended. Nothing leaks by doing so, because possessing the hash is already
the hard part — it is a SHA-256 digest, not reversible and not enumerable.

The **403** carries the same body as the 200, with `"usable": false`, so a
refusing service can still name the actor in a log or an audit trail.

No credential is required to call this. A caller must already hold a hash to
ask about one, so demanding a token would mean every downstream service needed
one of its own before it could check anybody else's.

**Answers are cached**, so a service calling this per request mostly costs no
database queries at all. Moderation reaches the cache immediately, so a
revocation, suspension or deletion shows up on the very next call rather than
after a TTL — the one thing that lags is an edit made directly in the database,
which no endpoint here promises to notice.

**401s are cached too**, and unlike the rest they never expire. A hash that
matches no token cannot come to match one later: tokens are only ever minted
from 32 bytes of fresh randomness, so nobody can arrange for a future token to
hash to a digest they asked about earlier. That makes a repeat unknown hash
cheaper than a live one — which is the point, because a flood of unknown hashes
is the one thing about this endpoint an anonymous caller fully controls. The
cache holding them is bounded, in process, and never consulted for anything but
"this hash names nothing", so a suspended or revoked token — which does exist,
and is a **403** — is never answered from it.

**A successful verify updates the token's `last_used_at`**, exactly as
presenting it on any authenticated route does — resolving a token on a
service's behalf is that token being used, and without it a credential reaching
the world only through this endpoint would read as dormant forever. A refused
call records nothing: a token that was rejected was not used, and a caller
holding no valid hash is answered before anything is recorded.

That write does not happen on the request path. Uses are buffered and written
in batches roughly once a second, so calling this per request does not put a
database write on your critical path, and a token resolved five hundred times a
second costs one `UPDATE` rather than five hundred. The cost is that
`last_used_at` lags by up to a second, which is what "best-effort" above means.

**This endpoint has its own rate-limit budget**, separate from the shared one
every other route draws on: `VERIFY_RATE_LIMIT_RPS` /
`VERIFY_RATE_LIMIT_BURST`, **2000 rps with a burst of 4000** by default, keyed
by IP as an abuse backstop rather than as a capacity limit. Per-request
verification is meant to fit inside that comfortably — see
[Integrating a downstream service](#integrating-a-downstream-service).

| Status | Body |
| --- | --- |
| **200** | `{ "id": "…", "usable": true, "permissions": ["tokens.revoke"] }` |
| **400** | `invalid request body` · `hash must be a hex-encoded SHA-256 digest of the token` |
| **401** | `no token matches this hash` — nothing has this hash |
| **403** | `{ "id": "…", "usable": false, "permissions": [] }` — it exists, but is suspended or revoked |
| **429** | `rate limit exceeded, retry later`, with `Retry-After` — verify's own budget, not the shared one |
| **500** | `could not verify token` |

---

### `GET /auth/me` — this account and this token

Requires a token. Confirms a token works and shows the quota, including revoked
tokens still holding slots — which is how a moderated user discovers why they
cannot get another.

**200**
```json
{
  "id": "24ebefaf-beac-45d4-b694-4f4500ef72f1",
  "created_at": "2026-08-15T06:37:55.498Z",
  "max_tokens": 5,
  "tokens_used": 2,
  "token_permissions": [],
  "account_permissions": ["tokens.revoke"]
}
```

| Field | Notes |
| --- | --- |
| `tokens_used` | Counts **revoked** tokens too. |
| `token_permissions` | What the presenting token may do. |
| `account_permissions` | The ceiling — what a *future* token could request via `?permissions=`. |

| Status | Body |
| --- | --- |
| **200** | as above |
| **401** | `a valid API token is required` |
| **500** | `could not load account` |

---

### `GET /auth/tokens` — list your own tokens

Requires a token. No permission needed — this is a general power. Newest first.

**200**
```json
{
  "tokens": [
    {
      "id": "…", "name": "laptop", "prefix": "ngp_A1b2C3d4",
      "created_at": "…", "last_used_at": null, "revoked_at": null,
      "permissions": []
    }
  ],
  "max_tokens": 5
}
```

Revoked tokens **are** included, and must be: they still consume quota, so
hiding them would leave a user blocked with no visible reason.

| Status | Body |
| --- | --- |
| **200** | as above |
| **401** | `a valid API token is required` |
| **500** | `could not list tokens` |

---

### `DELETE /auth/tokens/{tokenID}` — delete your own token

Requires a token. No permission needed. A **hard delete** — this is what frees
a quota slot.

**Only unrevoked tokens can be deleted.** A revoked token is a moderation
tombstone its owner cannot clear; being able to would hand back the quota slot
the revocation took and undo the ban.

A **suspended** token is still deletable, and this route is deliberately not
behind the suspension gate — see [Suspension](#suspension).

| Status | Body |
| --- | --- |
| **200** | `{ "message": "Token deleted" }` |
| **400** | `invalid token id` |
| **401** | `a valid API token is required` |
| **404** | `token not found` — also returned for someone else's token, and for an already-revoked one |
| **500** | `could not delete token` |

---

### `POST /auth/tokens/{tokenID}/rename` — rename your own token

Requires a token. No permission needed, but the caller's own token must not be
suspended — renaming is a power, not housekeeping, so this route sits behind
the suspension gate that `DELETE` deliberately does not. See
[Suspension](#suspension).

```json
{ "new_name": "laptop" }
```

**Only your own tokens.** There is no cross-user form of this and no permission
that unlocks one; renaming someone else's token is not a refused operation but
an absent one. The target must also be neither revoked nor suspended.

The name is trimmed before it is stored, and the stored form is echoed back —
it is not necessarily the string you sent. A name that is empty or only
whitespace is rejected rather than replaced with a default: an explicit rename
to nothing is a mistake worth reporting.

The name is a display label and nothing else. No permission, quota or liveness
decision reads it, and renaming does not disturb the token itself — the secret,
its permissions and its `created_at` are all untouched, and it keeps working
across the rename.

| Status | Body |
| --- | --- |
| **200** | `{ "message": "Token renamed", "name": "laptop" }` |
| **400** | `invalid token id` · `invalid request body` · `new_name is required` · `name is too long` |
| **401** | `a valid API token is required` |
| **403** | `this token is suspended and may not be used for this` |
| **404** | `token not found` — also returned for someone else's token, and for a revoked or suspended one |
| **500** | `could not rename token` |

---

### `POST /auth/tokens/{tokenID}/revoke` — revoke any user's token

Requires a token carrying **`tokens.revoke`**. No request body.

Revocation is a soft delete and is not reversible through the API. The row
stays, keeps consuming its owner's quota, and cannot be deleted by them — so
revoking a user's tokens up to their `max_tokens` is a durable ban rather than
a speed bump. Undoing one means editing the database.

Unlike every other token route this is **not** scoped to the caller's own
tokens; acting across users is the entire purpose.

A target carrying `tokens.immune` is refused, and no permission overrides that.

| Status | Body |
| --- | --- |
| **200** | `{ "message": "Token revoked" }` |
| **400** | `invalid token id` |
| **401** | `a valid API token is required` |
| **403** | `this token does not carry the tokens.revoke permission` · `this token is suspended and may not be used for this` · `this token carries tokens.immune and cannot be revoked` |
| **404** | `token not found or already revoked` |
| **429** | `rate limit exceeded, retry later`, with `Retry-After` |
| **500** | `could not revoke token` |

---

### `POST /auth/tokens/{tokenID}/suspend` — suspend any user's token

Requires a token carrying **`tokens.revoke`**. No request body.

Suspension is revocation's reversible sibling, and a narrower one. The target
keeps authenticating and keeps managing its own account; what it loses is every
privileged route, which starts answering 403. See [Suspension](#suspension) for
exactly what stays reachable and why.
[`/unsuspend`](#post-authtokenstokenidunsuspend--lift-a-suspension) puts it
straight back. Reach for this when a token should stop *doing things* now and
the decision to ban can wait.

Like revoke, this is not scoped to the caller's own tokens, and a target
carrying `tokens.immune` is refused — otherwise suspension would be a way
around that protection.

An already-revoked token is a 404 here: revocation has already suspended it,
and there is nothing further to do.

A suspended token cannot suspend anything itself — this route is behind the
same gate it applies, so lifting your own suspension takes another moderator.

| Status | Body |
| --- | --- |
| **200** | `{ "message": "Token suspended" }` |
| **400** | `invalid token id` |
| **401** | `a valid API token is required` |
| **403** | `this token does not carry the tokens.revoke permission` · `this token is suspended and may not be used for this` · `this token carries tokens.immune and cannot be suspended` |
| **404** | `token not found, already suspended, or revoked` |
| **429** | `rate limit exceeded, retry later`, with `Retry-After` |
| **500** | `could not suspend token` |

---

### `POST /auth/tokens/{tokenID}/unsuspend` — lift a suspension

Requires a token carrying **`tokens.revoke`**. No request body.

The token regains its privileged routes from the next request; the auth cache
entry is dropped rather than left to expire, so there is no lag.

**This is not a way to undo a revocation.** Revoking sets `suspended` as well,
but a revoked token is a 404 here — `revoked_at` still holds it out, and
clearing the suspension flag alone would report a success for a credential
that stays permanently dead. Revocation remains undoable only in the database.

No immunity check applies: `tokens.immune` protects a token from being taken
away, and this only gives one back.

| Status | Body |
| --- | --- |
| **200** | `{ "message": "Token unsuspended" }` |
| **400** | `invalid token id` |
| **401** | `a valid API token is required` |
| **403** | `this token does not carry the tokens.revoke permission` · `this token is suspended and may not be used for this` |
| **404** | `token not found, not suspended, or revoked` |
| **429** | `rate limit exceeded, retry later`, with `Retry-After` |
| **500** | `could not unsuspend token` |

---

### `POST /auth/recovery/tokens` — list tokens with a recovery code

**Public by necessity.** Recovery exists for a caller holding no usable token,
so requiring one would defeat it.

Use when every live token is lost *and* the quota is full, leaving no way to be
issued another.

**Request**
```json
{ "recovery_code": "ngr_..." }
```

**Does not spend the code** — you need this list to choose what to delete, and
charging a code per look would strand you with codes you cannot use.

**200**
```json
{
  "tokens": [ /* TokenSummary[] */ ],
  "max_tokens": 5,
  "recovery_codes_left": 10,
  "deleting_one_frees_up": "Deleting an unrevoked token frees a quota slot so a new token can be issued."
}
```

| Status | Body |
| --- | --- |
| **200** | as above |
| **400** | `invalid request body` |
| **401** | `invalid or already used recovery code` — identical for malformed, unknown, and spent |
| **500** | `could not list tokens` |

---

### `POST /auth/recovery/tokens/{tokenID}/delete` — spend a code to free a slot

Public. Deletes one unrevoked token and **consumes the recovery code**.

**Request**
```json
{ "recovery_code": "ngr_..." }
```

The lookup, delete and consumption share one transaction with the account row
locked, so two concurrent uses of one code cannot both delete a token. A
rejected target rolls back without costing you a code.

Revoked tokens are out of reach here for the same reason as
`DELETE /auth/tokens/{tokenID}`.

**200**
```json
{
  "message": "Token deleted. A quota slot is now free; request a new token from the provider.",
  "recovery_codes_left": 9
}
```

| Status | Body |
| --- | --- |
| **200** | as above |
| **400** | `invalid request body` · `invalid token id` |
| **401** | `invalid or already used recovery code` |
| **404** | `token not found, already revoked, or not yours` |

---

## Integrating a downstream service

Another NoGraph service receives `Authorization: Bearer ngp_…` from its own
users and needs to know who is calling. That is one endpoint,
[`POST /auth/verify`](#post-authverify--resolve-a-token-hash-for-another-service),
and five rules.

**1. Hash the token; never forward it.** The plaintext stops at your boundary.

```go
sum := sha256.Sum256([]byte(presentedToken))
body := map[string]string{"hash": hex.EncodeToString(sum[:])}
```

**2. Map the answers to distinct behaviours.** They are distinguished on
purpose, and collapsing them throws away the reason a user is being refused:

| Response | Meaning | What your service should do |
| --- | --- | --- |
| **200** `usable: true` | Live token | Serve the request as `id` |
| **403** `usable: false` | Real token, suspended or revoked | Refuse, and say the access is on hold — the user can act on that |
| **401** | No token has this hash | Refuse as unauthenticated |
| **400** | Not a well-formed SHA-256 hex digest | Your bug, not the caller's |
| **429** | You are over verify's budget | Fail closed, but answer **503**, not 401 — see rule 5 |

**3. Key your records on the returned `id`, which is the token's ID, not the
user's.** Authorization here hangs off the token: one person's two tokens are
two actors with different powers. Storing a user ID instead would silently
widen both to the union of their permissions.

**4. Do not cache the answer yourself.** This service already caches it, and
moderation invalidates that cache immediately — a revocation takes effect on
your very next call. A local TTL of your own would reintroduce exactly the lag
the shared cache exists to avoid, and would keep a banned token working against
your service after it had stopped working everywhere else.

**5. Call it once per inbound request, and size against verify's own budget.**
`VERIFY_RATE_LIMIT_RPS` / `VERIFY_RATE_LIMIT_BURST` default to **2000 rps with
a burst of 4000**, deliberately far above what a single service should need,
and deliberately separate from the budget the user-facing routes share — so
verifying per request does not throttle you, and does not spend anyone else's
budget either. Two things still to know:

- **The bucket is your service's IP, not your users.** A 429 here says your
  *service* is over budget; no individual end user can put you there on their
  own. If you and a sibling service share an egress IP or a NAT, you share the
  bucket — talk to whoever runs this service before assuming the ceiling is
  the problem.
- **Treat a 429 as an outage, not an authentication failure.** It means this
  service declined to answer, so you learned nothing about the token. Fail
  closed and return **503**, exactly as you would for a timeout — a 401 would
  tell a legitimate user their credential is bad when it is not.

Failure handling generally: this service being unreachable is not the same as a
token being invalid. Fail closed — refuse the request — but answer with a 503
from your own service rather than a 401, so the outage is legible as an outage.

---

## Verifying over gRPC

The same question, for services that would rather hold one multiplexed
connection than make an HTTP request per inbound call. It listens on
`GRPC_PORT` (default `9090`) and is what the forum and chat services use.

```proto
service AuthService {
  rpc VerifyToken(VerifyTokenRequest) returns (VerifyTokenResponse);
  rpc TokenExists(TokenExistsRequest) returns (TokenExistsResponse);
}

message VerifyTokenRequest  { string hash = 1; }
message VerifyTokenResponse {
  string id = 1;
  bool usable = 2;
  repeated string permissions = 3;
}

message TokenExistsRequest  { string id = 1; }
message TokenExistsResponse { bool exists = 1; }
```

Fully qualified: `nograph.auth.v1.AuthService/VerifyToken`. The contract lives
in `proto/nograph/auth/v1/auth.proto` at the root of the NoGraph workspace.

It is the same lookup as `POST /auth/verify` — one implementation behind both
transports, sharing the answer cache, the miss cache and the record of last
use — so everything said above about hashing and not caching applies
unchanged. Only the encoding of the outcome differs:

| `POST /auth/verify` | `VerifyToken` | Meaning |
| --- | --- | --- |
| `200` | `OK`, `usable: true` | Live token. |
| `403` | `OK`, `usable: false` | Suspended or revoked. Still names the actor. |
| `401` | `NOT_FOUND` | No token has this hash. |
| `400` | `INVALID_ARGUMENT` | Not a hex SHA-256 digest. |
| `500` | `INTERNAL` | The lookup failed. Treat as an outage. |

A suspended token is an `OK` rather than `PERMISSION_DENIED` so that its ID
arrives in the ordinary response instead of in error details. **Check `usable`
— an `OK` alone does not mean the token may be served.**

`TokenExists` answers a different question: does a token with this ID exist
at all, live, suspended or revoked? Chat asks it before storing an ID someone
typed as a room member or a direct room's peer, so that a mistyped or deleted
actor is refused rather than kept as a member nobody is. It has no HTTP twin
and no cache, as it is asked only when a membership is being made.

| `TokenExists` | Meaning |
| --- | --- |
| `OK`, `exists: true` | A token has this ID, whatever its state. |
| `OK`, `exists: false` | None does: never issued, or deleted. |
| `INVALID_ARGUMENT` | `id` is not a UUID. |
| `INTERNAL` | The lookup failed. Treat as an outage, never as "no". |

Two things the HTTP route has that this does not: a rate limit, and CORS. The
listener is unauthenticated for the reason verify always is, and with no limit
in front of it, it must stay on the internal network. The standard
`grpc.health.v1.Health` service is registered alongside for probes.

---

## Rules worth knowing before integrating

**Tokens are quota-bound, not time-bound.** `max_tokens` (default 5) caps how
many token rows an account may own. The count **includes revoked tokens**, which
is what makes revocation a durable ban. Free a slot by deleting a live token.

**A token's permissions are fixed when it is minted** and never widen under it.
`?permissions=` is a *request*, intersected with the account's ceiling in SQL;
anything above is silently dropped, and the granted set is reported back in
`TokenResponse.permissions`.

**Permissions are granted only in the database.** There is no endpoint that
widens an account's ceiling. The single exception is the first-superuser
bootstrap (`FIRST_SUPERUSER_GITHUB_EMAIL`, and `FIRST_SUPERUSER_GOOGLE_EMAIL`
for the Google flow), which fires once per provider, when an account is
*created* through that provider, for a verified matching address. The two
variables are independent — each fires only for its own provider's accounts.

**Recovery codes are shown exactly once**, ten per account, at creation. They
are stored as hashes and are never reissued, so ten is the total number of times
an account can be recovered.

**This service stores no personal data.** The `users` table holds a UUID, a
quota and recovery code hashes — no name, no email, not even from the OAuth
provider. Identity is `(provider, provider_user_id)` and lives in a separate
table. A downstream service that needs a display name must obtain it from the
user, not from here.
