package main

import (
	"testing"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

func TestServiceTokenFile(t *testing.T) {
	cfg := &config.Config{TokenFile: "/from/rules"}
	if got := serviceTokenFile(cfg, ""); got != "/from/rules" {
		t.Errorf("rule file: %q", got)
	}
	if got := serviceTokenFile(cfg, " /var/run/secrets/kagent/token "); got != "/var/run/secrets/kagent/token" {
		t.Errorf("env overrides: %q", got)
	}
	if got := serviceTokenFile(&config.Config{}, ""); got != "" {
		t.Errorf("neither: %q, want the X-User-Id path", got)
	}
}
