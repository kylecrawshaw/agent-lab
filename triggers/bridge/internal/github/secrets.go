package github

import (
	"os"
	"path/filepath"
	"strings"
)

// Secret names, as keys of the github-webhook Secret and as environment
// variables for running the bridge outside the cluster.
const (
	SecretCurrent  = "GITHUB_WEBHOOK_SECRET"
	SecretPrevious = "GITHUB_WEBHOOK_SECRET_PREVIOUS"
)

// SecretSource reads the webhook secrets from files named SecretCurrent and
// SecretPrevious in dir (a mounted Secret), falling back to the environment
// variables of the same names when dir is empty or holds neither file.
// Files are read on every call, so a rotated Secret applies within the
// kubelet's sync period, without a restart.
func SecretSource(dir string) func() [][]byte {
	return func() [][]byte {
		var out [][]byte
		for _, name := range []string{SecretCurrent, SecretPrevious} {
			if v := readSecret(dir, name); v != "" {
				out = append(out, []byte(v))
			}
		}
		return out
	}
}

func readSecret(dir, name string) string {
	if dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return strings.TrimSpace(os.Getenv(name))
}
