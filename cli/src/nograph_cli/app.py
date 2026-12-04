"""What every command shares: configuration, the token, an HTTP client."""

from __future__ import annotations

import sys
from typing import Any

import click
import httpx

from . import config, credentials
from .api import Client, CLIError, NotLoggedIn
from .output import Settings, clean


class App(Settings):
    """The click context object. Tests build one with a fake transport."""

    def __init__(self, json_output: bool = False, transport: httpx.BaseTransport | None = None):
        super().__init__(json_output)
        self.transport = transport
        self._cfg: config.Config | None = None
        self._client: Client | None = None

    @property
    def cfg(self) -> config.Config:
        if self._cfg is None:
            try:
                self._cfg = config.load()
            except config.ConfigError as e:
                raise CLIError(str(e)) from e
        return self._cfg

    def token(self) -> str | None:
        stored = credentials.get(self.cfg.url("auth"))
        return stored.token if stored else None

    def require_token(self) -> str:
        token = self.token()
        if not token:
            raise NotLoggedIn()
        return token

    def client(self) -> Client:
        if self._client is None:
            self._client = Client(self.cfg, self.token(), self.transport)
        return self._client

    def own_token(self) -> dict[str, Any] | None:
        """The TokenSummary of the token this client presents, if auth lists it.

        Its id is the actor ID forum and chat know this client by. Matched on
        the non-secret prefix, the token's first 12 characters.
        """
        token = self.require_token()
        listing = self.client().get("auth", "/auth/tokens")
        for summary in listing.get("tokens", []):
            if summary.get("prefix") == token[:12]:
                return summary
        return None

    def actor_id(self) -> str:
        summary = self.own_token()
        if summary is None:
            raise CLIError("auth does not list this token among the account's tokens")
        return summary["id"]


pass_app = click.make_pass_decorator(App)


def read_body(value: str | None, what: str) -> str:
    """Text for a message or post: the argument, stdin for "-", or an editor."""
    if value == "-":
        text = sys.stdin.read()
    elif value is not None:
        text = value
    elif sys.stdin.isatty():
        text = click.edit(f"\n# Write the {what} above. Lines starting with # are dropped.\n") or ""
        text = "\n".join(line for line in text.splitlines() if not line.startswith("#"))
    else:
        text = sys.stdin.read()
    text = text.strip()
    if not text:
        raise CLIError(f"empty {what}: nothing sent")
    return text


def show_untrusted(label: str, value: Any) -> str:
    return f"{label}: {clean(value)}"
