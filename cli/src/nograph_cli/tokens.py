"""Tokens, moderation, recovery and the display name."""

from __future__ import annotations

import sys
from typing import Any

import click

from .api import APIError, Client, CLIError
from .app import App, pass_app
from .output import clean, done, emit, note, table, when

# ---- tokens -----------------------------------------------------------------


def token_state(t: dict[str, Any]) -> str:
    """active, suspended or revoked: a revoked token is suspended too, for good."""
    if t.get("revoked_at"):
        return "revoked"
    return "suspended" if t.get("suspended") else "active"


def token_rows(listing: dict[str, Any], current_prefix: str | None) -> list[tuple[Any, ...]]:
    rows = []
    for t in listing.get("tokens", []):
        state = token_state(t)
        mark = "*" if current_prefix and t.get("prefix") == current_prefix else ""
        rows.append(
            (
                mark,
                t["id"],
                t.get("name"),
                t.get("prefix"),
                state,
                ",".join(t.get("permissions") or []) or "-",
                when(t.get("created_at")),
                when(t.get("last_used_at")),
            )
        )
    return rows


TOKEN_HEADERS = ["", "ID", "NAME", "PREFIX", "STATE", "PERMISSIONS", "CREATED", "LAST USED"]


@click.group()
def tokens() -> None:
    """Your account's tokens. Each one is a separate identity on forum and chat."""


@tokens.command("list")
@pass_app
def tokens_list(app: App) -> None:
    """List the account's tokens, revoked ones included (they still use a slot)."""
    listing = app.client().get("auth", "/auth/tokens")
    current = (app.token() or "")[:12]

    def human(data: dict[str, Any]) -> None:
        table(token_rows(data, current), TOKEN_HEADERS)
        used = len(data.get("tokens", []))
        click.echo(
            f"\n{used} of {data.get('max_tokens')} slots used. * is the token this client uses."
        )

    emit(listing, human)


@tokens.command("rename")
@click.argument("token_id")
@click.argument("name")
@pass_app
def tokens_rename(app: App, token_id: str, name: str) -> None:
    """Give one of your tokens a new label."""
    resp = app.client().post("auth", f"/auth/tokens/{token_id}/rename", json={"new_name": name})
    done(resp, f"Renamed {token_id} to {clean(resp.get('name', name))}.")


@tokens.command("delete")
@click.argument("token_id")
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def tokens_delete(app: App, token_id: str, yes: bool) -> None:
    """Delete one of your tokens for good, freeing its slot.

    Forum and chat forget it too: its profile, its room memberships and its
    notifications go. What it wrote stays.
    """
    summary = app.own_token()
    if summary and summary["id"] == token_id:
        note("warning: that is the token this client uses; it will stop working.")
    if not yes:
        click.confirm(f"Delete token {token_id}? This cannot be undone", abort=True, err=True)
    resp = app.client().delete("auth", f"/auth/tokens/{token_id}")
    done(resp, f"Deleted token {token_id}.")


# ---- admin ------------------------------------------------------------------


@click.group()
def admin() -> None:
    """Moderate any user's token. Needs a token with tokens.revoke."""


def _moderate(app: App, token_id: str, action: str, past: str) -> None:
    resp = app.client().post("auth", f"/auth/tokens/{token_id}/{action}")
    done(resp, f"{past} {token_id}.")


@admin.command("suspend")
@click.argument("token_id")
@pass_app
def admin_suspend(app: App, token_id: str) -> None:
    """Suspend a token: it still authenticates but may not act. Its sockets close."""
    _moderate(app, token_id, "suspend", "Suspended")


@admin.command("unsuspend")
@click.argument("token_id")
@pass_app
def admin_unsuspend(app: App, token_id: str) -> None:
    """Lift a suspension."""
    _moderate(app, token_id, "unsuspend", "Lifted the suspension of")


@admin.command("revoke")
@click.argument("token_id")
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def admin_revoke(app: App, token_id: str, yes: bool) -> None:
    """Revoke a token for good. It keeps its slot, so its owner cannot simply replace it."""
    if not yes:
        click.confirm(f"Revoke token {token_id}? This cannot be undone", abort=True, err=True)
    _moderate(app, token_id, "revoke", "Revoked")


# ---- recovery ---------------------------------------------------------------


@click.group()
def recovery() -> None:
    """Use a recovery code when you have lost every token and need a free slot."""


def _code() -> str:
    """The recovery code: typed at a hidden prompt, or piped in.

    A hidden prompt reads the terminal, not stdin, so a piped code would be
    ignored and the command would wait on the keyboard. Read the pipe instead.
    """
    if sys.stdin.isatty():
        code = click.prompt("recovery code", hide_input=True, err=True)
    else:
        code = sys.stdin.readline()
    code = code.strip()
    if not code:
        raise CLIError("no recovery code given")
    return code


@recovery.command("list")
@pass_app
def recovery_list(app: App) -> None:
    """List the account's tokens using a recovery code. Does not spend the code."""
    client = Client(app.cfg, None, app.transport)
    try:
        listing = client.post(
            "auth", "/auth/recovery/tokens", json={"recovery_code": _code()}, auth=False
        )
    finally:
        client.close()

    def human(data: dict[str, Any]) -> None:
        table(token_rows(data, None), TOKEN_HEADERS)
        click.echo(f"\nRecovery codes left: {data.get('recovery_codes_left')}.")

    emit(listing, human)


@recovery.command("delete")
@click.argument("token_id")
@pass_app
def recovery_delete(app: App, token_id: str) -> None:
    """Delete a token using a recovery code, which spends the code."""
    client = Client(app.cfg, None, app.transport)
    try:
        resp = client.post(
            "auth",
            f"/auth/recovery/tokens/{token_id}/delete",
            json={"recovery_code": _code()},
            auth=False,
        )
    finally:
        client.close()
    done(resp, f"Deleted token {token_id}. Run `nograph login` to get a new one.")


# ---- profile ----------------------------------------------------------------


@click.group()
def profile() -> None:
    """Your display name on the forum, shown in chat too."""


def _show_profile(data: dict[str, Any]) -> None:
    click.echo(f"actor id:     {data.get('actor_id')}")
    click.echo(f"display name: {clean(data.get('display_name'))}")
    online = data.get("online")
    if online is not None:
        click.echo(f"online:       {'yes' if online else 'no'}")


@profile.command("show")
@click.argument("actor_id", required=False)
@pass_app
def profile_show(app: App, actor_id: str | None) -> None:
    """Show your profile, or someone else's by actor ID."""
    path = f"/profiles/{actor_id}" if actor_id else "/profiles/me"
    try:
        data = app.client().get("forum", path)
    except APIError as e:
        if e.status == 404 and not actor_id:
            # Said once, in this client's words: the forum's own message is
            # written for whoever calls its API.
            raise CLIError(
                "you have no profile yet: `nograph profile set NAME`", e.exit_code
            ) from e
        raise
    emit(data, _show_profile)


@profile.command("set")
@click.argument("display_name")
@pass_app
def profile_set(app: App, display_name: str) -> None:
    """Choose your display name: 2-40 letters or digits, unique ignoring case."""
    data = app.client().put("forum", "/profiles/me", json={"display_name": display_name})
    done(data, f"You are now {clean(data.get('display_name'))}.")
