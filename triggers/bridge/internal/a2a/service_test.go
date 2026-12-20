package a2a

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bridge's ServiceAccount token: sent as the bearer with no X-User-Id,
// and read again on every request, because the kubelet rotates the file.
func TestFileBearerRereadsARotatedToken(t *testing.T) {
	var log headerLog
	srv := log.server(t)
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("sa-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{GatewayURL: srv.URL, UserID: "admin@kagent.dev", Credentials: FileBearer(path)}
	ctx := context.Background()
	if _, err := c.Send(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi", Wait: true}); err != nil {
		t.Fatal(err)
	}
	// The kubelet swaps the file for a fresh token.
	if err := os.WriteFile(path, []byte("sa-token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Task(ctx, "kagent", "hello", "task-1"); err != nil {
		t.Fatal(err)
	}
	got := log.all()
	want := []string{"|Bearer sa-token-1", "|Bearer sa-token-2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("headers = %q, want %q (no X-User-Id beside the token)", got, want)
	}
}

func TestFileBearerFailsBeforeSending(t *testing.T) {
	var log headerLog
	srv := log.server(t)
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "missing"), empty} {
		c := &Client{GatewayURL: srv.URL, UserID: "admin@kagent.dev", Credentials: FileBearer(path)}
		_, err := c.Send(context.Background(), Request{Namespace: "kagent", Agent: "hello", Text: "hi"})
		if err == nil || !strings.Contains(err.Error(), "service account token") {
			t.Errorf("%s: err = %v", path, err)
		}
	}
	if n := len(log.all()); n != 0 {
		t.Errorf("%d requests sent without a token", n)
	}
}
