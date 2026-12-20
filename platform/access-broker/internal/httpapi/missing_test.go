package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestClaimMissing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.signedIn("U1", alice)
	turn := h.clock.Now()
	h.clock.Add(time.Second)
	_ = h.store.RecordMissing(ctx, "sub-alice", "linear")
	h.clock.Add(time.Millisecond)
	_ = h.store.RecordMissing(ctx, "sub-alice", "linear")

	var out struct {
		Vendors []string `json:"vendors"`
	}
	path := "/v1/users/T1/U1/missing/claim"
	if code := h.api("POST", path, map[string]any{"since": turn}, &out); code != http.StatusOK || len(out.Vendors) != 1 || out.Vendors[0] != "linear" {
		t.Fatalf("claim: %d %+v", code, out)
	}
	// Claimed once: the second claim for the same turn is empty, not null.
	raw := h.rawAPIBody("POST", path, `{"since":"`+turn.Format(time.RFC3339Nano)+`"}`)
	if raw != "{\"vendors\":[]}\n" {
		t.Fatalf("second claim: %q", raw)
	}
	// A miss before the turn started is not this turn's.
	h.clock.Add(time.Minute)
	later := h.clock.Now()
	_ = h.store.RecordMissing(ctx, "sub-alice", "linear")
	h.clock.Add(time.Minute)
	if h.api("POST", path, map[string]any{"since": h.clock.Now()}, &out); len(out.Vendors) != 0 {
		t.Fatalf("claimed a miss from before the turn: %+v", out)
	}
	if h.api("POST", path, map[string]any{"since": later}, &out); len(out.Vendors) != 1 {
		t.Fatalf("since later: %+v", out)
	}

	if code := h.api("POST", "/v1/users/T1/U404/missing/claim", map[string]any{"since": turn}, &out); code != http.StatusOK || len(out.Vendors) != 0 {
		t.Fatalf("unknown person: %d %+v", code, out)
	}
	if code := h.api("POST", path, map[string]any{}, nil); code != http.StatusBadRequest {
		t.Fatalf("no since: %d", code)
	}
	if code := h.apiAs("x", "POST", path, map[string]any{"since": turn}, nil); code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: %d", code)
	}
}
