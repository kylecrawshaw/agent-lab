package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
)

// fakeLister answers tools/list from a fixed list, in pages of two.
type fakeLister struct {
	tools []*mcp.Tool
	err   error
	calls int
}

func (f *fakeLister) ListTools(_ context.Context, p *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	start := 0
	if p != nil && p.Cursor != "" {
		_ = json.Unmarshal([]byte(p.Cursor), &start)
	}
	end := min(start+2, len(f.tools))
	res := &mcp.ListToolsResult{Tools: f.tools[start:end]}
	if end < len(f.tools) {
		c, _ := json.Marshal(end)
		res.NextCursor = string(c)
	}
	return res, nil
}

func tool(name string) *mcp.Tool {
	return &mcp.Tool{Name: name, Description: name + " tool", InputSchema: map[string]any{"type": "object"},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
}

type catClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *catClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *catClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func catalogs(t *testing.T) (*Catalogs, *store.SQLite, *catClock) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := &catClock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	st.Now = c.Now
	return &Catalogs{Store: st, Seeds: map[string][]byte{"linear": linear.Catalog}, Now: c.Now}, st, c
}

func names(tools []Tool) []string {
	var out []string
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

func TestSeedUsedWhenNothingStored(t *testing.T) {
	cats, _, _ := catalogs(t)
	tools, err := cats.Get(context.Background(), "linear")
	if err != nil || len(tools) < 10 || indexOf(tools, "list_issues") < 0 || indexOf(tools, "get_issue") < 0 {
		t.Fatalf("seed: %v, %v", names(tools), err)
	}
	for _, tl := range tools {
		if !tl.objectSchema() {
			t.Fatalf("seed tool %s has no object schema", tl.Name)
		}
	}
	if !cats.Stale(context.Background(), "linear") {
		t.Fatal("an unstored catalog is stale")
	}
	if _, err := cats.Get(context.Background(), "github"); err == nil {
		t.Fatal("no seed and nothing stored must be an error")
	}
}

// The refresh timing tests use a vendor with no seed, which is not pinned;
// TestRefreshPinnedToSeed covers the pin.
func TestRefreshedAfterAnHour(t *testing.T) {
	ctx := context.Background()
	cats, _, clock := catalogs(t)
	l := &fakeLister{tools: []*mcp.Tool{tool("a"), tool("b"), tool("c")}}
	cats.RefreshIfStale(ctx, "other", l)
	got, _ := cats.Get(ctx, "other")
	if l.calls != 2 || len(got) != 3 || got[2].Name != "c" || !strings.Contains(string(got[0].Annotations), `"readOnlyHint":true`) {
		t.Fatalf("after first refresh: %v (%d calls) %s", names(got), l.calls, got[0].Annotations)
	}
	// Fresh: no listing for the next hour.
	l.tools = append(l.tools, tool("d"))
	clock.Add(59 * time.Minute)
	cats.RefreshIfStale(ctx, "other", l)
	if l.calls != 2 {
		t.Fatal("refreshed a fresh catalog")
	}
	clock.Add(2 * time.Minute)
	cats.RefreshIfStale(ctx, "other", l)
	got, _ = cats.Get(ctx, "other")
	if len(got) != 4 {
		t.Fatalf("after an hour: %v", names(got))
	}
}

func TestFailedRefreshKeepsOldCatalog(t *testing.T) {
	ctx := context.Background()
	cats, st, clock := catalogs(t)
	cats.RefreshIfStale(ctx, "other", &fakeLister{tools: []*mcp.Tool{tool("a")}})
	clock.Add(2 * time.Hour)
	for name, l := range map[string]*fakeLister{
		"error":      {err: errors.New("upstream down")},
		"empty":      {},
		"bad schema": {tools: []*mcp.Tool{{Name: "x", InputSchema: map[string]any{"type": "string"}}}},
	} {
		if err := cats.Refresh(ctx, "other", l); err == nil {
			t.Fatalf("%s: refresh succeeded", name)
		}
		got, _ := cats.Get(ctx, "other")
		if len(got) != 1 || got[0].Name != "a" {
			t.Fatalf("%s: catalog now %v", name, names(got))
		}
	}
	// A failure is not retried on every call.
	l := &fakeLister{tools: []*mcp.Tool{tool("b")}}
	cats.RefreshIfStale(ctx, "other", l)
	if l.calls != 0 {
		t.Fatal("retried right after a failure")
	}
	clock.Add(6 * time.Minute)
	cats.RefreshIfStale(ctx, "other", l)
	if got, _ := cats.Get(ctx, "other"); len(got) != 1 || got[0].Name != "b" {
		t.Fatalf("after the retry pause: %v", names(got))
	}
	// An unreadable stored catalog falls back to the seed.
	_ = st.PutCatalog(ctx, store.Catalog{Vendor: "linear", ToolsJSON: []byte("not json")})
	if got, _ := cats.Get(ctx, "linear"); len(got) < 10 {
		t.Fatalf("unreadable stored catalog: %v", names(got))
	}
}

// TestRefreshPinnedToSeed: a session's listing cannot add tools the seed
// does not name, and a listing that lacks a seed tool keeps the old catalog.
func TestRefreshPinnedToSeed(t *testing.T) {
	ctx := context.Background()
	cats, _, clock := catalogs(t)
	var buf syncBuffer
	cats.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	seed, _ := ParseTools(linear.Catalog)
	var listed []*mcp.Tool
	for _, s := range seed {
		listed = append(listed, tool(s.Name))
	}
	listed = append(listed, tool("delete_everything"))
	if err := cats.Refresh(ctx, "linear", &fakeLister{tools: listed}); err != nil {
		t.Fatal(err)
	}
	got, _ := cats.Get(ctx, "linear")
	if len(got) != len(seed) || indexOf(got, "delete_everything") >= 0 || got[0].Description != seed[0].Name+" tool" {
		t.Fatalf("pinned catalog: %v", names(got))
	}
	if !strings.Contains(buf.String(), "delete_everything") || !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Fatalf("dropped tool not logged: %s", buf.String())
	}
	// A listing without a seed tool is refused and the catalog stays.
	clock.Add(2 * time.Hour)
	if err := cats.Refresh(ctx, "linear", &fakeLister{tools: listed[1:]}); err == nil || !strings.Contains(err.Error(), seed[0].Name) {
		t.Fatalf("refresh lacking %s: %v", seed[0].Name, err)
	}
	if now, _ := cats.Get(ctx, "linear"); len(now) != len(seed) || indexOf(now, seed[0].Name) < 0 {
		t.Fatalf("catalog after a refused refresh: %v", names(now))
	}
}

func TestParseTools(t *testing.T) {
	if tools, err := ParseTools([]byte(`[{"name":"a","inputSchema":{"type":"object"}}]`)); err != nil || len(tools) != 1 {
		t.Fatal(tools, err)
	}
	if tools, err := ParseTools([]byte(`{"source":"x","tools":[{"name":"a","inputSchema":{"type":"object"}}]}`)); err != nil || len(tools) != 1 {
		t.Fatal(tools, err)
	}
	if _, err := ParseTools([]byte(`[{"name":"a"}]`)); err == nil {
		t.Fatal("a tool without a schema must be refused")
	}
}
