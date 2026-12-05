"""Boards, threads and posts."""

from __future__ import annotations

from datetime import datetime
from typing import Any

import click

from . import ws
from .app import App, pass_app, read_body
from .output import clean, clock, done, emit, note, table, when


def author(a: dict[str, Any] | None) -> str:
    """How to show an author: their display name, or their actor ID if they set none."""
    if not a:
        return "?"
    return clean(a.get("display_name")) or f"({a.get('id', '?')[:8]})"


@click.group()
def forum() -> None:
    """Boards, threads and posts. Reading needs no login; writing does."""


# ---- boards -----------------------------------------------------------------


@forum.command("boards")
@pass_app
def boards(app: App) -> None:
    """List the boards."""
    data = app.client().get("forum", "/boards", auth=False)
    emit(
        data,
        lambda d: table(
            [(b["slug"], b["name"], b.get("description", "")) for b in d.get("boards", [])],
            ["SLUG", "NAME", "DESCRIPTION"],
        ),
    )


@forum.command("board-create")
@click.argument("slug")
@click.argument("name")
@click.option("-d", "--description", default="", help="What the board is for.")
@pass_app
def board_create(app: App, slug: str, name: str, description: str) -> None:
    """Create a board. Needs forum.moderate."""
    data = app.client().post(
        "forum", "/boards", json={"slug": slug, "name": name, "description": description}
    )
    done(data, f"Created board {clean(data['slug'])}.")


# ---- threads ----------------------------------------------------------------


def thread_flags(t: dict[str, Any]) -> str:
    return " ".join(f for f, on in (("pinned", t.get("pinned")), ("locked", t.get("locked"))) if on)


@forum.command("threads")
@click.argument("board")
@click.option("--limit", type=click.IntRange(1, 100), help="Threads per page (default 30).")
@click.option("--cursor", help="The next_cursor of the previous page.")
@pass_app
def threads(app: App, board: str, limit: int | None, cursor: str | None) -> None:
    """List a board's threads: pinned first, then most recently active."""
    data = app.client().get(
        "forum", f"/boards/{board}/threads", params={"limit": limit, "cursor": cursor}, auth=False
    )

    def human(d: dict[str, Any]) -> None:
        table(
            [
                (
                    t["id"],
                    t["title"],
                    author(t.get("author")),
                    t.get("post_count"),
                    when(t.get("last_post_at")),
                    thread_flags(t),
                )
                for t in d.get("threads", [])
            ],
            ["ID", "TITLE", "AUTHOR", "POSTS", "LAST POST", ""],
        )
        if d.get("next_cursor"):
            click.echo(
                f"\nmore: nograph forum threads {board} --cursor {d['next_cursor']}"
                + (f" --limit {limit}" if limit else "")
            )

    emit(data, human)


def print_post(p: dict[str, Any]) -> None:
    edited = " (edited)" if p.get("edited_at") else ""
    click.secho(
        f"#{p['id']} {author(p.get('author'))} · {when(p.get('created_at'))}{edited}", bold=True
    )
    if p.get("deleted"):
        click.secho("  [deleted]", dim=True)
    else:
        for line in clean(p.get("body"), keep_newlines=True).splitlines() or [""]:
            click.echo(f"  {line}")
    click.echo("")


@forum.command("read")
@click.argument("thread_id")
@click.option("--limit", type=click.IntRange(1, 100), help="Posts per page (default 30).")
@click.option("--after", type=int, help="The next_after of the previous page.")
@pass_app
def read(app: App, thread_id: str, limit: int | None, after: int | None) -> None:
    """Read a thread: its header, then its posts, oldest first."""
    client = app.client()
    thread = client.get("forum", f"/threads/{thread_id}", auth=False)
    posts = client.get(
        "forum", f"/threads/{thread_id}/posts", params={"limit": limit, "after": after}, auth=False
    )

    def human(_: Any) -> None:
        flags = thread_flags(thread)
        click.secho(clean(thread["title"]) + (f"  [{flags}]" if flags else ""), bold=True)
        click.echo(
            f"in {clean(thread['board_slug'])} by {author(thread.get('author'))} · "
            f"{posts_label(thread.get('post_count'))} · id {thread['id']}\n"
        )
        for p in posts.get("posts", []):
            print_post(p)
        if posts.get("next_after"):
            click.echo(
                f"more: nograph forum read {thread_id} --after {posts['next_after']}"
                + (f" --limit {limit}" if limit else "")
            )

    emit({"thread": thread, **posts}, human)


@forum.command("post")
@click.argument("board")
@click.argument("title")
@click.argument("body", required=False)
@pass_app
def post(app: App, board: str, title: str, body: str | None) -> None:
    """Start a thread. BODY is the first post; "-" reads stdin, omitted opens an editor."""
    text = read_body(body, "first post")
    data = app.client().post(
        "forum", f"/boards/{board}/threads", json={"title": title, "body": text}
    )
    done(data, f"Started thread {data['thread']['id']}.")


@forum.command("reply")
@click.argument("thread_id")
@click.argument("body", required=False)
@pass_app
def reply(app: App, thread_id: str, body: str | None) -> None:
    """Reply to a thread. "-" reads stdin; omitted opens an editor."""
    data = app.client().post(
        "forum", f"/threads/{thread_id}/posts", json={"body": read_body(body, "reply")}
    )
    done(data, f"Posted #{data['id']}.")


@forum.command("edit-thread")
@click.argument("thread_id")
@click.option("--title", help="A new title (author or moderator).")
@click.option("--pin/--unpin", default=None, help="Pin or unpin (moderator).")
@click.option("--lock/--unlock", default=None, help="Lock or unlock (moderator).")
@pass_app
def edit_thread(
    app: App, thread_id: str, title: str | None, pin: bool | None, lock: bool | None
) -> None:
    """Retitle, pin or lock a thread."""
    body = {k: v for k, v in (("title", title), ("pinned", pin), ("locked", lock)) if v is not None}
    if not body:
        raise click.UsageError("give at least one of --title, --pin/--unpin, --lock/--unlock")
    data = app.client().patch("forum", f"/threads/{thread_id}", json=body)
    done(data, f"Updated thread {data['id']}.")


@forum.command("delete-thread")
@click.argument("thread_id")
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def delete_thread(app: App, thread_id: str, yes: bool) -> None:
    """Delete a thread (author or moderator)."""
    if not yes:
        click.confirm(f"Delete thread {thread_id}?", abort=True, err=True)
    app.client().delete("forum", f"/threads/{thread_id}")
    done({"deleted": thread_id}, f"Deleted thread {thread_id}.")


@forum.command("edit-post")
@click.argument("post_id", type=int)
@click.argument("body", required=False)
@pass_app
def edit_post(app: App, post_id: int, body: str | None) -> None:
    """Rewrite one of your posts."""
    data = app.client().patch("forum", f"/posts/{post_id}", json={"body": read_body(body, "post")})
    done(data, f"Edited #{data['id']}.")


@forum.command("delete-post")
@click.argument("post_id", type=int)
@click.option("--yes", is_flag=True, help="Do not ask for confirmation.")
@pass_app
def delete_post(app: App, post_id: int, yes: bool) -> None:
    """Delete a post (author or moderator). It stays as a placeholder."""
    if not yes:
        click.confirm(f"Delete post #{post_id}?", abort=True, err=True)
    app.client().delete("forum", f"/posts/{post_id}")
    done({"deleted": post_id}, f"Deleted #{post_id}.")


# ---- live -------------------------------------------------------------------


def posts_label(count: Any) -> str:
    return f"{count} post" if count == 1 else f"{count} posts"


def describe_event(frame: dict[str, Any]) -> str | None:
    """One line for a forum socket event, or None for frames that are not events."""
    kind, data = frame.get("type"), frame.get("data") or {}
    if kind == "post.updated":
        stamp = clock(data.get("edited_at"))
    elif kind in ("thread.deleted", "post.deleted"):
        # The event carries no time; it is live, so it happened just now.
        stamp = datetime.now().strftime("%H:%M")
    else:
        stamp = clock(data.get("last_post_at") or data.get("created_at"))
    title = clean(data.get("title"))
    if kind == "thread.created":
        return f"[{stamp}] new thread {title!r} by {author(data.get('author'))} ({data.get('id')})"
    if kind == "thread.updated":
        flags = thread_flags(data)
        return f"[{stamp}] thread {title!r}: {posts_label(data.get('post_count'))} {flags}".rstrip()
    if kind == "thread.deleted":
        return f"[{stamp}] thread {data.get('id')} deleted"
    if kind == "post.created":
        return (
            f"[{stamp}] #{data.get('id')} {author(data.get('author'))}: {clean(data.get('body'))}"
        )
    if kind == "post.updated":
        return f"[{stamp}] #{data.get('id')} edited: {clean(data.get('body'))}"
    if kind == "post.deleted":
        return f"[{stamp}] #{data.get('id')} deleted"
    if kind == "error":
        return f"error: {clean(data.get('message'))}"
    return None


@forum.command("watch")
@click.argument("what", type=click.Choice(["board", "thread"]))
@click.argument("target")
@pass_app
def watch(app: App, what: str, target: str) -> None:
    """Follow a board's listing or a thread live, until Ctrl+C.

    \b
      nograph forum watch board general
      nograph forum watch thread 0b9c…
    """
    token = app.require_token()
    topic = f"{what}:{target}"
    # The socket checks only a topic's shape: a misspelt board would be
    # followed in silence. Ask REST first, which answers 404.
    app.client().get(
        "forum", f"/boards/{target}" if what == "board" else f"/threads/{target}", auth=False
    )

    def on_open(sock: Any, _actor: str, reconnected: bool) -> None:
        ws.send(sock, {"type": "subscribe", "topic": topic, "ref": "watch"})
        note(
            ("· reconnected; " if reconnected else "· ")
            + f"watching {topic} (Ctrl+C to stop)"
            + (
                " - events while disconnected were missed; re-read to catch up"
                if reconnected
                else ""
            )
        )

    def on_frame(frame: dict[str, Any]) -> None:
        if frame.get("type") == "error" and frame.get("ref") == "watch":
            from .api import CLIError

            raise CLIError(
                f"cannot watch {topic}: {clean((frame.get('data') or {}).get('message'))}"
            )
        line = describe_event(frame)
        if line:
            click.echo(line)
        # A deleted thread has nothing more to say; a board goes on. The
        # subscription is to this one thread, so the event can only be its own.
        if what == "thread" and frame.get("type") == "thread.deleted":
            note("· the thread was deleted; stopped watching")
            raise ws.Finished

    ws.run(app.cfg.url("forum"), token, on_open=on_open, on_frame=on_frame)
