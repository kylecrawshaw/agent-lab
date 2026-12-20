package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestMissingClaimedOnce(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	start := c.Now()
	_ = s.RecordMissing(ctx, "sub-old", "linear")
	c.Add(time.Second)
	turn := c.Now()
	for range 3 {
		c.Add(time.Millisecond)
		if err := s.RecordMissing(ctx, "sub-alice", "linear"); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.RecordMissing(ctx, "sub-alice", "github")
	_ = s.RecordMissing(ctx, "sub-bob", "linear")

	got, err := s.ClaimMissing(ctx, "sub-alice", turn)
	if err != nil || !slices.Equal(got, []string{"github", "linear"}) {
		t.Fatalf("claim = %v, %v", got, err)
	}
	if got, _ := s.ClaimMissing(ctx, "sub-alice", turn); len(got) != 0 {
		t.Fatalf("second claim = %v", got)
	}
	// Before the turn started: not this turn's.
	if got, _ := s.ClaimMissing(ctx, "sub-old", turn); len(got) != 0 {
		t.Fatalf("old row claimed: %v", got)
	}
	if got, _ := s.ClaimMissing(ctx, "sub-old", start); !slices.Equal(got, []string{"linear"}) {
		t.Fatalf("old row since start: %v", got)
	}

	c.Add(25 * time.Hour)
	n, err := s.PurgeMissing(ctx, c.Now().Add(-24*time.Hour))
	if err != nil || n != 5 { // alice's 4 and sub-old's 1 were claimed; bob's is kept
		t.Fatalf("purged %d, %v", n, err)
	}
	if got, _ := s.ClaimMissing(ctx, "sub-bob", start); !slices.Equal(got, []string{"linear"}) {
		t.Fatalf("unclaimed row purged too early: %v", got)
	}
}

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	if _, err := s.GetCatalog(ctx, "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := s.PutCatalog(ctx, Catalog{Vendor: "linear", ToolsJSON: []byte(`[{"name":"a"}]`)}); err != nil {
		t.Fatal(err)
	}
	c.Add(time.Hour)
	_ = s.PutCatalog(ctx, Catalog{Vendor: "linear", ToolsJSON: []byte(`[{"name":"b"}]`)})
	got, err := s.GetCatalog(ctx, "linear")
	if err != nil || string(got.ToolsJSON) != `[{"name":"b"}]` || !got.FetchedAt.Equal(c.Now()) {
		t.Fatalf("got %+v, %v", got, err)
	}
}
