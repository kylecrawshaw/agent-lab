package httpapi

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
)

type apiErr struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
}

func TestBotAuth(t *testing.T) {
	h := newHarness(t)
	body := map[string]string{"slackTeam": "T1", "slackUser": "U1"}
	for _, path := range []string{"/v1/token", "/v1/signin-links", "/v1/signout"} {
		var e apiErr
		if code := h.apiAs("", "POST", path, body, &e); code != http.StatusUnauthorized || e.Error != "unauthorized" {
			t.Fatalf("%s without bearer: HTTP %d %+v", path, code, e)
		}
		if code := h.apiAs("wrong", "POST", path, body, nil); code != http.StatusUnauthorized {
			t.Fatalf("%s with wrong bearer: HTTP %d", path, code)
		}
		if code := h.apiAs(botToken+"x", "POST", path, body, nil); code != http.StatusUnauthorized {
			t.Fatalf("%s with longer bearer: HTTP %d", path, code)
		}
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/v1/token", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Basic "+botToken)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("basic auth: HTTP %d", resp.StatusCode)
	}
}

func TestTokenNotSignedIn(t *testing.T) {
	h := newHarness(t)
	var e apiErr
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1", "slackUser": "U404"}, &e); code != http.StatusNotFound ||
		e.Error != "not_signed_in" || e.Reason != "none" {
		t.Fatalf("HTTP %d %+v", code, e)
	}
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1"}, nil); code != http.StatusBadRequest {
		t.Fatalf("missing user: HTTP %d", code)
	}
}

func TestSigninLinkValidation(t *testing.T) {
	h := newHarness(t)
	if code := h.api("POST", "/v1/signin-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "slackEmail": " "}, nil); code != http.StatusBadRequest {
		t.Fatalf("empty email: HTTP %d", code)
	}
	long := strings.Repeat("r", maxRefLen+1)
	if code := h.api("POST", "/v1/signin-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "slackEmail": "a@x", "ref": long}, nil); code != http.StatusBadRequest {
		t.Fatalf("long ref: HTTP %d", code)
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/v1/signin-links", bytes.NewReader(bytes.Repeat([]byte("x"), 5000)))
	req.Header.Set("Authorization", "Bearer "+botToken)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body: HTTP %d", resp.StatusCode)
	}
	var out struct {
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if code := h.api("POST", "/v1/signin-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "slackEmail": "a@x"}, &out); code != http.StatusCreated {
		t.Fatalf("HTTP %d", code)
	}
	if d := time.Until(out.ExpiresAt); d < 9*time.Minute || d > 10*time.Minute+time.Second {
		t.Fatalf("link lasts %v, want 10 minutes", d)
	}
}

func TestSignOutThenToken(t *testing.T) {
	h := newHarness(t)
	h.signIn(h.link("U1", "alice@acme.dev", "r"))
	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout: HTTP %d", code)
	}
	if h.idp.Logouts() != 1 {
		t.Fatal("sign-out must end the IdP session")
	}
	var e apiErr
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, &e); code != http.StatusNotFound || e.Reason != "signed_out" {
		t.Fatalf("after signout: HTTP %d %+v", code, e)
	}
	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U404"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout of a stranger: HTTP %d", code)
	}
}

func TestTokenExpiredAndOutage(t *testing.T) {
	h := newHarness(t)
	h.idp.SetAccessTTL(30 * time.Second) // every call needs a refresh
	h.signIn(h.link("U1", "alice@acme.dev", "r"))
	who := map[string]string{"slackTeam": "T1", "slackUser": "U1"}
	if code := h.api("POST", "/v1/token", who, nil); code != http.StatusOK || h.idp.RefreshCalls() != 1 {
		t.Fatalf("HTTP %d, %d refreshes", code, h.idp.RefreshCalls())
	}

	h.idp.FailRefresh("server_error", http.StatusInternalServerError)
	var e apiErr
	if code := h.api("POST", "/v1/token", who, &e); code != http.StatusServiceUnavailable || e.Error != "idp_unavailable" {
		t.Fatalf("outage: HTTP %d %+v", code, e)
	}

	h.idp.FailRefresh("invalid_grant", http.StatusBadRequest)
	if code := h.api("POST", "/v1/token", who, &e); code != http.StatusNotFound || e.Reason != "expired" {
		t.Fatalf("revoked: HTTP %d %+v", code, e)
	}
}

func TestNewRequiresBotToken(t *testing.T) {
	box, _ := secretbox.New(make([]byte, 32))
	h := newHarness(t)
	cfg := Config{Store: h.store, Tokens: h.tokens, IdP: nil, Box: box, StateKey: make([]byte, 32), PublicURL: publicURL}
	for _, tok := range []string{"", "   "} {
		cfg.BotToken = tok
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "BROKER_BOT_TOKEN") {
			t.Fatalf("bot token %q: %v", tok, err)
		}
	}
}

func TestHealthz(t *testing.T) {
	h := newHarness(t)
	resp, body := h.get(publicURL + "/healthz")
	if resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Fatalf("HTTP %d %q", resp.StatusCode, body)
	}
}
