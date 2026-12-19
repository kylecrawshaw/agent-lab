// company-kb serves the company handbook to agents over MCP (streamable HTTP).
//
// Tools:
//
//	list_handbook        every page with its title and one-line summary
//	search_handbook      ranked matches with the best line, for citations
//	read_handbook_page   the full text of one page
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/inference/company/mcp-kb/internal/kb"
)

type searchIn struct {
	Query string `json:"query" jsonschema:"words to look for, e.g. 'parental leave' or 'hotel limit'"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum results (default 5)"`
}

type searchOut struct {
	Hits []kb.Hit `json:"hits"`
}

type readIn struct {
	Path string `json:"path" jsonschema:"page path from list_handbook or search_handbook, e.g. 'expense-policy.md'"`
}

type readOut struct {
	Path    string `json:"path"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

type listOut struct {
	Pages []kb.Page `json:"pages"`
}

// NewServer registers the handbook tools on an MCP server.
func NewServer(k *kb.KB) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "company-kb", Version: "0.1.0"}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_handbook",
		Description: "List every page of the company handbook (policies, benefits, IT help, brand and product facts) with a one-line summary.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listOut, error) {
		return nil, listOut{Pages: k.List()}, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_handbook",
		Description: "Search the company handbook. Returns matching pages with the most relevant line and its line number, so answers can cite the source.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
		return nil, searchOut{Hits: k.Search(in.Query, in.Limit)}, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_handbook_page",
		Description: "Read one handbook page in full by its path.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, readOut, error) {
		p, ok := k.Read(in.Path)
		if !ok {
			return nil, readOut{}, fmt.Errorf("no handbook page %q; call list_handbook for the paths", in.Path)
		}
		return nil, readOut{Path: p.Path, Title: p.Title, Content: p.Body}, nil
	})
	return s
}

func main() {
	dir := flag.String("handbook", "/handbook", "directory of Markdown pages")
	listen := flag.String("listen", ":8080", "HTTP listen address")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	k, err := kb.Load(*dir)
	if err != nil {
		log.Error("load handbook", "error", err)
		os.Exit(1)
	}
	server := NewServer(k)
	mux := http.NewServeMux()
	// Stateless: any replica can answer any request, and a restart drops nothing.
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	log.Info("company-kb listening", "addr", *listen, "pages", len(k.List()))
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("http server", "error", err)
		os.Exit(1)
	}
}
