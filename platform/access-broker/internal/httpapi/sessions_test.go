package httpapi

import (
	"net/http"
	"slices"
	"testing"
)

// TestSessionsDropped (review step3 F6): connecting, disconnecting and
// signing out drop the person's upstream MCP sessions, so a session opened
// with one Linear account is never reused with another's token.
func TestSessionsDropped(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	h.signedIn("U2", bob)
	h.connect(h.connectLink("U2", "linear", "rb"), "bob")
	h.drops.take()

	if resp, body := h.connect(h.connectLink("U1", "linear", "r1"), "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: HTTP %d: %s", resp.StatusCode, body)
	}
	if got := h.drops.take(); !slices.Equal(got, []string{"sub-alice/linear"}) {
		t.Fatalf("connect dropped %v", got)
	}
	if code := h.api("DELETE", "/v1/users/T1/U1/connections/linear", nil, nil); code != http.StatusNoContent {
		t.Fatalf("disconnect: %d", code)
	}
	if got := h.drops.take(); !slices.Equal(got, []string{"sub-alice/linear"}) {
		t.Fatalf("disconnect dropped %v", got)
	}
	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U2"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout: %d", code)
	}
	if got := h.drops.take(); !slices.Equal(got, []string{"sub-bob/linear"}) {
		t.Fatalf("sign out dropped %v", got)
	}
	// Nobody else's sessions go, and an unknown person drops nothing.
	if code := h.api("DELETE", "/v1/users/T1/U9/connections/linear", nil, nil); code != http.StatusNoContent {
		t.Fatalf("unknown person: %d", code)
	}
	if got := h.drops.take(); len(got) != 0 {
		t.Fatalf("unknown person dropped %v", got)
	}
}
