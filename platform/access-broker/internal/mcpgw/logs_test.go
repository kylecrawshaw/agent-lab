package mcpgw

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestLogsHoldNoTokens runs connected calls with refreshes, a not-connected
// call, an upstream 401 and refused JWTs with debug logging, then looks for
// every JWT the fake IdP signed and every secret the fake vendor issued in
// the captured log.
func TestLogsHoldNoTokens(t *testing.T) {
	fx := setup(t)
	fx.vendor.SetAccessTTL(30 * time.Second) // every call refreshes
	fx.connect(alice, "alice")
	ac := fx.client(alice)
	for range 3 {
		callTool(t, ac, "list_issues", map[string]any{"query": "late"})
	}
	callTool(t, fx.client(carol), "list_issues", nil)
	fx.vendor.SetAccessTTL(time.Hour) // bob's token stays fresh, so revoking it gives a 401
	fx.connect(bob, "bob")
	bc := fx.client(bob)
	callTool(t, bc, "list_issues", nil)
	fx.vendor.RevokeAccount("bob")
	callTool(t, bc, "list_issues", nil)
	post(t, fx.srv.URL+"/mcp/linear", "Bearer not-a-jwt", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	expired := fx.idp.AccessClaims(alice, time.Minute)
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	if r := post(t, fx.srv.URL+"/mcp/linear", "Bearer "+fx.idp.Sign(expired), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); r.StatusCode != http.StatusUnauthorized {
		t.Fatal("expired JWT accepted")
	}

	logs := fx.logs.String()
	for _, msg := range []string{`"msg":"mcp call"`, `"outcome":"not_connected"`, `"outcome":"vendor_401"`, `"msg":"mcp request refused"`, `"msg":"vendor token refreshed"`} {
		if !strings.Contains(logs, msg) {
			t.Fatalf("expected %s in the log:\n%s", msg, logs)
		}
	}
	secrets := append(fx.idp.Issued(), fx.vendor.Issued()...)
	if len(secrets) < 10 {
		t.Fatalf("only %d issued values recorded", len(secrets))
	}
	for _, v := range secrets {
		if strings.Contains(logs, v) {
			t.Fatalf("log contains an issued secret (%d chars)", len(v))
		}
		if parts := strings.Split(v, "."); len(parts) == 3 && strings.Contains(logs, parts[2]) {
			t.Fatal("log contains a JWT signature")
		}
	}
	for _, s := range []string{"eyJ", "lin_at_", "lin_rt_", "csecret-"} {
		if strings.Contains(logs, s) {
			t.Fatalf("log contains %q", s)
		}
	}
}
