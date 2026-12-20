// Package authntest is a fake token issuer for tests: an RSA key, a JWKS
// endpoint on httptest, and helpers that mint Keycloak-shaped access tokens.
package authntest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// IssuerURL is the iss the fake issuer's tokens carry, the lab's value.
const IssuerURL = "http://localhost:8094/realms/acme"

// Key is a signing key and the key ID tokens name it by.
type Key struct {
	ID      string
	Private *rsa.PrivateKey
}

// NewKey makes a 2048-bit RSA key with the given ID.
func NewKey(t testing.TB, id string) Key {
	t.Helper()
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return Key{ID: id, Private: pk}
}

// Issuer serves a JWKS with its current key and counts the fetches.
type Issuer struct {
	Server *httptest.Server
	// JWKSURL is where the key set is served.
	JWKSURL string
	// Fetches counts requests to JWKSURL.
	Fetches atomic.Int32

	mu      sync.Mutex
	current Key
}

// NewIssuer starts a JWKS server publishing one key, "k1".
func NewIssuer(t testing.TB) *Issuer {
	t.Helper()
	is := &Issuer{current: NewKey(t, "k1")}
	is.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		is.Fetches.Add(1)
		is.mu.Lock()
		k := is.current
		is.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{JWK(k)}})
	}))
	t.Cleanup(is.Server.Close)
	is.JWKSURL = is.Server.URL + "/realms/acme/protocol/openid-connect/certs"
	return is
}

// Rotate replaces the published key with a new one called id, as Keycloak
// does when an admin rotates the realm keys.
func (is *Issuer) Rotate(t testing.TB, id string) {
	t.Helper()
	k := NewKey(t, id)
	is.mu.Lock()
	is.current = k
	is.mu.Unlock()
}

// Key is the key currently published.
func (is *Issuer) Key() Key {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.current
}

// Token signs claims with the published key.
func (is *Issuer) Token(t testing.TB, claims jwt.MapClaims) string {
	t.Helper()
	return Sign(t, is.Key(), claims)
}

// Sign makes an RS256 token with kid set to k.ID.
func Sign(t testing.TB, k Key, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = k.ID
	s, err := tok.SignedString(k.Private)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Claims is a valid access token body for the fake issuer: audience
// company-kb (with kagent and access-broker beside it, as the realm's
// agents-audience scope sets), expiring in 15 minutes.
func Claims(sub, email string, groups ...string) jwt.MapClaims {
	now := time.Now()
	g := make([]any, 0, len(groups))
	for _, x := range groups {
		g = append(g, x)
	}
	return jwt.MapClaims{
		"iss":            IssuerURL,
		"aud":            []any{"kagent", "company-kb", "access-broker"},
		"azp":            "lab-cli",
		"sub":            sub,
		"email":          email,
		"email_verified": true,
		"groups":         g,
		"iat":            now.Unix(),
		"exp":            now.Add(15 * time.Minute).Unix(),
	}
}

// JWK is the public half of k in JWKS form.
func JWK(k Key) map[string]any {
	pub := k.Private.PublicKey
	enc := base64.RawURLEncoding
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": k.ID,
		"n":   enc.EncodeToString(pub.N.Bytes()),
		"e":   enc.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}
