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
	hook := brokerCredentials(ft, "T1", "admin@kagent.dev", a2a.FileBearer(path))
	if c, err := hook(ctx, ""); err != nil || c.Bearer != "sa-token" || c.UserID != "" {
		t.Errorf("unowned: %+v %v, want the ServiceAccount token and no X-User-Id", c, err)
	}
	if c, err := hook(ctx, "admin@kagent.dev"); err != nil || c.UserID != "admin@kagent.dev" || c.Bearer != "" {
		t.Errorf("shared: %+v %v", c, err)
	}
	if c, err := hook(ctx, "UALICE"); err != nil || c.Bearer != "jwt-UALICE" {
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
