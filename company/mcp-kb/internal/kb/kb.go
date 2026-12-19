// Package kb is a tiny searchable knowledge base over a directory of Markdown
// files: the company handbook that the internal agents cite.
//
// It stands in for whatever your company actually uses (Confluence, Notion,
// Google Drive, a docs site). The point is the shape: an MCP server inside the
// cluster that agents reach with no credentials of their own, so the people,
// finance, IT and marketing agents work out of the box.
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
	Body    string `json:"-"`
}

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

func (k *KB) add(path, body string) {
	title, summary := headline(body)
	if title == "" {
		title = strings.TrimSuffix(path, ".md")
	}
	k.pages[path] = &Page{Path: path, Title: title, Summary: summary, Body: body}
	k.order = append(k.order, path)
}

// List returns every page without its body.
func (k *KB) List() []Page {
	out := make([]Page, 0, len(k.order))
	for _, p := range k.order {
		pg := *k.pages[p]
		pg.Body = ""
		out = append(out, pg)
	}
	return out
}

// Read returns one page by path. Only loaded pages can be read, so a path
// can never escape the handbook directory.
func (k *KB) Read(path string) (*Page, bool) {
	path = strings.TrimPrefix(strings.TrimSpace(path), "/")
	if !strings.HasSuffix(path, ".md") {
		path += ".md"
	}
	p, ok := k.pages[path]
	return p, ok
}

// Search ranks pages by how often the query terms appear, weighting the title,
// and returns the best line of each page as a snippet.
func (k *KB) Search(query string, limit int) []Hit {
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
