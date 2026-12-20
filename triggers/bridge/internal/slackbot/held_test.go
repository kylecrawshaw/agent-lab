package slackbot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func heldFor(user, text string) heldRecord {
	return heldRecord{In: Inbound{Channel: "D1", User: user, Text: text, TS: text}, Text: text, Kind: heldMessage}
}

func TestHeldStorePutTake(t *testing.T) {
	s, err := OpenHeldStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.put("r1", heldFor("U1", "hello")); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.take("r1")
	if err != nil || !ok || r.Text != "hello" || r.In.User != "U1" || r.Posted.IsZero() {
		t.Fatalf("take = %+v %v %v", r, ok, err)
	}
	if _, ok, _ := s.take("r1"); ok {
		t.Error("a message can be taken only once")
	}
}

func TestHeldStoreTakeUserInOrderAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	s, err := OpenHeldStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	_ = s.put("old", heldFor("U1", "old"))
	now = now.Add(5 * time.Minute)
	_ = s.put("a", heldFor("U1", "first"))
	_ = s.put("b", heldFor("U1", "second")) // same instant: arrival order decides
	_ = s.put("x", heldFor("U2", "someone else's"))
	now = now.Add(6 * time.Minute) // "old" is 11 minutes old now, the others 6
	fresh, expired, err := s.takeUser("U1")
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != 2 || fresh[0].Text != "first" || fresh[1].Text != "second" {
		t.Errorf("fresh = %+v", fresh)
	}
	if len(expired) != 1 || expired[0].Text != "old" {
		t.Errorf("expired = %+v", expired)
	}
	if fresh, expired, _ := s.takeUser("U1"); len(fresh)+len(expired) != 0 {
		t.Error("taken messages must not come back")
	}
	if _, ok, _ := s.take("x"); !ok {
		t.Error("another person's message must stay")
	}
}

func TestHeldStoreSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenHeldStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.put("r1", heldFor("U1", "kept")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "held.json")); err != nil {
		t.Fatalf("held.json not written: %v", err)
	}
	again, err := OpenHeldStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, err := again.takeUser("U1")
	if err != nil || len(fresh) != 1 || fresh[0].Text != "kept" || fresh[0].In.Channel != "D1" {
		t.Fatalf("after reopen: %+v %v", fresh, err)
	}
}

func TestHeldStoreCap(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	s, _ := OpenHeldStore("") // in memory
	s.now = func() time.Time { return now }
	for i := 0; i < maxHeld; i++ {
		if err := s.put(string(rune('a'+i)), heldFor("U1", "q")); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	if err := s.put("f", heldFor("U1", "q")); !errors.Is(err, errTooManyHeld) {
		t.Errorf("sixth put = %v, want errTooManyHeld", err)
	}
	if err := s.put("g", heldFor("U2", "q")); err != nil {
		t.Errorf("the cap is per person: %v", err)
	}
	// Once they expire, the person can be held again.
	now = now.Add(heldTTL + time.Second)
	if err := s.put("h", heldFor("U1", "q")); err != nil {
		t.Errorf("expired messages should not count: %v", err)
	}
}
