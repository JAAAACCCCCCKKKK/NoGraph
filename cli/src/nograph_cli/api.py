"""HTTP access to the three services.

Every service answers an error with {"error": "..."} and a status that means
the same thing everywhere (see each service's README). This module turns those
into exceptions that carry an exit code, so a script can tell "log in again"
from "not allowed" from "try later" without parsing messages:

    1  the request failed (bad input, not found, conflict, server error)
    3  not authenticated: no token, or one the server does not know
    4  forbidden: a suspended or revoked token, or a missing permission
    5  unavailable: a service cannot be reached, or auth cannot (a 503)

(2 is click's own, for a malformed command line.)
"""

from __future__ import annotations

from typing import Any

import httpx

from . import __version__
from .config import Config

EXIT_FAILED = 1
EXIT_UNAUTHENTICATED = 3
EXIT_FORBIDDEN = 4
EXIT_UNAVAILABLE = 5

TIMEOUT = httpx.Timeout(10.0, connect=5.0)


class CLIError(Exception):
    """An error to report to the user and exit with."""

    exit_code = EXIT_FAILED

    def __init__(self, message: str, exit_code: int | None = None):
        super().__init__(message)
        if exit_code is not None:
            self.exit_code = exit_code


class APIError(CLIError):
    """A service answered with an error."""

    def __init__(
        self,
        service: str,
        status: int,
        message: str,
        retry_after: str | None = None,
        *,
        authenticated: bool = True,
    ):
        self.service = service
        self.status = status
        self.retry_after = retry_after
        code = {401: EXIT_UNAUTHENTICATED, 403: EXIT_FORBIDDEN, 503: EXIT_UNAVAILABLE}.get(
            status, EXIT_FAILED
        )
        text = f"{service}: {message}"
        # Only when a token was sent is it the token that was refused. Without
        # one - a recovery code, say - logging in is no answer.
        if status == 401 and authenticated:
            text += " (run `nograph login`)"
        elif status == 429 and retry_after:
            text += f" (retry in {retry_after}s)"
        super().__init__(text, code)


class NotLoggedIn(CLIError):
    exit_code = EXIT_UNAUTHENTICATED

    def __init__(self) -> None:
        super().__init__("not logged in: run `nograph login`, or set NOGRAPH_TOKEN")


class Client:
    """One client for the three services, presenting the same token to each."""

    def __init__(
        self, cfg: Config, token: str | None, transport: httpx.BaseTransport | None = None
    ):
        self.cfg = cfg
        self.token = token
        self._http = httpx.Client(
            timeout=TIMEOUT,
            transport=transport,
            headers={"User-Agent": f"nograph-cli/{__version__}"},
        )

    def close(self) -> None:
        self._http.close()

    def request(
        self,
        service: str,
        method: str,
        path: str,
        *,
        json: Any = None,
        params: dict[str, Any] | None = None,
        auth: bool = True,
    ) -> Any:
        """Send one request and return its decoded JSON body, or None for an empty one."""
        headers = {}
        if auth:
            if not self.token:
                raise NotLoggedIn()
            headers["Authorization"] = f"Bearer {self.token}"
        url = self.cfg.url(service) + path
        if params:
            params = {k: v for k, v in params.items() if v is not None}
        try:
            resp = self._http.request(method, url, json=json, params=params, headers=headers)
        except httpx.TransportError as e:
            raise CLIError(
                f"cannot reach {service} at {self.cfg.url(service)}: {e}", EXIT_UNAVAILABLE
            ) from e

        if resp.status_code >= 400:
            raise APIError(
                service,
                resp.status_code,
                _message(resp),
                resp.headers.get("Retry-After"),
                authenticated=auth,
            )
        if not resp.content:
            return None
        try:
            return resp.json()
        except ValueError as e:
            raise CLIError(f"{service} answered {resp.status_code} with something not JSON") from e

    def get(self, service: str, path: str, **kw: Any) -> Any:
        return self.request(service, "GET", path, **kw)

    def post(self, service: str, path: str, **kw: Any) -> Any:
        return self.request(service, "POST", path, **kw)

    def put(self, service: str, path: str, **kw: Any) -> Any:
        return self.request(service, "PUT", path, **kw)

    def patch(self, service: str, path: str, **kw: Any) -> Any:
        return self.request(service, "PATCH", path, **kw)

    def delete(self, service: str, path: str, **kw: Any) -> Any:
        return self.request(service, "DELETE", path, **kw)


def _message(resp: httpx.Response) -> str:
    try:
        body = resp.json()
    except ValueError:
        body = None
    if isinstance(body, dict) and isinstance(body.get("error"), str):
        return body["error"]
    return f"HTTP {resp.status_code}"
