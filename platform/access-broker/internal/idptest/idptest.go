// Package idptest is a fake OIDC provider for tests: discovery, an
// authorization endpoint that signs the configured person in at once, a
// token endpoint (authorization code with PKCE, refresh), JWKS and logout.
// Tokens are RS256 JWTs signed with a key made per server.
//
// The discovery document names Issuer (by default a localhost:8094 address
// nobody listens on) as the issuer and the test server as every endpoint,
// the way Keycloak does with KC_HOSTNAME and a dynamic back channel.
package idptest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// User is who the next sign-in produces.
type User struct {
	Subject       string
	Email         string
	EmailVerified bool
	Groups        []string
}

// Server is the fake provider.
type Server struct {
	*httptest.Server

	Issuer       string // the iss in every token and the discovery document
	ClientID     string
	ClientSecret string
	Audience     []string // aud of access tokens

	mu            sync.Mutex
	key           *rsa.PrivateKey
	kid           string
	user          User
	accessTTL     time.Duration
	refreshTTL    time.Duration
	refreshErr    string // non-empty: refresh grant fails with this OAuth error
	refreshStatus int
	codes         map[string]grant
	refresh       map[string]User
	issued        []string
	refreshCalls  int
	logouts       int
	nonceOverride string
}

type grant struct {
	user      User
	nonce     string
	challenge string
	redirect  string
}

const realmPath = "/realms/acme"

// New starts a fake provider; it is closed when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Issuer:       "http://localhost:8094/realms/acme",
		ClientID:     "slack-bot",
		ClientSecret: "client-secret-" + random(),
		Audience:     []string{"kagent", "company-kb", "access-broker"},
		key:          key,
		kid:          "k1",
		accessTTL:    15 * time.Minute,
		refreshTTL:   30 * 24 * time.Hour,
		codes:        map[string]grant{},
		refresh:      map[string]User{},
		user:         User{Subject: "sub-alice", Email: "alice@acme.dev", EmailVerified: true, Groups: []string{"people-ops"}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+realmPath+"/.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET "+realmPath+"/protocol/openid-connect/auth", s.authorize)
	mux.HandleFunc("POST "+realmPath+"/protocol/openid-connect/token", s.token)
	mux.HandleFunc("GET "+realmPath+"/protocol/openid-connect/certs", s.jwks)
	mux.HandleFunc("POST "+realmPath+"/protocol/openid-connect/logout", s.logout)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	s.issued = append(s.issued, s.ClientSecret)
	return s
}

// InternalURL is the realm on the test server (OIDC_INTERNAL_URL).
func (s *Server) InternalURL() string { return s.URL + realmPath }

// SetUser sets who the next authorization signs in.
func (s *Server) SetUser(u User) { s.mu.Lock(); s.user = u; s.mu.Unlock() }

// SetAccessTTL sets the lifetime of access tokens issued from now on.
func (s *Server) SetAccessTTL(d time.Duration) { s.mu.Lock(); s.accessTTL = d; s.mu.Unlock() }

// FailRefresh makes refresh grants fail with an OAuth error code and HTTP
// status (invalid_grant/400 for a revoked token, server_error/500 for an
// outage). An empty code makes them succeed again.
func (s *Server) FailRefresh(code string, status int) {
	s.mu.Lock()
	s.refreshErr, s.refreshStatus = code, status
	s.mu.Unlock()
}

// ForceNonce makes the next ID tokens carry this nonce instead of the one
// the client sent.
func (s *Server) ForceNonce(n string) { s.mu.Lock(); s.nonceOverride = n; s.mu.Unlock() }

// RefreshCalls counts refresh grants, successful or not.
func (s *Server) RefreshCalls() int { s.mu.Lock(); defer s.mu.Unlock(); return s.refreshCalls }

// Logouts counts logout calls.
func (s *Server) Logouts() int { s.mu.Lock(); defer s.mu.Unlock(); return s.logouts }

// Issued lists every secret value the server handed out: client secret,
// codes, access, refresh and ID tokens.
func (s *Server) Issued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.issued...)
}

// Browse follows an authorization URL the way a browser would, rewriting
// the issuer's host to the test server, and returns the redirect back to the
// client (its callback URL with code and state).
func (s *Server) Browse(t testing.TB, authURL string) *url.URL {
	t.Helper()
	if !strings.HasPrefix(authURL, s.Issuer) {
		t.Fatalf("authorization URL %q is not on the issuer %q", authURL, s.Issuer)
	}
	u := s.URL + realmPath + strings.TrimPrefix(authURL, s.Issuer)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: HTTP %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// Sign makes an RS256 JWT with the server's key from the given claims.
func (s *Server) Sign(claims map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signLocked(claims)
}

// AccessClaims are the claims of an access token for u, valid for ttl.
func (s *Server) AccessClaims(u User, ttl time.Duration) map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": s.Issuer, "sub": u.Subject, "aud": s.Audience, "azp": s.ClientID,
		"exp": now.Add(ttl).Unix(), "iat": now.Unix(), "typ": "Bearer", "jti": random(),
		"email": u.Email, "email_verified": u.EmailVerified, "groups": u.Groups,
	}
}

// IDClaims are the claims of an ID token for u, as Keycloak makes them
// with the agents-audience scope: typ ID, and an aud that names the
// client and the broker's audience.
func (s *Server) IDClaims(u User, nonce string) map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": s.Issuer, "sub": u.Subject, "aud": []string{s.ClientID, "company-kb", "access-broker"}, "azp": s.ClientID,
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "typ": "ID", "nonce": nonce,
		"email": u.Email, "email_verified": u.EmailVerified, "groups": u.Groups,
	}
}

func (s *Server) signLocked(claims map[string]any) string {
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": s.kid})
	body, _ := json.Marshal(claims)
	in := b64(head) + "." + b64(body)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	tok := in + "." + b64(sig)
	s.issued = append(s.issued, tok)
	return tok
}

func (s *Server) discovery(w http.ResponseWriter, _ *http.Request) {
	base := s.URL + realmPath + "/protocol/openid-connect"
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.Issuer,
		"authorization_endpoint":                base + "/auth",
		"token_endpoint":                        base + "/token",
		"jwks_uri":                              base + "/certs",
		"end_session_endpoint":                  base + "/logout",
		"userinfo_endpoint":                     base + "/userinfo",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != s.ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || q.Get("redirect_uri") == "" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	code := "code-" + random()
	s.mu.Lock()
	s.codes[code] = grant{user: s.user, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	s.issued = append(s.issued, code)
	s.mu.Unlock()
	back, _ := url.Parse(q.Get("redirect_uri"))
	bq := back.Query()
	bq.Set("code", code)
	bq.Set("state", q.Get("state"))
	back.RawQuery = bq.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (s *Server) clientOK(r *http.Request) bool {
	id, secret, ok := r.BasicAuth()
	if ok {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	return id == s.ClientID && secret == s.ClientSecret
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if !s.clientOK(r) {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		u      User
		nonce  string
		withID bool
	)
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, ok := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || b64(sum[:]) != g.challenge || r.PostForm.Get("redirect_uri") != g.redirect {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		u, nonce, withID = g.user, g.nonce, true
		if s.nonceOverride != "" {
			nonce = s.nonceOverride
		}
	case "refresh_token":
		s.refreshCalls++
		if s.refreshErr != "" {
			oauthError(w, s.refreshStatus, s.refreshErr)
			return
		}
		var ok bool
		if u, ok = s.refresh[r.PostForm.Get("refresh_token")]; !ok {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	refresh := "refresh-" + random()
	s.refresh[refresh] = u
	s.issued = append(s.issued, refresh)
	resp := map[string]any{
		"access_token":       s.signLocked(s.AccessClaims(u, s.accessTTL)),
		"token_type":         "Bearer",
		"expires_in":         int(s.accessTTL.Seconds()),
		"refresh_token":      refresh,
		"refresh_expires_in": int(s.refreshTTL.Seconds()),
		"scope":              "openid profile email",
	}
	if withID {
		resp["id_token"] = s.signLocked(s.IDClaims(u, nonce))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) jwks(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	pub := s.key.PublicKey
	kid := s.kid
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid,
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !s.clientOK(r) {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	s.mu.Lock()
	s.logouts++
	delete(s.refresh, r.PostForm.Get("refresh_token"))
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": "fake idp: " + code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b64(b)
}
