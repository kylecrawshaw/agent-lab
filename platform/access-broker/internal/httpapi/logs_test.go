package httpapi

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
)

// TestLogsHoldNoTokens runs sign-in, refreshes, a refused sign-in and a
// sign-out with debug logging, then looks for every secret the fake IdP
// issued (client secret, codes, access, refresh and ID tokens) and the bot
// token in the captured log.
func TestLogsHoldNoTokens(t *testing.T) {
	h := newHarness(t)
	h.idp.SetAccessTTL(30 * time.Second) // force refreshes
	who := map[string]string{"slackTeam": "T1", "slackUser": "U1"}

	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r1")); resp.StatusCode != http.StatusOK {
		t.Fatalf("sign-in: HTTP %d: %s", resp.StatusCode, body)
	}
	for range 3 {
		if code := h.api("POST", "/v1/token", who, nil); code != http.StatusOK {
			t.Fatalf("token: HTTP %d", code)
		}
	}
	h.idp.FailRefresh("server_error", http.StatusInternalServerError)
	h.api("POST", "/v1/token", who, nil)
	h.idp.FailRefresh("", 0)

	h.idp.SetUser(idptest.User{Subject: "sub-bob", Email: "bob@acme.dev", EmailVerified: true})
	h.signIn(h.link("U2", "carol@acme.dev", "r2")) // refused: wrong account

	h.api("POST", "/v1/signout", who, nil)
	h.idp.FailRefresh("invalid_grant", http.StatusBadRequest)
	h.api("POST", "/v1/token", who, nil)

	logs := h.logs.String()
	if !strings.Contains(logs, `"msg":"signed in"`) || !strings.Contains(logs, `"msg":"token refreshed"`) {
		t.Fatalf("expected the flow to be logged:\n%s", logs)
	}
	issued := h.idp.Issued()
	if len(issued) < 8 {
		t.Fatalf("only %d issued values recorded", len(issued))
	}
	for _, v := range append(issued, botToken) {
		if strings.Contains(logs, v) {
			t.Fatalf("log contains an issued secret (%d chars)", len(v))
		}
		// A JWT's signature part alone is enough to leak it.
		if parts := strings.Split(v, "."); len(parts) == 3 && strings.Contains(logs, parts[2]) {
			t.Fatal("log contains a JWT signature")
		}
	}
	if strings.Contains(logs, "eyJ") {
		t.Fatal("log contains something that looks like a JWT")
	}
}
