// company-kb serves the company handbook to agents over MCP (streamable HTTP).
//
// Tools:
//
//	list_handbook        every page with its title and one-line summary
//	search_handbook      ranked matches with the best line, for citations
//	read_handbook_page   the full text of one page
//
// With --oidc-issuer and --oidc-jwks-url set, every /mcp request must carry a
// valid bearer token, and pages with groups in their front matter are shown
// only to callers in one of those groups. Without them the server runs open,
// as an anonymous caller who sees only unrestricted pages.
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

	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/authn"
	"github.com/kylecrawshaw/agent-lab/company/mcp-kb/internal/kb"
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

// NewServer registers the handbook tools on an MCP server that answers for
// one viewer: every lookup is filtered by what v may see.
func NewServer(k *kb.KB, v kb.Viewer) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "company-kb", Version: "0.2.0"}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_handbook",
		Description: "List every page of the company handbook (policies, benefits, IT help, brand and product facts) with a one-line summary.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listOut, error) {
		logCall(ctx, v, "list_handbook")
		return nil, listOut{Pages: k.List(v)}, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_handbook",
		Description: "Search the company handbook. Returns matching pages with the most relevant line and its line number, so answers can cite the source.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
		logCall(ctx, v, "search_handbook")
		return nil, searchOut{Hits: k.Search(v, in.Query, in.Limit)}, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_handbook_page",
		Description: "Read one handbook page in full by its path.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, readOut, error) {
		logCall(ctx, v, "read_handbook_page")
		p, ok := k.Read(v, in.Path)
		if !ok {
			return nil, readOut{}, fmt.Errorf("no handbook page %q; call list_handbook for the paths", in.Path)
		}
		return nil, readOut{Path: p.Path, Title: p.Title, Content: p.Body}, nil
	})
	return s
}

// logCall writes one line per tool call: who (the token's subject, empty for
// an anonymous caller) and which tool. Never the token.
func logCall(ctx context.Context, v kb.Viewer, tool string) {
	slog.Default().InfoContext(ctx, "tool call", "tool", tool, "sub", v.Subject, "authenticated", v.Authenticated)
}

// Handler serves the handbook over stateless streamable HTTP. With a nil
// verifier every request is answered for an anonymous viewer. With one, the
// verifier's middleware refuses requests without a valid token, and each
// request gets its own server, closed over the viewer from its token; a
// stateless server handles the whole request (tool call included) within it.
func Handler(k *kb.KB, v *authn.Verifier) http.Handler {
	opts := &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}
	if v == nil {
		anonymous := NewServer(k, kb.Anonymous)
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return anonymous }, opts)
	}
	return authn.Middleware(v, mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		viewer, _ := authn.FromContext(r.Context())
		return NewServer(k, viewer)
	}, opts))
}

func main() {
	dir := flag.String("handbook", "/handbook", "directory of Markdown pages")
	listen := flag.String("listen", ":8080", "HTTP listen address")
	issuer := flag.String("oidc-issuer", "", "token issuer (iss) to require, e.g. http://localhost:8094/realms/acme; empty turns token checks off")
	jwksURL := flag.String("oidc-jwks-url", "", "URL of the issuer's signing keys (JWKS); required with --oidc-issuer")
	audience := flag.String("oidc-audience", "company-kb", "audience (aud) a token must carry")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	k, err := kb.Load(*dir)
	if err != nil {
		log.Error("load handbook", "error", err)
		os.Exit(1)
	}

	var verifier *authn.Verifier
	switch {
	case *issuer == "" && *jwksURL == "":
		log.Info("token checks off: every caller is anonymous and sees only unrestricted pages")
	case *issuer == "" || *jwksURL == "":
		log.Error("--oidc-issuer and --oidc-jwks-url go together")
		os.Exit(2)
	default:
		verifier, err = authn.New(context.Background(), *issuer, *jwksURL, *audience)
		if err != nil {
			log.Error("token verifier", "error", err)
			os.Exit(1)
		}
		verifier.Log = log
		log.Info("token checks on", "issuer", *issuer, "jwks", *jwksURL, "audience", *audience)
	}

	mux := http.NewServeMux()
	// Stateless: any replica can answer any request, and a restart drops nothing.
	mux.Handle("/mcp", Handler(k, verifier))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	log.Info("company-kb listening", "addr", *listen, "pages", k.Len(), "restricted", k.Restricted())
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("http server", "error", err)
		os.Exit(1)
	}
}
