"""WebSocket sessions with forum and chat, kept alive across disconnections.

A live command holds one socket. When it drops - the network, a redeploy, a
slow read - the command reconnects with a growing pause and calls its on_open
again, which is where it catches up over REST: delivery on a socket is best
effort, and both services say to re-fetch after a reconnect.

Some closes are final. 4401 means the token is no longer valid and 4403 that
it is suspended or revoked; reconnecting would only be refused again, so the
command stops and says why.
"""

from __future__ import annotations

import json
import time
from collections.abc import Callable
from typing import Any

from websockets.exceptions import ConnectionClosed, InvalidStatus, WebSocketException
from websockets.sync.client import ClientConnection, connect

from .api import EXIT_FORBIDDEN, EXIT_UNAUTHENTICATED, CLIError
from .output import note

CLOSE_INVALID_TOKEN = 4401
CLOSE_SUSPENDED = 4403

MIN_BACKOFF = 1.0
MAX_BACKOFF = 30.0


def ws_url(http_url: str) -> str:
    if http_url.startswith("https://"):
        return "wss://" + http_url[len("https://") :] + "/ws"
    if http_url.startswith("http://"):
        return "ws://" + http_url[len("http://") :] + "/ws"
    raise CLIError(f"not an http(s) URL: {http_url}")


class _Retry(Exception):
    """A failure worth reconnecting after."""


class Finished(Exception):
    """Raised by on_frame when nothing is left to follow; run then returns."""


def _await_ready(sock: ClientConnection) -> str:
    """Wait for the "ready" frame that opens every session; returns the actor ID."""
    try:
        first = json.loads(sock.recv(timeout=10))
    except (ConnectionClosed, TimeoutError, ValueError) as e:
        raise _Retry("no ready frame") from e
    if first.get("type") != "ready":
        raise _Retry(f"expected ready, got {first.get('type')!r}")
    return first["data"]["actor_id"]


def _session(
    http_url: str,
    token: str,
    on_open: Callable[[ClientConnection, str, bool], None],
    on_frame: Callable[[dict[str, Any]], None],
    reconnected: bool,
) -> int | None:
    """Hold one connection until it closes; returns its close code.

    Raises _Retry if it never got going, and CLIError if the handshake itself
    was refused for a reason reconnecting will not fix.
    """
    try:
        with connect(
            ws_url(http_url),
            additional_headers={"Authorization": f"Bearer {token}"},
            open_timeout=10,
            max_size=1 << 20,
        ) as sock:
            actor = _await_ready(sock)
            on_open(sock, actor, reconnected)
            for raw in sock:
                try:
                    frame = json.loads(raw)
                except ValueError:
                    continue
                on_frame(frame)
            return sock.close_code
    except ConnectionClosed as e:
        return e.rcvd.code if e.rcvd else None
    except InvalidStatus as e:
        status = e.response.status_code
        if status == 401:
            raise CLIError(
                "the token is not valid (run `nograph login`)", EXIT_UNAUTHENTICATED
            ) from e
        if status == 403:
            raise CLIError("the token is suspended or revoked", EXIT_FORBIDDEN) from e
        raise _Retry(f"refused with HTTP {status}") from e
    except (OSError, TimeoutError, WebSocketException) as e:
        raise _Retry(str(e) or type(e).__name__) from e


def run(
    http_url: str,
    token: str,
    *,
    on_open: Callable[[ClientConnection, str, bool], None],
    on_frame: Callable[[dict[str, Any]], None],
    sleep: Callable[[float], None] = time.sleep,
) -> None:
    """Hold a session until interrupted, reconnecting whenever it drops.

    on_open(ws, actor_id, reconnected) runs on every connection, before any
    frame is handed to on_frame. on_frame ends it by raising Finished.
    """
    backoff = MIN_BACKOFF
    reconnected = False
    while True:
        try:
            code = _session(http_url, token, on_open, on_frame, reconnected)
        except Finished:
            return
        except _Retry as e:
            note(f"· cannot connect ({e}); retrying in {backoff:.0f}s")
            sleep(backoff)
            backoff = min(backoff * 2, MAX_BACKOFF)
            continue

        if code == CLOSE_INVALID_TOKEN:
            raise CLIError(
                "the server closed the connection: the token is no longer valid "
                "(run `nograph login`)",
                EXIT_UNAUTHENTICATED,
            )
        if code == CLOSE_SUSPENDED:
            raise CLIError(
                "the server closed the connection: the token is suspended or revoked",
                EXIT_FORBIDDEN,
            )
        note(f"· disconnected ({code or 'no close code'}); reconnecting")
        reconnected = True
        backoff = MIN_BACKOFF
        sleep(backoff)


def send(ws: ClientConnection, frame: dict[str, Any]) -> None:
    ws.send(json.dumps(frame))
