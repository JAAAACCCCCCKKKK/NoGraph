"""Showing a URL in the person's browser, from WSL as well."""

from __future__ import annotations

import os
import platform
import shutil
import subprocess
import sys
import webbrowser
from collections.abc import Iterator
from contextlib import contextmanager, suppress

# Under WSL the Linux side seldom has a browser, yet WSLg sets DISPLAY, so
# Python's webbrowser picks gio or xdg-open. Those fail ("Operation not
# supported") only after webbrowser has taken their start for success, so it
# never tries anything else. These hand the URL to Windows instead: wslview,
# from wslu, when it is installed, otherwise the URL handler rundll32 runs.
# Both pass the URL through untouched; explorer.exe, often suggested, opened
# nothing when tried with a query string.
_WSL_OPENERS = (
    ("wslview",),
    ("rundll32.exe", "url.dll,FileProtocolHandler"),
)


def in_wsl() -> bool:
    return sys.platform == "linux" and (
        "WSL_DISTRO_NAME" in os.environ or "microsoft" in platform.release().lower()
    )


def open_url(url: str) -> bool:
    """Try to show url in a browser. False if nothing could be started.

    True means a browser or a helper was started, not that the page is on
    screen, so the caller prints the URL as well.
    """
    # $BROWSER is the person's own choice, and webbrowser honours it.
    if in_wsl() and not os.environ.get("BROWSER"):
        for opener in _WSL_OPENERS:
            path = shutil.which(opener[0])
            if path is None:
                continue
            try:
                subprocess.Popen(
                    [path, *opener[1:], url],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    start_new_session=True,
                )
            except OSError:
                continue
            return True
    with _stderr_silenced():
        return webbrowser.open(url)


@contextmanager
def _stderr_silenced() -> Iterator[None]:
    """Point file descriptor 2 at the null device while a helper is started.

    The helper inherits it, and one that fails writes its complaint whenever
    it gets round to it: usually into the middle of the prompt that follows.
    The URL is printed anyway, so nothing is lost. Descriptor 2 itself, not
    whatever sys.stderr is: that is what a child inherits.
    """
    with suppress(AttributeError, OSError, ValueError):
        sys.stderr.flush()
    try:
        saved = os.dup(2)
    except OSError:  # no descriptor 2 at all, as under pythonw
        yield
        return
    devnull = os.open(os.devnull, os.O_WRONLY)
    try:
        os.dup2(devnull, 2)
        yield
    finally:
        os.dup2(saved, 2)
        os.close(saved)
        os.close(devnull)
