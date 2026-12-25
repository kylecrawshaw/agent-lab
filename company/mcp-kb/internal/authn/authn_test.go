package authn_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/authn"
	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/authn/authntest"
	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/kb"
)

func newVerifier(t *testing.T, is *authntest.Issuer) *authn.Verifier {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	v, err := authn.New(ctx, authntest.IssuerURL, is.JWKSURL, "company-kb")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestNewNeedsEverything(t *testing.T) {
	for _, args := range [][3]string{
		{"", "http://jwks", "company-kb"},
		{authntest.IssuerURL, "", "company-kb"},
		{authntest.IssuerURL, "http://jwks", ""},
	} {
		if _, err := authn.New(context.Background(), args[0], args[1], args[2]); err == nil {
			t.Errorf("New(%q) accepted", args)
		}
	}
}

func TestVerifyValid(t *testing.T) {
	is := authntest.NewIssuer(t)
	v := newVerifier(t, is)

	got, err := v.Verify(context.Background(), is.Token(t, authntest.Claims("alice-id", "alice@acme.example", "people-ops")))
	if err != nil {
		t.Fatal(err)
	}
	want := kb.Viewer{Authenticated: true, Subject: "alice-id", Email: "alice@acme.example", Groups: []string{"people-ops"}}
	if got.Authenticated != want.Authenticated || got.Subject != want.Subject || got.Email != want.Email ||
		strings.Join(got.Groups, ",") != "people-ops" {
		t.Errorf("viewer = %+v, want %+v", got, want)
	}

	// A single audience string and full group paths are accepted too.
	c := authntest.Claims("bob-id", "bob@acme.example", "/finance")
	c["aud"] = "company-kb"
	got, err = v.Verify(context.Background(), is.Token(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Groups, ",") != "finance" {
		t.Errorf("groups = %v", got.Groups)
	}
}

func TestVerifyRefuses(t *testing.T) {
	is := authntest.NewIssuer(t)
	v := newVerifier(t, is)
	good := func() jwt.MapClaims { return authntest.Claims("alice-id", "alice@acme.example", "people-ops") }

	pubDER, err := x509.MarshalPKIXPublicKey(&is.Key().Private.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})

	cases := map[string]func() string{
		"wrong audience": func() string {
			c := good()
			c["aud"] = []any{"kagent", "access-broker"}
			return is.Token(t, c)
		},
		"wrong issuer": func() string {
			c := good()
			c["iss"] = "http://localhost:8094/realms/other"
			return is.Token(t, c)
		},
		"expired": func() string {
			c := good()
			c["exp"] = time.Now().Add(-time.Hour).Unix()
			return is.Token(t, c)
		},
		"no expiry": func() string {
			c := good()
			delete(c, "exp")
			return is.Token(t, c)
		},
		"alg none": func() string {
			tok := jwt.NewWithClaims(jwt.SigningMethodNone, good())
			tok.Header["kid"] = is.Key().ID
			s, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"HS256 signed with the public key": func() string {
			for _, secret := range [][]byte{pubPEM, pubDER} {
				tok := jwt.NewWithClaims(jwt.SigningMethodHS256, good())
				tok.Header["kid"] = is.Key().ID
				s, err := tok.SignedString(secret)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := v.Verify(context.Background(), s); err == nil {
					t.Errorf("HS256 token accepted")
				}
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, good())
			tok.Header["kid"] = is.Key().ID
			s, _ := tok.SignedString(pubPEM)
			return s
		},
		"unknown kid": func() string {
			return authntest.Sign(t, authntest.NewKey(t, "not-published"), good())
		},
		"known kid, wrong key": func() string {
			k := authntest.NewKey(t, is.Key().ID)
			return authntest.Sign(t, k, good())
		},
		"tampered payload": func() string {
			parts := strings.Split(is.Token(t, good()), ".")
			other := strings.Split(is.Token(t, authntest.Claims("bob-id", "bob@acme.example", "people-ops", "finance")), ".")
			return parts[0] + "." + other[1] + "." + parts[2]
		},
		"garbage": func() string { return "not-a-jwt" },
		"empty":   func() string { return "" },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			raw := mk()
			start := time.Now()
			if got, err := v.Verify(context.Background(), raw); err == nil {
				t.Errorf("accepted, viewer %+v", got)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("refusal took %v", d)
			}
		})
	}
}

func TestRotatedKeyPickedUpAfterOneRefresh(t *testing.T) {
	is := authntest.NewIssuer(t)
	v := newVerifier(t, is)
	if n := is.Fetches.Load(); n != 1 {
		t.Fatalf("fetches after New = %d, want 1", n)
	}
	if _, err := v.Verify(context.Background(), is.Token(t, authntest.Claims("a", "a@x", "people-ops"))); err != nil {
		t.Fatal(err)
	}
	if n := is.Fetches.Load(); n != 1 {
		t.Fatalf("a known key was fetched again: %d fetches", n)
	}

	is.Rotate(t, "k2")
	if _, err := v.Verify(context.Background(), is.Token(t, authntest.Claims("a", "a@x", "people-ops"))); err != nil {
		t.Fatalf("token with rotated key: %v", err)
	}
	if n := is.Fetches.Load(); n != 2 {
		t.Errorf("fetches after rotation = %d, want 2 (one refresh)", n)
	}
}

func TestMiddleware(t *testing.T) {
	is := authntest.NewIssuer(t)
	v := newVerifier(t, is)
	var logs bytes.Buffer
	v.Log = slog.New(slog.NewJSONHandler(&logs, nil))

	var seen []kb.Viewer
	h := authn.Middleware(v, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		viewer, ok := authn.FromContext(r.Context())
		if !ok {
			t.Error("no viewer in context")
		}
		seen = append(seen, viewer)
		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(auth string) *http.Response {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}

	wrongAud := authntest.Claims("alice-id", "alice@acme.example", "people-ops")
	wrongAud["aud"] = "kagent"
	badToken := is.Token(t, wrongAud)
	goodToken := is.Token(t, authntest.Claims("alice-id", "alice@acme.example", "people-ops"))

	for name, auth := range map[string]string{
		"no header":      "",
		"basic":          "Basic YWxpY2U6c2VjcmV0",
		"empty bearer":   "Bearer ",
		"wrong audience": "Bearer " + badToken,
	} {
		res := do(auth)
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, res.StatusCode)
		}
		if !strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate = %q", name, res.Header.Get("WWW-Authenticate"))
		}
	}
	if len(seen) != 0 {
		t.Fatalf("a refused request reached the handler: %+v", seen)
	}

	if res := do("bearer " + goodToken); res.StatusCode != http.StatusNoContent {
		t.Fatalf("good token: status %d", res.StatusCode)
	}
	if len(seen) != 1 || seen[0].Subject != "alice-id" || !seen[0].Authenticated {
		t.Errorf("viewer = %+v", seen)
	}

	// Tokens never in logs: neither the refused one nor the accepted one, nor
	// their signatures.
	for _, tok := range []string{badToken, goodToken} {
		sig := tok[strings.LastIndex(tok, ".")+1:]
		if strings.Contains(logs.String(), tok) || strings.Contains(logs.String(), sig) {
			t.Errorf("token in logs:\n%s", logs.String())
		}
	}
	if !strings.Contains(logs.String(), "refused request") {
		t.Errorf("refusals not logged:\n%s", logs.String())
	}
}

func TestFromContextAnonymous(t *testing.T) {
	v, ok := authn.FromContext(context.Background())
	if ok || v.Authenticated || len(v.Groups) != 0 {
		t.Errorf("FromContext on a bare context = %+v, %v", v, ok)
	}
}
