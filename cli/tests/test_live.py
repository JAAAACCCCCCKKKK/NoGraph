"""Live commands against a real local WebSocket server playing forum or chat."""

from __future__ import annotations

import contextlib
import json
import os
import queue
import re
import sys
import threading
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from typing import Any

import pytest
from websockets.sync.server import ServerConnection, serve

from nograph_cli import ws
from nograph_cli.api import CLIError
from nograph_cli.app import App
from nograph_cli.chat import RoomView, read_lines
from nograph_cli.main import cli

from .conftest import TOKEN

ACTOR = "11111111-1111-4111-8111-111111111111"
ROOM = "5d0c0000-0000-4000-8000-00000000000a"


@contextmanager
def socket_server(script: Callable[[ServerConnection, int], None]) -> Iterator[str]:
    """Serve script(connection, n) for the n-th connection; yields the server's http URL.

    Like forum and chat, it refuses a connection without the token in the
    Authorization header, and opens every session with "ready".
    """
    count = {"n": 0}
    lock = threading.Lock()

    def handler(conn: ServerConnection) -> None:
        with lock:
            count["n"] += 1
            n = count["n"]
        if conn.request.headers.get("Authorization") != f"Bearer {TOKEN}":
            conn.close(4401, "a valid API token is required")
            return
        conn.send(json.dumps({"type": "ready", "data": {"actor_id": ACTOR}}))
        script(conn, n)

    with serve(handler, "127.0.0.1", 0) as server:
        port = server.socket.getsockname()[1]
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            yield f"http://127.0.0.1:{port}"
        finally:
            server.shutdown()


def frame(kind: str, data: Any) -> str:
    return json.dumps({"type": kind, "data": data})


def ignore(*_: Any) -> None:
    pass


# ---- the session loop -----------------------------------------------------------


def test_a_transient_close_reconnects_and_4401_stops():
    def script(conn: ServerConnection, n: int) -> None:
        conn.send(frame("test", {"n": n}))
        conn.close(1013 if n == 1 else 4401, "bye")

    opened: list[tuple[str, bool]] = []
    frames: list[dict] = []
    slept: list[float] = []
    with socket_server(script) as url, pytest.raises(CLIError) as e:
        ws.run(
            url,
            TOKEN,
            on_open=lambda _s, actor, again: opened.append((actor, again)),
            on_frame=frames.append,
            sleep=slept.append,
        )
    assert e.value.exit_code == 3
    assert opened == [(ACTOR, False), (ACTOR, True)]
    assert [f["data"]["n"] for f in frames] == [1, 2]
    assert slept == [ws.MIN_BACKOFF]


def test_4403_stops_as_forbidden():
    with (
        socket_server(lambda conn, n: conn.close(4403, "suspended")) as url,
        pytest.raises(CLIError) as e,
    ):
        ws.run(url, TOKEN, on_open=ignore, on_frame=ignore, sleep=ignore)
    assert e.value.exit_code == 4


def test_the_token_travels_in_the_header_not_the_url():
    seen = {}

    def script(conn: ServerConnection, n: int) -> None:
        seen["path"] = conn.request.path
        conn.close(4401, "done")

    with socket_server(script) as url, pytest.raises(CLIError):
        ws.run(url, TOKEN, on_open=ignore, on_frame=ignore, sleep=ignore)
    assert seen["path"] == "/ws"


def test_an_unreachable_server_is_retried_with_a_growing_pause(monkeypatch):
    def refuse(*_a: Any, **_k: Any) -> Any:
        raise ConnectionRefusedError("refused")

    # Refused at once, rather than by a real closed port, which some systems
    # take seconds to refuse.
    monkeypatch.setattr(ws, "connect", refuse)
    slept: list[float] = []

    def fake_sleep(seconds: float) -> None:
        slept.append(seconds)
        if len(slept) == 7:
            raise KeyboardInterrupt

    with pytest.raises(KeyboardInterrupt):
        ws.run("http://127.0.0.1:1", TOKEN, on_open=ignore, on_frame=ignore, sleep=fake_sleep)
    assert slept == [1.0, 2.0, 4.0, 8.0, 16.0, 30.0, 30.0]  # doubling, capped


# ---- inbox watch ----------------------------------------------------------------


def entry(nid: int, read: bool = False) -> dict:
    return {
        "id": nid,
        "kind": "forum.reply",
        "title": f"reply {nid}",
        "body": "",
        "link": "",
        "occurred_at": "2026-12-04T10:00:00Z",
        "read_at": "2026-12-04T10:05:00Z" if read else None,
    }


def test_inbox_watch_follows_versions_and_catches_up_after_a_gap(run, fake, monkeypatch):
    pages = iter(
        [
            {"notifications": [entry(1)], "next_before": None, "unread_count": 1, "version": 1},
            {
                "notifications": [entry(4), entry(3), entry(2, read=True), entry(1, read=True)],
                "next_before": None,
                "unread_count": 2,
                "version": 5,
            },
        ]
    )
    fake.on("chat", "GET", "/notifications", lambda call: (200, next(pages)))

    def script(conn: ServerConnection, n: int) -> None:
        conn.send(
            frame("notification", {"notification": entry(2), "unread_count": 2, "version": 2})
        )
        conn.send(
            frame(
                "notifications.read",
                {"ids": [1, 2], "read_at": "2026-12-04T11:00:00Z", "unread_count": 0, "version": 3},
            )
        )
        # Version 4 is never sent: 5 shows the gap.
        conn.send(
            frame("notification", {"notification": entry(4), "unread_count": 2, "version": 5})
        )
        # Frames are delivered before the close, so the client handles all
        # three - the catch-up included - before it learns the session is over.
        conn.close(4401, "done")

    with socket_server(script) as url:
        monkeypatch.setenv("NOGRAPH_CHAT_URL", url)
        result = run("inbox", "watch")

    out = result.output
    assert result.exit_code == 3, out  # ended by the 4401
    assert "1 unread (version 1)" in out
    assert "#2 reply 2" in out and "#4 reply 4" in out
    assert "read elsewhere: #1, #2" in out
    assert "a push was missed" in out
    assert "#3 reply 3" in out  # found by the catch-up; never pushed
    assert "caught up: 2 unread (version 5)" in out
    assert len(fake.called("chat", "GET", "/notifications")) == 2


# ---- forum watch ----------------------------------------------------------------


def test_forum_watch_subscribes_and_prints_events_safely(run, fake, monkeypatch):
    fake.on("forum", "GET", "/boards/general", (200, {"slug": "general", "name": "General"}))
    received: list[dict] = []

    def script(conn: ServerConnection, n: int) -> None:
        received.append(json.loads(conn.recv(timeout=5)))
        conn.send(
            frame(
                "post.created",
                {
                    "id": 42,
                    "author": {"id": ACTOR, "display_name": "Bob"},
                    "body": "hi\x1b[2J there",
                    "created_at": "2026-12-04T10:00:00Z",
                },
            )
        )
        conn.close(4401, "done")

    with socket_server(script) as url:
        monkeypatch.setenv("NOGRAPH_FORUM_URL", url)
        result = run("forum", "watch", "board", "general")

    assert received == [{"type": "subscribe", "topic": "board:general", "ref": "watch"}]
    assert "#42 Bob: hi[2J there" in result.output
    assert "\x1b" not in result.output
    assert result.exit_code == 3


# ---- chat attach ----------------------------------------------------------------


def message(mid: int, room: str = ROOM, body: str = "hi") -> dict:
    return {
        "id": mid,
        "room_id": room,
        "author_id": ACTOR,
        "body": body,
        "deleted": False,
        "created_at": "2026-12-04T10:00:00Z",
        "edited_at": None,
    }


def test_a_room_view_shows_each_message_once_and_only_its_room(fake, capsys, monkeypatch):
    monkeypatch.setenv("NOGRAPH_TOKEN", TOKEN)
    fake.on(
        "chat",
        "GET",
        f"/rooms/{ROOM}/members",
        (200, {"members": [{"actor_id": ACTOR, "display_name": "Alice"}]}),
    )
    fake.on(
        "chat",
        "GET",
        f"/rooms/{ROOM}/messages",
        (200, {"messages": [message(3), message(2)], "next_before": None}),
    )

    view = RoomView(App(transport=fake.transport()), ROOM)
    view.catch_up(20)
    view.on_frame({"type": "message.created", "data": message(3)})  # already shown
    view.on_frame({"type": "message.created", "data": message(9, room="another-room")})
    view.on_frame({"type": "message.created", "data": message(4, body="new\x1b]0;x\x07")})
    view.catch_up(20)  # as after a reconnect: nothing already shown comes again

    lines = capsys.readouterr().out.splitlines()
    assert [line.split("#")[-1] for line in lines] == ["2", "3", "4"]
    assert "Alice: new]0;x" in lines[2]


def test_attach_sends_typed_lines_and_quits(run, fake, monkeypatch):
    fake.on("chat", "GET", f"/rooms/{ROOM}", (200, {"id": ROOM, "kind": "public", "name": "Lobby"}))
    fake.on("chat", "GET", f"/rooms/{ROOM}/members", (200, {"members": []}))
    fake.on("chat", "GET", f"/rooms/{ROOM}/messages", (200, {"messages": [], "next_before": None}))
    fake.on("chat", "POST", f"/rooms/{ROOM}/messages", (201, message(5)))
    monkeypatch.setattr(ws, "run", lambda *a, **k: None)  # sending needs no socket

    result = run("chat", "attach", ROOM, input="hello\n\n/who\nworld\n/quit\nnot sent\n")
    assert result.exit_code == 0, result.output
    bodies = [c.body["body"] for c in fake.called("chat", "POST", f"/rooms/{ROOM}/messages")]
    assert bodies == ["hello", "world"]


def attach_without_typing(fake, monkeypatch, url: str, *args: str) -> tuple[int | None, bool]:
    """Run `chat attach` against the socket at url while nobody types.

    Stdin is a real pipe that stays open and empty, as a terminal is while a
    person reads; CliRunner's stdin would end at once instead. Returns the
    exit code, and whether attach was still running when the pipe was closed
    after 10 seconds: a command that notices only at the end of input.
    """
    monkeypatch.setenv("NOGRAPH_TOKEN", TOKEN)
    monkeypatch.setenv("NOGRAPH_CHAT_URL", url)
    r, w = os.pipe()
    stdin = os.fdopen(r, "r", encoding="utf-8")
    monkeypatch.setattr(sys, "stdin", stdin)
    waited_out = threading.Event()

    def end_input() -> None:
        waited_out.set()
        os.close(w)

    watchdog = threading.Timer(10, end_input)
    watchdog.start()
    try:
        code = cli.main(
            ["chat", "attach", ROOM, *args],
            obj=App(transport=fake.transport()),
            standalone_mode=False,
        )
    finally:
        watchdog.cancel()
        if not waited_out.is_set():
            os.close(w)
        # The reader sees the end of input and stops; then its pipe can go.
        for t in threading.enumerate():
            if t.name == "attach-stdin":
                t.join(5)
        stdin.close()
    return code, waited_out.is_set()


def attach_routes(fake, messages: Any) -> None:
    fake.on("chat", "GET", f"/rooms/{ROOM}", (200, {"id": ROOM, "kind": "public", "name": "Lobby"}))
    fake.on("chat", "GET", f"/rooms/{ROOM}/members", (200, {"members": []}))
    fake.on("chat", "GET", f"/rooms/{ROOM}/messages", messages)


def test_attach_stops_at_once_when_the_token_is_suspended(fake, monkeypatch, capsys):
    attach_routes(fake, (200, {"messages": [], "next_before": None}))
    with socket_server(lambda conn, n: conn.close(4403, "suspended")) as url:
        code, waited_out = attach_without_typing(fake, monkeypatch, url)
    assert not waited_out, "attach noticed the closed socket only when input ended"
    assert code == 4
    assert "suspended or revoked" in capsys.readouterr().err


@pytest.mark.parametrize(("history", "shown"), [("20", ["3", "4"]), ("0", ["4"])])
def test_attach_shows_what_was_sent_before_its_socket_opened(
    fake, monkeypatch, capsys, history, shown
):
    reads: list[dict[str, str]] = []

    def messages(call: Any) -> tuple[int, Any]:
        reads.append(call.params)
        # #4 is sent after the first read, before the socket opens: the
        # socket never carries it, so only a read once it is open finds it.
        newest = [message(3)] if len(reads) == 1 else [message(4), message(3)]
        return 200, {"messages": newest, "next_before": None}

    attach_routes(fake, messages)
    with socket_server(lambda conn, n: conn.close(4401, "done")) as url:
        code, waited_out = attach_without_typing(fake, monkeypatch, url, "--history", history)
    assert code == 3 and not waited_out
    assert len(reads) == 2
    out = capsys.readouterr().out.splitlines()
    assert [line.split("#")[-1] for line in out if "#" in line] == shown


def test_typed_lines_are_read_from_the_unbuffered_stream():
    r, w = os.pipe()
    os.write(w, "héllo\r\n\nlast".encode())
    os.close(w)
    events: queue.Queue[tuple[str, Any]] = queue.Queue()
    with os.fdopen(r, "r", encoding="utf-8") as stream:
        read_lines(stream, events)
    got = [events.get_nowait() for _ in range(events.qsize())]
    assert got == [("line", "héllo\r"), ("line", ""), ("line", "last"), ("eof", None)]


THREAD_ID = "0b9c0000-0000-4000-8000-000000000001"
STAMP = r"\[\d\d:\d\d\] "


def test_watching_a_thread_stops_when_it_is_deleted(run, fake, monkeypatch):
    fake.on("forum", "GET", f"/threads/{THREAD_ID}", (200, {"id": THREAD_ID}))
    connections: list[int] = []

    def script(conn: ServerConnection, n: int) -> None:
        connections.append(n)
        conn.recv(timeout=5)  # the subscription
        conn.send(
            frame("post.updated", {"id": 42, "body": "fixed", "edited_at": "2026-12-04T10:05:00Z"})
        )
        conn.send(frame("post.deleted", {"id": 43}))
        conn.send(frame("thread.deleted", {"id": THREAD_ID}))
        with contextlib.suppress(Exception):
            conn.recv(timeout=5)  # until the client hangs up

    with socket_server(script) as url:
        monkeypatch.setenv("NOGRAPH_FORUM_URL", url)
        result = run("forum", "watch", "thread", THREAD_ID)

    assert result.exit_code == 0, result.output
    assert connections == [1]  # it did not reconnect to a thread that is gone
    # Every event line carries its time, edits and deletions included.
    assert re.search(STAMP + "#42 edited: fixed", result.output)
    assert re.search(STAMP + "#43 deleted", result.output)
    assert re.search(STAMP + f"thread {THREAD_ID} deleted", result.output)
    assert "stopped watching" in result.output


def test_a_board_goes_on_when_one_of_its_threads_is_deleted(run, fake, monkeypatch):
    fake.on("forum", "GET", "/boards/general", (200, {"slug": "general"}))

    def script(conn: ServerConnection, n: int) -> None:
        conn.recv(timeout=5)
        conn.send(frame("thread.deleted", {"id": THREAD_ID}))
        conn.close(4401, "done")  # what ends this test, not the deletion

    with socket_server(script) as url:
        monkeypatch.setenv("NOGRAPH_FORUM_URL", url)
        result = run("forum", "watch", "board", "general")

    assert result.exit_code == 3
    assert "stopped watching" not in result.output


def test_a_room_view_says_when_its_thread_is_deleted(fake, capsys, monkeypatch):
    monkeypatch.setenv("NOGRAPH_TOKEN", TOKEN)
    fake.on("chat", "GET", f"/rooms/{ROOM}/members", (200, {"members": []}))
    view = RoomView(App(transport=fake.transport()), ROOM)
    gone = {"thread_id": THREAD_ID, "title": "Hello\x1b[2J"}
    view.on_frame({"type": "room.thread_deleted", "data": {**gone, "room_id": "another-room"}})
    view.on_frame({"type": "room.thread_deleted", "data": {**gone, "room_id": ROOM}})
    out = capsys.readouterr().out
    assert out.count("was deleted; the room stays") == 1  # only this room's
    assert "'Hello[2J'" in out and "\x1b" not in out
