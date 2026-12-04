"""Printing what the services return.

Two rules hold for everything printed for a person.

Text from the server is untrusted. A message body, a thread title or a token
name is whatever someone typed, and a terminal acts on control characters: an
escape sequence in a chat message could rewrite the screen, set the window
title, or worse. So every such string passes through clean() first, which
drops control characters. --json output is left exact, since it is for
programs, and JSON escapes control characters anyway.

Columns are measured in terminal cells, not characters: a CJK character takes
two cells, and a table aligned by len() would not line up.
"""

from __future__ import annotations

import json
import sys
import unicodedata
from collections.abc import Callable, Iterable, Sequence
from datetime import UTC, datetime
from typing import Any

import click


def clean(value: Any, *, keep_newlines: bool = False) -> str:
    """value as text that is safe to show in a terminal."""
    if value is None:
        return ""
    text = str(value)
    out = []
    for ch in text:
        if ch == "\n" and keep_newlines:
            out.append(ch)
        elif ch in "\n\r\t":
            out.append(" ")
        elif unicodedata.category(ch) in ("Cc", "Cf") and ch not in "‍":
            # Control and format characters: escapes, bidi overrides that
            # could make text read differently from what it is.
            continue
        else:
            out.append(ch)
    return "".join(out)


def width(text: str) -> int:
    """How many terminal cells text takes."""
    return sum(
        0
        if unicodedata.combining(ch)
        else 2
        if unicodedata.east_asian_width(ch) in ("W", "F")
        else 1
        for ch in text
    )


def truncate(text: str, cells: int) -> str:
    """text cut to at most cells terminal cells, marked with an ellipsis if cut."""
    if width(text) <= cells:
        return text
    out, used = [], 0
    for ch in text:
        w = width(ch)
        if used + w > cells - 1:
            break
        out.append(ch)
        used += w
    return "".join(out) + "…"


def table(rows: Iterable[Sequence[Any]], headers: Sequence[str], *, max_cell: int = 60) -> None:
    """Print rows under headers as aligned columns. Cells are cleaned first."""
    body = [[truncate(clean(cell), max_cell) for cell in row] for row in rows]
    if not body:
        click.echo("(none)")
        return
    widths = [width(h) for h in headers]
    for row in body:
        for i, cell in enumerate(row):
            widths[i] = max(widths[i], width(cell))

    def line(cells: Sequence[str]) -> str:
        parts = [c + " " * (widths[i] - width(c)) for i, c in enumerate(cells)]
        return "  ".join(parts).rstrip()

    click.secho(line(list(headers)), bold=True)
    for row in body:
        click.echo(line(row))


def when(value: str | None) -> str:
    """An API timestamp as local time, or '-' for none."""
    if not value:
        return "-"
    try:
        moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return clean(value)
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=UTC)
    return moment.astimezone().strftime("%Y-%m-%d %H:%M")


def clock(value: str | None) -> str:
    """An API timestamp as a local HH:MM, for live output."""
    if not value:
        return "--:--"
    try:
        moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return "--:--"
    return moment.astimezone().strftime("%H:%M")


def emit(data: Any, human: Callable[[Any], None]) -> None:
    """Print data as JSON with --json, or for a person otherwise."""
    if click.get_current_context().find_object(Settings).json:
        click.echo(json.dumps(data, indent=2, ensure_ascii=False))
    else:
        human(data)


def done(data: Any, message: str) -> None:
    """Report a change: the response with --json, one line otherwise."""
    emit(data, lambda _: click.echo(message))


def note(message: str) -> None:
    """A remark for the person, kept out of stdout so --json output stays parseable."""
    click.echo(message, err=True)


class Settings:
    """Global flags, reachable from any command through the click context."""

    def __init__(self, json_output: bool = False):
        self.json = json_output


def is_tty() -> bool:
    return sys.stdin.isatty() and sys.stdout.isatty()


def enable_terminal_sequences() -> None:
    """Let a Windows console act on ANSI sequences; elsewhere they already work."""
    if sys.platform != "win32":
        return
    try:
        import ctypes

        kernel32 = ctypes.windll.kernel32  # type: ignore[attr-defined]
        handle = kernel32.GetStdHandle(-11)  # stdout
        mode = ctypes.c_uint32()
        if kernel32.GetConsoleMode(handle, ctypes.byref(mode)):
            kernel32.SetConsoleMode(handle, mode.value | 0x0004)  # virtual terminal processing
    except Exception:
        pass
