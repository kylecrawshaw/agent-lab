package tokens

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
)

// fakeIdP issues "access-N" and "refresh-N" and records calls.
type fakeIdP struct {
	mu       sync.Mutex
	now      func() time.Time
	ttl      time.Duration
	n        int
	refresh  atomic.Int32
	logouts  atomic.Int32
	err      error
	gate     chan struct{} // when set, Refresh waits for it
	lastSeen string        // refresh token presented last
}

func (f *fakeIdP) Refresh(_ context.Context, rt secret.Secret) (idp.Tokens, error) {
	f.refresh.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSeen = rt.Reveal()
	if f.err != nil {
		return idp.Tokens{}, f.err
	}
	f.n++
	return idp.Tokens{
		Access:        secret.New(fmt.Sprintf("access-%d", f.n)),
		Refresh:       secret.New(fmt.Sprintf("refresh-%d", f.n)),
		Expiry:        f.now().Add(f.ttl),
		RefreshExpiry: f.now().Add(30 * 24 * time.Hour),
	}, nil
}

func (f *fakeIdP) VerifyAccess(_ context.Context, raw secret.Secret) (idp.Claims, error) {
	return idp.Claims{Subject: "sub-alice", Email: "alice@acme.dev", Groups: []string{"people-ops"}, Expiry: f.now().Add(f.ttl)}, nil
}

func (f *fakeIdP) Logout(context.Context, secret.Secret) error { f.logouts.Add(1); return nil }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type fixture struct {
	svc   *Service
	st    *store.SQLite
	idp   *fakeIdP
	clock *clock
	box   *secretbox.Box
}

func setup(t *testing.T) *fixture {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.Now = c.Now
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secretbox.New(key)
	f := &fakeIdP{now: c.Now, ttl: 15 * time.Minute}
	svc := &Service{Store: st, IdP: f, Box: box, Now: c.Now}
	if err := st.UpsertUser(context.Background(), store.User{
		Subject: "sub-alice", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1",
		RefreshEnc: box.Seal(secret.New("refresh-0"), RefreshAAD("sub-alice")), RefreshExpiresAt: c.Now().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	return &fixture{svc: svc, st: st, idp: f, clock: c, box: box}
}

func TestUnknownPerson(t *testing.T) {
	fx := setup(t)
	_, err := fx.svc.Token(context.Background(), "T1", "U9")
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Reason != ReasonNone {
		t.Fatalf("want not signed in (none), got %v", err)
	}
}

func TestCachedThenRefreshed(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	a, err := fx.svc.Token(ctx, "T1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Token.Reveal() != "access-1" || a.Email != "alice@acme.dev" || a.Subject != "sub-alice" || fx.idp.refresh.Load() != 1 {
		t.Fatalf("first token = %+v, refreshes %d", a, fx.idp.refresh.Load())
	}
	if fx.idp.lastSeen != "refresh-0" {
		t.Fatalf("refreshed with %q", fx.idp.lastSeen)
	}
	// The rotated refresh token is saved, sealed.
	u, _ := fx.st.UserBySubject(ctx, "sub-alice")
	rt, err := fx.box.Open(u.RefreshEnc, RefreshAAD("sub-alice"))
	if err != nil || rt.Reveal() != "refresh-1" {
		t.Fatalf("stored refresh = %v, %v", rt.Reveal(), err)
	}

	// Cached while more than 5 minutes remain.
	fx.clock.Add(9 * time.Minute)
	a2, err := fx.svc.Token(ctx, "T1", "U1")
	if err != nil || a2.Token.Reveal() != "access-1" || fx.idp.refresh.Load() != 1 {
		t.Fatalf("expected cached token, got %v (%d refreshes)", a2.Token.Reveal(), fx.idp.refresh.Load())
	}
	// Refreshed when 5 minutes or less remain, with the rotated token.
	fx.clock.Add(1*time.Minute + 30*time.Second)
	a3, err := fx.svc.Token(ctx, "T1", "U1")
	if err != nil || a3.Token.Reveal() != "access-2" || fx.idp.refresh.Load() != 2 || fx.idp.lastSeen != "refresh-1" {
		t.Fatalf("expected refresh, got %v (%d refreshes, presented %s)", a3.Token.Reveal(), fx.idp.refresh.Load(), fx.idp.lastSeen)
	}
}

func TestConcurrentOneRefresh(t *testing.T) {
	fx := setup(t)
	fx.idp.gate = make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan string, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := fx.svc.Token(context.Background(), "T1", "U1")
			if err != nil {
				results <- "error: " + err.Error()
				return
			}
			results <- a.Token.Reveal()
		}()
	}
	// Let the callers pile up on the flight, then release the refresh.
	for fx.idp.refresh.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(fx.idp.gate)
	wg.Wait()
	close(results)
	for r := range results {
		if r != "access-1" {
			t.Fatalf("caller got %s", r)
		}
	}
	if n := fx.idp.refresh.Load(); n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
}

func TestInvalidGrantClearsOnlyRefresh(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	fx.idp.err = idp.ErrGrantInvalid
	_, err := fx.svc.Token(ctx, "T1", "U1")
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Reason != ReasonExpired {
		t.Fatalf("want expired, got %v", err)
	}
	u, err := fx.st.UserBySlack(ctx, "T1", "U1")
	if err != nil {
		t.Fatalf("the person's row must stay: %v", err)
	}
	if u.RefreshEnc != nil || u.Email != "alice@acme.dev" || u.Subject != "sub-alice" {
		t.Fatalf("after failed refresh: %+v", u)
	}
	// Later calls say expired without asking the IdP again.
	_, err = fx.svc.Token(ctx, "T1", "U1")
	if !errors.As(err, &ns) || ns.Reason != ReasonExpired || fx.idp.refresh.Load() != 1 {
		t.Fatalf("second call: %v, %d refreshes", err, fx.idp.refresh.Load())
	}
}

func TestOutageKeepsSignIn(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	fx.idp.err = errors.New("idp: token endpoint: server_error (HTTP 500)")
	if _, err := fx.svc.Token(ctx, "T1", "U1"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	u, _ := fx.st.UserBySlack(ctx, "T1", "U1")
	if u.RefreshEnc == nil {
		t.Fatal("an outage must not clear the refresh token")
	}
	fx.idp.err = nil
	if _, err := fx.svc.Token(ctx, "T1", "U1"); err != nil {
		t.Fatalf("after the outage: %v", err)
	}
}

func TestRefreshPastExpiry(t *testing.T) {
	fx := setup(t)
	fx.clock.Add(31 * 24 * time.Hour)
	_, err := fx.svc.Token(context.Background(), "T1", "U1")
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Reason != ReasonExpired || fx.idp.refresh.Load() != 0 {
		t.Fatalf("want expired without an IdP call, got %v (%d)", err, fx.idp.refresh.Load())
	}
}

// TestUndecryptableKeepsSignIn: a refresh token that does not open (most
// likely a changed VAULT_KEY) is kept, logged at error level without the
// token, and reported as unavailable; with the right key back it works.
func TestUndecryptableKeepsSignIn(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	var logs bytes.Buffer
	fx.svc.Log = slog.New(slog.NewTextHandler(&logs, nil))
	right := fx.svc.Box
	other := make([]byte, 32)
	_, _ = rand.Read(other)
	fx.svc.Box, _ = secretbox.New(other) // VAULT_KEY changed
	if _, err := fx.svc.Token(ctx, "T1", "U1"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	u, err := fx.st.UserBySlack(ctx, "T1", "U1")
	if err != nil || u.RefreshEnc == nil || u.RefreshExpiresAt.IsZero() {
		t.Fatalf("the stored sign-in must stay: %+v, %v", u, err)
	}
	out := logs.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "VAULT_KEY") || strings.Contains(out, "refresh-0") {
		t.Fatalf("log = %q", out)
	}
	if fx.idp.refresh.Load() != 0 {
		t.Fatal("no IdP call with an unopened token")
	}
	fx.svc.Box = right
	if a, err := fx.svc.Token(ctx, "T1", "U1"); err != nil || a.Token.Reveal() != "access-1" {
		t.Fatalf("with the right key: %v, %v", a.Token.Reveal(), err)
	}
}

// TestSignOutDuringRefresh: a sign-out while a refresh waits on the IdP
// ends with no stored refresh token and no cached access token; the refresh
// that started first does not restore either.
func TestSignOutDuringRefresh(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	fx.idp.gate = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := fx.svc.Token(ctx, "T1", "U1"); done <- err }()
	for fx.idp.refresh.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	signedOut := make(chan error, 1)
	go func() { signedOut <- fx.svc.SignOut(ctx, "T1", "U1") }()
	time.Sleep(20 * time.Millisecond) // let the sign-out run as far as it can
	close(fx.idp.gate)
	<-done
	if err := <-signedOut; err != nil {
		t.Fatal(err)
	}
	u, _ := fx.st.UserBySlack(ctx, "T1", "U1")
	if u.RefreshEnc != nil || !u.RefreshExpiresAt.IsZero() {
		t.Fatalf("refresh restored the sign-in after sign-out: %+v", u)
	}
	fx.idp.gate = nil
	_, err := fx.svc.Token(ctx, "T1", "U1")
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Reason != ReasonSignedOut {
		t.Fatalf("after sign-out: want signed_out, got %v", err)
	}
	if n := fx.idp.refresh.Load(); n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
}

// TestSignInDuringRefresh: a new sign-in while an older refresh waits on
// the IdP keeps its refresh token; the older refresh's rotated token is not
// saved, and the caller gets a token from the new sign-in.
func TestSignInDuringRefresh(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	fx.idp.gate = make(chan struct{})
	done := make(chan error, 1)
	var got Access
	go func() {
		var err error
		got, err = fx.svc.Token(ctx, "T1", "U1")
		done <- err
	}()
	for fx.idp.refresh.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// What the sign-in callback stores.
	fresh := fx.box.Seal(secret.New("refresh-signin"), RefreshAAD("sub-alice"))
	if err := fx.st.UpsertUser(ctx, store.User{
		Subject: "sub-alice", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1",
		RefreshEnc: fresh, RefreshExpiresAt: fx.clock.Now().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	close(fx.idp.gate)
	if err := <-done; err != nil {
		t.Fatalf("caller: %v", err)
	}
	// The lost refresh was retried once with the sign-in's token.
	if fx.idp.lastSeen != "refresh-signin" || got.Token.Reveal() != "access-2" {
		t.Fatalf("retry presented %q, got %q", fx.idp.lastSeen, got.Token.Reveal())
	}
	u, _ := fx.st.UserBySubject(ctx, "sub-alice")
	rt, err := fx.box.Open(u.RefreshEnc, RefreshAAD("sub-alice"))
	if err != nil || rt.Reveal() != "refresh-2" {
		t.Fatalf("stored refresh = %q, %v; want the rotation of the sign-in's token", rt.Reveal(), err)
	}
}

func TestSignOut(t *testing.T) {
	fx := setup(t)
	ctx := context.Background()
	if _, err := fx.svc.Token(ctx, "T1", "U1"); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.SignOut(ctx, "T1", "U1"); err != nil {
		t.Fatal(err)
	}
	if fx.idp.logouts.Load() != 1 {
		t.Fatal("sign-out must log out at the IdP")
	}
	_, err := fx.svc.Token(ctx, "T1", "U1")
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Reason != ReasonSignedOut {
		t.Fatalf("want signed_out (cache dropped), got %v", err)
	}
	if err := fx.svc.SignOut(ctx, "T1", "U404"); err != nil {
		t.Fatalf("signing out a stranger: %v", err)
	}
}

func TestSeed(t *testing.T) {
	fx := setup(t)
	u, _ := fx.st.UserBySubject(context.Background(), "sub-alice")
	fx.svc.Seed(context.Background(), u, idp.Tokens{Access: secret.New("seeded"), Expiry: fx.clock.Now().Add(15 * time.Minute)})
	a, err := fx.svc.Token(context.Background(), "T1", "U1")
	if err != nil || a.Token.Reveal() != "seeded" || fx.idp.refresh.Load() != 0 {
		t.Fatalf("seeded token not used: %v %v", a.Token.Reveal(), err)
	}
}

// TestFailedSignInKeepsVendorTokens (reviewer M6): neither a refused nor an
// expired company refresh touches the person's vendor connections. Only
// POST /v1/signout and DELETE .../connections/{vendor} remove them; the
// httpapi tests cover those two.
func TestFailedSignInKeepsVendorTokens(t *testing.T) {
	ctx := context.Background()
	for name, breakIt := range map[string]func(*fixture){
		"invalid_grant": func(fx *fixture) { fx.idp.err = idp.ErrGrantInvalid },
		"past expiry":   func(fx *fixture) { fx.clock.Add(31 * 24 * time.Hour) },
		"outage":        func(fx *fixture) { fx.idp.err = errors.New("idp: token endpoint: server_error (HTTP 500)") },
	} {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			row := store.VendorTokens{Subject: "sub-alice", Vendor: "linear", AccessEnc: []byte("sealed-access"),
				RefreshEnc: []byte("sealed-refresh"), Scopes: []string{"read"}}
			if err := fx.st.PutVendorTokens(ctx, row); err != nil {
				t.Fatal(err)
			}
			breakIt(fx)
			if _, err := fx.svc.Token(ctx, "T1", "U1"); err == nil {
				t.Fatal("want the company token to fail")
			}
			got, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear")
			if err != nil || string(got.AccessEnc) != "sealed-access" || string(got.RefreshEnc) != "sealed-refresh" {
				t.Fatalf("vendor tokens changed: %+v, %v", got, err)
			}
		})
	}
}
