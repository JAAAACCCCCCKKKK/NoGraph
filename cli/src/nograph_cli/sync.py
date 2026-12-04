"""Keeping a local copy of the inbox in step with every other client.

This is the client side of "Keeping clients in step" in services/chat/README.md,
kept apart from the network so the rules can be tested on their own:

1. Load the inbox over REST and remember its version.
2. On a "notification" frame, add the entry; on "notifications.read", set
   read_at on the listed entries. Both are safe to apply twice and in any
   order.
3. Take a frame's unread_count only if its version is greater than the last
   one applied.
4. A version more than one above the last applied means a push was missed:
   read the inbox again.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any


@dataclass
class Change:
    """What one frame changed, for the caller to show."""

    # Entries seen for the first time.
    arrived: list[dict[str, Any]] = field(default_factory=list)
    # IDs of entries this client knew as unread and now knows as read.
    read: list[int] = field(default_factory=list)
    # Whether the unread count moved.
    count_changed: bool = False
    # A push was missed: the caller must load the inbox again.
    resync: bool = False


@dataclass
class Inbox:
    version: int = -1  # nothing loaded yet
    unread: int = 0
    entries: dict[int, dict[str, Any]] = field(default_factory=dict)

    @property
    def loaded(self) -> bool:
        return self.version >= 0

    def load(self, page: dict[str, Any]) -> Change:
        """Take a GET /notifications response as the truth (rule 1)."""
        change = Change()
        for entry in page.get("notifications", []):
            known = self.entries.get(entry["id"])
            if known is None:
                change.arrived.append(entry)
            elif known.get("read_at") is None and entry.get("read_at") is not None:
                change.read.append(entry["id"])
            self.entries[entry["id"]] = entry
        change.count_changed = page["unread_count"] != self.unread
        self.unread = page["unread_count"]
        self.version = page["version"]
        return change

    def apply(self, frame_type: str, data: dict[str, Any]) -> Change:
        """Apply one socket frame (rules 2-4). Frames of other types change nothing."""
        change = Change()
        if frame_type == "notification":
            entry = data["notification"]
            if entry["id"] not in self.entries:
                change.arrived.append(entry)
                self.entries[entry["id"]] = entry
        elif frame_type == "notifications.read":
            for nid in data.get("ids", []):
                entry = self.entries.get(nid)
                if entry is not None and entry.get("read_at") is None:
                    entry["read_at"] = data.get("read_at")
                    change.read.append(nid)
        else:
            return change

        version = data["version"]
        if not self.loaded or version > self.version + 1:
            change.resync = True
        elif version == self.version + 1:
            change.count_changed = data["unread_count"] != self.unread
            self.unread = data["unread_count"]
            self.version = version
        # At or below the last version: old news for the count.
        return change
