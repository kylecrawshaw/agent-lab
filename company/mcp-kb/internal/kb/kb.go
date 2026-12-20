// Package kb is a tiny searchable knowledge base over a directory of Markdown
// files: the company handbook that the internal agents cite.
//
// It stands in for whatever your company actually uses (Confluence, Notion,
// Google Drive, a docs site). The point is the shape: an MCP server inside the
// cluster that agents reach with no credentials of their own, so the people,
// finance, IT and marketing agents work out of the box.
//
// A page can be restricted to groups with a front matter block at the very
// top of the file:
//
//	---
//	groups: [people-ops]
//	---
//
// Every lookup takes a Viewer. A restricted page is visible only to a viewer
// in one of its groups; to everyone else it does not exist.
package kb

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// Page is one Markdown document.
type Page struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	// Summary is the first paragraph after the title.
	Summary string `json:"summary,omitempty"`
	// Body is the page text with any front matter removed.
	Body string `json:"-"`
	// Groups restricts the page to viewers in at least one of these groups.
	// Empty means every viewer, signed in or not, may read it.
	Groups []string `json:"-"`
}

// Viewer is the caller a lookup is made for. The zero Viewer is an anonymous
// caller, who sees only unrestricted pages.
type Viewer struct {
	Authenticated bool
	Subject       string
	Email         string
	Groups        []string
}

// Anonymous is the viewer of a request that carried no token.
var Anonymous = Viewer{}

// Hit is one search result.
type Hit struct {
	Path    string  `json:"path"`
	Title   string  `json:"title"`
	Score   float64 `json:"score"`
	Snippet string  `json:"snippet"`
	// Line is the 1-based line of the snippet, for citations.
	Line int `json:"line"`
}

// KB holds the loaded pages.
type KB struct {
	pages map[string]*Page
	order []string
}

// Load reads every *.md file directly inside dir. ConfigMap mounts add
// "..data" symlinks and hidden entries; those are skipped.
func Load(dir string) (*KB, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	k := &KB{pages: map[string]*Page{}}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".md") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		k.add(name, string(raw))
	}
	if len(k.pages) == 0 {
		return nil, fmt.Errorf("no .md files in %s", dir)
	}
	sort.Strings(k.order)
	return k, nil
}

// FromMap builds a KB from path -> content (tests and embedding).
func FromMap(files map[string]string) *KB {
	k := &KB{pages: map[string]*Page{}}
	for p, c := range files {
		k.add(p, c)
	}
	sort.Strings(k.order)
	return k
}

func (k *KB) add(path, raw string) {
	groups, body := frontMatter(raw)
	title, summary := headline(body)
	if title == "" {
		title = strings.TrimSuffix(path, ".md")
	}
	k.pages[path] = &Page{Path: path, Title: title, Summary: summary, Body: body, Groups: groups}
	k.order = append(k.order, path)
}

// Len is the number of loaded pages, restricted ones included.
func (k *KB) Len() int { return len(k.order) }

// Restricted is the number of loaded pages that carry groups.
func (k *KB) Restricted() int {
	n := 0
	for _, p := range k.pages {
		if len(p.Groups) > 0 {
			n++
		}
	}
	return n
}

// visible reports whether v may see p: a page without groups is open to
// everyone; otherwise v needs at least one of the page's groups.
func (k *KB) visible(p *Page, v Viewer) bool {
	if len(p.Groups) == 0 {
		return true
	}
	for _, want := range p.Groups {
		for _, have := range v.Groups {
			if have == want {
				return true
			}
		}
	}
	return false
}

// List returns every page v may see, without its body.
func (k *KB) List(v Viewer) []Page {
	out := make([]Page, 0, len(k.order))
	for _, path := range k.order {
		p := k.pages[path]
		if !k.visible(p, v) {
			continue
		}
		pg := *p
		pg.Body = ""
		out = append(out, pg)
	}
	return out
}

// Read returns one page by path. Only loaded pages can be read, so a path
// can never escape the handbook directory. A page v may not see is reported
// exactly like a missing one, so its existence does not leak.
func (k *KB) Read(v Viewer, path string) (*Page, bool) {
	path = strings.TrimPrefix(strings.TrimSpace(path), "/")
	if !strings.HasSuffix(path, ".md") {
		path += ".md"
	}
	p, ok := k.pages[path]
	if !ok || !k.visible(p, v) {
		return nil, false
	}
	return p, true
}

// Search ranks the pages v may see by how often the query terms appear,
// weighting the title, and returns the best line of each page as a snippet.
func (k *KB) Search(v Viewer, query string, limit int) []Hit {
	terms := tokens(query)
	if len(terms) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 5
	}
	var hits []Hit
	for _, path := range k.order {
		p := k.pages[path]
		if !k.visible(p, v) {
			continue
		}
		titleToks := tokens(p.Title)
		score := 0.0
		for _, t := range terms {
			for _, tt := range titleToks {
				if tt == t {
					score += 3
				}
			}
		}
		bestLine, bestScore, lineNo := "", 0.0, 0
		sc := bufio.NewScanner(strings.NewReader(p.Body))
		n := 0
		for sc.Scan() {
			n++
			line := sc.Text()
			ls := 0.0
			for _, lt := range tokens(line) {
				for _, t := range terms {
					if lt == t {
						ls++
					}
				}
			}
			score += ls
			if ls > bestScore {
				bestScore, bestLine, lineNo = ls, strings.TrimSpace(line), n
			}
		}
		if score == 0 {
			continue
		}
		if bestLine == "" {
			bestLine, lineNo = p.Summary, 1
		}
		hits = append(hits, Hit{Path: path, Title: p.Title, Score: score, Snippet: bestLine, Line: lineNo})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// frontMatter splits an optional front matter block off the top of a page
// and returns the groups it names and the rest of the page. The block starts
// with a "---" line on the first line of the file and ends at the next "---"
// line. Only the groups key is read; it takes a flow list (groups: [a, b]), a
// block list (groups: then "- a" lines) or a single name (groups: a). A page
// whose first line is not "---", or whose block never closes, has no front
// matter and is returned unchanged.
func frontMatter(raw string) (groups []string, body string) {
	text := strings.TrimPrefix(raw, "\ufeff")
	lines := strings.SplitAfter(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, raw
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, raw
	}
	inGroups := false
	for _, line := range lines[1:end] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if inGroups && strings.HasPrefix(trimmed, "- ") {
			groups = appendGroup(groups, strings.TrimPrefix(trimmed, "- "))
			continue
		}
		inGroups = false
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(key) != "groups" {
			continue
		}
		value = strings.TrimSpace(value)
		switch {
		case value == "":
			inGroups = true
		case strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]"):
			for _, g := range strings.Split(value[1:len(value)-1], ",") {
				groups = appendGroup(groups, g)
			}
		default:
			groups = appendGroup(groups, value)
		}
	}
	body = strings.TrimLeft(strings.Join(lines[end+1:], ""), "\r\n")
	return groups, body
}

// appendGroup adds one group name, without quotes or a leading slash (the
// form Keycloak uses when full group paths are on), skipping empty names.
func appendGroup(groups []string, g string) []string {
	g = strings.Trim(strings.TrimSpace(g), `"'`)
	g = strings.TrimPrefix(g, "/")
	if g == "" {
		return groups
	}
	return append(groups, g)
}

func headline(body string) (title, summary string) {
	var para []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case title == "" && strings.HasPrefix(trimmed, "# "):
			title = strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		case title != "" && trimmed == "" && len(para) > 0:
			return title, strings.Join(para, " ")
		case title != "" && trimmed != "" && !strings.HasPrefix(trimmed, "#"):
			para = append(para, trimmed)
		}
	}
	return title, strings.Join(para, " ")
}

var stop = map[string]bool{"the": true, "a": true, "an": true, "and": true, "or": true, "of": true, "to": true, "in": true,
	"is": true, "for": true, "on": true, "do": true, "i": true, "my": true, "how": true, "what": true, "can": true, "we": true}

func tokens(s string) []string {
	f := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	out := f[:0]
	for _, w := range f {
		if !stop[w] {
			out = append(out, stem(w))
		}
	}
	return out
}

// stem drops a plural "s" so "expenses" finds "expense".
func stem(w string) string {
	if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
		return w[:len(w)-1]
	}
	return w
}
