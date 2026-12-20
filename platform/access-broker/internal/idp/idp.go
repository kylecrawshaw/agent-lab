// Package idp talks to the company identity provider (Keycloak) for the
// sign-in flow and for refreshing people's access tokens.
//
// The issuer has two addresses. Browsers reach Keycloak on the port-forward
// that tokens name as their issuer (OIDC_ISSUER, http://localhost:8094/...);
// the broker's pod reaches it on the Service name (OIDC_INTERNAL_URL). The
// Provider discovers endpoints from the internal URL, checks tokens against
// the issuer string, sends browsers to the public authorization endpoint and
// makes every back-channel call (token, JWKS, logout) on the internal URL,
// whichever host the discovery document names.
package idp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
)

// ErrGrantInvalid means the IdP answered invalid_grant: the refresh token or
// code is no longer good, so the person has to sign in again.
var ErrGrantInvalid = errors.New("idp: invalid_grant")

// Config is what the Provider needs. Every field but InternalURL and HTTP is
// required.
type Config struct {
	Issuer       string // what tokens say in iss, and the browser's base URL
	InternalURL  string // the same realm as the pod reaches it; empty means Issuer
	ClientID     string
	ClientSecret secret.Secret
	RedirectURL  string // PUBLIC_URL + /signin/callback
	Audience     string // access tokens must name it in aud (TOKEN_AUDIENCE)
	// AllowedAZP lists the clients an access token may have been issued to
	// (its azp claim, ACCESS_BROKER_ALLOWED_AZP); empty means ClientID only.
	AllowedAZP []string
	HTTP       *http.Client
}

// Claims are the parts of a token the broker relies on.
type Claims struct {
	Subject       string
	Issuer        string
	Email         string
	EmailVerified bool
	Groups        []string
	Nonce         string
	Expiry        time.Time
}

// Tokens is one token endpoint answer. ID is set only by Exchange.
type Tokens struct {
	Access        secret.Secret
	Refresh       secret.Secret
	Expiry        time.Time // of Access
	RefreshExpiry time.Time // zero when the IdP does not say
	ID            Claims    // verified ID token claims, from Exchange
}

// Provider is one OIDC client. Discovery happens on first use and is retried
// on later calls until it succeeds, so the broker can start before Keycloak.
type Provider struct {
	cfg Config

	mu        sync.Mutex
	ready     bool
	oauth     oauth2.Config
	idVerify  *oidc.IDTokenVerifier
	accVerify *oidc.IDTokenVerifier
	logoutURL string
}

// New checks the configuration; it makes no network call.
func New(cfg Config) (*Provider, error) {
	switch {
	case cfg.Issuer == "":
		return nil, errors.New("idp: issuer is required")
	case cfg.ClientID == "":
		return nil, errors.New("idp: client ID is required")
	case cfg.ClientSecret.IsZero():
		return nil, errors.New("idp: client secret is required")
	case cfg.RedirectURL == "":
		return nil, errors.New("idp: redirect URL is required")
	case cfg.Audience == "":
		return nil, errors.New("idp: token audience is required")
	}
	cfg.Issuer = strings.TrimSuffix(cfg.Issuer, "/")
	cfg.InternalURL = strings.TrimSuffix(cfg.InternalURL, "/")
	if cfg.InternalURL == "" {
		cfg.InternalURL = cfg.Issuer
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	var azp []string
	for _, a := range cfg.AllowedAZP {
		if a = strings.TrimSpace(a); a != "" {
			azp = append(azp, a)
		}
	}
	if len(azp) == 0 {
		azp = []string{cfg.ClientID}
	}
	cfg.AllowedAZP = azp
	return &Provider{cfg: cfg}, nil
}

// Issuer is the iss value tokens carry.
func (p *Provider) Issuer() string { return p.cfg.Issuer }

func (p *Provider) clientCtx(ctx context.Context) context.Context {
	return oidc.ClientContext(context.WithValue(ctx, oauth2.HTTPClient, p.cfg.HTTP), p.cfg.HTTP)
}

// toPublic moves a URL on the internal host to the issuer's host.
func (p *Provider) toPublic(u string) string {
	if p.cfg.InternalURL != p.cfg.Issuer && strings.HasPrefix(u, p.cfg.InternalURL) {
		return p.cfg.Issuer + strings.TrimPrefix(u, p.cfg.InternalURL)
	}
	return u
}

// toInternal moves a URL on the issuer's host to the internal host.
func (p *Provider) toInternal(u string) string {
	if p.cfg.InternalURL != p.cfg.Issuer && strings.HasPrefix(u, p.cfg.Issuer) {
		return p.cfg.InternalURL + strings.TrimPrefix(u, p.cfg.Issuer)
	}
	return u
}

func (p *Provider) discover(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready {
		return nil
	}
	ctx = p.clientCtx(ctx)
	found, err := oidc.NewProvider(oidc.InsecureIssuerURLContext(ctx, p.cfg.Issuer), p.cfg.InternalURL)
	if err != nil {
		return fmt.Errorf("idp: discovery: %w", err)
	}
	var meta struct {
		Issuer     string `json:"issuer"`
		JWKS       string `json:"jwks_uri"`
		EndSession string `json:"end_session_endpoint"`
		UserInfo   string `json:"userinfo_endpoint"`
	}
	if err := found.Claims(&meta); err != nil {
		return fmt.Errorf("idp: discovery: %w", err)
	}
	// InsecureIssuerURLContext lets the document come from another host;
	// the issuer it names must still be the configured one.
	if strings.TrimSuffix(meta.Issuer, "/") != p.cfg.Issuer {
		return fmt.Errorf("idp: discovery names issuer %q, want %q", meta.Issuer, p.cfg.Issuer)
	}
	ep := found.Endpoint()
	prov := (&oidc.ProviderConfig{
		IssuerURL:   p.cfg.Issuer,
		AuthURL:     p.toPublic(ep.AuthURL),
		TokenURL:    p.toInternal(ep.TokenURL),
		UserInfoURL: p.toInternal(meta.UserInfo),
		JWKSURL:     p.toInternal(meta.JWKS),
		Algorithms:  []string{oidc.RS256},
	}).NewProvider(ctx)

	p.oauth = oauth2.Config{
		ClientID:     p.cfg.ClientID,
		ClientSecret: p.cfg.ClientSecret.Reveal(), // used only in token endpoint requests
		RedirectURL:  p.cfg.RedirectURL,
		Endpoint:     prov.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
	}
	algs := []string{oidc.RS256}
	p.idVerify = prov.Verifier(&oidc.Config{ClientID: p.cfg.ClientID, SupportedSigningAlgs: algs})
	p.accVerify = prov.Verifier(&oidc.Config{ClientID: p.cfg.Audience, SupportedSigningAlgs: algs})
	if meta.EndSession != "" {
		p.logoutURL = p.toInternal(meta.EndSession)
	}
	p.ready = true
	return nil
}

func (p *Provider) snapshot(ctx context.Context) (oauth2.Config, *oidc.IDTokenVerifier, *oidc.IDTokenVerifier, string, error) {
	if err := p.discover(ctx); err != nil {
		return oauth2.Config{}, nil, nil, "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.oauth, p.idVerify, p.accVerify, p.logoutURL, nil
}

// AuthURL is where the browser goes to sign in: the public authorization
// endpoint with the state, the nonce and an S256 PKCE challenge. It asks
// for prompt=login, so a browser that already holds someone's IdP session
// is not signed in silently as that person, and passes loginHint (the
// Slack email the link was made for) to fill in the sign-in form.
func (p *Provider) AuthURL(ctx context.Context, state, nonce, challenge, loginHint string) (string, error) {
	oc, _, _, _, err := p.snapshot(ctx)
	if err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		oauth2.SetAuthURLParam("prompt", "login"),
	}
	if loginHint != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", loginHint))
	}
	return oc.AuthCodeURL(state, opts...), nil
}

// Exchange trades an authorization code for tokens and verifies the ID
// token. The caller checks the nonce against the one it sent.
func (p *Provider) Exchange(ctx context.Context, code, verifier string) (Tokens, error) {
	oc, idv, _, _, err := p.snapshot(ctx)
	if err != nil {
		return Tokens{}, err
	}
	tok, err := oc.Exchange(p.clientCtx(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return Tokens{}, tokenError(err)
	}
	out := fromOAuth(tok)
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return Tokens{}, errors.New("idp: no id_token in the code exchange")
	}
	idt, err := idv.Verify(p.clientCtx(ctx), rawID)
	if err != nil {
		return Tokens{}, fmt.Errorf("idp: id token: %w", err)
	}
	if out.ID, err = claimsOf(idt); err != nil {
		return Tokens{}, err
	}
	return out, nil
}

// Refresh uses a refresh token. ErrGrantInvalid means it is no longer good;
// any other error is the IdP being unreachable or broken.
func (p *Provider) Refresh(ctx context.Context, refresh secret.Secret) (Tokens, error) {
	oc, _, _, _, err := p.snapshot(ctx)
	if err != nil {
		return Tokens{}, err
	}
	tok, err := oc.TokenSource(p.clientCtx(ctx), &oauth2.Token{RefreshToken: refresh.Reveal()}).Token()
	if err != nil {
		return Tokens{}, tokenError(err)
	}
	return fromOAuth(tok), nil
}

// VerifyAccess checks an access token's signature, issuer, expiry, that its
// aud names the broker's audience, that it is an access token (typ Bearer,
// as Keycloak marks them; the realm's ID tokens name the broker's audience
// too) and that its azp is an allowed client, and returns its claims.
func (p *Provider) VerifyAccess(ctx context.Context, raw secret.Secret) (Claims, error) {
	_, _, av, _, err := p.snapshot(ctx)
	if err != nil {
		return Claims{}, err
	}
	t, err := av.Verify(p.clientCtx(ctx), raw.Reveal())
	if err != nil {
		return Claims{}, fmt.Errorf("idp: access token: %w", err)
	}
	var kind struct {
		Typ string `json:"typ"`
		AZP string `json:"azp"`
	}
	if err := t.Claims(&kind); err != nil {
		return Claims{}, fmt.Errorf("idp: access token: %w", err)
	}
	if kind.Typ != "Bearer" {
		return Claims{}, fmt.Errorf("idp: access token: typ is %q, want Bearer", kind.Typ)
	}
	if !slices.Contains(p.cfg.AllowedAZP, kind.AZP) {
		return Claims{}, fmt.Errorf("idp: access token: azp %q is not an allowed client", kind.AZP)
	}
	return claimsOf(t)
}

// Logout ends the IdP session the refresh token belongs to.
func (p *Provider) Logout(ctx context.Context, refresh secret.Secret) error {
	oc, _, _, logoutURL, err := p.snapshot(ctx)
	if err != nil {
		return err
	}
	if logoutURL == "" {
		return errors.New("idp: no end_session_endpoint")
	}
	form := url.Values{
		"client_id":     {oc.ClientID},
		"client_secret": {oc.ClientSecret},
		"refresh_token": {refresh.Reveal()},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logoutURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.cfg.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("idp: logout: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("idp: logout: HTTP %d", resp.StatusCode)
	}
	return nil
}

func fromOAuth(tok *oauth2.Token) Tokens {
	out := Tokens{
		Access:  secret.New(tok.AccessToken),
		Refresh: secret.New(tok.RefreshToken),
		Expiry:  tok.Expiry,
	}
	if n := number(tok.Extra("refresh_expires_in")); n > 0 {
		out.RefreshExpiry = time.Now().Add(time.Duration(n) * time.Second)
	}
	return out
}

func number(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		var n int64
		_, _ = fmt.Sscan(x, &n)
		return n
	}
	return 0
}

func claimsOf(t *oidc.IDToken) (Claims, error) {
	var c struct {
		Email         string   `json:"email"`
		EmailVerified bool     `json:"email_verified"`
		Groups        []string `json:"groups"`
	}
	if err := t.Claims(&c); err != nil {
		return Claims{}, fmt.Errorf("idp: claims: %w", err)
	}
	return Claims{
		Subject: t.Subject, Issuer: t.Issuer, Email: c.Email, EmailVerified: c.EmailVerified,
		Groups: c.Groups, Nonce: t.Nonce, Expiry: t.Expiry,
	}, nil
}

// tokenError turns an oauth2 error into one that names the OAuth error code
// and status only. The response body is not repeated.
func tokenError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		code := re.ErrorCode
		status := 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		if code == "invalid_grant" {
			return ErrGrantInvalid
		}
		if code == "" {
			code = "error"
		}
		return fmt.Errorf("idp: token endpoint: %s (HTTP %d)", code, status)
	}
	return fmt.Errorf("idp: token endpoint: %w", err)
}
