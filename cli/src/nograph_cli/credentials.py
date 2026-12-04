"""Where the API token is kept.

A NoGraph token never expires, so whoever reads it holds the account until
someone deletes or revokes it. It is therefore kept in the operating system's
credential store - Windows Credential Manager, the macOS Keychain, the Secret
Service on Linux - and only when there is none (a server with no desktop
session, say) in a file only its owner can read, with a warning.

A token belongs to one auth server, so it is stored under that server's URL:
switching servers never sends one server's token to another.

NOGRAPH_TOKEN overrides whatever is stored, for scripts and CI.
NOGRAPH_KEYRING=0 skips the credential store and uses the file.
"""

from __future__ import annotations

import json
import os
import stat
import sys
from dataclasses import dataclass
from pathlib import Path

from . import config

SERVICE = "nograph"


@dataclass
class Stored:
    token: str
    # Where it came from: "env NOGRAPH_TOKEN", "credential store" or the file.
    source: str


def _keyring():
    """The usable keyring module, or None if there is no real backend."""
    if os.environ.get("NOGRAPH_KEYRING", "1") == "0":
        return None
    try:
        import keyring
        from keyring.backends import fail, null
    except Exception:
        return None
    backend = keyring.get_keyring()
    if isinstance(backend, fail.Keyring | null.Keyring):
        return None
    return keyring


def _file() -> Path:
    return config.config_dir() / "credentials.json"


def _read_file() -> dict[str, str]:
    try:
        raw = json.loads(_file().read_text(encoding="utf-8"))
    except FileNotFoundError:
        return {}
    except (OSError, ValueError):
        return {}
    return {k: v for k, v in raw.items() if isinstance(v, str)} if isinstance(raw, dict) else {}


def _write_file(tokens: dict[str, str]) -> None:
    directory = config.config_dir()
    directory.mkdir(parents=True, exist_ok=True)
    data = json.dumps(tokens, indent=2, sort_keys=True) + "\n"
    target = _file()
    # Created owner-only from the start, rather than written and then
    # narrowed, so there is no moment another user could read it. On Windows
    # the mode is advisory; the per-user profile directory is what protects
    # the file there.
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(data)
    if sys.platform != "win32":
        os.chmod(target, stat.S_IRUSR | stat.S_IWUSR)


def get(auth_url: str) -> Stored | None:
    env = os.environ.get("NOGRAPH_TOKEN")
    if env:
        return Stored(env.strip(), "env NOGRAPH_TOKEN")
    kr = _keyring()
    if kr is not None:
        try:
            token = kr.get_password(SERVICE, auth_url)
        except Exception:
            token = None
        if token:
            return Stored(token, "credential store")
    token = _read_file().get(auth_url)
    if token:
        return Stored(token, str(_file()))
    return None


def put(auth_url: str, token: str) -> str:
    """Store token for auth_url and say where it went."""
    kr = _keyring()
    if kr is not None:
        try:
            kr.set_password(SERVICE, auth_url, token)
        except Exception:
            pass
        else:
            # A copy left in the file from an earlier fallback would outlive
            # this one; remove it.
            _forget_file(auth_url)
            return "credential store"
    tokens = _read_file()
    tokens[auth_url] = token
    _write_file(tokens)
    return str(_file())


def delete(auth_url: str) -> bool:
    """Forget the token for auth_url, wherever it is. Reports whether there was one."""
    removed = False
    kr = _keyring()
    if kr is not None:
        try:
            if kr.get_password(SERVICE, auth_url):
                kr.delete_password(SERVICE, auth_url)
                removed = True
        except Exception:
            pass
    return _forget_file(auth_url) or removed


def _forget_file(auth_url: str) -> bool:
    tokens = _read_file()
    if auth_url not in tokens:
        return False
    del tokens[auth_url]
    _write_file(tokens)
    return True
