"""Each command against a fake of the services: what it sends, what it prints, how it exits."""

from __future__ import annotations

import json

import pytest

from nograph_cli import config, credentials
from nograph_cli import main as main_module
from nograph_cli.api import CLIError
from nograph_cli.main import parse_token

from .conftest import TOKEN, own_tokens

ME = {
    "id": "acc-1",
    "created_at": "2026-12-01T10:00:00Z",
    "max_tokens": 5,
    "tokens_used": 1,
    "token_permissions": [],
    "account_permissions": [],
}
AUTH = config.DEFAULT_URLS["auth"]
ROOM_A = "5d0c0000-0000-4000-8000-00000000000a"
ROOM_B = "5d0c1111-0000-4000-8000-00000000000b"
BOB = "9f1c0000-0000-4000-8000-000000000b0b"


# ---- login, logout, whoami, status ---------------------------------------------


def test_parse_token_takes_the_token_or_the_whole_page():
    assert parse_token("  ngp_abc \n") == ("ngp_abc", [])
    assert parse_token('"ngp_abc"') == ("ngp_abc", [])
    page = json.dumps({"token": "ngp_abc", "recovery_codes": ["ngr_1", "ngr_2"]})
    assert parse_token(page) == ("ngp_abc", ["ngr_1", "ngr_2"])
    for bad in ("hello", "{not json", '{"token": "xyz"}'):
        with pytest.raises(CLIError):
            parse_token(bad)


def test_login_checks_the_token_before_keeping_it(run, fake):
    fake.on("auth", "GET", "/auth/me", (200, ME))
    result = run("login", "--with-token", token=None, input=TOKEN + "\n")
    assert result.exit_code == 0, result.output
    assert credentials.get(AUTH).token == TOKEN
    assert fake.called("auth", "GET", "/auth/me")[0].headers["Authorization"] == f"Bearer {TOKEN}"
    # No credential store in the tests: the person is told where it went.
    assert "readable only by you" in result.output


def test_login_with_token_at_a_terminal_prompts_for_one_line(run, fake, monkeypatch):
    # Waiting for the end of input there would look like a hang.
    monkeypatch.setattr(main_module, "stdin_is_terminal", lambda: True)
    fake.on("auth", "GET", "/auth/me", (200, ME))
    result = run("login", "--with-token", token=None, input=TOKEN + "\n")
    assert result.exit_code == 0, result.output
    assert "token:" in result.output
    assert TOKEN not in result.output  # not echoed
    assert credentials.get(AUTH).token == TOKEN


def test_login_refuses_a_token_auth_does_not_know(run, fake):
    fake.on("auth", "GET", "/auth/me", (401, {"error": "a valid API token is required"}))
    result = run("login", "--with-token", token=None, input=TOKEN)
    assert result.exit_code == 3
    assert "does not recognise" in result.output
    assert credentials.get(AUTH) is None


def test_login_through_the_browser_prompts_and_reminds_about_recovery_codes(run, fake):
    fake.on("auth", "GET", "/auth/me", (200, ME))
    page = json.dumps({"token": TOKEN, "recovery_codes": ["ngr_1"]})
    result = run("login", "--no-browser", "--name", "test box", token=None, input=page + "\n")
    assert result.exit_code == 0, result.output
    assert "/auth/github/issue?name=test+box" in result.output
    assert "recovery codes" in result.output
    assert credentials.get(AUTH).token == TOKEN


@pytest.mark.parametrize(
    ("started", "hint"),
    [(True, "If none opened, open this address"), (False, "Open this address in a browser")],
)
def test_login_opens_the_browser_and_prints_the_address_anyway(
    run, fake, monkeypatch, started, hint
):
    opened: list[str] = []
    monkeypatch.setattr(main_module, "open_url", lambda url: opened.append(url) or started)
    fake.on("auth", "GET", "/auth/me", (200, ME))
    result = run("login", "--name", "test box", token=None, input=TOKEN)
    assert result.exit_code == 0, result.output
    assert opened == [f"{AUTH}/auth/github/issue?name=test+box"]
    assert hint in result.output
    assert opened[0] in result.output


def test_login_requests_permissions_and_says_which_were_not_granted(run, fake):
    fake.on("auth", "GET", "/auth/me", (200, {**ME, "token_permissions": ["forum.moderate"]}))
    result = run(
        "login",
        "--no-browser",
        "--name",
        "mod",
        "--permissions",
        "forum.moderate, chat.moderate",
        token=None,
        input=TOKEN,
    )
    assert result.exit_code == 0, result.output
    assert "/auth/github/issue?name=mod&permissions=forum.moderate,chat.moderate" in result.output
    assert "Not granted: chat.moderate." in result.output


def test_login_will_not_take_permissions_for_an_existing_token(run, fake):
    args = ("login", "--with-token", "--permissions", "forum.moderate")
    result = run(*args, token=None, input=TOKEN)
    assert result.exit_code == 2
    assert not fake.called("auth", "GET", "/auth/me")


def test_logout_forgets_and_optionally_deletes_on_the_server(run, fake):
    credentials.put(AUTH, TOKEN)
    fake.on("auth", "GET", "/auth/tokens", (200, own_tokens()))
    fake.on(
        "auth",
        "DELETE",
        "/auth/tokens/11111111-1111-4111-8111-111111111111",
        (200, {"message": "Token deleted"}),
    )
    result = run("logout", "--delete", token=None)
    assert result.exit_code == 0, result.output
    assert credentials.get(AUTH) is None
    assert (
        len(fake.called("auth", "DELETE", "/auth/tokens/11111111-1111-4111-8111-111111111111")) == 1
    )


def test_whoami_names_the_actor_id_others_use(run, fake):
    fake.on("auth", "GET", "/auth/me", (200, ME))
    fake.on("auth", "GET", "/auth/tokens", (200, own_tokens()))
    fake.on("forum", "GET", "/profiles/me", (404, {"error": "profile not found"}))
    result = run("whoami")
    assert result.exit_code == 0, result.output
    assert "11111111-1111-4111-8111-111111111111" in result.output
    assert "nograph profile set" in result.output

    data = json.loads(run("--json", "whoami").output)
    assert data["token"]["id"] == "11111111-1111-4111-8111-111111111111"
    assert data["profile"] is None


def test_commands_needing_a_token_say_so(run):
    result = run("chat", "rooms", token=None)
    assert result.exit_code == 3
    assert "nograph login" in result.output


def test_status_reports_each_service_and_fails_if_one_is_down(run, fake):
    fake.on("auth", "GET", "/readyz", (200, {"status": "ready"}))
    fake.on("forum", "GET", "/readyz", (200, {"status": "ready"}))
    fake.on("chat", "GET", "/readyz", (503, {"error": "redis down"}))
    result = run("status")
    assert result.exit_code == 5
    assert "not ready (503)" in result.output
    fake.on("chat", "GET", "/readyz", (200, {"status": "ready"}))
    assert run("status").exit_code == 0


# ---- tokens, admin, recovery, profile ------------------------------------------


def test_tokens_list_marks_the_one_in_use(run, fake):
    other = {
        "id": "2222",
        "name": "phone",
        "prefix": "ngp_Zz9",
        "created_at": None,
        "last_used_at": None,
        "revoked_at": "2026-12-02T00:00:00Z",
        "suspended": True,
        "permissions": ["tokens.revoke"],
    }
    fake.on("auth", "GET", "/auth/tokens", (200, own_tokens(other)))
    result = run("tokens", "list")
    assert result.exit_code == 0, result.output
    lines = result.output.splitlines()
    assert next(line for line in lines if "laptop" in line).startswith("*")
    assert "revoked" in next(line for line in lines if "phone" in line)
    assert "2 of 5 slots used" in result.output


def test_renaming_and_deleting_tokens(run, fake):
    fake.on(
        "auth",
        "POST",
        "/auth/tokens/2222/rename",
        (200, {"message": "Token renamed", "name": "desk"}),
    )
    assert run("tokens", "rename", "2222", "desk").exit_code == 0
    assert fake.called("auth", "POST", "/auth/tokens/2222/rename")[0].body == {"new_name": "desk"}

    fake.on("auth", "GET", "/auth/tokens", (200, own_tokens()))
    fake.on("auth", "DELETE", "/auth/tokens/2222", (200, {"message": "Token deleted"}))
    assert run("tokens", "delete", "2222", input="n\n").exit_code == 1  # declined
    assert not fake.called("auth", "DELETE", "/auth/tokens/2222")
    assert run("tokens", "delete", "2222", "--yes").exit_code == 0
    assert fake.called("auth", "DELETE", "/auth/tokens/2222")


def test_admin_actions_and_a_missing_permission(run, fake):
    fake.on("auth", "POST", "/auth/tokens/2222/suspend", (200, {"message": "Token suspended"}))
    assert run("admin", "suspend", "2222").exit_code == 0
    fake.on(
        "auth",
        "POST",
        "/auth/tokens/2222/revoke",
        (403, {"error": "this token does not carry the tokens.revoke permission"}),
    )
    result = run("admin", "revoke", "2222", "--yes")
    assert result.exit_code == 4
    assert "tokens.revoke" in result.output


def test_recovery_sends_the_code_and_no_token(run, fake):
    fake.on(
        "auth", "POST", "/auth/recovery/tokens", (200, {**own_tokens(), "recovery_codes_left": 9})
    )
    result = run("recovery", "list", input="ngr_secret\n")
    assert result.exit_code == 0, result.output
    call = fake.called("auth", "POST", "/auth/recovery/tokens")[0]
    assert call.body == {"recovery_code": "ngr_secret"}
    assert "Authorization" not in call.headers
    assert "Recovery codes left: 9" in result.output


def test_profile(run, fake):
    fake.on("forum", "PUT", "/profiles/me", (200, {"actor_id": "a", "display_name": "Alice"}))
    assert "You are now Alice" in run("profile", "set", "Alice").output
    fake.on(
        "forum",
        "GET",
        f"/profiles/{BOB}",
        (200, {"actor_id": BOB, "display_name": "Bob", "online": True}),
    )
    assert "online:       yes" in run("profile", "show", BOB).output


def test_no_profile_of_your_own_is_said_once(run, fake):
    fake.on("forum", "GET", "/profiles/me", (404, {"error": "PUT /profiles/me to create one"}))
    result = run("profile", "show")
    assert result.exit_code == 1
    assert result.output.count("no profile yet") == 1
    assert "PUT /profiles/me" not in result.output


# ---- forum --------------------------------------------------------------------

THREAD = {
    "id": "0b9c0000-0000-4000-8000-000000000001",
    "board_slug": "general",
    "title": "Hello\x1b[31m red",
    "author": {"id": BOB, "display_name": None},
    "pinned": True,
    "locked": False,
    "post_count": 2,
    "last_post_at": "2026-12-04T09:00:00Z",
    "created_at": "2026-12-04T08:00:00Z",
}


def test_threads_are_listed_safely_with_a_next_page_hint(run, fake):
    fake.on(
        "forum",
        "GET",
        "/boards/general/threads",
        (200, {"threads": [THREAD], "next_cursor": "abc"}),
    )
    result = run("forum", "threads", "general", "--limit", "1", token=None)
    assert result.exit_code == 0, result.output
    assert "\x1b" not in result.output  # the title's escape never reaches the terminal
    assert "Hello[31m red" in result.output
    assert f"({BOB[:8]})" in result.output  # no display name: the actor ID stands in
    assert "--cursor abc --limit 1" in result.output  # the next page is the same size
    assert fake.calls[0].params == {"limit": "1"}


def test_reading_a_thread(run, fake):
    tid = THREAD["id"]
    fake.on("forum", "GET", f"/threads/{tid}", (200, THREAD))
    fake.on(
        "forum",
        "GET",
        f"/threads/{tid}/posts",
        (
            200,
            {
                "posts": [
                    {
                        "id": 1,
                        "thread_id": tid,
                        "author": {"id": BOB, "display_name": "Bob"},
                        "body": "line one\nline two",
                        "deleted": False,
                        "created_at": "2026-12-04T08:00:00Z",
                        "edited_at": None,
                    },
                    {
                        "id": 2,
                        "thread_id": tid,
                        "author": {"id": BOB, "display_name": "Bob"},
                        "body": "",
                        "deleted": True,
                        "created_at": "2026-12-04T08:30:00Z",
                        "edited_at": None,
                    },
                ],
                "next_after": None,
            },
        ),
    )
    result = run("forum", "read", tid, token=None)
    assert result.exit_code == 0, result.output
    assert "  line one\n  line two" in result.output
    assert "[deleted]" in result.output
    assert "[pinned]" in result.output


def test_reading_on_keeps_the_page_size(run, fake):
    tid = THREAD["id"]
    fake.on("forum", "GET", f"/threads/{tid}", (200, THREAD))
    fake.on("forum", "GET", f"/threads/{tid}/posts", (200, {"posts": [], "next_after": 9}))
    result = run("forum", "read", tid, "--limit", "3", token=None)
    assert f"more: nograph forum read {tid} --after 9 --limit 3" in result.output


def test_posting_reads_the_body_from_stdin(run, fake):
    fake.on(
        "forum", "POST", "/boards/general/threads", (201, {"thread": THREAD, "post": {"id": 1}})
    )
    result = run("forum", "post", "general", "Hello", "-", input="first post\n")
    assert result.exit_code == 0, result.output
    assert fake.calls[0].body == {"title": "Hello", "body": "first post"}
    assert run("forum", "reply", THREAD["id"], "-", input="   \n").exit_code == 1  # empty


def test_editing_a_thread_needs_something_to_change(run, fake):
    assert run("forum", "edit-thread", THREAD["id"]).exit_code == 2
    fake.on("forum", "PATCH", f"/threads/{THREAD['id']}", (200, THREAD))
    assert run("forum", "edit-thread", THREAD["id"], "--lock", "--unpin").exit_code == 0
    assert fake.calls[-1].body == {"pinned": False, "locked": True}


def test_watching_a_board_that_does_not_exist_fails_before_connecting(run, fake):
    fake.on("forum", "GET", "/boards/nope", (404, {"error": "board not found"}))
    result = run("forum", "watch", "board", "nope")
    assert result.exit_code == 1
    assert "board not found" in result.output


# ---- chat ---------------------------------------------------------------------

ROOMS = {
    "rooms": [
        {
            "id": ROOM_A,
            "kind": "public",
            "name": "Lobby",
            "thread_id": None,
            "created_by": BOB,
            "created_at": "2026-12-01T00:00:00Z",
            "role": "member",
        },
        {
            "id": ROOM_B,
            "kind": "direct",
            "name": "",
            "thread_id": None,
            "created_by": BOB,
            "created_at": "2026-12-02T00:00:00Z",
            "role": "member",
            "peer_id": BOB,
        },
    ]
}


@pytest.fixture
def rooms(fake):
    fake.on("chat", "GET", "/rooms", (200, ROOMS))
    fake.on("chat", "GET", "/rooms/public", (200, {"rooms": [ROOMS["rooms"][0]]}))


def test_a_room_is_named_by_id_prefix_or_name(run, fake, rooms):
    fake.on("chat", "POST", f"/rooms/{ROOM_A}/messages", (201, {"id": 7}))
    assert run("chat", "send", "lobby", "hi").exit_code == 0  # by name, any case
    assert run("chat", "send", ROOM_A[:8] + "00", "hi").exit_code == 1  # no such prefix
    result = run("chat", "send", "5d0c", "hi")  # both rooms start with it
    assert result.exit_code == 1
    assert "more than one room" in result.output
    assert run("chat", "send", "5d0c0000", "hi").exit_code == 0
    assert [c.body for c in fake.called("chat", "POST", f"/rooms/{ROOM_A}/messages")] == [
        {"body": "hi"},
        {"body": "hi"},
    ]


def test_history_reads_oldest_first_with_names(run, fake, rooms):
    fake.on(
        "chat",
        "GET",
        f"/rooms/{ROOM_A}/messages",
        (
            200,
            {
                "messages": [
                    {
                        "id": 9,
                        "room_id": ROOM_A,
                        "author_id": BOB,
                        "body": "second",
                        "deleted": False,
                        "created_at": "2026-12-04T10:01:00Z",
                        "edited_at": None,
                    },
                    {
                        "id": 8,
                        "room_id": ROOM_A,
                        "author_id": BOB,
                        "body": "first",
                        "deleted": False,
                        "created_at": "2026-12-04T10:00:00Z",
                        "edited_at": None,
                    },
                ],
                "next_before": 8,
            },
        ),
    )
    fake.on(
        "chat",
        "GET",
        f"/rooms/{ROOM_A}/members",
        (200, {"members": [{"actor_id": BOB, "display_name": "Bob", "role": "owner"}]}),
    )
    result = run("chat", "history", "Lobby")
    assert result.exit_code == 0, result.output
    assert result.output.index("first") < result.output.index("second")
    assert "Bob: first" in result.output
    assert "--before 8" in result.output
    # The next page keeps the size asked for, and a room name with a space
    # is quoted so the hint can be pasted as it is.
    paged = run("chat", "history", "Lobby", "--limit", "2").output
    assert "older: nograph chat history Lobby --before 8 --limit 2" in paged
    renamed = {**ROOMS["rooms"][0], "name": "Big room"}
    fake.on("chat", "GET", "/rooms", (200, {"rooms": [renamed]}))
    fake.on("chat", "GET", "/rooms/public", (200, {"rooms": [renamed]}))
    assert "history 'Big room' --before 8" in run("chat", "history", "Big room").output


def test_leaving_a_room_you_own_asks_first(run, fake):
    fake.on("chat", "GET", f"/rooms/{ROOM_A}", (200, {**ROOMS["rooms"][0], "role": "owner"}))
    fake.on("chat", "POST", f"/rooms/{ROOM_A}/leave", (204, None))

    declined = run("chat", "leave", ROOM_A, input="n\n")
    assert declined.exit_code == 1
    assert "no owner, for good" in declined.output
    assert fake.called("chat", "POST", f"/rooms/{ROOM_A}/leave") == []

    assert run("chat", "leave", ROOM_A, "--yes").exit_code == 0
    assert len(fake.called("chat", "POST", f"/rooms/{ROOM_A}/leave")) == 1


def test_leaving_a_room_you_do_not_own_just_leaves(run, fake):
    fake.on("chat", "GET", f"/rooms/{ROOM_A}", (200, ROOMS["rooms"][0]))  # a member
    fake.on("chat", "POST", f"/rooms/{ROOM_A}/leave", (204, None))
    result = run("chat", "leave", ROOM_A)
    assert result.exit_code == 0, result.output
    assert "for good" not in result.output


def test_deleting_a_message_asks_first(run, fake):
    fake.on("chat", "DELETE", "/messages/7", (204, None))
    assert run("chat", "delete", "7", input="n\n").exit_code == 1
    assert fake.called("chat", "DELETE", "/messages/7") == []
    assert run("chat", "delete", "7", "--yes").exit_code == 0
    assert len(fake.called("chat", "DELETE", "/messages/7")) == 1


def test_adding_a_member_says_who_may():
    help_text = main_module.cli.commands["chat"].commands["add"].help
    assert "you own" in help_text and "private room (owner only)" not in help_text


def test_dm_and_room_creation(run, fake):
    fake.on("chat", "POST", "/dms", (201, ROOMS["rooms"][1]))
    result = run("chat", "dm", BOB)
    assert result.exit_code == 0 and ROOM_B in result.output
    fake.on("chat", "POST", "/rooms", (201, ROOMS["rooms"][0]))
    assert run("chat", "create", "Secret", "--private").exit_code == 0
    assert fake.called("chat", "POST", "/rooms")[0].body == {"name": "Secret", "kind": "private"}


# ---- inbox --------------------------------------------------------------------


def test_inbox_list_and_marking_read(run, fake):
    fake.on(
        "chat",
        "GET",
        "/notifications",
        (
            200,
            {
                "notifications": [
                    {
                        "id": 2,
                        "kind": "forum.reply",
                        "title": "Bob replied to Hello",
                        "body": "hi",
                        "link": "/threads/x",
                        "occurred_at": "2026-12-04T10:00:00Z",
                        "read_at": None,
                    },
                ],
                "next_before": None,
                "unread_count": 1,
                "version": 4,
            },
        ),
    )
    result = run("inbox", "list", "--unread")
    assert result.exit_code == 0, result.output
    assert "●" in result.output and "1 unread" in result.output
    assert fake.calls[-1].params == {"unread": "1"}

    fake.on("chat", "POST", "/notifications/2/read", (200, {"unread_count": 0, "version": 5}))
    fake.on("chat", "POST", "/notifications/3/read", (200, {"unread_count": 0, "version": 5}))
    assert "Marked 2 read; 0 unread" in run("inbox", "read", "2", "3").output

    fake.on("chat", "POST", "/notifications/read-all", (200, {"unread_count": 0, "version": 6}))
    data = json.loads(run("--json", "inbox", "read-all").output)
    assert data == {"unread_count": 0, "version": 6}


def test_inbox_paging_keeps_the_filter_and_the_size(run, fake):
    fake.on(
        "chat",
        "GET",
        "/notifications",
        (200, {"notifications": [], "next_before": 2, "unread_count": 0, "version": 1}),
    )
    result = run("inbox", "list", "--unread", "--limit", "5")
    assert "older: nograph inbox list --before 2 --unread --limit 5" in result.output


def test_whoami_still_answers_for_a_suspended_token(run, fake):
    fake.on("auth", "GET", "/auth/me", (200, ME))
    fake.on(
        "auth",
        "GET",
        "/auth/tokens",
        (200, {"tokens": [{**own_tokens()["tokens"][0], "suspended": True}]}),
    )
    fake.on("forum", "GET", "/profiles/me", (403, {"error": "this token is suspended or revoked"}))
    result = run("whoami")
    assert result.exit_code == 0, result.output
    assert "state:        suspended" in result.output
    assert "display name: (unavailable: forum: this token is suspended or revoked)" in result.output


def test_logout_with_nothing_kept_says_so_once(run):
    result = run("logout", token=None)
    assert result.exit_code == 0
    assert "nothing to forget" in result.output
    assert "Forgot" not in result.output


def test_one_post_is_not_posts():
    from nograph_cli.forum import describe_event

    line = describe_event({"type": "thread.updated", "data": {"title": "t", "post_count": 1}})
    assert line.endswith("'t': 1 post")


def test_a_piped_recovery_code_is_read_from_the_pipe(run, fake):
    fake.on("auth", "POST", "/auth/recovery/tokens", (401, {"error": "invalid recovery code"}))
    result = run("recovery", "list", input="ngr_piped\n", token=None)
    assert fake.called("auth", "POST", "/auth/recovery/tokens")[0].body == {
        "recovery_code": "ngr_piped"
    }
    assert "recovery code:" not in result.output  # no prompt: it came from the pipe
    assert "nograph login" not in result.output
    assert run("recovery", "list", input="\n", token=None).exit_code == 1
