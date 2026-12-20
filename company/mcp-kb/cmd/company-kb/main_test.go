package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/authn"
	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/authn/authntest"
	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/kb"
)

func handbookDir(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "handbook")
}

// TestMCPRoundTrip talks to the server with the SDK's own streamable HTTP
// client, the same transport kagent uses for a RemoteMCPServer.
func TestMCPRoundTrip(t *testing.T) {
	k, err := kb.Load(handbookDir(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(k, nil))
	defer srv.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "list_handbook,read_handbook_page,search_handbook" {
		t.Errorf("tools = %v", names)
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_handbook", Arguments: map[string]any{"query": "hotel limit New York"}})
	if err != nil || res.IsError {
		t.Fatalf("search: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out searchOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Hits) == 0 || out.Hits[0].Path != "expense-policy.md" || !strings.Contains(out.Hits[0].Snippet, "$250") {
		t.Errorf("hits = %+v", out.Hits)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_handbook_page", Arguments: map[string]any{"path": "parental-leave"}})
	if err != nil || res.IsError {
		t.Fatalf("read: %v %+v", err, res)
	}
	raw, _ = json.Marshal(res.StructuredContent)
	if !strings.Contains(string(raw), "16 weeks") {
		t.Errorf("read = %s", raw)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_handbook_page", Arguments: map[string]any{"path": "../../etc/passwd"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("expected a tool error for an unknown path")
	}
}

func TestSearchRanking(t *testing.T) {
	k, err := kb.Load(handbookDir(t))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"how many weeks of parental leave": "parental-leave.md",
		"carry over unused PTO days":       "pto-policy.md",
		"lost laptop":                      "it-helpdesk.md",
		"can we say ACME":                  "brand-guidelines.md",
		"expenses receipts":                "expense-policy.md",
	}
	for q, want := range cases {
		hits := k.Search(kb.Anonymous, q, 3)
		if len(hits) == 0 || hits[0].Path != want {
			t.Errorf("%q: top hit = %+v, want %s", q, hits, want)
		}
	}
	if k.Len() < 9 {
		t.Errorf("expected the whole handbook, got %d pages", k.Len())
	}
}

// bearerTransport adds one person's token to every request, the way kagent
// passes the caller's token through to a RemoteMCPServer.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connectAs(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func searchPaths(t *testing.T, cs *mcp.ClientSession, query string) []string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "search_handbook", Arguments: map[string]any{"query": query}})
	if err != nil || res.IsError {
		t.Fatalf("search: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out searchOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, h := range out.Hits {
		paths = append(paths, h.Path)
	}
	return paths
}

const bandsPage = `---
groups: [people-ops]
---
# Compensation bands

Salary bands by level. Sample content.

- Senior Engineer: 180,000 to 220,000 a year.
`

// TestMCPPerCaller runs the server with token checks on and two callers on
// the same stateless endpoint: the same search returns the people-ops page
// for Alice and not for Bob, and a request without a token never reaches a
// tool.
func TestMCPPerCaller(t *testing.T) {
	k := kb.FromMap(map[string]string{
		"compensation-bands.md": bandsPage,
		"pto-policy.md":         "# PTO policy\n\nSenior Engineer and everyone else get 20 days of PTO.\n",
	})
	is := authntest.NewIssuer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v, err := authn.New(ctx, authntest.IssuerURL, is.JWKSURL, "company-kb")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	v.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	srv := httptest.NewServer(Handler(k, v))
	defer srv.Close()

	aliceTok := is.Token(t, authntest.Claims("alice-sub", "alice@acme.example", "people-ops"))
	bobTok := is.Token(t, authntest.Claims("bob-sub", "bob@acme.example", "finance"))
	alice := connectAs(t, srv.URL, aliceTok)
	bob := connectAs(t, srv.URL, bobTok)

	// Interleave the calls so a server shared between requests would show.
	for range 2 {
		if got := strings.Join(searchPaths(t, alice, "Senior Engineer salary band"), ","); got != "compensation-bands.md,pto-policy.md" {
			t.Errorf("alice hits = %s", got)
		}
		if got := strings.Join(searchPaths(t, bob, "Senior Engineer salary band"), ","); got != "pto-policy.md" {
			t.Errorf("bob hits = %s", got)
		}
	}

	res, err := bob.CallTool(ctx, &mcp.CallToolParams{Name: "read_handbook_page", Arguments: map[string]any{"path": "compensation-bands.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("bob read the people-ops page")
	}
	res, err = alice.CallTool(ctx, &mcp.CallToolParams{Name: "read_handbook_page", Arguments: map[string]any{"path": "compensation-bands.md"}})
	if err != nil || res.IsError {
		t.Fatalf("alice read: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(raw), "180,000") || strings.Contains(string(raw), "groups:") {
		t.Errorf("alice read = %s", raw)
	}

	// No bearer, and a bad bearer: HTTP 401 before any MCP handling.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_handbook","arguments":{"query":"salary"}}}`
	for name, auth := range map[string]string{"none": "", "bad": "Bearer " + aliceTok[:len(aliceTok)-4] + "AAAA"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s token: status %d, WWW-Authenticate %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}

	// One line per tool call names the subject and tool; no token anywhere.
	if !strings.Contains(logs.String(), `"tool":"search_handbook","sub":"alice-sub"`) ||
		!strings.Contains(logs.String(), `"tool":"search_handbook","sub":"bob-sub"`) {
		t.Errorf("tool calls not logged with subject:\n%s", logs.String())
	}
	for _, tok := range []string{aliceTok, bobTok} {
		if strings.Contains(logs.String(), tok[strings.LastIndex(tok, ".")+1:]) {
			t.Errorf("token in logs:\n%s", logs.String())
		}
	}
}

// TestMCPAnonymousHidesRestricted checks the real handbook with token checks
// off: whatever pages carry groups, an anonymous caller never sees them.
func TestMCPAnonymousHidesRestricted(t *testing.T) {
	k, err := kb.Load(handbookDir(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(k, nil))
	defer srv.Close()
	cs := connectAs(t, srv.URL, "ignored-when-checks-are-off")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_handbook"})
	if err != nil || res.IsError {
		t.Fatalf("list: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out listOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Pages) != k.Len()-k.Restricted() {
		t.Errorf("anonymous lists %d pages; %d loaded, %d restricted", len(out.Pages), k.Len(), k.Restricted())
	}
}
