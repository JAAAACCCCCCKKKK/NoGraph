"""Rooms, members and messages, and talking in a room live."""

from __future__ import annotations

import _thread
import shlex
import threading
from typing import Any

import click

from . import ws
from .api import APIError, CLIError
from .app import App, pass_app, read_body
from .output import clean, clock, done, emit, enable_terminal_sequences, is_tty, note, table, when

UUID_LEN = 36


@click.group()
def chat() -> None:
    """Rooms, members and messages. Everything here needs a login.

    A ROOM argument is a room ID, a unique prefix of one (8 characters are
    plenty), or the exact name of a room you are in or that is public.
    """


# ---- rooms ------------------------------------------------------------------


def room_label(r: dict[str, Any]) -> str:
    if r.get("kind") == "direct":
        return f"(direct with {r.get('peer_id', '?')[:8]})"
    return clean(r.get("name"))


def resolve_room(app: App, ref: str) -> str:
    """The room ID a ROOM argument names."""
    if len(ref) == UUID_LEN:
        return ref
    client = app.client()
    rooms = {r["id"]: r for r in client.get("chat", "/rooms").get("rooms", [])}
    for r in client.get("chat", "/rooms/public").get("rooms", []):
        rooms.setdefault(r["id"], r)

    by_prefix = [rid for rid in rooms if rid.startswith(ref.lower())] if len(ref) >= 4 else []
    by_name = [rid for rid, r in rooms.items() if r.get("name", "").lower() == ref.lower()]
    matches = list(dict.fromkeys(by_prefix + by_name))
    if len(matches) == 1:
        return matches[0]
    if not matches:
        raise CLIError(f"no room of yours, and no public room, matches {ref!r}")
    listed = ", ".join(f"{rid[:8]} {room_label(rooms[rid])}" for rid in matches[:5])
    raise CLIError(f"{ref!r} matches more than one room: {listed}")


ROOM_HEADERS = ["ID", "NAME", "KIND", "YOUR ROLE", "THREAD", "CREATED"]


def room_rows(rooms: list[dict[str, Any]]) -> list[tuple[Any, ...]]:
    return [
        (
            r["id"],
            room_label(r),
            r.get("kind"),
            r.get("role") or "-",
            r.get("thread_id") or "-",
            when(r.get("created_at")),
        )
        for r in rooms
    ]


@chat.command("rooms")
@click.option("--public", "public", is_flag=True, help="Public rooms anyone may join, not yours.")
@click.option("--thread", "thread_id", help="With --public: the room attached to a forum thread.")
@pass_app
def rooms(app: App, public: bool, thread_id: str | None) -> None:
    """List the rooms you are in, or the public ones."""
    if public:
        data = app.client().get("chat", "/rooms/public", params={"thread_id": thread_id})
    else:
        data = app.client().get("chat", "/rooms")
    emit(data, lambda d: table(room_rows(d.get("rooms", [])), ROOM_HEADERS))


@chat.command("create")
@click.argument("name")
@click.option("--private", is_flag=True, help="Unlisted; you add members yourself.")
@click.option("--thread", "thread_id", help="Attach the room to a forum thread.")
@pass_app
def create(app: App, name: str, private: bool, thread_id: str | None) -> None:
    """Create a room. You become its owner."""
    body: dict[str, Any] = {"name": name, "kind": "private" if private else "public"}
    if thread_id:
        body["thread_id"] = thread_id
    data = app.client().post("chat", "/rooms", json=body)
    done(data, f"Created room {data['id']}.")


@chat.command("show")
@click.argument("room")
@pass_app
def show(app: App, room: str) -> None:
    """Show a room."""
    data = app.client().get("chat", f"/rooms/{resolve_room(app, room)}")
    emit(data, lambda d: table(room_rows([d]), ROOM_HEADERS))


@chat.command("join")
@click.argument("room")
@pass_app
def join(app: App, room: str) -> None:
    """Join a public room."""
    data = app.client().post("chat", f"/rooms/{resolve_room(app, room)}/join")
    done(data, f"Joined {room_label(data)} ({data['id']}).")


@chat.command("leave")
@click.argument("room")
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def leave(app: App, room: str, yes: bool) -> None:
    """Leave a room. Direct rooms cannot be left.

    A room you own is left with no owner, for good, so you are asked first.
    """
    room_id = resolve_room(app, room)
    client = app.client()
    if not yes and client.get("chat", f"/rooms/{room_id}").get("role") == "owner":
        click.confirm(
            "You own this room. Leaving leaves it with no owner, for good: nobody can add "
            "members again, and only a chat moderator can remove them. Leave anyway?",
            abort=True,
            err=True,
        )
    client.post("chat", f"/rooms/{room_id}/leave")
    done({"left": room_id}, f"Left {room_id}.")


@chat.command("dm")
@click.argument("actor_id")
@pass_app
def dm(app: App, actor_id: str) -> None:
    """Open the direct room with someone, by their actor ID (see `nograph whoami`)."""
    data = app.client().post("chat", "/dms", json={"actor_id": actor_id})
    done(data, f"Direct room {data['id']}. Talk with: nograph chat attach {data['id'][:8]}")


# ---- members ----------------------------------------------------------------


@chat.command("members")
@click.argument("room")
@pass_app
def members(app: App, room: str) -> None:
    """List a room's members, with their display names and whether they are online."""
    data = app.client().get("chat", f"/rooms/{resolve_room(app, room)}/members")

    def online(m: dict[str, Any]) -> str:
        return "-" if m.get("online") is None else ("yes" if m["online"] else "no")

    emit(
        data,
        lambda d: table(
            [
                (
                    m["actor_id"],
                    clean(m.get("display_name")) or "-",
                    m.get("role"),
                    online(m),
                    when(m.get("joined_at")),
                )
                for m in d.get("members", [])
            ],
            ["ACTOR ID", "NAME", "ROLE", "ONLINE", "JOINED"],
        ),
    )


@chat.command("add")
@click.argument("room")
@click.argument("actor_id")
@pass_app
def add(app: App, room: str, actor_id: str) -> None:
    """Add someone to a room you own, private or public."""
    room_id = resolve_room(app, room)
    app.client().post("chat", f"/rooms/{room_id}/members", json={"actor_id": actor_id})
    done({"room_id": room_id, "added": actor_id}, f"Added {actor_id}.")


@chat.command("remove")
@click.argument("room")
@click.argument("actor_id")
@pass_app
def remove(app: App, room: str, actor_id: str) -> None:
    """Remove someone from a room (owner, or chat.moderate)."""
    room_id = resolve_room(app, room)
    app.client().delete("chat", f"/rooms/{room_id}/members/{actor_id}")
    done({"room_id": room_id, "removed": actor_id}, f"Removed {actor_id}.")


# ---- messages ---------------------------------------------------------------


def names_in(app: App, room_id: str) -> dict[str, str]:
    """Actor ID -> display name for a room's members; empty if they cannot be listed."""
    try:
        listing = app.client().get("chat", f"/rooms/{room_id}/members")
    except APIError:
        return {}
    return {
        m["actor_id"]: clean(m.get("display_name"))
        for m in listing.get("members", [])
        if m.get("display_name")
    }


def who(names: dict[str, str], actor_id: str) -> str:
    return names.get(actor_id) or f"({actor_id[:8]})"


def message_line(m: dict[str, Any], names: dict[str, str]) -> str:
    stamp = clock(m.get("created_at"))
    if m.get("deleted"):
        return f"[{stamp}] {who(names, m['author_id'])}: [deleted]  #{m['id']}"
    edited = " (edited)" if m.get("edited_at") else ""
    return f"[{stamp}] {who(names, m['author_id'])}: {clean(m.get('body'))}{edited}  #{m['id']}"


@chat.command("history")
@click.argument("room")
@click.option("--limit", type=click.IntRange(1, 100), default=30, show_default=True)
@click.option("--before", type=int, help="Show messages older than this message ID.")
@pass_app
def history(app: App, room: str, limit: int, before: int | None) -> None:
    """Show a room's recent messages, oldest at the top."""
    room_id = resolve_room(app, room)
    data = app.client().get(
        "chat", f"/rooms/{room_id}/messages", params={"limit": limit, "before": before}
    )

    def human(d: dict[str, Any]) -> None:
        names = names_in(app, room_id)
        for m in reversed(d.get("messages", [])):
            click.echo(message_line(m, names))
        if d.get("next_before"):
            click.echo(
                f"\nolder: nograph chat history {shlex.quote(room)} --before {d['next_before']}"
                + (f" --limit {limit}" if limit else "")
            )

    emit(data, human)


@chat.command("send")
@click.argument("room")
@click.argument("body", required=False)
@pass_app
def send(app: App, room: str, body: str | None) -> None:
    """Send a message. "-" reads stdin; omitted opens an editor."""
    room_id = resolve_room(app, room)
    data = app.client().post(
        "chat", f"/rooms/{room_id}/messages", json={"body": read_body(body, "message")}
    )
    done(data, f"Sent #{data['id']}.")


@chat.command("edit")
@click.argument("message_id", type=int)
@click.argument("body", required=False)
@pass_app
def edit(app: App, message_id: int, body: str | None) -> None:
    """Rewrite one of your messages."""
    data = app.client().patch(
        "chat", f"/messages/{message_id}", json={"body": read_body(body, "message")}
    )
    done(data, f"Edited #{data['id']}.")


@chat.command("delete")
@click.argument("message_id", type=int)
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def delete(app: App, message_id: int, yes: bool) -> None:
    """Delete a message (author, or chat.moderate). It stays as a placeholder."""
    if not yes:
        click.confirm(f"Delete message #{message_id}?", abort=True, err=True)
    app.client().delete("chat", f"/messages/{message_id}")
    done({"deleted": message_id}, f"Deleted #{message_id}.")


# ---- attach -----------------------------------------------------------------


class RoomView:
    """What `chat attach` knows about the room, shared by its two threads."""

    def __init__(self, app: App, room_id: str):
        self.app = app
        self.room_id = room_id
        self.names = names_in(app, room_id)
        self.last_seen = 0
        self.lock = threading.Lock()

    def show(self, m: dict[str, Any]) -> None:
        with self.lock:
            if m["id"] <= self.last_seen:
                return
            self.last_seen = m["id"]
        click.echo(message_line(m, self.names))

    def catch_up(self, limit: int) -> None:
        """Print what arrived since the last message seen, at most limit of the newest."""
        page = self.app.client().get(
            "chat", f"/rooms/{self.room_id}/messages", params={"limit": limit}
        )
        for m in reversed(page.get("messages", [])):
            if m["id"] > self.last_seen:
                self.show(m)

    def on_frame(self, frame: dict[str, Any]) -> None:
        kind, data = frame.get("type"), frame.get("data") or {}
        # The socket carries every room the actor is in; keep this one's.
        # Frames with no room - notifications - are the actor's own.
        if data.get("room_id") not in (None, self.room_id):
            return
        if kind == "message.created":
            self.show(data)
        elif kind == "message.updated":
            click.echo(
                f"  ✎ #{data['id']} {who(self.names, data['author_id'])}: {clean(data.get('body'))}"
            )
        elif kind == "message.deleted":
            click.echo(f"  ✗ #{data['id']} deleted")
        elif kind == "member.joined":
            self.names = names_in(self.app, self.room_id)
            click.secho(f"  → {who(self.names, data['actor_id'])} joined", dim=True)
        elif kind == "member.left":
            click.secho(f"  ← {who(self.names, data['actor_id'])} left", dim=True)
        elif kind == "room.thread_deleted":
            title = clean(data.get("title")) or data.get("thread_id")
            click.secho(
                f"  ⚠ the forum thread {title!r} this room was attached to was deleted;"
                " the room stays",
                dim=True,
            )
        elif kind == "notification":
            n = data.get("notification") or {}
            click.secho(
                f"  ✉ {clean(n.get('title'))} ({data.get('unread_count')} unread)", dim=True
            )
        elif kind == "error":
            click.secho(f"  error: {clean(data.get('message'))}", fg="red")


@chat.command("attach")
@click.argument("room")
@click.option(
    "--history",
    "backlog",
    type=click.IntRange(0, 100),
    default=20,
    show_default=True,
    help="How many earlier messages to show first.",
)
@pass_app
def attach(app: App, room: str, backlog: int) -> None:
    """Talk in a room live: see messages as they arrive, type to send.

    Lines you type are sent as messages. /who lists the members, /quit (or
    Ctrl+C) leaves. If the connection drops it reconnects and shows what was
    missed.
    """
    token = app.require_token()
    room_id = resolve_room(app, room)
    info = app.client().get("chat", f"/rooms/{room_id}")
    view = RoomView(app, room_id)
    failure: list[BaseException] = []
    tty = is_tty()
    if tty:
        enable_terminal_sequences()

    click.secho(f"── {room_label(info)} ({room_id}) ── type to send, /quit to leave", bold=True)
    if backlog:
        view.catch_up(backlog)

    def on_open(_sock: Any, _actor: str, reconnected: bool) -> None:
        if reconnected:
            note("· reconnected")
            view.catch_up(100)

    def listen() -> None:
        try:
            ws.run(app.cfg.url("chat"), token, on_open=on_open, on_frame=view.on_frame)
        except BaseException as e:
            failure.append(e)
            _thread.interrupt_main()

    threading.Thread(target=listen, daemon=True).start()

    try:
        while True:
            try:
                line = input()
            except EOFError:
                break
            if tty:
                # The line just typed is reprinted, formatted, when the
                # server sends it back; erase the raw one.
                click.echo("\x1b[1A\x1b[2K", nl=False)
            text = line.strip()
            if not text:
                continue
            if text in ("/quit", "/q", "/exit"):
                break
            if text == "/who":
                view.names = names_in(app, room_id)
                click.echo("  in the room: " + (", ".join(view.names.values()) or "(no names set)"))
                continue
            try:
                app.client().post("chat", f"/rooms/{room_id}/messages", json={"body": text})
            except CLIError as e:
                click.secho(f"  not sent: {e}", fg="red")
    except KeyboardInterrupt:
        if failure and isinstance(failure[0], CLIError):
            raise failure[0] from None
        raise
