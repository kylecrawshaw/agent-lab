// Package authn checks the bearer token on a request to company-kb and turns
// it into a kb.Viewer.
//
// It is off unless company-kb is started with an issuer. The token is a
// Keycloak access token that kagent passes through from the person who asked
// (RemoteMCPServer tokenPassthrough). The issuer string and the JWKS URL are
// configured separately and nothing is discovered from the issuer URL: in the
// lab the issuer is the browser-facing http://localhost:8094/realms/acme while
// the keys are fetched from Keycloak's in-cluster Service name.
package authn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/time/rate"

	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/kb"
)

// Tuning for the JWKS cache. A token whose key ID is not in the cache makes
// the verifier fetch the key set again, at most once per refreshUnknownEvery,
// so a key rotation in Keycloak is picked up without a restart while a flood
// of made-up key IDs cannot turn into a flood of fetches. A refused refresh
// waits at most refreshWaitMax, so a bad token is answered quickly.
var (
	refreshUnknownEvery = 30 * time.Second
	refreshWaitMax      = 2 * time.Second
	refreshInterval     = time.Hour
	fetchTimeout        = 10 * time.Second
	// leeway absorbs clock skew between Keycloak and company-kb.
	leeway = 30 * time.Second
)

// Verifier checks Keycloak access tokens: RS256 signature against the
// issuer's JWKS, iss, aud and exp.
type Verifier struct {
	Issuer   string
	Audience string
	// Log receives one line per refused request (reason only, never the
	// token). Nil means slog.Default().
	Log *slog.Logger

	keys keyfunc.Keyfunc
}

// New returns a Verifier that accepts tokens issued by issuer for audience,
// signed by a key from jwksURL. The key set is fetched now and refreshed in
// the background until ctx ends. If the first fetch fails (Keycloak still
// starting), New still succeeds and the keys are fetched on the first token.
func New(ctx context.Context, issuer, jwksURL, audience string) (*Verifier, error) {
	if issuer == "" || jwksURL == "" || audience == "" {
		return nil, errors.New("authn: issuer, JWKS URL and audience are all required")
	}
	keys, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{jwksURL}, keyfunc.Override{
		Client:            &http.Client{Timeout: fetchTimeout},
		HTTPTimeout:       fetchTimeout,
		RateLimitWaitMax:  refreshWaitMax,
		RefreshInterval:   refreshInterval,
		RefreshUnknownKID: rate.NewLimiter(rate.Every(refreshUnknownEvery), 1),
		RefreshErrorHandlerFunc: func(u string) func(context.Context, error) {
			return func(ctx context.Context, err error) {
				slog.Default().WarnContext(ctx, "fetch JWKS", "url", u, "error", err)
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("authn: JWKS %s: %w", jwksURL, err)
	}
	return &Verifier{Issuer: issuer, Audience: audience, keys: keys}, nil
}

// claims is what company-kb reads from a Keycloak access token.
type claims struct {
	jwt.RegisteredClaims
	Email  string   `json:"email"`
	Groups []string `json:"groups"`
}

// Verify checks raw and returns the person it was issued to. Only RS256 is
// accepted, so "none" and an HMAC signed with the public key are refused
// before any key is looked up.
func (v *Verifier) Verify(ctx context.Context, raw string) (kb.Viewer, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, v.keys.KeyfuncCtx(ctx),
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.Issuer),
		jwt.WithAudience(v.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(leeway),
	)
	if err != nil {
		return kb.Viewer{}, err
	}
	groups := make([]string, 0, len(c.Groups))
	for _, g := range c.Groups {
		// Keycloak sends "/people-ops" when full group paths are on.
		if g = strings.TrimPrefix(g, "/"); g != "" {
			groups = append(groups, g)
		}
	}
	return kb.Viewer{Authenticated: true, Subject: c.Subject, Email: c.Email, Groups: groups}, nil
}

func (v *Verifier) log() *slog.Logger {
	if v.Log != nil {
		return v.Log
	}
	return slog.Default()
}

type ctxKey struct{}

// WithViewer returns ctx carrying v.
func WithViewer(ctx context.Context, v kb.Viewer) context.Context {
	return context.WithValue(ctx, ctxKey{}, v)
}

// FromContext returns the viewer Middleware stored, or kb.Anonymous and false
// when there is none (authentication is off).
func FromContext(ctx context.Context) (kb.Viewer, bool) {
	v, ok := ctx.Value(ctxKey{}).(kb.Viewer)
	if !ok {
		return kb.Anonymous, false
	}
	return v, true
}

// Middleware lets a request through to next only with a valid bearer token,
// and stores the token's viewer in the request context. A missing or bad
// token gets 401 with a WWW-Authenticate challenge and never reaches next.
func Middleware(v *Verifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := bearer(r)
		if !ok {
			v.log().Info("refused request", "path", r.URL.Path, "reason", "no bearer token")
			w.Header().Set("WWW-Authenticate", `Bearer realm="company-kb"`)
			http.Error(w, "bearer token required", http.StatusUnauthorized)
			return
		}
		viewer, err := v.Verify(r.Context(), raw)
		if err != nil {
			// jwt and keyfunc errors name the failed check or key ID, never
			// the token itself.
			v.log().Info("refused request", "path", r.URL.Path, "reason", err.Error())
			w.Header().Set("WWW-Authenticate", `Bearer realm="company-kb", error="invalid_token"`)
			http.Error(w, "invalid bearer token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithViewer(r.Context(), viewer)))
	})
}

// bearer returns the token of an "Authorization: Bearer <token>" header.
func bearer(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}
