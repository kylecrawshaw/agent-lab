// skillpack packages a directory of Agent Skills as one OCI image, so kagent
// can mount it into agent sandboxes.
//
// kagent 1.0 loads skills from a digest-pinned OCI reference (git and S3
// sources cannot be fetched from inside a Substrate sandbox yet). skillpack
// turns skills/<library>/<skill>/SKILL.md into a single-layer image index for
// linux/amd64 and linux/arm64, with fixed timestamps and ownership, so the
// digest depends only on the files: the same skills give the same digest on
// every machine.
//
//	go run ./tools/skillpack --dir skills/acme --ref localhost:5000/skills/acme --push \
//	   --write agents/skills-library/skills-digest.yaml
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

var platforms = []v1.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "arm64"}}

var skillName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Skill is one validated skill directory.
type Skill struct {
	Name        string
	Description string
}

func main() {
	dir := flag.String("dir", "", "skills library directory (one sub-directory per skill)")
	ref := flag.String("ref", "", "image repository, e.g. localhost:5000/skills/acme")
	push := flag.Bool("push", false, "push the image index to the registry")
	write := flag.String("write", "", "write a kustomize ConfigMap with the digest-pinned reference to this file")
	key := flag.String("key", "", "data key in that ConfigMap (default: the library directory name)")
	pushTo := flag.String("push-registry", "", "push to this registry host instead of the one in --ref (e.g. localhost:5001); the recorded reference keeps --ref")
	flag.Parse()
	if *dir == "" || *ref == "" {
		fmt.Fprintln(os.Stderr, "usage: skillpack --dir DIR --ref REPO [--push] [--write FILE]")
		os.Exit(2)
	}
	if err := run(*dir, *ref, *push, *pushTo, *write, *key); err != nil {
		fmt.Fprintln(os.Stderr, "skillpack:", err)
		os.Exit(1)
	}
}

func run(dir, repo string, push bool, pushTo, write, key string) error {
	skills, err := Validate(dir)
	if err != nil {
		return err
	}
	idx, err := Build(dir)
	if err != nil {
		return err
	}
	digest, err := idx.Digest()
	if err != nil {
		return err
	}
	pinned := repo + "@" + digest.String()
	if push {
		r, err := pushRef(repo, pushTo)
		if err != nil {
			return err
		}
		if err := remote.WriteIndex(r, idx); err != nil {
			return fmt.Errorf("push %s: %w (is the registry port-forward up? see hack/skills-publish.sh)", r, err)
		}
	}
	if write != "" {
		if key == "" {
			key = filepath.Base(filepath.Clean(dir))
		}
		if err := writeDigestFile(write, key, pinned, skills); err != nil {
			return err
		}
	}
	fmt.Println(pinned)
	for _, s := range skills {
		fmt.Fprintf(os.Stderr, "  %s: %s\n", s.Name, s.Description)
	}
	return nil
}

// Validate checks that every sub-directory is a skill whose SKILL.md front
// matter names it after its directory and describes when to use it.
func Validate(dir string) ([]Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var skills []Skill
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		fm, err := frontMatter(filepath.Join(dir, e.Name(), "SKILL.md"))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if fm["name"] != e.Name() {
			return nil, fmt.Errorf("%s/SKILL.md: name %q must match the directory name", e.Name(), fm["name"])
		}
		if !skillName.MatchString(fm["name"]) {
			return nil, fmt.Errorf("%s: name must be lowercase letters, digits and hyphens", e.Name())
		}
		if strings.TrimSpace(fm["description"]) == "" {
			return nil, fmt.Errorf("%s/SKILL.md: description is required; it is how the model decides to use the skill", e.Name())
		}
		skills = append(skills, Skill{Name: fm["name"], Description: fm["description"]})
	}
	if len(skills) == 0 {
		return nil, fmt.Errorf("no skills in %s", dir)
	}
	return skills, nil
}

func frontMatter(file string) (map[string]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "---" {
		return nil, fmt.Errorf("SKILL.md must start with --- front matter")
	}
	out := map[string]string{}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "---" {
			return out, nil
		}
		if k, v, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, " ") {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return nil, fmt.Errorf("SKILL.md front matter is not closed with ---")
}

// Build returns a reproducible image index whose single layer holds dir's
// contents at the image root (skill directories become /<skill>/SKILL.md).
func Build(dir string) (v1.ImageIndex, error) {
	layerTar, err := deterministicTar(dir)
	if err != nil {
		return nil, err
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(layerTar)), nil
	}, tarball.WithMediaType(types.OCILayer))
	if err != nil {
		return nil, err
	}
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, p := range platforms {
		img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
		img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
		img, err = mutate.AppendLayers(img, layer)
		if err != nil {
			return nil, err
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			return nil, err
		}
		cfg = cfg.DeepCopy()
		cfg.OS, cfg.Architecture = p.OS, p.Architecture
		img, err = mutate.ConfigFile(img, cfg)
		if err != nil {
			return nil, err
		}
		plat := p
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &plat}})
	}
	return idx, nil
}

func deterministicTar(root string) ([]byte, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: symlinks are not allowed in a skills library", p)
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range files {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil, err
		}
		rel = path.Clean(filepath.ToSlash(rel))
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		hdr := &tar.Header{Name: rel, Mode: 0o644, Format: tar.FormatPAX}
		if info.IsDir() {
			hdr.Typeflag, hdr.Name, hdr.Mode = tar.TypeDir, rel+"/", 0o755
		} else {
			hdr.Typeflag, hdr.Size = tar.TypeReg, info.Size()
			if info.Mode()&0o111 != 0 {
				hdr.Mode = 0o755 // keep scripts executable
			}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if !info.IsDir() {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if _, err := tw.Write(data); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeDigestFile(file, key, pinned string, skills []Skill) error {
	var b strings.Builder
	b.WriteString("# Generated by tools/skillpack (make skills). Do not edit by hand.\n")
	b.WriteString("# The digest depends only on the skill files, so it is stable across machines;\n")
	b.WriteString("# kustomize copies it into every AgentTemplate that uses the library.\n")
	b.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: skill-libraries\n")
	b.WriteString("  annotations:\n    config.kubernetes.io/local-config: \"true\"\n")
	b.WriteString("data:\n")
	fmt.Fprintf(&b, "  %s: %s\n", key, pinned)
	b.WriteString("# skills in this library:\n")
	for _, s := range skills {
		fmt.Fprintf(&b, "#   %s\n", s.Name)
	}
	// Leave an unchanged file alone so file watchers (Tilt) don't reload.
	if old, err := os.ReadFile(file); err == nil && string(old) == b.String() {
		return nil
	}
	return os.WriteFile(file, []byte(b.String()), 0o644)
}

// pushRef is repo:latest, with the registry host swapped for pushTo when set.
// The local port-forward can then use any port while agents keep the
// localhost:5000 reference that atelet rewrites to the in-cluster registry.
func pushRef(repo, pushTo string) (name.Reference, error) {
	r, err := name.NewRepository(repo)
	if err != nil {
		return nil, err
	}
	if pushTo != "" {
		if r, err = name.NewRepository(pushTo + "/" + r.RepositoryStr()); err != nil {
			return nil, err
		}
	}
	return r.Tag("latest"), nil
}
