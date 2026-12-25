package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendortest"
)

func goodEnv(t *testing.T) map[string]string {
	k := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	return map[string]string{
		"LISTEN":             "127.0.0.1:0",
		"OIDC_ISSUER":        "http://localhost:8094/realms/acme",
		"OIDC_INTERNAL_URL":  "http://127.0.0.1:1/realms/acme",
		"OIDC_CLIENT_SECRET": "client-secret",
		"BROKER_BOT_TOKEN":   "bot-token",
		"STATE_KEY":          k,
		"VAULT_KEY":          k,
		"DB_PATH":            filepath.Join(t.TempDir(), "broker.db"),
	}
}

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestRefusesWithoutBotToken(t *testing.T) {
	env := goodEnv(t)
	for _, v := range []string{"", "  "} {
		env["BROKER_BOT_TOKEN"] = v
		var out bytes.Buffer
		err := run(context.Background(), nil, getenv(env), &out)
		if err == nil || !strings.Contains(err.Error(), "BROKER_BOT_TOKEN") {
			t.Fatalf("bot token %q: err = %v", v, err)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	cases := map[string]func(map[string]string){
		"OIDC_CLIENT_SECRET": func(e map[string]string) { delete(e, "OIDC_CLIENT_SECRET") },
		"OIDC_ISSUER":        func(e map[string]string) { delete(e, "OIDC_ISSUER") },
		"STATE_KEY":          func(e map[string]string) { e["STATE_KEY"] = "short" },
		"VAULT_KEY":          func(e map[string]string) { e["VAULT_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 16)) },
	}
	for name, mutate := range cases {
		env := goodEnv(t)
		mutate(env)
		if _, err := loadConfig(nil, getenv(env)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	c, err := loadConfig([]string{"--token-audience=x"}, getenv(goodEnv(t)))
	if err != nil || c.Audience != "x" || c.ClientID != "slack-bot" || c.PublicURL != "http://localhost:8093" {
		t.Fatalf("defaults and flags: %+v, %v", c, err)
	}
	if len(c.AllowedAZP) != 1 || c.AllowedAZP[0] != "slack-bot" {
		t.Fatalf("allowed azp defaults to the client: %q", c.AllowedAZP)
	}
	env := goodEnv(t)
	env["ACCESS_BROKER_ALLOWED_AZP"] = " slack-bot, kagent ,,"
	if c, err = loadConfig(nil, getenv(env)); err != nil || strings.Join(c.AllowedAZP, "|") != "slack-bot|kagent" {
		t.Fatalf("ACCESS_BROKER_ALLOWED_AZP: %q, %v", c.AllowedAZP, err)
	}
}

// The broker starts without reaching the IdP (discovery is lazy) and stops
// cleanly on cancel; its start line names no secret.
func TestRunStartsAndStops(t *testing.T) {
	env := goodEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuf
	done := make(chan error, 1)
	go func() { done <- run(ctx, nil, getenv(env), &out) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "access-broker listening") {
		if time.Now().After(deadline) {
			t.Fatalf("did not start: %s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"client-secret", "bot-token", env["STATE_KEY"]} {
		if strings.Contains(out.String(), v) {
			t.Fatalf("start log contains a secret: %s", out.String())
		}
	}
}

func TestLinearConfig(t *testing.T) {
	env := goodEnv(t)
	c, err := loadConfig(nil, getenv(env))
	if err != nil || c.LinearMCPURL != "https://mcp.linear.app/mcp/readonly" || c.LinearClientID != "" {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	env["LINEAR_MCP_URL"] = "https://example.test/mcp"
	env["LINEAR_OAUTH_CLIENT_ID"] = "app"
	env["LINEAR_OAUTH_CLIENT_SECRET"] = "app-secret"
	c, err = loadConfig(nil, getenv(env))
	if err != nil || c.LinearMCPURL != "https://example.test/mcp" || c.LinearClientID != "app" || c.LinearClientSecret.Reveal() != "app-secret" {
		t.Fatalf("overrides: %+v, %v", c, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", c), "app-secret") {
		t.Fatal("config prints the client secret")
	}
	if c.LinearAuthorizeURL != "" || c.LinearTokenURL != "" || c.LinearRevokeURL != "" {
		t.Fatalf("endpoints default to empty (Linear's documented ones): %+v", c)
	}
	env["LINEAR_OAUTH_AUTHORIZE_URL"] = "https://example.test/oauth/authorize"
	env["LINEAR_OAUTH_TOKEN_URL"] = "https://example.test/oauth/token"
	env["LINEAR_OAUTH_REVOKE_URL"] = "https://example.test/oauth/revoke"
	c, err = loadConfig(nil, getenv(env))
	if err != nil || c.LinearAuthorizeURL != "https://example.test/oauth/authorize" ||
		c.LinearTokenURL != "https://example.test/oauth/token" || c.LinearRevokeURL != "https://example.test/oauth/revoke" {
		t.Fatalf("endpoint overrides: %+v, %v", c, err)
	}
	delete(env, "LINEAR_OAUTH_CLIENT_ID")
	if _, err := loadConfig(nil, getenv(env)); err == nil || !strings.Contains(err.Error(), "LINEAR_OAUTH_CLIENT_ID") {
		t.Fatalf("secret without ID: %v", err)
	}
}

func TestInspectConnections(t *testing.T) {
	ctx := context.Background()
	env := goodEnv(t)
	db, err := store.OpenSQLite(ctx, env["DB_PATH"])
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertUser(ctx, store.User{Subject: "sub-bob", Issuer: "iss", Email: "bob@acme.dev", SlackTeam: "T1", SlackUser: "U2"})
	if err := db.PutVendorTokens(ctx, store.VendorTokens{Subject: "sub-bob", Vendor: "linear", AccessEnc: []byte("SEALED-ACCESS"),
		RefreshEnc: []byte("SEALED-REFRESH"), Scopes: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	// inspect needs only DB_PATH: no bot token, keys or IdP.
	if err := run(ctx, []string{"inspect", "connections"}, getenv(map[string]string{"DB_PATH": env["DB_PATH"]}), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "bob@acme.dev") || !strings.Contains(out.String(), "linear") || !strings.Contains(out.String(), "read") ||
		strings.Contains(out.String(), "SEALED") {
		t.Fatalf("inspect output:\n%s", out.String())
	}
	if err := run(ctx, []string{"inspect", "tokens"}, getenv(env), &out); err == nil {
		t.Fatal("unknown inspect target accepted")
	}
}

// The gateway is mounted: /mcp/linear refuses a request without a JWT and
// answers 405 to GET, and /healthz still works.
func TestRunMountsGateway(t *testing.T) {
	env := goodEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuf
	done := make(chan error, 1)
	go func() { done <- run(ctx, nil, getenv(env), &out) }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for addr == "" {
		for _, line := range strings.Split(out.String(), "\n") {
			var l struct {
				Msg  string `json:"msg"`
				Addr string `json:"addr"`
			}
			if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "access-broker listening" {
				addr = l.Addr
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not start: %s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	resp, err := http.Post("http://"+addr+"/mcp/linear", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("POST /mcp/linear without a JWT: HTTP %d", resp.StatusCode)
	}
	resp, _ = http.Get("http://" + addr + "/mcp/linear")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp/linear: HTTP %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// catalog refresh lists the vendor's tools as a connected person, stores
// them, and with --print writes the seed's shape.
func TestCatalogRefresh(t *testing.T) {
	ctx := context.Background()
	fake := vendortest.New(t)
	fake.ServeMCP()
	env := goodEnv(t)
	env["LINEAR_MCP_URL"] = fake.MCPURL()
	cfg, err := loadConfig(nil, getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(ctx, cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	box, _ := secretbox.New(cfg.VaultKey)
	vlt, err := newVault(cfg, db, box, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertUser(ctx, store.User{Subject: "sub-bob", Issuer: "iss", Email: "bob@acme.dev", SlackTeam: "T1", SlackUser: "U2"})
	v, _ := vlt.Vendors.Get("linear")
	oc, err := v.OAuth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	back := fake.Browse(t, oc.AuthCodeURL("s", oauth2.S256ChallengeOption(verifier)))
	tok, err := vlt.Exchange(ctx, v, "sub-bob", back.Query().Get("code"), verifier)
	if err != nil {
		t.Fatal(err)
	}
	if err := vlt.Save(ctx, "sub-bob", "linear", tok); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	if err := run(ctx, []string{"catalog", "refresh", "linear", "--as", "sub-bob", "--print"}, getenv(env), &out); err != nil {
		t.Fatal(err)
	}
	var seed struct {
		Source string            `json:"source"`
		Tools  []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(out.Bytes(), &seed); err != nil || len(seed.Tools) != 2 || !strings.Contains(seed.Source, fake.MCPURL()) {
		t.Fatalf("printed seed: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "lin_at_") {
		t.Fatal("printed a token")
	}
	db, _ = store.OpenSQLite(ctx, cfg.DBPath)
	defer db.Close()
	if c, err := db.GetCatalog(ctx, "linear"); err != nil || !strings.Contains(string(c.ToolsJSON), "list_issues") {
		t.Fatalf("stored catalog: %v", err)
	}
	for _, bad := range [][]string{{"catalog"}, {"catalog", "refresh", "linear"}, {"catalog", "refresh", "github", "--as", "x"}} {
		if err := run(ctx, bad, getenv(env), &out); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
