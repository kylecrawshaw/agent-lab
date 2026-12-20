package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func open(t *testing.T, path string, c *clock) *SQLite {
	t.Helper()
	s, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = c.Now
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newState(id string, c *clock) State {
	return State{
		ID: id, Kind: KindSignIn, SlackTeam: "T1", SlackUser: "U1", SlackEmail: "alice@acme.dev",
		Ref: "ref-1", PKCEVerifier: "verifier", Nonce: "nonce", ExpiresAt: c.Now().Add(10 * time.Minute),
	}
}

func TestStateSingleUse(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	if err := s.PutState(ctx, newState("s1", c)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetState(ctx, "s1")
	if err != nil || got.SlackEmail != "alice@acme.dev" || got.Ref != "ref-1" || !got.UsedAt.IsZero() {
		t.Fatalf("GetState = %+v, %v", got, err)
	}
	st, err := s.ConsumeState(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if st.PKCEVerifier != "verifier" || st.Nonce != "nonce" || st.UsedAt.IsZero() {
		t.Fatalf("consumed state = %+v", st)
	}
	if _, err := s.ConsumeState(ctx, "s1"); !errors.Is(err, ErrStateUsed) {
		t.Fatalf("second consume: want ErrStateUsed, got %v", err)
	}
	if _, err := s.ConsumeState(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: want ErrNotFound, got %v", err)
	}
}

func TestStateConcurrentConsume(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Now()}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	if err := s.PutState(ctx, newState("s1", c)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.ConsumeState(ctx, "s1"); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d consumers succeeded, want 1", ok)
	}
}

func TestStateExpires(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	if err := s.PutState(ctx, newState("s1", c)); err != nil {
		t.Fatal(err)
	}
	c.Add(9*time.Minute + 59*time.Second)
	if _, err := s.GetState(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	c.Add(2 * time.Second)
	if _, err := s.ConsumeState(ctx, "s1"); !errors.Is(err, ErrStateExpired) {
		t.Fatalf("want ErrStateExpired, got %v", err)
	}
	n, err := s.PurgeStates(ctx, c.Now())
	if err != nil || n != 1 {
		t.Fatalf("purge = %d, %v", n, err)
	}
}

func TestStateSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Now()}
	path := filepath.Join(t.TempDir(), "b.db")
	s, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = c.Now
	if err := s.PutState(ctx, newState("s1", c)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := open(t, path, c) // migrations run again and must be a no-op
	if _, err := s2.ConsumeState(ctx, "s1"); err != nil {
		t.Fatalf("after reopen: %v", err)
	}
}

func TestSlackUserUnique(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Now()}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	alice := User{Subject: "sub-alice", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1", RefreshEnc: []byte{1, 2, 3}}
	if err := s.UpsertUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	// The same person signing in again updates the row.
	alice.RefreshEnc = []byte{4, 5}
	if err := s.UpsertUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	// Another IdP account for the same Slack user is refused.
	if err := s.UpsertUser(ctx, User{Subject: "sub-bob", Issuer: "iss", Email: "bob@acme.dev", SlackTeam: "T1", SlackUser: "U1"}); !errors.Is(err, ErrSlackUserBound) {
		t.Fatalf("want ErrSlackUserBound, got %v", err)
	}
	// The same IdP account for another Slack user is refused.
	if err := s.UpsertUser(ctx, User{Subject: "sub-alice", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U2"}); !errors.Is(err, ErrSubjectBound) {
		t.Fatalf("want ErrSubjectBound, got %v", err)
	}
	u, err := s.UserBySlack(ctx, "T1", "U1")
	if err != nil || u.Subject != "sub-alice" || string(u.RefreshEnc) != string([]byte{4, 5}) {
		t.Fatalf("UserBySlack = %+v, %v", u, err)
	}
	if _, err := s.UserBySlack(ctx, "T1", "U2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestClearRefreshKeepsUser(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	u := User{Subject: "sub", Issuer: "iss", Email: "a@x", SlackTeam: "T", SlackUser: "U", RefreshEnc: []byte{1}, RefreshExpiresAt: c.Now().Add(time.Hour)}
	if err := s.UpsertUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetRefresh(ctx, "sub", []byte{1}, []byte{9}, c.Now().Add(2*time.Hour)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := s.UserBySubject(ctx, "sub")
	if string(got.RefreshEnc) != "\x09" || !got.RefreshExpiresAt.Equal(c.Now().Add(2*time.Hour)) {
		t.Fatalf("after SetRefresh: %+v", got)
	}
	if _, err := s.ClearRefresh(ctx, "sub", nil, ClearExpired); err != nil {
		t.Fatal(err)
	}
	got, err := s.UserBySubject(ctx, "sub")
	if err != nil || got.RefreshEnc != nil || !got.RefreshExpiresAt.Equal(c.Now()) || got.Email != "a@x" {
		t.Fatalf("after expiry: %+v, %v", got, err)
	}
	if _, err := s.ClearRefresh(ctx, "sub", nil, ClearSignedOut); err != nil {
		t.Fatal(err)
	}
	got, _ = s.UserBySubject(ctx, "sub")
	if got.RefreshEnc != nil || !got.RefreshExpiresAt.IsZero() {
		t.Fatalf("after sign-out: %+v", got)
	}
	if _, err := s.ClearRefresh(ctx, "nobody", nil, ClearSignedOut); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := s.Audit(ctx, AuditEntry{Subject: "sub", Action: ActionRefreshFailed}); err != nil {
		t.Fatal(err)
	}
}

// TestRefreshCompareAndSwap: SetRefresh and a conditional ClearRefresh
// change the row only while it still holds the token they read, so a
// refresh that started before a sign-out or a new sign-in cannot undo it.
func TestRefreshCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	u := User{Subject: "sub", Issuer: "iss", Email: "a@x", SlackTeam: "T", SlackUser: "U", RefreshEnc: []byte{1}, RefreshExpiresAt: c.Now().Add(time.Hour)}
	if err := s.UpsertUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	// A sign-out wins; the older refresh then loses and restores nothing.
	if _, err := s.ClearRefresh(ctx, "sub", nil, ClearSignedOut); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetRefresh(ctx, "sub", []byte{1}, []byte{2}, c.Now().Add(time.Hour)); err != nil || ok {
		t.Fatalf("after sign-out: SetRefresh = %v, %v; want false, nil", ok, err)
	}
	got, _ := s.UserBySubject(ctx, "sub")
	if got.RefreshEnc != nil {
		t.Fatalf("a lost SetRefresh restored the token: %+v", got)
	}
	// A new sign-in wins; neither an older refresh nor an older expiry
	// touches its token.
	u.RefreshEnc = []byte{3}
	if err := s.UpsertUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetRefresh(ctx, "sub", []byte{1}, []byte{4}, c.Now().Add(time.Hour)); err != nil || ok {
		t.Fatalf("after sign-in: SetRefresh = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.ClearRefresh(ctx, "sub", []byte{1}, ClearExpired); err != nil || ok {
		t.Fatalf("after sign-in: ClearRefresh = %v, %v; want false, nil", ok, err)
	}
	if got, _ := s.UserBySubject(ctx, "sub"); string(got.RefreshEnc) != "\x03" {
		t.Fatalf("sign-in token overwritten: %+v", got)
	}
	// The current token swaps and clears.
	if ok, err := s.SetRefresh(ctx, "sub", []byte{3}, []byte{5}, c.Now().Add(time.Hour)); err != nil || !ok {
		t.Fatalf("current token: SetRefresh = %v, %v", ok, err)
	}
	if ok, err := s.ClearRefresh(ctx, "sub", []byte{5}, ClearExpired); err != nil || !ok {
		t.Fatalf("current token: ClearRefresh = %v, %v", ok, err)
	}
	if ok, err := s.SetRefresh(ctx, "nobody", []byte{5}, []byte{6}, time.Time{}); err != nil || ok {
		t.Fatalf("unknown subject: SetRefresh = %v, %v", ok, err)
	}
}

// TestRebindSignedOutSlackUser: a Slack person whose bound account holds no
// refresh token (signed out, or an IdP reset gave the account a new subject)
// can sign in as another subject; the old row goes.
func TestRebindSignedOutSlackUser(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Now()}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	old := User{Subject: "sub-old", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1", RefreshEnc: []byte{1}}
	if err := s.UpsertUser(ctx, old); err != nil {
		t.Fatal(err)
	}
	fresh := User{Subject: "sub-new", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1", RefreshEnc: []byte{2}}
	if err := s.UpsertUser(ctx, fresh); !errors.Is(err, ErrSlackUserBound) {
		t.Fatalf("still signed in: want ErrSlackUserBound, got %v", err)
	}
	for _, why := range []ClearReason{ClearExpired, ClearSignedOut} {
		if _, err := s.ClearRefresh(ctx, old.Subject, nil, why); err != nil {
			t.Fatal(err)
		}
	}
	// A subject bound to someone else still refuses, and the refusal keeps
	// the old row.
	if err := s.UpsertUser(ctx, User{Subject: "sub-u2", Issuer: "iss", Email: "x@acme.dev", SlackTeam: "T1", SlackUser: "U2", RefreshEnc: []byte{3}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertUser(ctx, User{Subject: "sub-u2", Issuer: "iss", Email: "x@acme.dev", SlackTeam: "T1", SlackUser: "U1"}); !errors.Is(err, ErrSubjectBound) {
		t.Fatalf("want ErrSubjectBound, got %v", err)
	}
	if u, err := s.UserBySubject(ctx, old.Subject); err != nil || u.SlackUser != "U1" {
		t.Fatalf("refused rebind removed the old row: %+v, %v", u, err)
	}

	if err := s.UpsertUser(ctx, fresh); err != nil {
		t.Fatalf("signed out: want rebind, got %v", err)
	}
	u, err := s.UserBySlack(ctx, "T1", "U1")
	if err != nil || u.Subject != "sub-new" || string(u.RefreshEnc) != "\x02" {
		t.Fatalf("UserBySlack = %+v, %v", u, err)
	}
	if _, err := s.UserBySubject(ctx, old.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old row: want ErrNotFound, got %v", err)
	}
}
