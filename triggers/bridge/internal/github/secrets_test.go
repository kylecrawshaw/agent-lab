package github

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecretSource(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(SecretCurrent, "from-env")
	t.Setenv(SecretPrevious, "")

	got := SecretSource(dir)()
	if len(got) != 1 || string(got[0]) != "from-env" {
		t.Fatalf("env fallback: %q", got)
	}

	// A mounted file wins, trailing newline trimmed, and changes are picked up.
	if err := os.WriteFile(filepath.Join(dir, SecretCurrent), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SecretPrevious), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = SecretSource(dir)()
	if len(got) != 2 || string(got[0]) != "new" || string(got[1]) != "old" {
		t.Fatalf("files: %q", got)
	}

	t.Setenv(SecretCurrent, "")
	if got := SecretSource("")(); len(got) != 0 {
		t.Fatalf("nothing configured: %q", got)
	}
}
