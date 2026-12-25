package vault

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendortest"
)

type clock struct {
	mu sync.Mutex
	d  time.Duration
}

// Now runs at wall-clock speed plus an offset, since the fake vendor's
// token lifetimes are real.
func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.d) }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.d += d; c.mu.Unlock() }

// named renames a vendor, so one test can hold two connections per person.
type named struct {
	vendors.Vendor
	name string
}

func (n named) Name() string { return n.name }

type fixture struct {
	v      *Vault
	st     *store.SQLite
	clock  *clock
	fake   *vendortest.Server // behind "linear"
	other  *vendortest.Server // behind "other"
	linear vendors.Vendor
}

const redirect = "http://localhost:8093/connect/linear/callback"

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := &clock{}
	st.Now = c.Now
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secretbox.New(key)
	fx := &fixture{st: st, clock: c, fake: vendortest.New(t), other: vendortest.New(t)}
	lin, err := linear.New(linear.Config{MCPURL: fx.fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	if err != nil {
		t.Fatal(err)
	}
	fx.other.AddClient("other-client", "other-secret", redirect)
	oth, _ := linear.New(linear.Config{MCPURL: fx.other.MCPURL(), RedirectURL: redirect, ClientID: "other-client", ClientSecret: secret.New("other-secret"),
		AuthorizeURL: fx.other.URL + "/authorize", TokenURL: fx.other.URL + "/token", RevokeURL: fx.other.URL + "/revoke"})
	fx.linear = lin
	fx.v = &Vault{Store: st, Box: box, Vendors: vendors.NewRegistry(lin, named{oth, "other"}), Now: c.Now}
	for _, u := range []store.User{
		{Subject: "sub-alice", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1"},
		{Subject: "sub-bob", Issuer: "iss", Email: "bob@acme.dev", SlackTeam: "T1", SlackUser: "U2"},
	} {
		if err := st.UpsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

// connect runs the code flow against the vendor's fake as account and
// stores the result for subject.
func (fx *fixture) connect(t *testing.T, fake *vendortest.Server, vendorName, subject, account string) {
	t.Helper()
	ctx := context.Background()
	vendor, _ := fx.v.Vendors.Get(vendorName)
	cfg, err := vendor.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	fake.SetAccount(account)
	back := fake.Browse(t, cfg.AuthCodeURL("st", oauth2.S256ChallengeOption(verifier)))
	tok, err := fx.v.Exchange(ctx, vendor, subject, back.Query().Get("code"), verifier)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.v.Save(ctx, subject, vendorName, tok); err != nil {
		t.Fatal(err)
	}
}

func (fx *fixture) owner(t *testing.T, fake *vendortest.Server, tok secret.Secret) string {
	t.Helper()
	a, ok := fake.AccountOf(tok.Reveal())
	if !ok {
		t.Fatal("token is not live at the vendor")
	}
	return a
}

func TestValidTokenWithoutNetwork(t *testing.T) {
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	calls := fx.fake.TokenCalls()
	for range 3 {
		tok, err := fx.v.Token(context.Background(), "sub-alice", "linear")
		if err != nil || fx.owner(t, fx.fake, tok) != "alice" {
			t.Fatalf("token: %v", err)
		}
	}
	if fx.fake.TokenCalls() != calls {
		t.Fatalf("token endpoint called %d more times", fx.fake.TokenCalls()-calls)
	}
	row, _ := fx.st.GetVendorTokens(context.Background(), "sub-alice", "linear")
	if len(row.Scopes) != 1 || row.Scopes[0] != "read" || row.RefreshEnc == nil {
		t.Fatalf("row %+v", row)
	}
}

func TestExpiredRefreshedOnceAndRotationSaved(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	before, _ := fx.st.GetVendorTokens(ctx, "sub-alice", "linear")
	fx.clock.Add(2 * time.Hour) // the stored access token has expired
	// Expiries come from the vendor's expires_in on the wall clock, so
	// refreshed tokens must outlive the test clock's offset.
	fx.fake.SetAccessTTL(24 * time.Hour)

	var wg sync.WaitGroup
	got := make([]secret.Secret, 8)
	for i := range got {
		wg.Go(func() {
			tok, err := fx.v.Token(ctx, "sub-alice", "linear")
			if err != nil {
				t.Error(err)
			}
			got[i] = tok
		})
	}
	wg.Wait()
	if fx.fake.RefreshCalls() != 1 {
		t.Fatalf("refresh calls = %d, want 1", fx.fake.RefreshCalls())
	}
	for _, g := range got[1:] {
		if !g.Equal(got[0]) {
			t.Fatal("concurrent callers got different tokens")
		}
	}
	after, _ := fx.st.GetVendorTokens(ctx, "sub-alice", "linear")
	if string(after.RefreshEnc) == string(before.RefreshEnc) || !after.ConnectedAt.Equal(before.ConnectedAt) {
		t.Fatal("rotated refresh token not saved, or connected_at changed")
	}
	// The fake rotates refresh tokens, so a second refresh works only if the
	// rotated one was saved.
	fx.clock.Add(24 * time.Hour)
	tok, err := fx.v.Token(ctx, "sub-alice", "linear")
	if err != nil || fx.owner(t, fx.fake, tok) != "alice" || fx.fake.RefreshCalls() != 2 {
		t.Fatalf("second refresh: %v, calls %d", err, fx.fake.RefreshCalls())
	}
}

func TestInvalidGrantDeletesOnlyThatVendor(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.connect(t, fx.other, "other", "sub-alice", "alice")
	fx.connect(t, fx.fake, "linear", "sub-bob", "bob")
	fx.clock.Add(2 * time.Hour)
	fx.fake.FailRefresh("invalid_grant", http.StatusBadRequest)

	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("alice's linear row should be gone")
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "other"); err != nil {
		t.Fatal("alice's other vendor must stay")
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-bob", "linear"); err != nil {
		t.Fatal("bob's linear must stay")
	}
	if u, err := fx.st.UserBySubject(ctx, "sub-alice"); err != nil || u.Email != "alice@acme.dev" {
		t.Fatal("the person must stay")
	}
}

func TestVendorErrorKeepsTokens(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.clock.Add(2 * time.Hour)
	fx.fake.FailRefresh("server_error", http.StatusServiceUnavailable)
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); err != nil {
		t.Fatal("a 5xx must leave the tokens in place")
	}
	fx.fake.FailRefresh("", 0)
	if tok, err := fx.v.Token(ctx, "sub-alice", "linear"); err != nil || fx.owner(t, fx.fake, tok) != "alice" {
		t.Fatalf("after the vendor recovers: %v", err)
	}
}

func TestNotConnected(t *testing.T) {
	fx := setup(t)
	if _, err := fx.v.Token(context.Background(), "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
}

func TestDisconnectRevokesAndDeletes(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.connect(t, fx.other, "other", "sub-alice", "alice")
	tok, _ := fx.v.Token(ctx, "sub-alice", "linear")
	if err := fx.v.Disconnect(ctx, "sub-alice", "linear"); err != nil {
		t.Fatal(err)
	}
	if len(fx.fake.Revoked()) != 1 {
		t.Fatalf("revoked %d tokens at the vendor", len(fx.fake.Revoked()))
	}
	if _, ok := fx.fake.AccountOf(tok.Reveal()); ok {
		t.Fatal("the access token still works at the vendor")
	}
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatal("still connected after Disconnect")
	}
	if err := fx.v.Disconnect(ctx, "sub-alice", "linear"); err != nil {
		t.Fatal("a second Disconnect is not an error")
	}
	if c, _ := fx.v.Connections(ctx, "sub-alice"); len(c) != 1 || c[0].Vendor != "other" {
		t.Fatalf("connections %+v", c)
	}
}

func TestForgetRemovesEveryVendor(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.connect(t, fx.other, "other", "sub-alice", "alice")
	fx.connect(t, fx.fake, "linear", "sub-bob", "bob")
	if err := fx.v.Forget(ctx, "sub-alice"); err != nil {
		t.Fatal(err)
	}
	if c, _ := fx.v.Connections(ctx, "sub-alice"); len(c) != 0 {
		t.Fatalf("alice still has %+v", c)
	}
	if c, _ := fx.v.Connections(ctx, "sub-bob"); len(c) != 1 {
		t.Fatal("bob lost his connection")
	}
}

func TestInvalidate(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	_, used, err := fx.v.TokenVersion(ctx, "sub-alice", "linear")
	if err != nil {
		t.Fatal(err)
	}
	fx.v.Invalidate(ctx, "sub-alice", "linear", used)
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatal("still connected after Invalidate")
	}
}

// TestLateInvalidateKeepsNewConnection: a 401 for a token handed out before
// the person connected again does not delete the new connection.
func TestLateInvalidateKeepsNewConnection(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	_, old, err := fx.v.TokenVersion(ctx, "sub-alice", "linear")
	if err != nil {
		t.Fatal(err)
	}
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.v.Invalidate(ctx, "sub-alice", "linear", old)
	if tok, err := fx.v.Token(ctx, "sub-alice", "linear"); err != nil || fx.owner(t, fx.fake, tok) != "alice" {
		t.Fatalf("the new connection was deleted by a late 401: %v", err)
	}
	fx.v.Invalidate(ctx, "sub-alice", "linear", nil)
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); err != nil {
		t.Fatalf("an Invalidate without a version deleted the connection: %v", err)
	}
}

// TestInvalidClientRegistersAgain (review step3 F4): when the vendor no
// longer knows the client the broker registered, and says so for two
// different people, the registration is forgotten, the tokens of the person
// whose refresh confirmed it are treated as refused, and the next connect
// registers a new client.
func TestInvalidClientRegistersAgain(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.connect(t, fx.fake, "linear", "sub-bob", "bob")
	old, err := fx.st.GetOAuthClient(ctx, "linear")
	if err != nil {
		t.Fatal(err)
	}
	fx.clock.Add(2 * time.Hour)
	fx.fake.ForgetClients()

	// The first answer alone keeps everything.
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("first invalid_client: want ErrUnavailable, got %v", err)
	}
	if _, err := fx.st.GetOAuthClient(ctx, "linear"); err != nil {
		t.Fatalf("one invalid_client must keep the registration: %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); err != nil {
		t.Fatal("one invalid_client must keep the tokens")
	}
	// A second person meeting it confirms it.
	if _, err := fx.v.Token(ctx, "sub-bob", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("bob: want ErrNotConnected, got %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-bob", "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("bob's tokens belong to the dead client and must go")
	}
	if _, err := fx.st.GetOAuthClient(ctx, "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the stored registration must go: %v", err)
	}
	// Alice's go on her own next refresh.
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("alice: want ErrNotConnected, got %v", err)
	}

	// Connecting again registers a new client, without a restart.
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	now, err := fx.st.GetOAuthClient(ctx, "linear")
	if err != nil || now.ClientID == old.ClientID || fx.fake.Registrations() != 2 {
		t.Fatalf("after reconnect: %+v, %v, registrations %d", now, err, fx.fake.Registrations())
	}
	if tok, err := fx.v.Token(ctx, "sub-alice", "linear"); err != nil || fx.owner(t, fx.fake, tok) != "alice" {
		t.Fatalf("after reconnect: %v", err)
	}
}

// TestOneInvalidClientKeepsRegistration: one invalid_client answer, or the
// same person meeting it again, or two people more than ten minutes apart,
// keep the shared registration and every connection.
func TestOneInvalidClientKeepsRegistration(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.connect(t, fx.fake, "linear", "sub-bob", "bob")
	fx.clock.Add(2 * time.Hour)
	fx.fake.SetAccessTTL(24 * time.Hour)
	fx.fake.FailRefresh("invalid_client", http.StatusUnauthorized)
	for range 2 {
		if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("alice: want ErrUnavailable, got %v", err)
		}
	}
	fx.clock.Add(11 * time.Minute)
	if _, err := fx.v.Token(ctx, "sub-bob", "linear"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("bob, outside the window: want ErrUnavailable, got %v", err)
	}
	if _, err := fx.st.GetOAuthClient(ctx, "linear"); err != nil {
		t.Fatalf("the registration must stay: %v", err)
	}
	for _, sub := range []string{"sub-alice", "sub-bob"} {
		if _, err := fx.st.GetVendorTokens(ctx, sub, "linear"); err != nil {
			t.Fatalf("%s's tokens must stay", sub)
		}
	}
	fx.fake.FailRefresh("", 0)
	if tok, err := fx.v.Token(ctx, "sub-alice", "linear"); err != nil || fx.owner(t, fx.fake, tok) != "alice" {
		t.Fatalf("after the vendor recovers: %v", err)
	}
}

// TestInvalidClientAtExchangeForgetsClient: connects whose code exchange
// meets invalid_client fail; once two people met it the next connect
// registers again.
func TestInvalidClientAtExchangeForgetsClient(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	cfg, err := fx.linear.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	back := fx.fake.Browse(t, cfg.AuthCodeURL("st", oauth2.S256ChallengeOption(verifier)))
	fx.fake.ForgetClients()
	if _, err := fx.v.Exchange(ctx, fx.linear, "sub-alice", back.Query().Get("code"), verifier); err == nil {
		t.Fatal("want the exchange to fail")
	}
	if _, err := fx.st.GetOAuthClient(ctx, "linear"); err != nil {
		t.Fatalf("one invalid_client must keep the registration: %v", err)
	}
	if _, err := fx.v.Exchange(ctx, fx.linear, "sub-bob", back.Query().Get("code"), verifier); err == nil {
		t.Fatal("want the exchange to fail")
	}
	if _, err := fx.st.GetOAuthClient(ctx, "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the stored registration must go: %v", err)
	}
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	if fx.fake.Registrations() != 2 {
		t.Fatalf("registrations = %d, want 2", fx.fake.Registrations())
	}
}

// atVendor runs a function once, while a refresh grant is at the vendor,
// to stand in for a request that changes the connection meanwhile.
type atVendor struct {
	once sync.Once
	fn   func()
}

func (a *atVendor) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if r.Body != nil && r.GetBody != nil {
		if b, _ := r.GetBody(); b != nil {
			body, _ := io.ReadAll(b)
			if strings.Contains(string(body), "grant_type=refresh_token") {
				a.once.Do(a.fn)
			}
		}
	}
	return resp, err
}

// TestRefreshDoesNotReviveDisconnected: a Disconnect or sign-out that lands
// while a refresh is at the vendor is not undone by the refresh's write.
func TestRefreshDoesNotReviveDisconnected(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.clock.Add(2 * time.Hour)
	fx.fake.SetAccessTTL(24 * time.Hour)
	fx.v.HTTP = &http.Client{Transport: &atVendor{fn: func() {
		if err := fx.v.Forget(ctx, "sub-alice"); err != nil {
			t.Error(err)
		}
	}}}
	if _, err := fx.v.Token(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refresh brought the connection back: %v", err)
	}
}

// TestRefreshDoesNotOverwriteNewConnection: a connection saved while a
// refresh is at the vendor stays, and the caller gets its token.
func TestRefreshDoesNotOverwriteNewConnection(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.fake, "linear", "sub-alice", "alice")
	fx.clock.Add(2 * time.Hour)
	fx.fake.SetAccessTTL(24 * time.Hour)
	fresh := Tokens{Access: secret.New("new-access"), Refresh: secret.New("new-refresh"), Expiry: fx.clock.Now().Add(time.Hour), Scopes: []string{"read"}}
	fx.v.HTTP = &http.Client{Transport: &atVendor{fn: func() {
		if err := fx.v.Save(ctx, "sub-alice", "linear", fresh); err != nil {
			t.Error(err)
		}
	}}}
	tok, err := fx.v.Token(ctx, "sub-alice", "linear")
	if err != nil || tok.Reveal() != "new-access" {
		t.Fatalf("want the newly saved token, got %v", err)
	}
	row, _ := fx.st.GetVendorTokens(ctx, "sub-alice", "linear")
	if got, err := fx.v.open(row); err != nil || got.Reveal() != "new-access" {
		t.Fatalf("the refresh overwrote the new connection: %v", err)
	}
}

// TestInvalidClientKeepsHandMadeClient: a hand-made client cannot be
// registered again, so its tokens stay until its configuration is fixed.
func TestInvalidClientKeepsHandMadeClient(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(t, fx.other, "other", "sub-alice", "alice")
	fx.clock.Add(2 * time.Hour)
	fx.other.ForgetClients()
	if _, err := fx.v.Token(ctx, "sub-alice", "other"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "other"); err != nil {
		t.Fatal("a hand-made client's refusal must leave the tokens in place")
	}
}
