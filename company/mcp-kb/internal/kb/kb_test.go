package kb

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const restricted = `---
groups: [people-ops]
---

# Compensation bands

Salary bands for every level. Sample content.

## Engineering

- Senior Engineer: 180,000 to 220,000.
`

const open = `# PTO policy

Everyone gets 20 days of PTO.

- PTO carries over up to 5 days.
`

var (
	peopleOps = Viewer{Authenticated: true, Subject: "alice", Groups: []string{"people-ops"}}
	finance   = Viewer{Authenticated: true, Subject: "bob", Groups: []string{"finance"}}
)

func testKB() *KB {
	return FromMap(map[string]string{"compensation-bands.md": restricted, "pto-policy.md": open})
}

func paths(pages []Page) string {
	var out []string
	for _, p := range pages {
		out = append(out, p.Path)
	}
	return strings.Join(out, ",")
}

func hitPaths(hits []Hit) string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Path)
	}
	return strings.Join(out, ",")
}

func TestFrontMatterStripped(t *testing.T) {
	k := testKB()
	p, ok := k.Read(peopleOps, "compensation-bands.md")
	if !ok {
		t.Fatal("people-ops cannot read its page")
	}
	if !strings.HasPrefix(p.Body, "# Compensation bands\n") {
		t.Errorf("body starts %q", p.Body[:min(40, len(p.Body))])
	}
	if strings.Contains(p.Body, "groups:") || strings.Contains(p.Body, "---") {
		t.Errorf("front matter left in body:\n%s", p.Body)
	}
	if p.Title != "Compensation bands" || p.Summary != "Salary bands for every level. Sample content." {
		t.Errorf("title %q summary %q", p.Title, p.Summary)
	}
	if strings.Join(p.Groups, ",") != "people-ops" {
		t.Errorf("groups = %v", p.Groups)
	}
	if k.Len() != 2 || k.Restricted() != 1 {
		t.Errorf("Len %d Restricted %d", k.Len(), k.Restricted())
	}
}

func TestRestrictedPage(t *testing.T) {
	k := testKB()

	if got := paths(k.List(peopleOps)); got != "compensation-bands.md,pto-policy.md" {
		t.Errorf("people-ops list = %s", got)
	}
	if got := hitPaths(k.Search(peopleOps, "Senior Engineer salary band", 5)); got != "compensation-bands.md" {
		t.Errorf("people-ops search = %s", got)
	}

	for name, v := range map[string]Viewer{"finance": finance, "anonymous": Anonymous} {
		if got := paths(k.List(v)); got != "pto-policy.md" {
			t.Errorf("%s list = %s", name, got)
		}
		if got := hitPaths(k.Search(v, "Senior Engineer salary band", 5)); got != "" {
			t.Errorf("%s search = %s", name, got)
		}
		for _, path := range []string{"compensation-bands.md", "compensation-bands", "/compensation-bands.md"} {
			if p, ok := k.Read(v, path); ok || p != nil {
				t.Errorf("%s read %s = %+v", name, path, p)
			}
		}
		// A hidden page reads exactly like a missing one.
		_, hiddenOK := k.Read(v, "compensation-bands.md")
		_, missingOK := k.Read(v, "no-such-page.md")
		if hiddenOK != missingOK {
			t.Errorf("%s: hidden and missing pages differ", name)
		}
	}
}

func TestOpenPageVisibleToAll(t *testing.T) {
	k := testKB()
	for name, v := range map[string]Viewer{"people-ops": peopleOps, "finance": finance, "anonymous": Anonymous} {
		p, ok := k.Read(v, "pto-policy")
		if !ok || p.Body != open || len(p.Groups) != 0 {
			t.Errorf("%s read pto-policy = %+v %v", name, p, ok)
		}
		if got := hitPaths(k.Search(v, "PTO carry over", 5)); got != "pto-policy.md" {
			t.Errorf("%s search = %s", name, got)
		}
	}
}

func TestFrontMatterForms(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		groups string
		body   string
	}{
		{"flow list", "---\ngroups: [people-ops, finance]\n---\n# T\n", "people-ops,finance", "# T\n"},
		{"quoted", "---\ngroups: [\"people-ops\", 'finance']\n---\n# T\n", "people-ops,finance", "# T\n"},
		{"block list", "---\ntitle: ignored\ngroups:\n  - people-ops\n  - /finance\nowner: x\n---\n\n# T\n", "people-ops,finance", "# T\n"},
		{"single", "---\ngroups: finance\n---\n# T\n", "finance", "# T\n"},
		{"crlf", "---\r\ngroups: [finance]\r\n---\r\n# T\r\n", "finance", "# T\r\n"},
		{"bom", "\ufeff---\ngroups: [finance]\n---\n# T\n", "finance", "# T\n"},
		{"no groups key", "---\nowner: hr\n---\n# T\n", "", "# T\n"},
		{"unclosed", "---\ngroups: [finance]\n# T\n", "", "---\ngroups: [finance]\n# T\n"},
		{"not at top", "# T\n\n---\ngroups: [finance]\n---\n", "", "# T\n\n---\ngroups: [finance]\n---\n"},
		{"none", "# T\n\nBody.\n", "", "# T\n\nBody.\n"},
	}
	for _, c := range cases {
		groups, body := frontMatter(c.raw)
		if strings.Join(groups, ",") != c.groups || body != c.body {
			t.Errorf("%s: groups %q body %q, want %q %q", c.name, groups, body, c.groups, c.body)
		}
	}
}

func TestViewerNeedsOneGroup(t *testing.T) {
	k := FromMap(map[string]string{"both.md": "---\ngroups: [people-ops, finance]\n---\n# Both\n"})
	for name, v := range map[string]Viewer{"people-ops": peopleOps, "finance": finance} {
		if _, ok := k.Read(v, "both.md"); !ok {
			t.Errorf("%s cannot read a page for either group", name)
		}
	}
	if _, ok := k.Read(Viewer{Authenticated: true, Groups: []string{"marketing"}}, "both.md"); ok {
		t.Error("marketing reads a people-ops/finance page")
	}
}

// TestHandbookRestrictedPagesHidden loads the real handbook: every page that
// names groups is invisible to an anonymous caller (company-kb with token
// checks off) and visible to a caller in its groups.
func TestHandbookRestrictedPagesHidden(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	k, err := Load(filepath.Join(filepath.Dir(file), "..", "..", "..", "handbook"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(k.List(Anonymous)), k.Len()-k.Restricted(); got != want {
		t.Errorf("anonymous sees %d pages, want %d", got, want)
	}
	for _, path := range k.order {
		p := k.pages[path]
		if len(p.Groups) == 0 {
			continue
		}
		if _, ok := k.Read(Anonymous, path); ok {
			t.Errorf("anonymous reads %s", path)
		}
		if strings.Contains(hitPaths(k.Search(Anonymous, p.Title, 50)), path) {
			t.Errorf("anonymous finds %s", path)
		}
		member := Viewer{Authenticated: true, Groups: p.Groups[:1]}
		if _, ok := k.Read(member, path); !ok {
			t.Errorf("%v cannot read %s", p.Groups[:1], path)
		}
		if strings.Contains(p.Body, "groups:") {
			t.Errorf("%s: front matter left in body", path)
		}
	}
}
