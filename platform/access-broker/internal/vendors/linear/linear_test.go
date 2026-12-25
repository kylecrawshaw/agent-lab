package linear

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendortest"
)

const redirect = "http://localhost:8093/connect/linear/callback"

func fixture(t *testing.T) (*store.SQLite, *secretbox.Box, *vendortest.Server) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secretbox.New(key)
	return st, box, vendortest.New(t)
}

func TestRegistersOnceAndReuses(t *testing.T) {
	ctx := context.Background()
	st, box, fake := fixture(t)
	l, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := l.OAuth(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	c, err := l.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fake.Registrations() != 1 {
		t.Fatalf("registrations = %d, want 1", fake.Registrations())
	}
	if c.Endpoint.AuthURL != fake.URL+"/authorize" || c.Endpoint.TokenURL != fake.URL+"/token" ||
		c.RedirectURL != redirect || strings.Join(c.Scopes, " ") != "read" || c.Endpoint.AuthStyle != oauth2.AuthStyleInHeader {
		t.Fatalf("config = %+v", c)
	}

	// The registration is stored with its secret sealed, not in the clear.
	stored, err := st.GetOAuthClient(ctx, Name)
	if err != nil || stored.ClientID != c.ClientID || stored.SecretEnc == nil {
		t.Fatalf("stored %+v, %v", stored, err)
	}
	if strings.Contains(stored.RegistrationJSON, c.ClientSecret) || !strings.Contains(stored.RegistrationJSON, redirect) {
		t.Fatalf("registration_json = %s", stored.RegistrationJSON)
	}
	if got, err := box.Open(stored.SecretEnc, clientSecretAAD()); err != nil || got.Reveal() != c.ClientSecret {
		t.Fatal("stored secret does not open to the registered one")
	}

	// A new broker process (new Linear value) reuses the stored client.
	l2, _ := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	c2, err := l2.OAuth(ctx)
	if err != nil || c2.ClientID != c.ClientID || c2.ClientSecret != c.ClientSecret || fake.Registrations() != 1 {
		t.Fatalf("second process: %+v, %v, registrations %d", c2, err, fake.Registrations())
	}

	// A changed PUBLIC_URL (redirect) registers again.
	l3, _ := New(Config{MCPURL: fake.MCPURL(), RedirectURL: "http://localhost:9999/connect/linear/callback", Store: st, Box: box})
	if c3, err := l3.OAuth(ctx); err != nil || c3.ClientID == c.ClientID || fake.Registrations() != 2 {
		t.Fatalf("new redirect: %+v, %v, registrations %d", c3, err, fake.Registrations())
	}
}

func TestStaticClientWins(t *testing.T) {
	ctx := context.Background()
	st, box, fake := fixture(t)
	l, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box,
		ClientID: "hand-made", ClientSecret: secret.New("hand-made-secret")})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientID != "hand-made" || c.ClientSecret != "hand-made-secret" || fake.Registrations() != 0 || fake.MetadataCalls() != 0 {
		t.Fatalf("config %+v, registrations %d, metadata calls %d", c, fake.Registrations(), fake.MetadataCalls())
	}
	if _, err := st.GetOAuthClient(ctx, Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a static client must not be stored: %v", err)
	}
	// A static client needs no store at all.
	if _, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, ClientID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, ClientSecret: secret.New("y")}); err == nil {
		t.Fatal("a secret without a client ID must be refused")
	}
}

func TestNoRegistrationEndpoint(t *testing.T) {
	st, box, fake := fixture(t)
	fake.NoRegistration()
	l, _ := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	if _, err := l.OAuth(context.Background()); err == nil || !strings.Contains(err.Error(), "LINEAR_OAUTH_CLIENT_ID") {
		t.Fatalf("want a hint to set the static client, got %v", err)
	}
}

func TestDefaultsAndRevoke(t *testing.T) {
	ctx := context.Background()
	st, box, fake := fixture(t)
	l, _ := New(Config{RedirectURL: redirect, Store: st, Box: box})
	if l.MCPURL() != DefaultMCPURL || l.Resource() != DefaultMCPURL || l.Name() != "linear" || l.DisplayName() != "Linear" {
		t.Fatal("defaults")
	}
	l, _ = New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	if opts := vendors.AuthOptions(l); len(opts) != 1 {
		t.Fatalf("want the resource parameter, got %d options", len(opts))
	}
	if err := l.Revoke(ctx, secret.New("lin_at_x")); err != nil {
		t.Fatal(err)
	}
	if r := fake.Revoked(); len(r) != 1 || r[0] != "lin_at_x" {
		t.Fatalf("revoked %v", r)
	}

	fake2 := vendortest.New(t)
	fake2.NoRevocation()
	st2, box2, _ := fixture(t)
	l2, _ := New(Config{MCPURL: fake2.MCPURL(), RedirectURL: redirect, Store: st2, Box: box2})
	if err := l2.Revoke(ctx, secret.New("t")); !errors.Is(err, vendors.ErrRevokeUnsupported) {
		t.Fatalf("want ErrRevokeUnsupported, got %v", err)
	}
}

// TestStaticClientUsesLinearOAuth (review step3 F2): a hand-made Linear
// OAuth application belongs to Linear's own OAuth service, so it uses that
// service's documented endpoints, overridable, with no discovery and no
// resource parameter.
func TestStaticClientUsesLinearOAuth(t *testing.T) {
	ctx := context.Background()
	_, _, fake := fixture(t)
	l, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, ClientID: "app", ClientSecret: secret.New("app-secret")})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Endpoint.AuthURL != "https://linear.app/oauth/authorize" || c.Endpoint.TokenURL != "https://api.linear.app/oauth/token" ||
		c.Endpoint.AuthStyle != oauth2.AuthStyleInParams || c.RedirectURL != redirect || strings.Join(c.Scopes, " ") != "read" {
		t.Fatalf("config = %+v", c)
	}
	if fake.MetadataCalls() != 0 || fake.Registrations() != 0 {
		t.Fatalf("no discovery or registration with a static client: metadata %d, registrations %d", fake.MetadataCalls(), fake.Registrations())
	}
	if l.Resource() != "" || len(vendors.AuthOptions(l)) != 0 {
		t.Fatal("Linear's own OAuth service takes no resource parameter")
	}
	if forgot, err := l.ForgetClient(ctx, "app"); forgot || err != nil {
		t.Fatalf("a static client is never forgotten: %v, %v", forgot, err)
	}

	// Each endpoint can be moved (LINEAR_OAUTH_*_URL); here to the fake,
	// which then serves the whole flow, revocation included.
	fake.AddClient("app", "app-secret", redirect)
	l, err = New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, ClientID: "app", ClientSecret: secret.New("app-secret"),
		AuthorizeURL: fake.URL + "/authorize", TokenURL: fake.URL + "/token", RevokeURL: fake.URL + "/revoke"})
	if err != nil {
		t.Fatal(err)
	}
	c, err = l.OAuth(ctx)
	if err != nil || c.Endpoint.AuthURL != fake.URL+"/authorize" || c.Endpoint.TokenURL != fake.URL+"/token" {
		t.Fatalf("overridden config = %+v, %v", c, err)
	}
	verifier := oauth2.GenerateVerifier()
	fake.SetAccount("alice")
	back := fake.Browse(t, c.AuthCodeURL("st", oauth2.S256ChallengeOption(verifier)))
	tok, err := c.Exchange(ctx, back.Query().Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Revoke(ctx, secret.New(tok.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	if r := fake.Revoked(); len(r) != 1 || r[0] != tok.RefreshToken || fake.MetadataCalls() != 0 {
		t.Fatalf("revoked %d tokens, metadata calls %d", len(r), fake.MetadataCalls())
	}

	if _, err := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, ClientID: "app", TokenURL: "not a url"}); err == nil ||
		!strings.Contains(err.Error(), "LINEAR_OAUTH_TOKEN_URL") {
		t.Fatalf("want a bad LINEAR_OAUTH_TOKEN_URL refused, got %v", err)
	}
}

// TestForgetClientRegistersAgain (review step3 F4): a forgotten registration
// leaves memory and the store, and the next OAuth call registers again.
func TestForgetClientRegistersAgain(t *testing.T) {
	ctx := context.Background()
	st, box, fake := fixture(t)
	l, _ := New(Config{MCPURL: fake.MCPURL(), RedirectURL: redirect, Store: st, Box: box})
	c1, err := l.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Forgetting a client that is not the current one changes nothing.
	if forgot, err := l.ForgetClient(ctx, "someone-else"); !forgot || err != nil {
		t.Fatalf("ForgetClient = %v, %v", forgot, err)
	}
	if c, err := l.OAuth(ctx); err != nil || c.ClientID != c1.ClientID || fake.Registrations() != 1 {
		t.Fatalf("unrelated forget: %+v, %v", c, err)
	}
	if forgot, err := l.ForgetClient(ctx, c1.ClientID); !forgot || err != nil {
		t.Fatalf("ForgetClient = %v, %v", forgot, err)
	}
	if _, err := st.GetOAuthClient(ctx, Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stored client: want ErrNotFound, got %v", err)
	}
	c2, err := l.OAuth(ctx)
	if err != nil || c2.ClientID == c1.ClientID || fake.Registrations() != 2 {
		t.Fatalf("after forget: %+v, %v, registrations %d", c2, err, fake.Registrations())
	}
}
