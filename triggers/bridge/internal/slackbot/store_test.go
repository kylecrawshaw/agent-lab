package slackbot

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitStoreRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := OpenWaitStore(dir) // creates the directory
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.all()
	if err != nil || len(got) != 0 {
		t.Fatalf("empty store: all() = %v, %v", got, err)
	}

	posted := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rec := waitRecord{Channel: "C1", TS: "1.2", Thread: "1.0", Posted: posted}
	if err := s.put("k1", rec); err != nil {
		t.Fatal(err)
	}
	if err := s.put("k2", waitRecord{Channel: "C2"}); err != nil {
		t.Fatal(err)
	}

	// A second store on the same directory sees what the first wrote.
	s2, err := OpenWaitStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err = s2.all()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["k1"].Channel != "C1" || got["k1"].TS != "1.2" || !got["k1"].Posted.Equal(posted) {
		t.Fatalf("after reopen: %+v", got)
	}

	if err := s.delete("k1"); err != nil {
		t.Fatal(err)
	}
	if err := s.delete("missing"); err != nil {
		t.Errorf("deleting an absent key should be a no-op, got %v", err)
	}
	got, _ = s.all()
	if len(got) != 1 || got["k2"].Channel != "C2" {
		t.Fatalf("after delete: %+v", got)
	}
}

func TestWaitStoreCorruptFile(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenWaitStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.all(); err == nil {
		t.Error("a corrupt state file should be reported, not treated as empty")
	}
	if err := s.put("k", waitRecord{}); err == nil {
		t.Error("put should not overwrite a state file it cannot read")
	}
}
