package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/inference/company/mcp-kb/internal/kb"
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
	server := NewServer(k)
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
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
		hits := k.Search(q, 3)
		if len(hits) == 0 || hits[0].Path != want {
			t.Errorf("%q: top hit = %+v, want %s", q, hits, want)
		}
	}
	if len(k.List()) < 9 {
		t.Errorf("expected the whole handbook, got %d pages", len(k.List()))
	}
}
