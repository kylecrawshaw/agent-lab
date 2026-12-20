package slackbot

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIdentityModeNeedsBrokerURL(t *testing.T) {
	_, err := ParseConfig([]byte("defaultAgent: kagent/concierge\nuserIDMode: identity\n"))
	if err == nil || !strings.Contains(err.Error(), "identity.brokerURL") {
		t.Fatalf("error = %v, want identity.brokerURL required", err)
	}
	c, err := ParseConfig([]byte("defaultAgent: kagent/concierge\nuserIDMode: identity\nidentity:\n  brokerURL: http://access-broker:8080/\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UserIDMode != "identity" || c.Identity.BrokerURL != "http://access-broker:8080" || c.UserID != "admin@kagent.dev" {
		t.Errorf("config = %+v", c)
	}
}

func TestUnknownUserIDModeRejected(t *testing.T) {
	_, err := ParseConfig([]byte("defaultAgent: kagent/concierge\nuserIDMode: perPerson\n"))
	if err == nil || !strings.Contains(err.Error(), "userIDMode") {
		t.Fatalf("error = %v", err)
	}
	// The team comes from Slack, never from the file.
	if _, err := ParseConfig([]byte("defaultAgent: kagent/concierge\nidentity:\n  team: T1\n")); err == nil {
		t.Error("identity.team should not be accepted from the file")
	}
}

func TestLoadConfigOverlay(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "slack.yaml")
	over := filepath.Join(dir, "identity.yaml")
	if err := os.WriteFile(base, []byte("defaultAgent: kagent/concierge\nuserIDMode: shared\naliases:\n  hr: kagent/people-ops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(over, []byte("userIDMode: identity\nidentity:\n  brokerURL: http://broker:8080\naliases:\n  fin: kagent/finance-ops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(base, over)
	if err != nil {
		t.Fatal(err)
	}
	if c.UserIDMode != "identity" || c.Identity.BrokerURL != "http://broker:8080" || c.DefaultAgent != "kagent/concierge" {
		t.Errorf("config = %+v", c)
	}
	if c.Aliases["hr"] != "kagent/people-ops" || c.Aliases["fin"] != "kagent/finance-ops" {
		t.Errorf("aliases should merge: %v", c.Aliases)
	}
	// Without an overlay the file is read as before.
	if c, err := LoadConfig(base); err != nil || c.UserIDMode != "shared" {
		t.Errorf("base alone: %+v %v", c, err)
	}
}

func TestUserIDByMode(t *testing.T) {
	for mode, want := range map[string]string{"shared": "admin@kagent.dev", "perSlackUser": "slack:U1", "identity": "U1"} {
		h := &Handler{Config: &Config{UserID: "admin@kagent.dev", UserIDMode: mode}}
		if got := h.userID("U1"); got != want {
			t.Errorf("%s: userID(U1) = %q, want %q", mode, got, want)
		}
		// In identity mode a run with no Slack user is the empty subject,
		// which the credentials hook sends as the ServiceAccount (PR 2a).
		unowned := "admin@kagent.dev"
		if mode == "identity" {
			unowned = ""
		}
		if got := h.userID(""); got != unowned {
			t.Errorf("%s: a run with no Slack user runs as %q, want %q", mode, got, unowned)
		}
	}
}

// The identity overlay's file, laid over the shipped slack.yaml, is valid.
func TestShippedIdentityOverlay(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	deploy := filepath.Join(filepath.Dir(file), "..", "..", "..", "slack", "deploy")
	c, err := LoadConfig(filepath.Join(deploy, "base", "slack.yaml"), filepath.Join(deploy, "identity", "identity.yaml"))
	if err != nil {
		t.Fatalf("triggers/slack/deploy/identity/identity.yaml: %v", err)
	}
	if c.UserIDMode != "identity" || c.Identity.BrokerURL == "" || c.DefaultAgent != "kagent/concierge" {
		t.Errorf("config = %+v", c)
	}
	// A person's calls go through oauth2-proxy; the bot's own keep the controller.
	if c.Identity.GatewayURL != "http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180" || c.GatewayURL != "http://kagent-controller.kagent.svc.cluster.local:8083" {
		t.Errorf("gateways = %q (people), %q (bot)", c.Identity.GatewayURL, c.GatewayURL)
	}
}
