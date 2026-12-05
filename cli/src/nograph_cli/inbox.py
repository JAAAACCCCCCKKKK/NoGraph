"""The notification inbox, and watching it live in step with your other clients."""

from __future__ import annotations

from typing import Any

import click

from . import ws
from .app import App, pass_app
from .output import clean, clock, done, emit, note, table, when
from .sync import Inbox


@click.group()
def inbox() -> None:
    """Your notifications: replies to your threads, and whatever else is sent to you.

    Every terminal window or browser tab is a client of its own; reading a
    notification in one shows as read in all of them.
    """


def entry_rows(entries: list[dict[str, Any]]) -> list[tuple[Any, ...]]:
    return [
        (
            e["id"],
            "" if e.get("read_at") else "●",
            when(e.get("occurred_at")),
            e.get("title"),
            e.get("link") or "-",
        )
        for e in entries
    ]


@inbox.command("list")
@click.option("--unread", is_flag=True, help="Only what you have not read.")
@click.option("--limit", type=click.IntRange(1, 100), help="Entries per page (default 50).")
@click.option("--before", type=int, help="The next_before of the previous page.")
@pass_app
def list_(app: App, unread: bool, limit: int | None, before: int | None) -> None:
    """List your notifications, newest first. ● marks the unread ones."""
    data = app.client().get(
        "chat",
        "/notifications",
        params={"unread": "1" if unread else None, "limit": limit, "before": before},
    )

    def human(d: dict[str, Any]) -> None:
        table(entry_rows(d.get("notifications", [])), ["ID", "", "WHEN", "TITLE", "LINK"])
        click.echo(f"\n{d.get('unread_count')} unread.")
        if d.get("next_before"):
            click.echo(
                f"older: nograph inbox list --before {d['next_before']}"
                + (" --unread" if unread else "")
                + (f" --limit {limit}" if limit else "")
            )

    emit(data, human)


def _state(d: dict[str, Any]) -> str:
    return f"{d.get('unread_count')} unread"


@inbox.command("read")
@click.argument("ids", nargs=-1, type=int, required=True)
@pass_app
def read(app: App, ids: tuple[int, ...]) -> None:
    """Mark notifications read, by ID. Your other clients see it at once."""
    client = app.client()
    state: dict[str, Any] = {}
    for nid in ids:
        state = client.post("chat", f"/notifications/{nid}/read")
    done(state, f"Marked {len(ids)} read; {_state(state)}.")


@inbox.command("read-all")
@pass_app
def read_all(app: App) -> None:
    """Mark every notification read."""
    state = app.client().post("chat", "/notifications/read-all")
    done(state, f"All read; {_state(state)}.")


def arrival_line(e: dict[str, Any]) -> str:
    link = f"  {clean(e['link'])}" if e.get("link") else ""
    body = f" — {clean(e['body'])}" if e.get("body") else ""
    return f"[{clock(e.get('occurred_at'))}] #{e['id']} {clean(e.get('title'))}{body}{link}"


@inbox.command("watch")
@click.option(
    "--show",
    type=click.IntRange(0, 100),
    default=10,
    show_default=True,
    help="How many unread notifications to show on start.",
)
@pass_app
def watch(app: App, show: int) -> None:
    """Follow your inbox live, until Ctrl+C.

    New notifications are printed as they arrive, and reads made in any of
    your other clients are reflected. It follows the inbox's version, so a
    push that arrives late is not taken for news, and one that was missed is
    noticed and caught up on.
    """
    token = app.require_token()
    local = Inbox()

    def load(first: bool) -> None:
        page = app.client().get("chat", "/notifications", params={"limit": 100})
        change = local.load(page)
        if first:
            unread = [e for e in page.get("notifications", []) if not e.get("read_at")]
            for e in reversed(unread[:show]):
                click.echo(arrival_line(e))
            note(f"· {local.unread} unread (version {local.version}); watching (Ctrl+C to stop)")
            return
        for e in sorted(change.arrived, key=lambda e: e["id"]):
            click.echo(arrival_line(e))
        if change.read:
            note(f"· read elsewhere: {', '.join(f'#{i}' for i in sorted(change.read))}")
        note(f"· caught up: {local.unread} unread (version {local.version})")

    def on_open(_sock: Any, _actor: str, reconnected: bool) -> None:
        # The socket is open before the inbox is read, so nothing can fall
        # between the two; pushes that overlap the read are recognised by
        # their version.
        load(first=not reconnected and not local.loaded)

    def on_frame(frame: dict[str, Any]) -> None:
        kind = frame.get("type")
        if kind not in ("notification", "notifications.read"):
            return
        change = local.apply(kind, frame.get("data") or {})
        for e in change.arrived:
            click.echo(arrival_line(e))
        if change.read:
            note(f"· read elsewhere: {', '.join(f'#{i}' for i in sorted(change.read))}")
        if change.resync:
            note("· a push was missed; catching up")
            load(first=False)
        elif change.count_changed:
            note(f"· {local.unread} unread")

    ws.run(app.cfg.url("chat"), token, on_open=on_open, on_frame=on_frame)
