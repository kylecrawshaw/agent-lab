// Package linear connects people's Linear accounts through Linear's MCP
// authorization server.
//
// The broker finds the authorization server from the MCP endpoint's
// protected-resource metadata (RFC 9728), reads its metadata (RFC 8414) and
// registers itself once as a client (RFC 7591), keeping the registration in
// the oauth_clients table. When LINEAR_OAUTH_CLIENT_ID and
// LINEAR_OAUTH_CLIENT_SECRET are set (a Linear OAuth application made by
// hand), that client is used and nothing is discovered or registered: such
// an application belongs to Linear's own OAuth service, so the broker uses
// that service's documented endpoints instead of the MCP authorization
// server's.
package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

const (
	// Name is the vendor key.
	Name = "linear"
	// DefaultMCPURL is the read-only endpoint the lab's shared-key
	// connector uses today.
	DefaultMCPURL = "https://mcp.linear.app/mcp/readonly"
	// ClientName is what Linear shows on its consent page.
	ClientName = "Acme Agents (agent-lab)"

	// Linear's documented OAuth endpoints, used with a hand-made client.
	DefaultAuthorizeURL = "https://linear.app/oauth/authorize"
	DefaultTokenURL     = "https://api.linear.app/oauth/token"
	DefaultRevokeURL    = "https://api.linear.app/oauth/revoke"
)

// Config sets up the vendor. Store, Box and RedirectURL are required unless
// a static client is given, which needs no store.
type Config struct {
	MCPURL      string // LINEAR_MCP_URL; empty means DefaultMCPURL
	RedirectURL string // PUBLIC_URL + /connect/linear/callback
	// ClientID and ClientSecret are a hand-made Linear OAuth application
	// (LINEAR_OAUTH_CLIENT_ID, LINEAR_OAUTH_CLIENT_SECRET). When ClientID
	// is set, dynamic registration is not used.
	ClientID     string
	ClientSecret secret.Secret
	// AuthorizeURL, TokenURL and RevokeURL are the hand-made client's
	// endpoints (LINEAR_OAUTH_AUTHORIZE_URL, LINEAR_OAUTH_TOKEN_URL,
	// LINEAR_OAUTH_REVOKE_URL); empty means Linear's documented ones.
	// They are not used without ClientID.
	AuthorizeURL string
	TokenURL     string
	RevokeURL    string
	Store        store.VendorStore
	Box          *secretbox.Box
	HTTP         *http.Client
	Log          *slog.Logger
}

// Linear is the Linear vendor.
type Linear struct {
	cfg Config

	mu     sync.Mutex
	meta   *serverMeta
	oauth  *oauth2.Config
	revoke string
}

var (
	_ vendors.Vendor            = (*Linear)(nil)
	_ vendors.ResourceIndicator = (*Linear)(nil)
	_ vendors.ClientForgetter   = (*Linear)(nil)
)

// New checks the configuration; it makes no network call.
func New(cfg Config) (*Linear, error) {
	if cfg.MCPURL == "" {
		cfg.MCPURL = DefaultMCPURL
	}
	u, err := url.Parse(cfg.MCPURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("linear: bad MCP URL %q", cfg.MCPURL)
	}
	switch {
	case cfg.RedirectURL == "":
		return nil, errors.New("linear: redirect URL is required")
	case cfg.ClientID == "" && !cfg.ClientSecret.IsZero():
		return nil, errors.New("linear: LINEAR_OAUTH_CLIENT_SECRET is set without LINEAR_OAUTH_CLIENT_ID")
	case cfg.ClientID == "" && (cfg.Store == nil || cfg.Box == nil):
		return nil, errors.New("linear: registration needs the store and the box")
	}
	if cfg.ClientID != "" {
		for _, e := range []struct {
			v   *string
			def string
			env string
		}{
			{&cfg.AuthorizeURL, DefaultAuthorizeURL, "LINEAR_OAUTH_AUTHORIZE_URL"},
			{&cfg.TokenURL, DefaultTokenURL, "LINEAR_OAUTH_TOKEN_URL"},
			{&cfg.RevokeURL, DefaultRevokeURL, "LINEAR_OAUTH_REVOKE_URL"},
		} {
			if *e.v == "" {
				*e.v = e.def
			}
			if u, err := url.Parse(*e.v); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
				return nil, fmt.Errorf("linear: bad %s %q", e.env, *e.v)
			}
		}
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Linear{cfg: cfg}, nil
}

func (*Linear) Name() string           { return Name }
func (*Linear) DisplayName() string    { return "Linear" }
func (l *Linear) MCPURL() string       { return l.cfg.MCPURL }
func (*Linear) Scopes() []string       { return []string{"read"} }
func (l *Linear) Resource() string     { return l.resource() }
func (l *Linear) StaticClient() bool   { return l.cfg.ClientID != "" }
func clientSecretAAD() string          { return secretbox.AAD("oauth_clients", "client_secret_enc", Name) }
func (l *Linear) log() *slog.Logger    { return l.cfg.Log }
func (l *Linear) client() *http.Client { return l.cfg.HTTP }

// resource is the RFC 8707 resource parameter: the MCP endpoint when the
// MCP authorization server issues the token, none for a hand-made client,
// whose tokens come from Linear's own OAuth service.
func (l *Linear) resource() string {
	if l.StaticClient() {
		return ""
	}
	return l.cfg.MCPURL
}

// serverMeta is the part of the authorization server metadata the broker
// uses (RFC 8414).
type serverMeta struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	RevocationEndpoint    string   `json:"revocation_endpoint"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
}

// OAuth returns the client configuration, discovering the authorization
// server and registering on first use. A failure is not cached, so the next
// connect tries again. A hand-made client uses its configured endpoints and
// makes no network call.
func (l *Linear) OAuth(ctx context.Context) (*oauth2.Config, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.oauth != nil {
		c := *l.oauth
		return &c, nil
	}
	if l.StaticClient() {
		c := &oauth2.Config{
			ClientID:     l.cfg.ClientID,
			ClientSecret: l.cfg.ClientSecret.Reveal(), // sent only to the token and revocation endpoints
			RedirectURL:  l.cfg.RedirectURL,
			Scopes:       l.Scopes(),
			Endpoint: oauth2.Endpoint{
				AuthURL:  l.cfg.AuthorizeURL,
				TokenURL: l.cfg.TokenURL,
				// Linear's token endpoint takes the client in the form body.
				AuthStyle: oauth2.AuthStyleInParams,
			},
		}
		l.oauth, l.revoke = c, l.cfg.RevokeURL
		out := *c
		return &out, nil
	}
	meta, err := l.discover(ctx)
	if err != nil {
		return nil, err
	}
	id, sec, method, err := l.registered(ctx, meta)
	if err != nil {
		return nil, err
	}
	c := &oauth2.Config{
		ClientID:     id,
		ClientSecret: sec.Reveal(), // sent only to the token and revocation endpoints
		RedirectURL:  l.cfg.RedirectURL,
		Scopes:       l.Scopes(),
		Endpoint: oauth2.Endpoint{
			AuthURL:   meta.AuthorizationEndpoint,
			TokenURL:  meta.TokenEndpoint,
			AuthStyle: authStyle(method),
		},
	}
	l.oauth, l.revoke = c, meta.RevocationEndpoint
	out := *c
	return &out, nil
}

func authStyle(method string) oauth2.AuthStyle {
	switch method {
	case "client_secret_post", "none":
		return oauth2.AuthStyleInParams
	case "client_secret_basic":
		return oauth2.AuthStyleInHeader
	}
	return oauth2.AuthStyleAutoDetect
}

// discover finds the authorization server of the MCP endpoint. Called with
// l.mu held.
func (l *Linear) discover(ctx context.Context) (*serverMeta, error) {
	if l.meta != nil {
		return l.meta, nil
	}
	mcp, _ := url.Parse(l.cfg.MCPURL)
	origin := mcp.Scheme + "://" + mcp.Host
	path := strings.TrimSuffix(mcp.Path, "/")

	// RFC 9728: the resource's metadata names its authorization servers.
	issuer := origin
	var res struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	found := false
	for _, u := range wellKnown(origin, "oauth-protected-resource", path) {
		if err := l.getJSON(ctx, u, &res); err == nil && len(res.AuthorizationServers) > 0 {
			issuer, found = strings.TrimSuffix(res.AuthorizationServers[0], "/"), true
			break
		}
	}
	if !found {
		// Earlier MCP servers had no resource metadata; the MCP origin is
		// then the authorization server.
		l.log().Info("no protected-resource metadata; using the MCP origin as authorization server", "vendor", Name, "origin", origin)
	}
	iu, err := url.Parse(issuer)
	if err != nil || iu.Host == "" {
		return nil, fmt.Errorf("linear: bad authorization server %q", issuer)
	}
	ipath := strings.TrimSuffix(iu.Path, "/")
	iorigin := iu.Scheme + "://" + iu.Host
	candidates := append(wellKnown(iorigin, "oauth-authorization-server", ipath), wellKnown(iorigin, "openid-configuration", ipath)...)
	var meta serverMeta
	var last error
	for _, u := range candidates {
		if last = l.getJSON(ctx, u, &meta); last == nil && meta.AuthorizationEndpoint != "" && meta.TokenEndpoint != "" {
			if len(meta.CodeChallengeMethods) > 0 && !slices.Contains(meta.CodeChallengeMethods, "S256") {
				return nil, errors.New("linear: authorization server does not offer PKCE S256")
			}
			l.meta = &meta
			l.log().Info("found authorization server", "vendor", Name, "issuer", meta.Issuer,
				"registration", meta.RegistrationEndpoint != "", "revocation", meta.RevocationEndpoint != "")
			return l.meta, nil
		}
	}
	if last == nil {
		last = errors.New("no authorization or token endpoint")
	}
	return nil, fmt.Errorf("linear: authorization server metadata for %s: %w", issuer, last)
}

// wellKnown lists the metadata URLs for a base: with the path inserted after
// the well-known segment first (RFC 8414, RFC 9728), then at the root.
func wellKnown(origin, name, path string) []string {
	root := origin + "/.well-known/" + name
	if path == "" {
		return []string{root}
	}
	return []string{root + path, root}
}

func (l *Linear) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := l.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// registration is the part of an RFC 7591 answer the broker keeps.
type registration struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientSecretExpiresAt   int64    `json:"client_secret_expires_at,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
}

// registered returns the stored client, registering one when there is none,
// or when the stored one was made for another redirect URL (PUBLIC_URL
// changed) or its secret has expired. Called with l.mu held.
func (l *Linear) registered(ctx context.Context, meta *serverMeta) (string, secret.Secret, string, error) {
	c, err := l.cfg.Store.GetOAuthClient(ctx, Name)
	switch {
	case err == nil:
		var reg registration
		_ = json.Unmarshal([]byte(c.RegistrationJSON), &reg)
		expired := reg.ClientSecretExpiresAt > 0 && time.Now().Unix() >= reg.ClientSecretExpiresAt
		if slices.Contains(reg.RedirectURIs, l.cfg.RedirectURL) && !expired {
			var sec secret.Secret
			if c.SecretEnc != nil {
				if sec, err = l.cfg.Box.Open(c.SecretEnc, clientSecretAAD()); err != nil {
					return "", secret.Secret{}, "", errors.New("linear: stored client secret does not decrypt (VAULT_KEY changed?)")
				}
			}
			return c.ClientID, sec, reg.TokenEndpointAuthMethod, nil
		}
		l.log().Info("registering again", "vendor", Name, "redirectChanged", !slices.Contains(reg.RedirectURIs, l.cfg.RedirectURL), "secretExpired", expired)
	case !errors.Is(err, store.ErrNotFound):
		return "", secret.Secret{}, "", err
	}
	if meta.RegistrationEndpoint == "" {
		return "", secret.Secret{}, "", errors.New("linear: the authorization server offers no dynamic registration; set LINEAR_OAUTH_CLIENT_ID and LINEAR_OAUTH_CLIENT_SECRET")
	}
	reg, err := l.register(ctx, meta.RegistrationEndpoint)
	if err != nil {
		return "", secret.Secret{}, "", err
	}
	sec := secret.New(reg.ClientSecret)
	var enc []byte
	if !sec.IsZero() {
		enc = l.cfg.Box.Seal(sec, clientSecretAAD())
	}
	reg.ClientSecret = "" // never stored in the clear
	kept, _ := json.Marshal(reg)
	if err := l.cfg.Store.PutOAuthClient(ctx, store.OAuthClient{Vendor: Name, ClientID: reg.ClientID, SecretEnc: enc, RegistrationJSON: string(kept)}); err != nil {
		return "", secret.Secret{}, "", err
	}
	l.log().Info("registered OAuth client", "vendor", Name, "clientID", reg.ClientID, "authMethod", reg.TokenEndpointAuthMethod)
	return reg.ClientID, sec, reg.TokenEndpointAuthMethod, nil
}

// ForgetClient drops the registered client clientID, which the authorization
// server no longer knows (invalid_client): from memory and from the
// oauth_clients table, unless another registration has already replaced it.
// The next OAuth call registers again. A hand-made client is never
// forgotten; ForgetClient then reports false.
func (l *Linear) ForgetClient(ctx context.Context, clientID string) (bool, error) {
	if l.StaticClient() {
		return false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.oauth != nil && l.oauth.ClientID == clientID {
		l.oauth, l.revoke = nil, ""
	}
	gone, err := l.cfg.Store.DeleteOAuthClient(ctx, Name, clientID)
	if err != nil {
		return true, err
	}
	if gone {
		l.log().Warn("forgot the registered OAuth client; the next connect registers again", "vendor", Name, "clientID", clientID)
	}
	return true, nil
}

func (l *Linear) register(ctx context.Context, endpoint string) (registration, error) {
	body, _ := json.Marshal(map[string]any{
		"client_name":                ClientName,
		"redirect_uris":              []string{l.cfg.RedirectURL},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "client_secret_basic",
		"scope":                      strings.Join(l.Scopes(), " "),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return registration{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := l.client().Do(req)
	if err != nil {
		return registration{}, fmt.Errorf("linear: register: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		// An error answer names a code, never a secret; report only that.
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return registration{}, fmt.Errorf("linear: register: HTTP %d %s", resp.StatusCode, e.Error)
	}
	var reg registration
	if err := json.Unmarshal(raw, &reg); err != nil || reg.ClientID == "" {
		return registration{}, errors.New("linear: register: answer has no client_id")
	}
	if len(reg.RedirectURIs) == 0 {
		reg.RedirectURIs = []string{l.cfg.RedirectURL}
	}
	return reg, nil
}

// Revoke asks Linear to forget a token (RFC 7009). Without a revocation
// endpoint it returns vendors.ErrRevokeUnsupported.
func (l *Linear) Revoke(ctx context.Context, tok secret.Secret) error {
	c, err := l.OAuth(ctx)
	if err != nil {
		return err
	}
	l.mu.Lock()
	endpoint := l.revoke
	l.mu.Unlock()
	if endpoint == "" {
		return vendors.ErrRevokeUnsupported
	}
	form := url.Values{"token": {tok.Reveal()}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	if c.Endpoint.AuthStyle == oauth2.AuthStyleInParams || c.ClientSecret == "" {
		form.Set("client_id", c.ClientID)
		if c.ClientSecret != "" {
			form.Set("client_secret", c.ClientSecret)
		}
	} else {
		req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.ClientSecret))
	}
	req.Body = io.NopCloser(strings.NewReader(form.Encode()))
	req.ContentLength = int64(len(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := l.client().Do(req)
	if err != nil {
		return fmt.Errorf("linear: revoke: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("linear: revoke: HTTP %d", resp.StatusCode)
	}
	return nil
}
