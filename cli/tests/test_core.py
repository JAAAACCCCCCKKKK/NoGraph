"""Configuration, credentials, HTTP error mapping and output."""

from __future__ import annotations

import os
import stat
import subprocess
import sys

import httpx
import keyring
import pytest
from keyring.backend import KeyringBackend

from nograph_cli import api, browser, config, credentials
from nograph_cli.output import clean, truncate, width

# ---- config -----------------------------------------------------------------


def test_defaults_are_the_public_deployment():
    cfg = config.load()
    assert cfg.url("auth") == "https://auth.nograph.cc"
    assert cfg.url("forum") == "https://forum.nograph.cc"
    assert cfg.url("chat") == "https://chat.nograph.cc"
    assert cfg.source("chat-url") == "default"


def test_environment_beats_the_file_which_beats_the_default(monkeypatch):
    config.save({"chat-url": "https://chat.example/"})
    assert config.load().url("chat") == "https://chat.example"  # trailing slash dropped
    assert config.load().source("chat-url") == "config file"
    monkeypatch.setenv("NOGRAPH_CHAT_URL", "http://10.0.0.5:8082")
    assert config.load().url("chat") == "http://10.0.0.5:8082"
    assert config.load().source("chat-url") == "env NOGRAPH_CHAT_URL"


def test_a_broken_config_file_is_reported():
    config.config_dir().mkdir(parents=True)
    config.path().write_text("[1, 2", encoding="utf-8")
    with pytest.raises(config.ConfigError):
        config.load()


def test_config_set_and_unset(run):
    assert run("config", "set", "chat-url", "ftp://nope").exit_code == 1
    assert run("config", "set", "chat-url", "https://chat.example").exit_code == 0
    assert config.load().url("chat") == "https://chat.example"
    assert run("config", "unset", "chat-url").exit_code == 0
    assert config.load().url("chat") == "https://chat.nograph.cc"


# ---- credentials ------------------------------------------------------------

AUTH = "http://127.0.0.1:8080"


def test_without_a_keyring_the_token_goes_to_an_owner_only_file():
    assert credentials.put(AUTH, "ngp_x") == str(credentials._file())
    assert credentials.get(AUTH).token == "ngp_x"
    if sys.platform != "win32":
        mode = stat.S_IMODE(os.stat(credentials._file()).st_mode)
        assert mode == 0o600
    assert credentials.delete(AUTH) is True
    assert credentials.get(AUTH) is None
    assert credentials.delete(AUTH) is False


def test_tokens_are_kept_per_auth_server():
    credentials.put(AUTH, "ngp_one")
    credentials.put("https://auth.example", "ngp_two")
    assert credentials.get(AUTH).token == "ngp_one"
    assert credentials.get("https://auth.example").token == "ngp_two"


def test_the_environment_overrides_what_is_stored(monkeypatch):
    credentials.put(AUTH, "ngp_stored")
    monkeypatch.setenv("NOGRAPH_TOKEN", "ngp_from_env")
    stored = credentials.get(AUTH)
    assert (stored.token, stored.source) == ("ngp_from_env", "env NOGRAPH_TOKEN")


class MemoryKeyring(KeyringBackend):
    priority = 1

    def __init__(self, fail: bool = False):
        super().__init__()
        self.items: dict[tuple[str, str], str] = {}
        self.fail = fail

    def get_password(self, service, username):
        return self.items.get((service, username))

    def set_password(self, service, username, password):
        if self.fail:
            raise keyring.errors.PasswordSetError("locked")
        self.items[(service, username)] = password

    def delete_password(self, service, username):
        self.items.pop((service, username), None)


@pytest.fixture
def memory_keyring(monkeypatch):
    monkeypatch.setenv("NOGRAPH_KEYRING", "1")
    previous = keyring.get_keyring()
    backend = MemoryKeyring()
    keyring.set_keyring(backend)
    yield backend
    keyring.set_keyring(previous)


def test_with_a_keyring_the_token_goes_there_and_not_to_the_file(memory_keyring):
    credentials._write_file({AUTH: "ngp_old_fallback"})
    assert credentials.put(AUTH, "ngp_new") == "credential store"
    assert memory_keyring.items[("nograph", AUTH)] == "ngp_new"
    assert AUTH not in credentials._read_file()  # the stale copy is gone
    assert credentials.get(AUTH).source == "credential store"
    credentials.delete(AUTH)
    assert memory_keyring.items == {}


def test_a_keyring_that_refuses_falls_back_to_the_file(memory_keyring):
    memory_keyring.fail = True
    assert credentials.put(AUTH, "ngp_x") == str(credentials._file())
    assert credentials.get(AUTH).token == "ngp_x"


# ---- api --------------------------------------------------------------------


def client_answering(status: int, body=None, headers=None, token="ngp_x") -> api.Client:
    def handle(request: httpx.Request) -> httpx.Response:
        return httpx.Response(status, json=body, headers=headers)

    return api.Client(config.load(), token, httpx.MockTransport(handle))


@pytest.mark.parametrize(
    ("status", "code"),
    [(400, 1), (401, 3), (403, 4), (404, 1), (409, 1), (500, 1), (503, 5)],
)
def test_statuses_map_to_exit_codes(status, code):
    with pytest.raises(api.APIError) as e:
        client_answering(status, {"error": "nope"}).get("chat", "/rooms")
    assert e.value.exit_code == code
    assert "chat: nope" in str(e.value)


def test_a_401_says_how_to_recover_and_a_429_says_when():
    with pytest.raises(api.APIError, match="nograph login"):
        client_answering(401, {"error": "a valid API token is required"}).get("auth", "/auth/me")
    with pytest.raises(api.APIError, match="retry in 7s"):
        client_answering(429, {"error": "slow down"}, {"Retry-After": "7"}).get("chat", "/rooms")


def test_a_401_without_a_token_does_not_suggest_logging_in():
    # A refused recovery code: the person is there because they cannot log in.
    refused = client_answering(401, {"error": "invalid or already used recovery code"})
    with pytest.raises(api.APIError) as caught:
        refused.post("auth", "/auth/recovery/tokens", json={}, auth=False)
    assert "nograph login" not in str(caught.value)
    assert caught.value.exit_code == api.EXIT_UNAUTHENTICATED


def test_no_token_is_caught_before_sending():
    with pytest.raises(api.NotLoggedIn) as e:
        client_answering(200, {}, token=None).get("chat", "/rooms")
    assert e.value.exit_code == 3


def test_an_unreachable_service_is_unavailable():
    def refuse(request):
        raise httpx.ConnectError("refused", request=request)

    client = api.Client(config.load(), "ngp_x", httpx.MockTransport(refuse))
    with pytest.raises(api.CLIError, match="cannot reach forum") as e:
        client.get("forum", "/boards", auth=False)
    assert e.value.exit_code == 5


def test_the_token_is_sent_only_when_asked():
    seen = []

    def handle(request):
        seen.append(request.headers.get("Authorization"))
        return httpx.Response(200, json={})

    client = api.Client(config.load(), "ngp_x", httpx.MockTransport(handle))
    client.get("forum", "/boards", auth=False)
    client.get("chat", "/rooms")
    assert seen == [None, "Bearer ngp_x"]


# ---- output -----------------------------------------------------------------


def test_clean_drops_what_a_terminal_would_act_on():
    hostile = "hi\x1b[2J\x1b]0;pwned\x07 there‮evil\r\nnext"
    # The escape and bell bytes go, so what is left is inert text.
    assert clean(hostile) == "hi[2J]0;pwned thereevil  next"
    assert "\x1b" not in clean(hostile)
    assert "‮" not in clean(hostile)
    assert clean("a\nb", keep_newlines=True) == "a\nb"
    assert clean(None) == ""


def test_width_counts_terminal_cells():
    assert width("abc") == 3
    assert width("你好") == 4
    assert width("é") == 1  # e + combining accent
    assert truncate("你好世界", 5) == "你好…"
    assert truncate("short", 10) == "short"


# ---- browser ----------------------------------------------------------------

URL = "http://127.0.0.1:8080/auth/github/issue?name=a+b&permissions=x"


@pytest.fixture
def launched(monkeypatch):
    """What open_url would start, recorded instead of started."""
    started: list[list[str]] = []
    monkeypatch.setattr(browser.subprocess, "Popen", lambda args, **_: started.append(args))
    monkeypatch.setattr(
        browser.webbrowser, "open", lambda url: started.append(["webbrowser", url]) or True
    )
    monkeypatch.delenv("BROWSER", raising=False)
    return started


def on_path(monkeypatch, *names):
    def which(name):
        return f"/bin/{name}" if name in names else None

    monkeypatch.setattr(browser.shutil, "which", which)


@pytest.mark.parametrize(
    ("available", "expected"),
    [
        (("wslview", "rundll32.exe"), ["/bin/wslview", URL]),
        (("rundll32.exe",), ["/bin/rundll32.exe", "url.dll,FileProtocolHandler", URL]),
        ((), ["webbrowser", URL]),
    ],
)
def test_from_wsl_the_url_goes_to_windows_whole(monkeypatch, launched, available, expected):
    monkeypatch.setattr(browser, "in_wsl", lambda: True)
    on_path(monkeypatch, *available)
    assert browser.open_url(URL)
    assert launched == [expected]


def test_outside_wsl_or_with_browser_set_webbrowser_decides(monkeypatch, launched):
    on_path(monkeypatch, "wslview")
    monkeypatch.setattr(browser, "in_wsl", lambda: False)
    browser.open_url(URL)
    monkeypatch.setattr(browser, "in_wsl", lambda: True)
    monkeypatch.setenv("BROWSER", "firefox")
    browser.open_url(URL)
    assert launched == [["webbrowser", URL], ["webbrowser", URL]]


def test_wsl_is_recognised(monkeypatch):
    monkeypatch.setattr(browser.sys, "platform", "linux")
    monkeypatch.setattr(browser.platform, "release", lambda: "6.8.0-45-generic")
    monkeypatch.setenv("WSL_DISTRO_NAME", "Ubuntu")
    assert browser.in_wsl()
    monkeypatch.delenv("WSL_DISTRO_NAME")
    assert not browser.in_wsl()
    monkeypatch.setattr(browser.platform, "release", lambda: "5.15.167.4-microsoft-standard-WSL2")
    assert browser.in_wsl()
    monkeypatch.setattr(browser.sys, "platform", "win32")
    assert not browser.in_wsl()


def test_a_failing_helper_cannot_write_into_the_prompt(capfd):
    with browser._stderr_silenced():
        noise = "import sys; sys.stderr.write('gio: Operation not supported')"
        subprocess.run([sys.executable, "-c", noise], check=True)
    os.write(2, b"after")
    assert capfd.readouterr().err == "after"
