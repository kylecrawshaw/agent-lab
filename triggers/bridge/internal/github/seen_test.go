package github

import (
	"testing"
	"time"
)

func TestSeenClaimFinish(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSeen(time.Hour, 10, func() time.Time { return now })

	if !s.claim("a", time.Time{}) {
		t.Fatal("first claim refused")
	}
	if s.claim("a", time.Time{}) {
		t.Fatal("in-flight id claimed twice")
	}
	s.finish("a", false)
	if !s.claim("a", time.Time{}) {
		t.Fatal("failed id should be claimable again")
	}
	s.finish("a", true)
	if s.claim("a", time.Time{}) {
		t.Fatal("done id claimed again")
	}
	now = now.Add(2 * time.Hour)
	if !s.claim("a", time.Time{}) {
		t.Fatal("expired id should be claimable")
	}

	// A shorter deadline (a token's expiry) wins over the TTL.
	if !s.claim("b", now.Add(time.Minute)) {
		t.Fatal("claim b")
	}
	s.finish("b", true)
	now = now.Add(2 * time.Minute)
	if !s.claim("b", time.Time{}) {
		t.Fatal("b should have expired with its token")
	}
}

func TestSeenStaysBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSeen(time.Hour, 3, func() time.Time { return now })
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if !s.claim(id, time.Time{}) {
			t.Fatalf("claim %s refused", id)
		}
		now = now.Add(time.Second)
	}
	if len(s.items) != 3 {
		t.Fatalf("len = %d, want 3", len(s.items))
	}
}
