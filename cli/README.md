# nograph — the NoGraph command-line client

The default frontend for NoGraph. Everything the platform offers - tokens,
the forum, chat, the notification inbox - from a terminal, over the same
public REST and WebSocket interfaces any other client uses. Nothing here
relies on more than the services' READMEs promise, so it doubles as a worked
example for writing a client of your own.

Each terminal window you run it in is a client of its own. Two windows logged
in with the same token are two clients of one actor: a notification read in
one shows as read in the other.

## Install

Needs Python 3.11 or newer. The package is `nograph-cli`; the command it
installs is `nograph`.

```sh
uv tool install nograph-cli  # or: pipx install nograph-cli
nograph --help
```

From a checkout of the repository, `uv tool install ./cli` installs the code
in front of you, and `uv run --directory cli nograph --help` runs it in place.

## Getting started

```sh
nograph status               # are auth, forum and chat up?
nograph login                # opens your browser; paste the token it shows
nograph whoami               # your actor ID, token, and display name
nograph profile set Alice    # the name others see
```

A token can only be issued in a browser: `login` opens auth's page, you
approve with GitHub (or `--provider google`), and the page shows JSON once.
Paste the value of `"token"`. If that login created your account, the page
also shows recovery codes - save them, they are shown only once.

A token's permissions are fixed when it is issued, and `login` asks for none.
To create boards, moderate, or suspend tokens, log in with them:
`nograph login --permissions forum.moderate,chat.moderate,tokens.revoke`. A
token gets at most what your account holds; `whoami` shows both.

The client talks to the public deployment by default: `https://auth.nograph.cc`,
`https://forum.nograph.cc` and `https://chat.nograph.cc`. Point it elsewhere
with `nograph config set auth-url https://…` (and `forum-url`, `chat-url`), or
with `NOGRAPH_AUTH_URL` and friends. A local stack started from the
repository's `docker-compose.yml` is at `http://127.0.0.1:8080`, `8081` and
`8082` - use 127.0.0.1, not localhost, or auth's OAuth callback will not match.

## Commands

| | |
| --- | --- |
| `status` | Readiness of the three services, and where the token comes from |
| `login` · `logout [--delete]` · `whoami` | Get, forget (and optionally delete) and inspect your token |
| `config show` · `set` · `unset` | Service addresses |
| `profile show [ACTOR]` · `profile set NAME` | Display names |
| `tokens list` · `rename` · `delete` | Your account's tokens |
| `admin suspend` · `unsuspend` · `revoke` | Moderation; needs `tokens.revoke` |
| `recovery list` · `recovery delete` | Free a token slot with a recovery code |
| `forum boards` · `threads BOARD` · `read THREAD` | Read the forum (no login needed) |
| `forum post` · `reply` · `edit-post` · `delete-post` | Write to it |
| `forum edit-thread` · `delete-thread` · `board-create` | Retitle, pin, lock, delete; create boards (`forum.moderate`) |
| `forum watch board SLUG` · `forum watch thread ID` | Follow a board or a thread live |
| `chat rooms [--public]` · `create` · `show` · `join` · `leave` · `dm ACTOR` | Rooms |
| `chat members` · `add` · `remove` | Members |
| `chat history` · `send` · `edit` · `delete` | Messages |
| `chat attach ROOM` | Talk in a room live: messages arrive as they are sent, lines you type are sent |
| `inbox list [--unread]` · `read ID…` · `read-all` | Your notifications |
| `inbox watch` | Follow your inbox live, in step with your other clients |

`nograph COMMAND --help` explains each one. A `ROOM` may be a room ID, a
unique prefix of one, or the exact name of a room you are in or that is
public. Post and message bodies are an argument, `-` for stdin, or - when
left out in a terminal - your editor.

## Live commands

`forum watch`, `chat attach` and `inbox watch` hold a WebSocket open until you
press Ctrl+C. If the connection drops they reconnect, with a pause that grows
to 30 seconds, and catch up over REST: `chat attach` prints the messages that
arrived meanwhile, and `inbox watch` reloads the inbox. If the server closes
the connection because the token was deleted, suspended or revoked, they stop
and say so.

`inbox watch` follows the inbox's version, as the chat service's README
(`services/chat/README.md` in the NoGraph repository) describes in "Keeping
clients in step": a push that arrives late is not taken
for news, and a missed one is noticed and caught up on.

## Scripting

`--json` (before the command: `nograph --json chat rooms`) prints the
services' JSON unchanged, on stdout; remarks go to stderr. Exit codes:

| Code | Meaning |
| --- | --- |
| 0 | Done |
| 1 | The request failed: bad input, not found, a conflict, a server error |
| 2 | The command line was wrong |
| 3 | Not authenticated: no token, or one the server does not know |
| 4 | Forbidden: a suspended or revoked token, or a missing permission |
| 5 | Unavailable: a service cannot be reached, or auth cannot |

`NOGRAPH_TOKEN` overrides the stored token, which is what a script or CI job
should use. `nograph login --with-token < file` stores one non-interactively.

## Security

- **Your token is kept in the operating system's credential store** - Windows
  Credential Manager, the macOS Keychain, the Linux Secret Service - under the
  auth server's address. Where there is none, it goes to `credentials.json` in
  the config directory, readable only by you, and `login` says so. NoGraph
  tokens never expire, so treat that file like a password.
  `NOGRAPH_KEYRING=0` skips the credential store.
- **Text from the server is shown inert.** Messages, titles, names and token
  labels are typed by other people, and a terminal acts on control
  characters. Everything printed for a person has control and bidirectional
  formatting characters removed first; `--json` output is exact.
- **The token travels in the `Authorization` header only**, never in a URL,
  on REST and WebSocket alike.

## Development

```sh
cd cli
uv sync                      # creates .venv with the dev tools
uv run pytest                # unit tests, plus live tests against a local WebSocket server
uv run ruff check . && uv run ruff format --check .
```

The tests need no running services: HTTP goes to an in-process fake, and the
live commands talk to a WebSocket server the tests start. To try the client
against a local stack, start the root `docker-compose.yml`, set
`NOGRAPH_AUTH_URL=http://127.0.0.1:8080` (and `NOGRAPH_FORUM_URL`,
`NOGRAPH_CHAT_URL` on 8081 and 8082), and log in.

### Releasing

The version lives in `pyproject.toml` alone. To publish to PyPI, raise it,
merge, and push a tag named after it:

```sh
git tag cli-v0.2.0 && git push origin cli-v0.2.0
```

The `Release CLI` workflow checks that the tag is on `main` and names the
version, runs the lint and the tests, builds the sdist and the wheel, and
uploads them through PyPI's trusted publishing - no token is stored anywhere.
Only a repository admin can push a `cli-v*` tag, and PyPI accepts an upload
only from that workflow's `pypi` environment, which admits nothing but those
tags.
