package idp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
)

func newProvider(t *testing.T, f *idptest.Server) *Provider {
	t.Helper()
	p, err := New(Config{
		Issuer: f.Issuer, InternalURL: f.InternalURL(), ClientID: f.ClientID,
		ClientSecret: secret.New(f.ClientSecret), RedirectURL: "http://localhost:8093/signin/callback",
		Audience: "access-broker",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func signIn(t *testing.T, f *idptest.Server, p *Provider, nonce string) Tokens {
	t.Helper()
	ctx := context.Background()
	verifier := oauth2.GenerateVerifier()
	u, err := p.AuthURL(ctx, "st", nonce, oauth2.S256ChallengeFromVerifier(verifier), "")
	if err != nil {
		t.Fatal(err)
	}
	back := f.Browse(t, u)
	if back.Query().Get("state") != "st" {
		t.Fatalf("state not echoed: %s", back)
	}
	tok, err := p.Exchange(ctx, back.Query().Get("code"), verifier)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestSplitIssuer(t *testing.T) {
	f := idptest.New(t)
	p := newProvider(t, f)
	u, err := p.AuthURL(context.Background(), "s", "n", "c", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "http://localhost:8094/realms/acme/protocol/openid-connect/auth?") {
		t.Fatalf("browser must go to the public issuer, got %s", u)
	}
	if strings.Contains(u, "login_hint") {
		t.Fatalf("no hint given, none sent: %s", u)
	}
	for _, want := range []string{"code_challenge=c", "code_challenge_method=S256", "nonce=n", "state=s", "client_id=slack-bot", "prompt=login"} {
		if !strings.Contains(u, want) {
			t.Fatalf("%s missing %s", u, want)
		}
	}
	// Back-channel endpoints that discovery names on the public host move to
	// the internal one.
	if got := p.toInternal("http://localhost:8094/realms/acme/protocol/openid-connect/token"); got != f.InternalURL()+"/protocol/openid-connect/token" {
		t.Fatalf("toInternal = %s", got)
	}
}

func TestDiscoveryRetries(t *testing.T) {
	f := idptest.New(t)
	p, err := New(Config{Issuer: f.Issuer, InternalURL: "http://127.0.0.1:1/realms/acme", ClientID: "c",
		ClientSecret: secret.New("s"), RedirectURL: "r", Audience: "a", HTTP: &http.Client{Timeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.AuthURL(context.Background(), "s", "n", "c", ""); err == nil {
		t.Fatal("discovery against nothing must fail")
	}
	p.cfg.InternalURL = f.InternalURL() // Keycloak came up
	if _, err := p.AuthURL(context.Background(), "s", "n", "c", ""); err != nil {
		t.Fatalf("second try: %v", err)
	}
}

func TestDiscoveryWrongIssuer(t *testing.T) {
	f := idptest.New(t)
	p, _ := New(Config{Issuer: "http://elsewhere/realms/acme", InternalURL: f.InternalURL(), ClientID: "c",
		ClientSecret: secret.New("s"), RedirectURL: "r", Audience: "a"})
	if _, err := p.AuthURL(context.Background(), "s", "n", "c", ""); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("want issuer mismatch, got %v", err)
	}
}

func TestExchangeAndRefresh(t *testing.T) {
	f := idptest.New(t)
	p := newProvider(t, f)
	tok := signIn(t, f, p, "nonce-1")
	if tok.ID.Subject != "sub-alice" || tok.ID.Email != "alice@acme.dev" || !tok.ID.EmailVerified || tok.ID.Nonce != "nonce-1" {
		t.Fatalf("ID claims = %+v", tok.ID)
	}
	if tok.Access.IsZero() || tok.Refresh.IsZero() || tok.RefreshExpiry.IsZero() {
		t.Fatalf("tokens missing: %+v", tok)
	}
	c, err := p.VerifyAccess(context.Background(), tok.Access)
	if err != nil {
		t.Fatal(err)
	}
	if c.Email != "alice@acme.dev" || len(c.Groups) != 1 || c.Groups[0] != "people-ops" || c.Issuer != f.Issuer {
		t.Fatalf("access claims = %+v", c)
	}
	again, err := p.Refresh(context.Background(), tok.Refresh)
	if err != nil {
		t.Fatal(err)
	}
	if again.Access.Equal(tok.Access) || again.Access.IsZero() {
		t.Fatal("refresh must return a new access token")
	}

	f.FailRefresh("invalid_grant", http.StatusBadRequest)
	if _, err := p.Refresh(context.Background(), again.Refresh); !errors.Is(err, ErrGrantInvalid) {
		t.Fatalf("want ErrGrantInvalid, got %v", err)
	}
	f.FailRefresh("server_error", http.StatusInternalServerError)
	_, err = p.Refresh(context.Background(), again.Refresh)
	if err == nil || errors.Is(err, ErrGrantInvalid) {
		t.Fatalf("an outage is not invalid_grant: %v", err)
	}
	if strings.Contains(err.Error(), again.Refresh.Reveal()) {
		t.Fatal("error repeats the refresh token")
	}
}

func TestBadPKCE(t *testing.T) {
	f := idptest.New(t)
	p := newProvider(t, f)
	u, _ := p.AuthURL(context.Background(), "st", "n", oauth2.S256ChallengeFromVerifier(oauth2.GenerateVerifier()), "")
	back := f.Browse(t, u)
	if _, err := p.Exchange(context.Background(), back.Query().Get("code"), oauth2.GenerateVerifier()); !errors.Is(err, ErrGrantInvalid) {
		t.Fatalf("wrong verifier: %v", err)
	}
}

func TestVerifyAccessRefuses(t *testing.T) {
	f := idptest.New(t)
	p := newProvider(t, f)
	u := idptest.User{Subject: "s", Email: "a@x", EmailVerified: true}
	good := f.AccessClaims(u, time.Minute)
	if _, err := p.VerifyAccess(context.Background(), secret.New(f.Sign(good))); err != nil {
		t.Fatalf("good token refused: %v", err)
	}
	cases := map[string]func(map[string]any){
		"wrong audience": func(c map[string]any) { c["aud"] = []string{"kagent"} },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "http://evil/realms/acme" },
		"expired":        func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"no typ":         func(c map[string]any) { delete(c, "typ") },
		"wrong azp":      func(c map[string]any) { c["azp"] = "lab-cli" },
		"no azp":         func(c map[string]any) { delete(c, "azp") },
	}
	for name, mutate := range cases {
		c := f.AccessClaims(u, time.Minute)
		mutate(c)
		if _, err := p.VerifyAccess(context.Background(), secret.New(f.Sign(c))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// An ID token names the broker's audience too, but is not an access token.
	if _, err := p.VerifyAccess(context.Background(), secret.New(f.Sign(f.IDClaims(u, "n")))); err == nil {
		t.Error("ID token accepted as an access token")
	}
	// alg none and HS256 signed with the public modulus are refused.
	b := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	none := b(`{"alg":"none","typ":"JWT"}`) + "." + b(`{"iss":"`+f.Issuer+`","aud":"access-broker","sub":"s","exp":9999999999}`) + "."
	if _, err := p.VerifyAccess(context.Background(), secret.New(none)); err == nil {
		t.Error("alg none accepted")
	}
	hsBody := b(`{"alg":"HS256","typ":"JWT","kid":"k1"}`) + "." + b(`{"iss":"`+f.Issuer+`","aud":"access-broker","sub":"s","exp":9999999999}`)
	sum := sha256.Sum256([]byte(hsBody))
	if _, err := p.VerifyAccess(context.Background(), secret.New(hsBody+"."+base64.RawURLEncoding.EncodeToString(sum[:]))); err == nil {
		t.Error("HS256 accepted")
	}
}

func TestVerifyAccessAllowedAZP(t *testing.T) {
	f := idptest.New(t)
	p, err := New(Config{
		Issuer: f.Issuer, InternalURL: f.InternalURL(), ClientID: f.ClientID,
		ClientSecret: secret.New(f.ClientSecret), RedirectURL: "http://localhost:8093/signin/callback",
		Audience: "access-broker", AllowedAZP: []string{" kagent ", ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	u := idptest.User{Subject: "s", Email: "a@x", EmailVerified: true}
	c := f.AccessClaims(u, time.Minute)
	if _, err := p.VerifyAccess(context.Background(), secret.New(f.Sign(c))); err == nil {
		t.Error("azp slack-bot accepted with only kagent allowed")
	}
	c["azp"] = "kagent"
	if _, err := p.VerifyAccess(context.Background(), secret.New(f.Sign(c))); err != nil {
		t.Errorf("allowed azp refused: %v", err)
	}
}

func TestLogout(t *testing.T) {
	f := idptest.New(t)
	p := newProvider(t, f)
	tok := signIn(t, f, p, "n")
	if err := p.Logout(context.Background(), tok.Refresh); err != nil {
		t.Fatal(err)
	}
	if f.Logouts() != 1 {
		t.Fatalf("logouts = %d", f.Logouts())
	}
	if _, err := p.Refresh(context.Background(), tok.Refresh); !errors.Is(err, ErrGrantInvalid) {
		t.Fatalf("refresh after logout: %v", err)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{Issuer: "i", ClientID: "c", RedirectURL: "r", Audience: "a"}); err == nil {
		t.Fatal("missing client secret must be refused")
	}
}
