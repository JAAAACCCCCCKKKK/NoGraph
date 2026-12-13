"""Where the three services are, and where this client keeps its files.

NoGraph is three services, each on its own address: auth (tokens), forum and
chat. The defaults are the public deployment at nograph.cc. A local stack
started with the root docker-compose.yml is at http://127.0.0.1:8080, 8081 and
8082 - 127.0.0.1 rather than localhost, as the platform README insists: auth's
OAuth state cookie is host-scoped, and the callback is registered on 127.0.0.1.

Precedence, highest first: an environment variable, the config file, the
default. The config file is JSON in the user's config directory, which
NOGRAPH_CONFIG_DIR overrides.
"""

from __future__ import annotations

import json
import os
from dataclasses import dataclass, field
from pathlib import Path

import platformdirs

SERVICES = ("auth", "forum", "chat")

DEFAULT_URLS = {
    "auth": "https://auth.nograph.cc",
    "forum": "https://forum.nograph.cc",
    "chat": "https://chat.nograph.cc",
}

# The keys `nograph config set` accepts, and the environment variable that
# overrides each.
KEYS = {f"{service}-url": f"NOGRAPH_{service.upper()}_URL" for service in SERVICES}


def config_dir() -> Path:
    override = os.environ.get("NOGRAPH_CONFIG_DIR")
    if override:
        return Path(override)
    return Path(platformdirs.user_config_dir("nograph", appauthor=False))


@dataclass
class Config:
    """The resolved configuration, and what the file itself says."""

    urls: dict[str, str]
    # What the config file holds, so `config set` can rewrite it without
    # baking environment overrides into it.
    stored: dict[str, str] = field(default_factory=dict)

    def url(self, service: str) -> str:
        return self.urls[service]

    def source(self, key: str) -> str:
        if os.environ.get(KEYS[key]):
            return "env " + KEYS[key]
        if key in self.stored:
            return "config file"
        return "default"


def path() -> Path:
    return config_dir() / "config.json"


def load() -> Config:
    stored: dict[str, str] = {}
    if path().exists():
        try:
            raw = json.loads(path().read_text(encoding="utf-8"))
        except (OSError, ValueError) as e:
            raise ConfigError(f"cannot read {path()}: {e}") from e
        if not isinstance(raw, dict):
            raise ConfigError(f"{path()} does not hold a JSON object")
        stored = {k: v for k, v in raw.items() if k in KEYS and isinstance(v, str)}

    urls = {}
    for service in SERVICES:
        key = f"{service}-url"
        value = os.environ.get(KEYS[key]) or stored.get(key) or DEFAULT_URLS[service]
        urls[service] = value.rstrip("/")
    return Config(urls=urls, stored=stored)


def save(stored: dict[str, str]) -> None:
    config_dir().mkdir(parents=True, exist_ok=True)
    path().write_text(json.dumps(stored, indent=2, sort_keys=True) + "\n", encoding="utf-8")


class ConfigError(Exception):
    pass
