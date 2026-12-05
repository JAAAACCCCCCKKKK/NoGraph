"""The `nograph` command."""

from __future__ import annotations

import json
import socket
import sys
from typing import Any
from urllib.parse import urlencode

import click

from . import __version__, config, credentials
from .api import EXIT_UNAVAILABLE, APIError, Client, CLIError
from .app import App, pass_app
from .browser import open_url
from .chat import chat
from .forum import forum
from .inbox import inbox
from .output import clean, done, emit, note, table, when
from .tokens import admin, profile, recovery, token_state, tokens


class Root(click.Group):
    """Reports a CLIError as one line on stderr and exits with its code."""

    def invoke(self, ctx: click.Context) -> Any:
        try:
            return super().invoke(ctx)
        except CLIError as e:
            click.secho(f"error: {e}", fg="red", err=True)
            ctx.exit(e.exit_code)
        except KeyboardInterrupt:
            click.echo("", err=True)
            ctx.exit(130)


@click.group(cls=Root, context_settings={"help_option_names": ["-h", "--help"]})
@click.option(
    "--json", "json_output", is_flag=True, help="Print the services' JSON instead of tables."
)
@click.version_option(__version__, prog_name="nograph")
@click.pass_context
def cli(ctx: click.Context, json_output: bool) -> None:
    """The NoGraph command-line client.

    \b
    Start with:
      nograph status        are the services up?
      nograph login         get a token through your browser
      nograph whoami        who this client is
    """
    if ctx.obj is None:
        ctx.obj = App(json_output)
    else:
        ctx.obj.json = ctx.obj.json or json_output
    ctx.call_on_close(lambda: ctx.obj._client and ctx.obj._client.close())


# ---- config ---------------------------------------------------------------


@cli.group("config")
def config_group() -> None:
    """Where the auth, forum and chat services are."""


@config_group.command("show")
@pass_app
def config_show(app: App) -> None:
    """Show each service's address and where it comes from."""
    cfg = app.cfg
    stored = credentials.get(cfg.url("auth"))
    data = {
        "file": str(config.path()),
        **{key: cfg.url(key.removesuffix("-url")) for key in config.KEYS},
        "token": stored.source if stored else None,
    }

    def human(_: Any) -> None:
        table(
            [(key, cfg.url(key.removesuffix("-url")), cfg.source(key)) for key in config.KEYS],
            ["KEY", "VALUE", "FROM"],
        )
        click.echo(f"\nconfig file: {config.path()}")
        click.echo(f"token:       {stored.source if stored else 'none (run `nograph login`)'}")

    emit(data, human)


@config_group.command("set")
@click.argument("key", type=click.Choice(sorted(config.KEYS)))
@click.argument("value")
@pass_app
def config_set(app: App, key: str, value: str) -> None:
    """Set a service's address, e.g. `nograph config set chat-url https://chat.example`."""
    if not value.startswith(("http://", "https://")):
        raise CLIError("the address must start with http:// or https://")
    stored = dict(app.cfg.stored)
    stored[key] = value.rstrip("/")
    config.save(stored)
    if key == "auth-url":
        note("note: tokens are kept per auth server; run `nograph login` for this one if needed")
    done({key: stored[key]}, f"{key} = {stored[key]}")


@config_group.command("unset")
@click.argument("key", type=click.Choice(sorted(config.KEYS)))
@pass_app
def config_unset(app: App, key: str) -> None:
    """Go back to the default address for a service."""
    stored = dict(app.cfg.stored)
    stored.pop(key, None)
    config.save(stored)
    default = config.DEFAULT_URLS[key.removesuffix("-url")]
    done({key: default}, f"{key} = {default} (default)")


# ---- status -----------------------------------------------------------------


@cli.command()
@pass_app
def status(app: App) -> None:
    """Check that the three services are up and ready."""
    client = app.client()
    rows, data, down = [], {}, False
    for service in config.SERVICES:
        try:
            client.get(service, "/readyz", auth=False)
            state = "ready"
        except APIError as e:
            state, down = f"not ready ({e.status})", True
        except CLIError:
            state, down = "unreachable", True
        rows.append((service, app.cfg.url(service), state))
        data[service] = {"url": app.cfg.url(service), "state": state}
    stored = credentials.get(app.cfg.url("auth"))
    data["token"] = stored.source if stored else None

    def human(_: Any) -> None:
        table(rows, ["SERVICE", "URL", "STATE"])
        click.echo(f"\ntoken: {stored.source if stored else 'none (run `nograph login`)'}")

    emit(data, human)
    if down:
        click.get_current_context().exit(EXIT_UNAVAILABLE)


# ---- login, logout, whoami ---------------------------------------------------


def parse_token(raw: str) -> tuple[str, list[str]]:
    """The token from what was pasted: the bare token, or the JSON the page showed.

    Returns the token and any recovery codes the JSON carried - present only
    when the login created the account.
    """
    raw = raw.strip()
    if raw.startswith("{"):
        try:
            body = json.loads(raw)
        except ValueError as e:
            raise CLIError("that is not the JSON the page showed; paste just the token") from e
        token, codes = body.get("token", ""), body.get("recovery_codes") or []
    else:
        token, codes = raw.strip('"'), []
    if not isinstance(token, str) or not token.startswith("ngp_"):
        raise CLIError("that does not look like a NoGraph token (they start with ngp_)")
    return token, list(codes)


def stdin_is_terminal() -> bool:
    return sys.stdin.isatty()


@cli.command()
@click.option(
    "--provider",
    type=click.Choice(["github", "google"]),
    default="github",
    show_default=True,
    help="Who vouches for you.",
)
@click.option("--name", help="A label for the new token. Default: 'nograph CLI on <this host>'.")
@click.option(
    "--permissions",
    metavar="LIST",
    help="Comma-separated permissions for the new token, e.g. forum.moderate,chat.moderate. "
    "It gets at most what your account holds.",
)
@click.option("--no-browser", is_flag=True, help="Print the address instead of opening it.")
@click.option(
    "--with-token",
    is_flag=True,
    help="Take an existing token instead: piped in, or pasted at the prompt.",
)
@pass_app
def login(
    app: App,
    provider: str,
    name: str | None,
    permissions: str | None,
    no_browser: bool,
    with_token: bool,
) -> None:
    """Get a token through your browser, check it, and keep it.

    A token can only be issued in a browser: auth sends you to GitHub (or
    Google) to approve, then shows the new token once. Paste it here. It is
    kept in your system's credential store.
    """
    auth = app.cfg.url("auth")
    wanted = [p for p in (s.strip() for s in (permissions or "").split(",")) if p]
    if with_token and wanted:
        raise click.UsageError("--permissions applies to a new token, not to --with-token")
    if with_token and stdin_is_terminal():
        # Pasted at a terminal there is no end of input to wait for, and
        # reading to one would sit there silently: the line is the token.
        raw = click.prompt("token", hide_input=True, err=True)
    elif with_token:
        raw = sys.stdin.read()
    else:
        label = name or f"nograph CLI on {socket.gethostname()}"
        query = {"name": label}
        if wanted:
            query["permissions"] = ",".join(wanted)
        url = f"{auth}/auth/{provider}/issue?" + urlencode(query, safe=",")
        if no_browser or not open_url(url):
            note("Open this address in a browser and approve the request:")
        else:
            note("Approve the request in your browser. If none opened, open this address:")
        note(f"  {url}")
        note('The page then shows JSON. Copy the value of "token" (ngp_…) and paste it here.')
        raw = click.prompt("token", hide_input=True, err=True)
    token, codes = parse_token(raw)

    checker = Client(app.cfg, token, app.transport)
    try:
        me = checker.get("auth", "/auth/me")
    except APIError as e:
        if e.status == 401:
            raise CLIError(
                "auth does not recognise that token: check it was copied whole, "
                "or it may have been deleted",
                e.exit_code,
            ) from e
        raise
    finally:
        checker.close()

    where = credentials.put(auth, token)
    message = f"Logged in to {auth} (account {me['id']}). Token kept in the {where}."
    if where != "credential store":
        message = (
            f"Logged in to {auth} (account {me['id']}). No credential store is available, "
            f"so the token is in {where}, readable only by you. Tokens never expire: "
            "keep that file private."
        )
    done({"account": me, "stored_in": where}, message)
    # Auth silently caps a request at what the account holds.
    missing = [p for p in wanted if p not in me.get("token_permissions", [])]
    if missing:
        note(f"Not granted: {', '.join(missing)}. Your account does not hold them; see `whoami`.")
    if codes:
        note("This login created your account. The page also showed recovery codes:")
        note("store them somewhere safe now - they are shown only once, and they are the")
        note("only way to free a token slot if you lose access to every token.")


@cli.command()
@click.option(
    "--delete",
    "delete_remote",
    is_flag=True,
    help="Also delete the token on the server, freeing its slot.",
)
@pass_app
def logout(app: App, delete_remote: bool) -> None:
    """Forget the token kept for this auth server."""
    auth = app.cfg.url("auth")
    deleted = None
    if delete_remote:
        summary = app.own_token()
        if summary is None:
            raise CLIError("auth does not list this token; nothing deleted on the server")
        app.client().delete("auth", f"/auth/tokens/{summary['id']}")
        deleted = summary["id"]
    removed = credentials.delete(auth)
    if removed:
        message = f"Forgot the token for {auth}."
    elif deleted:
        message = "It was not kept here; nothing to forget."
    else:
        message = f"No token was kept for {auth}; nothing to forget."
    if deleted:
        message += f" Deleted it on the server ({deleted})."
    done({"forgotten": removed, "deleted_on_server": deleted}, message)


@cli.command()
@pass_app
def whoami(app: App) -> None:
    """Show this account, this token, and your forum profile."""
    client = app.client()
    me = client.get("auth", "/auth/me")
    summary = app.own_token()
    # The profile is the one part forum may refuse - to a suspended token, or
    # while it is down. Who you are still comes from auth, so say the rest.
    prof, prof_note = None, "(none: `nograph profile set NAME`)"
    try:
        prof = client.get("forum", "/profiles/me")
    except APIError as e:
        if e.status != 404:
            prof_note = f"(unavailable: {e})"
    except CLIError as e:
        prof_note = f"(unavailable: {e})"
    data = {"account": me, "token": summary, "profile": prof}

    def human(_: Any) -> None:
        click.echo(f"actor id:     {summary['id'] if summary else '?'}  (others reach you by this)")
        if summary:
            click.echo(f"token:        {clean(summary['name'])} ({clean(summary['prefix'])}…)")
            click.echo(f"state:        {token_state(summary)}")
            click.echo(f"permissions:  {', '.join(summary.get('permissions') or []) or '(none)'}")
        name = clean(prof["display_name"]) if prof else prof_note
        click.echo(f"display name: {name}")
        click.echo(f"account:      {me['id']}, since {when(me.get('created_at'))}")
        click.echo(f"token slots:  {me['tokens_used']} of {me['max_tokens']} used")

    emit(data, human)


cli.add_command(tokens)
cli.add_command(admin)
cli.add_command(recovery)
cli.add_command(profile)
cli.add_command(forum)
cli.add_command(chat)
cli.add_command(inbox)
