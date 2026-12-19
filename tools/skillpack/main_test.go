package main

import (
	"archive/tar"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func libraryDir(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "skills", "acme")
}

func TestShippedLibraryIsValid(t *testing.T) {
	skills, err := Validate(libraryDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) < 6 {
		t.Errorf("skills = %d", len(skills))
	}
}

// The committed agents/skills-library/skills-digest.yaml must match the skill files,
// or the cluster would mount stale skills. `make skills` regenerates it.
func TestCommittedDigestIsCurrent(t *testing.T) {
	idx, err := Build(libraryDir(t))
	if err != nil {
		t.Fatal(err)
	}
	d, _ := idx.Digest()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "agents", "skills-library", "skills-digest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "localhost:5000/skills/acme@"+d.String()) {
		t.Fatalf("agents/skills-library/skills-digest.yaml is stale; run `make skills` (want %s)", d)
	}
}

func TestBuildIsReproducible(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("alpha/SKILL.md", "---\nname: alpha\ndescription: first\n---\nbody\n")
	write("alpha/reference.md", "ref\n")
	write("beta/SKILL.md", "---\nname: beta\ndescription: second\n---\n")
	a, err := Build(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Different mtimes must not change the digest.
	later := time.Now().Add(48 * time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "alpha", "SKILL.md"), later, later)
	b, _ := Build(dir)
	da, _ := a.Digest()
	db, _ := b.Digest()
	if da != db {
		t.Errorf("digest changed with mtime: %s vs %s", da, db)
	}
	write("beta/SKILL.md", "---\nname: beta\ndescription: changed\n---\n")
	c, _ := Build(dir)
	if dc, _ := c.Digest(); dc == da {
		t.Error("digest did not change with content")
	}

	write("gamma/SKILL.md", "---\nname: wrong\ndescription: x\n---\n")
	if _, err := Validate(dir); err == nil {
		t.Error("expected a name mismatch error")
	}
}

// TestPushAndPull pushes to an in-memory registry and reads the skill back
// for both platforms, the way Substrate's image cache would.
func TestPushAndPull(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	repo := host + "/skills/acme"
	if err := run(libraryDir(t), repo, true, "", "", ""); err != nil {
		t.Fatal(err)
	}
	idx, _ := Build(libraryDir(t))
	d, _ := idx.Digest()
	ref, err := name.NewDigest(repo+"@"+d.String(), name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := remote.Image(ref, remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch}))
		if err != nil {
			t.Fatalf("%s: %v", arch, err)
		}
		layers, _ := img.Layers()
		if len(layers) != 1 {
			t.Fatalf("%s: layers = %d", arch, len(layers))
		}
		rc, _ := layers[0].Uncompressed()
		tr := tar.NewReader(rc)
		found := false
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Name == "brand-voice/SKILL.md" {
				body, _ := io.ReadAll(tr)
				found = strings.Contains(string(body), "name: brand-voice")
				if h.Uid != 0 || !h.ModTime.Equal(time.Unix(0, 0)) && !h.ModTime.IsZero() {
					t.Errorf("non-deterministic header: %+v", h)
				}
			}
		}
		rc.Close()
		if !found {
			t.Errorf("%s: brand-voice/SKILL.md missing", arch)
		}
	}
}

func TestPushRef(t *testing.T) {
	for _, tc := range []struct{ repo, to, want string }{
		{"localhost:5000/skills/acme", "", "localhost:5000/skills/acme:latest"},
		{"localhost:5000/skills/acme", "localhost:5001", "localhost:5001/skills/acme:latest"},
	} {
		r, err := pushRef(tc.repo, tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if r.String() != tc.want {
			t.Errorf("pushRef(%q, %q) = %s, want %s", tc.repo, tc.to, r, tc.want)
		}
	}
}
