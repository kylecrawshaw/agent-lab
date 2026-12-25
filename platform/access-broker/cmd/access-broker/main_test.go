package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
