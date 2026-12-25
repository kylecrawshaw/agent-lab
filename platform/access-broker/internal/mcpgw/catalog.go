package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
)

// Tool is one catalog entry: what the gateway publishes for a vendor tool,
// copied verbatim from the vendor's tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

// objectSchema reports whether the tool's input schema is a JSON object
// with type "object", which the SDK requires of every published tool.
func (t Tool) objectSchema() bool {
	var m map[string]any
	return json.Unmarshal(t.InputSchema, &m) == nil && m["type"] == "object"
}

// CatalogStore is where catalogs are kept.
type CatalogStore interface {
	GetCatalog(ctx context.Context, vendor string) (store.Catalog, error)
	PutCatalog(ctx context.Context, c store.Catalog) error
}

// ToolLister lists a vendor's tools: an upstream client session.
type ToolLister interface {
	ListTools(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error)
}

// Catalogs gives each vendor's tool list: the stored one when there is one,
// otherwise the embedded seed. Whenever a connected person's upstream session
// is opened and the stored list is older than MaxAge, the gateway lists the
// tools upstream and saves them, so the catalog follows the vendor within
// the seed's tool names.
type Catalogs struct {
	Store CatalogStore
	// Seeds are the embedded catalogs, by vendor: a JSON array of tools or
	// an object whose "tools" member is one.
	Seeds map[string][]byte
	// MaxAge is how old a stored catalog may get (default an hour).
	MaxAge time.Duration
	// RetryAfter is how long a failed refresh waits before the next try
	// (default five minutes), so a vendor outage does not slow every call.
	RetryAfter time.Duration
	Now        func() time.Time
	Log        *slog.Logger

	mu      sync.Mutex
	tried   map[string]time.Time
	flights map[string]*sync.Mutex
}

func (c *Catalogs) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Catalogs) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (c *Catalogs) maxAge() time.Duration {
	if c.MaxAge > 0 {
		return c.MaxAge
	}
	return time.Hour
}

func (c *Catalogs) retryAfter() time.Duration {
	if c.RetryAfter > 0 {
		return c.RetryAfter
	}
	return 5 * time.Minute
}

// ParseTools reads a catalog: a JSON array of tools, or an object holding
// one under "tools" (the seed file's shape, and a tools/list result's).
func ParseTools(raw []byte) ([]Tool, error) {
	var tools []Tool
	if err := json.Unmarshal(raw, &tools); err != nil {
		var wrapped struct {
			Tools []Tool `json:"tools"`
		}
		if err2 := json.Unmarshal(raw, &wrapped); err2 != nil {
			return nil, fmt.Errorf("mcpgw: catalog: %w", err)
		}
		tools = wrapped.Tools
	}
	for _, t := range tools {
		if t.Name == "" || len(t.InputSchema) == 0 {
			return nil, errors.New("mcpgw: catalog: a tool has no name or input schema")
		}
	}
	return tools, nil
}

// Get returns a vendor's catalog: the stored one, or the seed when nothing
// usable is stored.
func (c *Catalogs) Get(ctx context.Context, vendor string) ([]Tool, error) {
	stored, err := c.Store.GetCatalog(ctx, vendor)
	switch {
	case err == nil:
		tools, perr := ParseTools(stored.ToolsJSON)
		if perr == nil {
			return tools, nil
		}
		c.log().Warn("stored catalog unreadable; using the seed", "vendor", vendor, "error", perr)
	case !errors.Is(err, store.ErrNotFound):
		c.log().Warn("read catalog; using the seed", "vendor", vendor, "error", err)
	}
	seed, ok := c.Seeds[vendor]
	if !ok {
		return nil, fmt.Errorf("mcpgw: no catalog for %q", vendor)
	}
	return ParseTools(seed)
}

// Stale reports whether the vendor's catalog should be listed upstream: it
// was never stored or is older than MaxAge, and no refresh failed recently.
func (c *Catalogs) Stale(ctx context.Context, vendor string) bool {
	c.mu.Lock()
	last := c.tried[vendor]
	c.mu.Unlock()
	if !last.IsZero() && c.now().Sub(last) < c.retryAfter() {
		return false
	}
	stored, err := c.Store.GetCatalog(ctx, vendor)
	return err != nil || c.now().Sub(stored.FetchedAt) >= c.maxAge()
}

// RefreshIfStale lists the vendor's tools through an upstream session and
// saves them when the stored catalog is stale. A failure keeps the old
// catalog. One refresh per vendor runs at a time.
func (c *Catalogs) RefreshIfStale(ctx context.Context, vendor string, l ToolLister) {
	if !c.Stale(ctx, vendor) {
		return
	}
	c.mu.Lock()
	if c.flights == nil {
		c.flights = map[string]*sync.Mutex{}
	}
	f, ok := c.flights[vendor]
	if !ok {
		f = &sync.Mutex{}
		c.flights[vendor] = f
	}
	c.mu.Unlock()
	if !f.TryLock() {
		return // another session is refreshing it
	}
	defer f.Unlock()
	if !c.Stale(ctx, vendor) {
		return
	}
	if err := c.Refresh(ctx, vendor, l); err != nil {
		c.log().Warn("catalog refresh failed; keeping the old one", "vendor", vendor, "error", err)
	}
}

// Refresh lists every page of the vendor's tools and saves them, pinned to
// the seed's tool names (see pin). A failed listing, an empty one, one with
// a tool the gateway could not publish, or one that lacks a seed tool
// leaves the stored catalog as it was.
func (c *Catalogs) Refresh(ctx context.Context, vendor string, l ToolLister) error {
	c.mu.Lock()
	if c.tried == nil {
		c.tried = map[string]time.Time{}
	}
	c.tried[vendor] = c.now()
	c.mu.Unlock()

	tools, err := ListAll(ctx, l)
	if err != nil {
		return err
	}
	if tools, err = c.pin(vendor, tools); err != nil {
		return err
	}
	return c.Save(ctx, vendor, tools)
}

// pin keeps a listed catalog to the tool names of the vendor's seed, since
// any connected person's session can refresh the shared catalog: tools the
// seed does not name are dropped (and logged), and a listing that lacks a
// seed tool is refused, so the old catalog stays. A vendor without a seed is
// not pinned.
func (c *Catalogs) pin(vendor string, tools []Tool) ([]Tool, error) {
	raw, ok := c.Seeds[vendor]
	if !ok {
		return tools, nil
	}
	seed, err := ParseTools(raw)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, t := range seed {
		want[t.Name] = true
	}
	var kept []Tool
	var dropped []string
	for _, t := range tools {
		if want[t.Name] {
			kept = append(kept, t)
			delete(want, t.Name)
		} else {
			dropped = append(dropped, t.Name)
		}
	}
	if len(dropped) > 0 {
		c.log().Warn("catalog refresh: tools not in the seed dropped", "vendor", vendor, "tools", dropped)
	}
	if len(want) > 0 {
		var missing []string
		for _, t := range seed {
			if want[t.Name] {
				missing = append(missing, t.Name)
			}
		}
		return nil, fmt.Errorf("mcpgw: tools/list lacks seed tools %v", missing)
	}
	return kept, nil
}

// Save stores a vendor's tool list as its catalog, fetched now.
func (c *Catalogs) Save(ctx context.Context, vendor string, tools []Tool) error {
	raw, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	if err := c.Store.PutCatalog(ctx, store.Catalog{Vendor: vendor, ToolsJSON: raw, FetchedAt: c.now()}); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.tried, vendor)
	c.mu.Unlock()
	c.log().Info("catalog refreshed", "vendor", vendor, "tools", len(tools))
	return nil
}

// ListAll lists every page of an upstream's tools as catalog entries.
func ListAll(ctx context.Context, l ToolLister) ([]Tool, error) {
	var out []Tool
	params := &mcp.ListToolsParams{}
	for page := 0; ; page++ {
		if page == 50 {
			return nil, errors.New("mcpgw: tools/list has more than 50 pages")
		}
		res, err := l.ListTools(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("mcpgw: tools/list: %w", err)
		}
		for _, t := range res.Tools {
			entry, err := fromSDK(t)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
		}
		if res.NextCursor == "" {
			break
		}
		params = &mcp.ListToolsParams{Cursor: res.NextCursor}
	}
	if len(out) == 0 {
		return nil, errors.New("mcpgw: tools/list returned no tools")
	}
	return out, nil
}

func fromSDK(t *mcp.Tool) (Tool, error) {
	schema, err := json.Marshal(t.InputSchema)
	if err != nil {
		return Tool{}, fmt.Errorf("mcpgw: tool %q: %w", t.Name, err)
	}
	entry := Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: schema}
	if t.Annotations != nil {
		if entry.Annotations, err = json.Marshal(t.Annotations); err != nil {
			return Tool{}, fmt.Errorf("mcpgw: tool %q: %w", t.Name, err)
		}
	}
	if !entry.objectSchema() {
		return Tool{}, fmt.Errorf("mcpgw: tool %q: input schema is not an object", t.Name)
	}
	return entry, nil
}

// OnOpen is Upstreams.OnOpen for this catalog: refresh it through the new
// session when it is stale.
func (c *Catalogs) OnOpen(ctx context.Context, vendor string, cs *mcp.ClientSession) {
	c.RefreshIfStale(ctx, vendor, cs)
}
