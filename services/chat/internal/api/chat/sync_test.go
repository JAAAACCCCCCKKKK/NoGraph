package chat_test

import (
	"fmt"
	"net/http"
	"testing"
)

// One actor, two clients - a terminal window and a browser tab, say - on two
// different replicas. Reading in one shows as read in the other, through
// whichever replica either went through, and the state each is told is the
// same. Another actor hears none of it.
func TestReadingInOneClientShowsInTheOthers(t *testing.T) {
	a, b := newReplicas(t)
	alice := a.auth.Issue("ngp_alice")
	a.auth.Issue("ngp_bob")

	terminal := a.socket("ngp_alice")
	browser := b.socket("ngp_alice")
	bobs := b.socket("ngp_bob")

	a.notify("first", alice.ID)
	a.notify("second", alice.ID)
	for name, s := range map[string]*socket{"terminal": terminal, "browser": browser} {
		for want := 1; want <= 2; want++ {
			if v := data(s.expect("notification"))["version"]; v != float64(want) {
				t.Fatalf("%s: arrival at version %v, want %d", name, v, want)
			}
		}
	}

	var page inboxPage
	a.must(http.StatusOK, "GET", "/notifications", "ngp_alice", nil, &page)
	newest, oldest := page.Notifications[0].ID, page.Notifications[1].ID

	// Read in the terminal, through replica a.
	var state inboxState
	a.must(http.StatusOK, "POST", fmt.Sprintf("/notifications/%d/read", newest), "ngp_alice", nil, &state)
	if state != (inboxState{UnreadCount: 1, Version: 3}) {
		t.Fatalf("marking read answered %+v, want 1 unread at version 3", state)
	}
	for name, s := range map[string]*socket{"terminal": terminal, "browser": browser} {
		d := data(s.expect("notifications.read"))
		ids, _ := d["ids"].([]any)
		if len(ids) != 1 || ids[0] != float64(newest) || d["read_at"] == nil ||
			d["unread_count"] != float64(1) || d["version"] != float64(3) {
			t.Errorf("%s heard %v, want [%d] read, 1 unread at version 3", name, d, newest)
		}
	}

	// Read the rest in the browser, through replica b.
	b.must(http.StatusOK, "POST", "/notifications/read-all", "ngp_alice", nil, &state)
	if state != (inboxState{UnreadCount: 0, Version: 4}) {
		t.Fatalf("read-all answered %+v, want none unread at version 4", state)
	}
	for name, s := range map[string]*socket{"terminal": terminal, "browser": browser} {
		d := data(s.expect("notifications.read"))
		ids, _ := d["ids"].([]any)
		if len(ids) != 1 || ids[0] != float64(oldest) || d["unread_count"] != float64(0) || d["version"] != float64(4) {
			t.Errorf("%s heard %v, want [%d] read, none unread at version 4", name, d, oldest)
		}
	}

	// A client that polls instead of holding a socket sees the same state.
	b.must(http.StatusOK, "GET", "/notifications?limit=1", "ngp_alice", nil, &page)
	if page.UnreadCount != 0 || page.Version != 4 {
		t.Errorf("polling: %d unread at version %d, want 0 at 4", page.UnreadCount, page.Version)
	}

	// Bob's frames are his own: the next thing he hears is the answer to his
	// ping, with nothing of alice's inbox before it.
	bobs.send(obj{"type": "ping", "ref": "bob"})
	for {
		frame := bobs.next()
		if frame["type"] == "pong" {
			break
		}
		if frame["type"] == "notification" || frame["type"] == "notifications.read" {
			t.Fatalf("bob heard alice's %v", frame)
		}
	}
}
