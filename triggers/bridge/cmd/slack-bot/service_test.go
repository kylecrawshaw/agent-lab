package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// With the ServiceAccount token (LAB_IDENTITY from PR 2a), a run with no
// Slack requester is sent as that account; the shared user still goes as
// X-User-Id, and people still go through the broker.
func TestBrokerCredentialsServiceAccount(t *testing.T) {
	ctx := context.Background()
	ft := &fakeTokens{}
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const proxy = "http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180"
	hook := brokerCredentials(ft, "T1", "admin@kagent.dev", proxy, a2a.FileBearer(path))
	// Only a person's calls go through the proxy; the ServiceAccount's and
	// the shared user's keep the controller.
	if c, err := hook(ctx, ""); err != nil || c.Bearer != "sa-token" || c.UserID != "" || c.GatewayURL != "" {
		t.Errorf("unowned: %+v %v, want the ServiceAccount token, no X-User-Id, the controller", c, err)
	}
	if c, err := hook(ctx, "admin@kagent.dev"); err != nil || c.UserID != "admin@kagent.dev" || c.Bearer != "" || c.GatewayURL != "" {
		t.Errorf("shared: %+v %v", c, err)
	}
	if c, err := hook(ctx, "UALICE"); err != nil || c.Bearer != "jwt-UALICE" || c.GatewayURL != proxy {
		t.Errorf("person: %+v %v", c, err)
	}
	if len(ft.calls) != 1 {
		t.Errorf("broker calls = %v, want only the person", ft.calls)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := hook(ctx, ""); err == nil || errors.Is(err, a2a.ErrNoCredentials) {
		t.Errorf("missing token: %v, want a plain error", err)
	}
}
