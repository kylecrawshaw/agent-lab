package httpapi

import (
	"context"
	"net/http"
	"net/url"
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

// TestConnectLogsHoldNoTokens runs the connect flow, refreshes, a refused
// and a failed refresh, a bad code, Disconnect and Sign out with debug
// logging, and looks for every secret the fake vendor issued (client
// secret, codes, access and refresh tokens) in the captured log.
func TestConnectLogsHoldNoTokens(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.vendor.SetAccessTTL(30 * time.Second) // under the vault's minimum: every Token refreshes
	h.signedIn("U1", alice)
	h.signedIn("U2", bob)
	if resp, body := h.connect(h.connectLink("U1", "linear", "r1"), "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: HTTP %d: %s", resp.StatusCode, body)
	}
	h.connect(h.connectLink("U2", "linear", "r2"), "bob")
	for range 3 {
		if _, err := h.vault.Token(ctx, "sub-alice", "linear"); err != nil {
			t.Fatal(err)
		}
	}
	h.vendor.FailRefresh("server_error", http.StatusBadGateway)
	_, _ = h.vault.Token(ctx, "sub-alice", "linear")
	h.vendor.FailRefresh("invalid_grant", http.StatusBadRequest)
	_, _ = h.vault.Token(ctx, "sub-bob", "linear")
	h.vendor.FailRefresh("", 0)

	// A callback with a made-up code fails at the exchange.
	link, _ := url.Parse(h.connectLink("U1", "linear", "r3"))
	h.get(link.String()) // the page sets the link's cookie
	if resp, body := h.get(publicURL + "/connect/linear/callback?code=bogus&state=" + url.QueryEscape(link.Query().Get("state"))); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("bogus code: HTTP %d: %s", resp.StatusCode, body)
	}

	h.connect(h.connectLink("U1", "linear", "r4"), "alice")
	h.api("DELETE", "/v1/users/T1/U1/connections/linear", nil, nil)
	h.connect(h.connectLink("U1", "linear", "r5"), "alice")
	h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil)

	logs := h.logs.String()
	for _, msg := range []string{"vendor connected", "vendor token refreshed", "vendor tokens removed", "vendor disconnected", "registered OAuth client"} {
		if !strings.Contains(logs, `"msg":"`+msg+`"`) {
			t.Fatalf("expected %q in the log:\n%s", msg, logs)
		}
	}
	issued := h.vendor.Issued()
	if len(issued) < 10 {
		t.Fatalf("only %d issued values recorded", len(issued))
	}
	for _, v := range append(append(issued, h.idp.Issued()...), botToken) {
		if strings.Contains(logs, v) {
			t.Fatalf("log contains an issued secret (%d chars)", len(v))
		}
	}
	if strings.Contains(logs, "lin_at_") || strings.Contains(logs, "lin_rt_") || strings.Contains(logs, "csecret-") {
		t.Fatal("log contains something that looks like a vendor token")
	}
}
