# Security policy

NoGraph's auth service issues the credentials the rest of the platform trusts,
and forum and chat check them on every request and every socket, so a flaw in
one part is often a flaw everywhere downstream. Reports are welcome and taken
seriously.

## Reporting a vulnerability

**Do not open a public issue**, and do not open a pull request with the fix
first: a patch is a public disclosure of the flaw it fixes. Use GitHub's
private reporting instead:

> **Security** tab → **Report a vulnerability**
> ([direct link](https://github.com/JAAAACCCCCCKKKK/NoGraph/security/advisories/new))

That opens a private advisory only the maintainers can see, and it stays
private until a fix is ready to publish.

What helps most, roughly in order:

1. The part involved — auth, forum, chat, authclient or the `nograph`
   client — and the endpoint, WebSocket frame or gRPC method.
2. What you were able to do that you should not have been able to do.
3. The smallest sequence of requests that reproduces it.
4. Which commit or image tag you tested, or, for the client, what
   `nograph --version` prints.

You do not need a proof-of-concept exploit; a clear description of the flaw is
enough to start.

**Never include a real credential in a report.** Anything beginning `ngp_`,
`ngh_` or `ngr_` is live. Redact to the non-secret `prefix`, and if a token was
already exposed, delete it with `DELETE /auth/tokens/{id}`.

## Testing

**Do not test against nograph.cc, or against any instance you do not run.**
That means no scanners, no fuzzing, no load or rate-limit tests, no attempts on
other people's accounts or data, and no test suites or scripted client
sessions pointed at it. The public deployment is a service people use, not a
test bed. The whole platform runs on one machine from the repository's
`docker-compose.yml`: reproduce there, and report what you found.

If you came across a problem on nograph.cc in ordinary use, report it — and
stop there rather than probing further.

## Official releases

Two things are published from this repository, and nothing else is:

- **The client**, on PyPI as [`nograph-cli`](https://pypi.org/p/nograph-cli).
  Every version is uploaded by the repository's `Release CLI` workflow, which
  only a `cli-v*` tag pushed by a repository admin can start; PyPI accepts
  uploads from nothing else.
- **The container images**: `ghcr.io/jaaaacccccckkkk/nograph-auth`,
  `nograph-forum` and `nograph-chat`, and a `-migrations` image beside each,
  for linux/arm64, tagged with the last commit that changed `services/`. The
  repository's `Images` workflow pushes them once CI has passed on `main`; a
  pull request cannot. The maintainer may also push them by hand.

A package or image under any other name or owner — `nograph` on PyPI, an image
on another registry, a fork's build — is not from this project. If you find
one passing itself off as NoGraph, report it the same way as a vulnerability.

## Especially interesting

Findings in these areas are the ones the platform most wants to hear about:

- **Privilege escalation** — any path where a token ends up with a permission
  its account's ceiling does not include, or where a token's powers widen after
  it was minted.
- **Quota bypass** — issuing more tokens than `max_tokens` allows, or clearing
  a revoked token's slot, since revocation depends on that slot staying taken.
- **Moderation bypass** — a revoked or suspended token that still works, on any
  route of any service, including through a stale cache entry or a WebSocket
  that stays open longer than `WS_REVERIFY_SECONDS` after it.
- **Credential exposure** — a token, its hash or a recovery code reaching a
  response body, a log line or a URL, or a user's token reaching any service
  other than the one it was sent to.
- **Cross-account access** — reading, renaming or deleting a token belonging to
  someone else.
- **Hidden content** — learning that a private or direct chat room exists, or
  reading its members or messages, without being in it.
- **Failing open** — forum or chat treating a request as authenticated while
  auth cannot be reached.
- **OAuth flow flaws** — anything that lets a token be issued for an account the
  requester does not control.
- **Terminal injection** — text from the server reaching a terminal through
  the `nograph` client with control or bidirectional formatting characters
  intact.

## Known and intentional

These look like findings and are not. Reporting them is fine, but the answer
will be a link back here:

- **`POST /auth/verify` is unauthenticated and distinguishes its errors.** The
  caller already has to hold a SHA-256 hash to ask anything, and a service
  needs to tell "no such token" from "suspended". The reasoning is in
  [API.md](../services/auth/docs/API.md#post-authverify--resolve-a-token-hash-for-another-service).
- **Tokens never expire.** The quota, not a clock, bounds credentials here.
- **A revoked token cannot be deleted by its owner.** That is what makes a ban
  durable rather than a speed bump.
- **`tokens.immune` cannot be overridden by any permission.** No override
  exists by design; clearing it means editing the database.
- **The browser-only guard on `/auth/{provider}/issue`** (every mounted
  provider, not just GitHub) is a usability guard, not a security control.
  CSRF protection is the state cookie checked at the callback.
- **The gRPC ports are for the services' private network.** Auth's is
  unauthenticated, forum's and chat's ask only for the shared
  `INTERNAL_GRPC_SECRET`, and none of them is rate limited. The compose file
  publishes only the HTTP ports; a gRPC port reachable from outside is a
  deployment mistake, not a flaw in the code.
- **The client keeps its token on disk where there is no credential store.**
  `nograph` uses the operating system's credential store, and only where there
  is none falls back to a `credentials.json` readable by its owner alone —
  and says so when it does.

## Scope

This policy covers the code in this repository: the three services,
authclient, the `nograph` client — including the `nograph-cli` package on
PyPI — and the deployment manifests under `deploy/` as written. A
misconfigured deployment of it — an exposed Postgres, a `.env` committed to a
downstream repo, a missing TLS terminator — belongs to whoever runs that
instance.

## Supported versions

The services and authclient have no tagged releases. Fixes land on `main`; if
you run them, track `main` and rebuild.

The client is released to PyPI as `nograph-cli`, and fixes go out in a new
version: upgrade with `uv tool upgrade nograph-cli` or
`pipx upgrade nograph-cli`. Only the newest version is supported.
