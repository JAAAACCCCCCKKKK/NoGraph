"""The inbox sync rules from services/chat/README.md, "Keeping clients in step"."""

from __future__ import annotations

from nograph_cli.sync import Inbox


def entry(nid: int, read: bool = False) -> dict:
    return {
        "id": nid,
        "kind": "forum.reply",
        "title": f"n{nid}",
        "body": "",
        "link": "",
        "occurred_at": "2026-12-04T10:00:00Z",
        "read_at": "2026-12-04T10:05:00Z" if read else None,
    }


def page(version: int, unread: int, *entries: dict) -> dict:
    return {
        "notifications": list(entries),
        "next_before": None,
        "unread_count": unread,
        "version": version,
    }


def arrival(nid: int, version: int, unread: int) -> tuple[str, dict]:
    return "notification", {"notification": entry(nid), "unread_count": unread, "version": version}


def read(ids: list[int], version: int, unread: int) -> tuple[str, dict]:
    return "notifications.read", {
        "ids": ids,
        "read_at": "2026-12-04T11:00:00Z",
        "unread_count": unread,
        "version": version,
    }


def test_loading_sets_the_version_and_count():
    inbox = Inbox()
    assert not inbox.loaded
    change = inbox.load(page(3, 2, entry(3), entry(2), entry(1, read=True)))
    assert (inbox.version, inbox.unread) == (3, 2)
    assert [e["id"] for e in change.arrived] == [3, 2, 1]


def test_the_next_version_is_applied():
    inbox = Inbox()
    inbox.load(page(3, 2, entry(3), entry(2)))
    change = inbox.apply(*arrival(4, version=4, unread=3))
    assert [e["id"] for e in change.arrived] == [4]
    assert change.count_changed and not change.resync
    assert (inbox.version, inbox.unread) == (4, 3)

    change = inbox.apply(*read([3, 4], version=5, unread=1))
    assert change.read == [3, 4]
    assert (inbox.version, inbox.unread) == (5, 1)
    assert inbox.entries[3]["read_at"] is not None


def test_a_late_push_is_old_news_for_the_count_but_its_facts_still_hold():
    inbox = Inbox()
    inbox.load(page(5, 0, entry(4, read=True)))
    # Version 4 arrives after 5 was loaded: it re-announces entry 4, unread.
    change = inbox.apply(*arrival(4, version=4, unread=1))
    assert change.arrived == []  # already known
    assert not change.count_changed and not change.resync
    assert (inbox.version, inbox.unread) == (5, 0)
    assert inbox.entries[4]["read_at"] is not None  # not undone


def test_a_gap_means_a_push_was_missed():
    inbox = Inbox()
    inbox.load(page(2, 1, entry(2)))
    change = inbox.apply(*arrival(5, version=4, unread=2))
    assert change.resync
    assert [e["id"] for e in change.arrived] == [5]  # shown, but the count waits
    assert (inbox.version, inbox.unread) == (2, 1)

    # Reloading takes the server's state, and reports only what is new.
    change = inbox.load(page(4, 2, entry(5), entry(3), entry(2)))
    assert [e["id"] for e in change.arrived] == [3]
    assert (inbox.version, inbox.unread) == (4, 2)


def test_a_reload_reports_reads_made_elsewhere():
    inbox = Inbox()
    inbox.load(page(2, 2, entry(2), entry(1)))
    change = inbox.load(page(3, 0, entry(2, read=True), entry(1, read=True)))
    assert sorted(change.read) == [1, 2]
    assert change.count_changed


def test_reads_are_idempotent_and_ignore_unknown_entries():
    inbox = Inbox()
    inbox.load(page(1, 1, entry(1)))
    assert inbox.apply(*read([1, 99], version=2, unread=0)).read == [1]
    assert inbox.apply(*read([1], version=2, unread=0)).read == []


def test_a_push_before_anything_is_loaded_asks_for_a_load():
    inbox = Inbox()
    assert inbox.apply(*arrival(1, version=1, unread=1)).resync


def test_other_frames_change_nothing():
    inbox = Inbox()
    inbox.load(page(1, 0))
    change = inbox.apply("message.created", {"id": 1})
    assert not (change.arrived or change.read or change.resync or change.count_changed)
