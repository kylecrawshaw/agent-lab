// Package vendortest is a fake vendor for tests, shaped like Linear's MCP
// authorization: protected-resource metadata on the MCP origin (RFC 9728),
// authorization server metadata (RFC 8414), dynamic client registration
// (RFC 7591), an authorization endpoint that signs the configured account in
// at once (or refuses), a token endpoint (authorization code with PKCE,
// refresh with rotation) and token revocation (RFC 7009).
//
// Tokens are random strings tied to an account name, so a test can tell
// whose token reached the fake.
package vendortest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// MCPPath is where the fake's MCP endpoint lives, as on mcp.linear.app.
const MCPPath = "/mcp/readonly"

// Server is the fake vendor.
type Server struct {
	*httptest.Server

	mu             sync.Mutex
	clients        map[string]client
	registrations  int
	account        string
	deny           bool
	codes          map[string]grant
	access         map[string]tokenInfo
	refresh        map[string]string // refresh token -> account
	accessTTL      time.Duration
	refreshErr     string
	refreshStatus  int
	refreshCalls   int
	tokenCalls     int
	issued         []string
	revoked        []string
	noRegistration bool
	noRevocation   bool
	metadataCalls  int
	resources      []string // resource parameters seen on authorize
	mux            *http.ServeMux
}

type client struct {
	secret    string
	redirects []string
}

type grant struct {
	account, challenge, redirect, clientID string
}

type tokenInfo struct {
	account string
	expires time.Time
}

// New starts a fake vendor; it is closed when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		clients: map[string]client{}, codes: map[string]grant{}, access: map[string]tokenInfo{},
		refresh: map[string]string{}, accessTTL: time.Hour, account: "alice",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource"+MCPPath, s.resourceMeta)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.serverMeta)
	mux.HandleFunc("POST /register", s.register)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("POST /revoke", s.revoke)
	s.mux = mux
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// Handle adds a route to the fake (the MCP endpoint in gateway tests).
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// MCPURL is the fake's MCP endpoint.
func (s *Server) MCPURL() string { return s.URL + MCPPath }

// SetAccount sets who the next authorization signs in as.
func (s *Server) SetAccount(a string) { s.mu.Lock(); s.account = a; s.mu.Unlock() }

// Deny makes the authorization endpoint answer error=access_denied.
func (s *Server) Deny(d bool) { s.mu.Lock(); s.deny = d; s.mu.Unlock() }

// SetAccessTTL sets the lifetime of access tokens issued from now on.
func (s *Server) SetAccessTTL(d time.Duration) { s.mu.Lock(); s.accessTTL = d; s.mu.Unlock() }

// FailRefresh makes refresh grants fail with an OAuth error code and HTTP
// status; an empty code makes them work again.
func (s *Server) FailRefresh(code string, status int) {
	s.mu.Lock()
	s.refreshErr, s.refreshStatus = code, status
	s.mu.Unlock()
}

// NoRegistration removes the registration endpoint from the metadata.
func (s *Server) NoRegistration() { s.mu.Lock(); s.noRegistration = true; s.mu.Unlock() }

// NoRevocation removes the revocation endpoint from the metadata.
func (s *Server) NoRevocation() { s.mu.Lock(); s.noRevocation = true; s.mu.Unlock() }

// ForgetClients makes the fake forget every client, registered or added,
// and the tokens issued to them, as an authorization server that lost its
// registrations does: the token endpoint then answers invalid_client to the
// old clients and invalid_grant to their refresh tokens.
func (s *Server) ForgetClients() {
	s.mu.Lock()
	s.clients = map[string]client{}
	s.access = map[string]tokenInfo{}
	s.refresh = map[string]string{}
	s.mu.Unlock()
}

// MetadataCalls counts requests for the resource and authorization server
// metadata (discovery).
func (s *Server) MetadataCalls() int { s.mu.Lock(); defer s.mu.Unlock(); return s.metadataCalls }

// AddClient makes a client known without registration (a hand-made app).
func (s *Server) AddClient(id, secret, redirect string) {
	s.mu.Lock()
	s.clients[id] = client{secret: secret, redirects: []string{redirect}}
	s.mu.Unlock()
}

// Registrations counts registration requests.
func (s *Server) Registrations() int { s.mu.Lock(); defer s.mu.Unlock(); return s.registrations }

// RefreshCalls counts refresh grants.
func (s *Server) RefreshCalls() int { s.mu.Lock(); defer s.mu.Unlock(); return s.refreshCalls }

// TokenCalls counts token endpoint requests of any grant.
func (s *Server) TokenCalls() int { s.mu.Lock(); defer s.mu.Unlock(); return s.tokenCalls }

// Resources lists the resource parameters sent to the authorization endpoint.
func (s *Server) Resources() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.resources...)
}

// Revoked lists the tokens revoked through the revocation endpoint.
func (s *Server) Revoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// Issued lists every secret the fake handed out: client secrets, codes,
// access and refresh tokens.
func (s *Server) Issued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.issued...)
}

// AccountOf tells whose live access token tok is.
func (s *Server) AccountOf(tok string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ti, ok := s.access[tok]
	if !ok || !time.Now().Before(ti.expires) {
		return "", false
	}
	return ti.account, true
}

// RevokeAccount forgets every token of an account, as when a person removes
// the app in the vendor's settings.
func (s *Server) RevokeAccount(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokeAccountLocked(account)
}

func (s *Server) revokeAccountLocked(account string) {
	for k, v := range s.access {
		if v.account == account {
			delete(s.access, k)
		}
	}
	for k, v := range s.refresh {
		if v == account {
			delete(s.refresh, k)
		}
	}
}

// Browse plays the browser at the authorization endpoint: it opens authURL
// and returns where the fake sends the browser back to (the broker's
// callback, with code and state, or with error=access_denied).
func (s *Server) Browse(t testing.TB, authURL string) *url.URL {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: HTTP %d", resp.StatusCode)
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (s *Server) resourceMeta(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.metadataCalls++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":              s.MCPURL(),
		"authorization_servers": []string{s.URL},
		"scopes_supported":      []string{"read", "write"},
	})
}

func (s *Server) serverMeta(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataCalls++
	m := map[string]any{
		"issuer":                                s.URL,
		"authorization_endpoint":                s.URL + "/authorize",
		"token_endpoint":                        s.URL + "/token",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"plain", "S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none"},
	}
	if !s.noRegistration {
		m["registration_endpoint"] = s.URL + "/register"
	}
	if !s.noRevocation {
		m["revocation_endpoint"] = s.URL + "/revoke"
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.RedirectURIs) == 0 || req.ClientName == "" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registrations++
	id, sec := "client-"+random(), "csecret-"+random()
	s.clients[id] = client{secret: sec, redirects: req.RedirectURIs}
	s.issued = append(s.issued, sec)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_secret": sec, "client_name": req.ClientName,
		"redirect_uris": req.RedirectURIs, "token_endpoint_auth_method": "client_secret_basic",
		"grant_types": []string{"authorization_code", "refresh_token"}, "client_id_issued_at": time.Now().Unix(),
	})
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clients[q.Get("client_id")]
	redirect := q.Get("redirect_uri")
	if !ok || !contains(c.redirects, redirect) {
		http.Error(w, "unknown client or redirect", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("response_type") != "code" {
		http.Error(w, "PKCE S256 required", http.StatusBadRequest)
		return
	}
	s.resources = append(s.resources, q.Get("resource"))
	back, _ := url.Parse(redirect)
	v := url.Values{"state": {q.Get("state")}}
	if s.deny {
		v.Set("error", "access_denied")
	} else {
		code := "code-" + random()
		s.issued = append(s.issued, code)
		s.codes[code] = grant{account: s.account, challenge: q.Get("code_challenge"), redirect: redirect, clientID: q.Get("client_id")}
		v.Set("code", code)
	}
	back.RawQuery = v.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// clientAuth accepts client_secret_basic or client_secret_post.
func (s *Server) clientAuth(r *http.Request) (string, bool) {
	id, sec, ok := r.BasicAuth()
	if ok {
		id, _ = url.QueryUnescape(id)
		sec, _ = url.QueryUnescape(sec)
	} else {
		id, sec = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	c, known := s.clients[id]
	return id, known && c.secret == sec
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenCalls++
	clientID, ok := s.clientAuth(r)
	if !ok {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	var account string
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, found := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !found || g.clientID != clientID || g.redirect != r.PostForm.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		account = g.account
	case "refresh_token":
		s.refreshCalls++
		if s.refreshErr != "" {
			oauthError(w, s.refreshStatus, s.refreshErr)
			return
		}
		a, found := s.refresh[r.PostForm.Get("refresh_token")]
		if !found {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		delete(s.refresh, r.PostForm.Get("refresh_token")) // rotation
		account = a
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	at, rt := "lin_at_"+account+"_"+random(), "lin_rt_"+account+"_"+random()
	s.access[at] = tokenInfo{account: account, expires: time.Now().Add(s.accessTTL)}
	s.refresh[rt] = account
	s.issued = append(s.issued, at, rt)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": at, "token_type": "Bearer", "expires_in": int(s.accessTTL / time.Second),
		"refresh_token": rt, "scope": "read",
	})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.clientAuth(r); !ok {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	tok := r.PostForm.Get("token")
	s.revoked = append(s.revoked, tok)
	// Revoking either token ends the grant, as Linear does.
	account := s.refresh[tok]
	if ti, ok := s.access[tok]; ok {
		account = ti.account
	}
	if account != "" {
		s.revokeAccountLocked(account)
	}
	w.WriteHeader(http.StatusOK)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func oauthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func random() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return strings.TrimRight(base64.RawURLEncoding.EncodeToString(b), "=")
}
