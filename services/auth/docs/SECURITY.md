# Security policy

NoGraph-Auth issues and validates the credentials the rest of the platform
trusts, so a flaw here is a flaw everywhere downstream. Reports are welcome and
taken seriously.

## Reporting a vulnerability

**Do not open a public issue.** Use GitHub's private reporting instead:

> **Security** tab → **Report a vulnerability**
> ([direct link](https://github.com/JAAAACCCCCCKKKK/nograph-auth/security/advisories/new))

That opens a private advisory only the maintainers can see, and it stays
private until a fix is ready to publish.

What helps most, roughly in order:

1. The endpoint and HTTP method involved.
2. What you were able to do that you should not have been able to do.
3. The smallest sequence of requests that reproduces it.
4. Which commit or image tag you tested.

You do not need a proof-of-concept exploit; a clear description of the flaw is
enough to start.

**Never include a real credential in a report.** Anything beginning `ngp_`,
`ngh_` or `ngr_` is live. Redact to the non-secret `prefix`, and if a token was
already exposed, delete it with `DELETE /auth/tokens/{id}`.

## Especially interesting

Findings in these areas are the ones this service most wants to hear about:

- **Privilege escalation** — any path where a token ends up with a permission
  its account's ceiling does not include, or where a token's powers widen after
  it was minted.
- **Quota bypass** — issuing more tokens than `max_tokens` allows, or clearing
  a revoked token's slot, since revocation depends on that slot staying taken.
- **Moderation bypass** — a revoked or suspended token that still works, on any
  route, including through a stale cache entry.
- **Credential exposure** — a token hash, plaintext, or recovery code reaching
  a response body, a log line, or a URL.
- **Cross-account access** — reading, renaming or deleting a token belonging to
  someone else.
- **OAuth flow flaws** — anything that lets a token be issued for an account the
  requester does not control.

## Known and intentional

These look like findings and are not. Reporting them is fine, but the answer
will be a link back here:

- **`POST /auth/verify` is unauthenticated and distinguishes its errors.** The
  caller already has to hold a SHA-256 hash to ask anything, and a service
  needs to tell "no such token" from "suspended". The reasoning is in
  [API.md](API.md#post-authverify--resolve-a-token-hash-for-another-service).
- **Tokens never expire.** The quota, not a clock, bounds credentials here.
- **A revoked token cannot be deleted by its owner.** That is what makes a ban
  durable rather than a speed bump.
- **`tokens.immune` cannot be overridden by any permission.** No override
  exists by design; clearing it means editing the database.
- **The browser-only guard on `/auth/{provider}/issue`** (every mounted
  provider, not just GitHub) is a usability guard, not a security control.
  CSRF protection is the state cookie checked at the callback.

## Scope

This policy covers the code in this repository. A misconfigured deployment of
it — an exposed Postgres, a `.env` committed to a downstream repo, a missing
TLS terminator — belongs to whoever runs that instance.

## Supported versions

This project has not cut a tagged release yet. Fixes land on `master`; if you
run it, track `master` and rebuild.
