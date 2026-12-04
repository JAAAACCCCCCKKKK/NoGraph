"""A fake of the three services' HTTP surface, and a way to run the CLI against it."""

from __future__ import annotations

import json
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any

import httpx
import pytest
from click.testing import CliRunner, Result

from nograph_cli import config
from nograph_cli.app import App
from nograph_cli.main import cli

# A stand-in in the shape of a token, not a real one. Built from a repeated
# word rather than written out as random-looking text, so that secret scanning
# (CI runs GitGuardian) does not take it for a leaked credential.
TOKEN = "ngp_" + "test" * 6


@pytest.fixture(autouse=True)
def isolated(tmp_path, monkeypatch):
    """Every test gets its own config directory, no keyring, and no stray environment."""
    monkeypatch.setenv("NOGRAPH_CONFIG_DIR", str(tmp_path / "config"))
    monkeypatch.setenv("NOGRAPH_KEYRING", "0")
    for var in ("NOGRAPH_TOKEN", *config.KEYS.values()):
        monkeypatch.delenv(var, raising=False)


@dataclass
class Call:
    service: str
    method: str
    path: str
    params: dict[str, str]
    body: Any
    headers: httpx.Headers


Handler = Callable[[Call], tuple[int, Any]]


@dataclass
class Fake:
    """Routes requests to handlers by (service, method, path) and records them."""

    routes: dict[tuple[str, str, str], Handler | tuple[int, Any]] = field(default_factory=dict)
    calls: list[Call] = field(default_factory=list)

    def on(self, service: str, method: str, path: str, response: Handler | tuple[int, Any]) -> None:
        self.routes[(service, method, path)] = response

    def transport(self) -> httpx.MockTransport:
        cfg = config.load()

        def handle(request: httpx.Request) -> httpx.Response:
            url = str(request.url)
            service = next(s for s in config.SERVICES if url.startswith(cfg.url(s)))
            raw = request.content
            call = Call(
                service,
                request.method,
                request.url.path,
                dict(request.url.params),
                json.loads(raw) if raw else None,
                request.headers,
            )
            self.calls.append(call)
            route = self.routes.get((service, request.method, request.url.path))
            if route is None:
                return httpx.Response(404, json={"error": "not found"})
            status, body = route(call) if callable(route) else route
            if body is None:
                return httpx.Response(status)
            return httpx.Response(status, json=body)

        return httpx.MockTransport(handle)

    def called(self, service: str, method: str, path: str) -> list[Call]:
        return [c for c in self.calls if (c.service, c.method, c.path) == (service, method, path)]


@pytest.fixture
def fake() -> Fake:
    return Fake()


@pytest.fixture
def run(fake: Fake) -> Callable[..., Result]:
    """Run the CLI against the fake, logged in unless token=None."""

    def invoke(*args: str, token: str | None = TOKEN, input: str | None = None) -> Result:
        env = {"NOGRAPH_TOKEN": token} if token else {}
        return CliRunner().invoke(
            cli,
            list(args),
            obj=App(transport=fake.transport()),
            env=env,
            input=input,
            catch_exceptions=False,
        )

    return invoke


def own_tokens(*extra: dict[str, Any]) -> dict[str, Any]:
    """An /auth/tokens listing that includes the token the tests present."""
    mine = {
        "id": "11111111-1111-4111-8111-111111111111",
        "name": "laptop",
        "prefix": TOKEN[:12],
        "created_at": "2026-12-01T10:00:00Z",
        "last_used_at": None,
        "revoked_at": None,
        "suspended": False,
        "permissions": [],
    }
    return {"tokens": [mine, *extra], "max_tokens": 5}
