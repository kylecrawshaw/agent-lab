// Package mcpgw is the broker's MCP gateway (step 3): agents call a vendor's
// tools at /mcp/{vendor} with the person's company JWT (kagent's
// tokenPassthrough), and the gateway makes the call upstream with that
// person's own vendor token.
//
// The gateway terminates MCP on both sides instead of relaying bytes: a
// stateless SDK server toward kagent, whose tool list comes from the
// vendor's catalog (so people who have not connected still see the tools),
// and one SDK client session per (person, vendor) toward the vendor. A
// person who has not connected gets a tool result with isError set and a
// fixed message, and a missing row the bot reads after the turn to offer
// Connect.
package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

// Verifier checks a company access token: signature against the IdP's
// keys, issuer, an aud that names the broker, and expiry (idp.Provider).
type Verifier interface {
	VerifyAccess(ctx context.Context, raw secret.Secret) (idp.Claims, error)
}

// Vault is the part of the vault the gateway uses.
type Vault interface {
	TokenSource
	// Invalidate deletes a connection the vendor refused with 401, only
	// while it is still the version whose token was refused.
	Invalidate(ctx context.Context, subject, vendor string, used vault.Version)
}

// Recorder writes what the gateway saw: missing vendors and the audit log.
type Recorder interface {
	RecordMissing(ctx context.Context, subject, vendor string) error
	Audit(ctx context.Context, e store.AuditEntry) error
}

// Gateway serves /mcp/{vendor}. Every field but Log is required.
type Gateway struct {
	Verifier  Verifier
	Vault     Vault
	Catalogs  *Catalogs
	Upstreams *Upstreams
	Missing   Recorder
	Vendors   vendors.Registry
	Log       *slog.Logger
}

func (g *Gateway) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Routes mounts POST /mcp/{vendor} for every vendor. Other methods answer
// 405: the gateway is stateless, so there is no stream to GET and no
// session to DELETE.
func (g *Gateway) Routes(mux *http.ServeMux) {
	for _, name := range g.Vendors.Names() {
		mux.Handle("/mcp/"+name, g.Handler(name))
	}
}

type ctxKey struct{}

// caller is who a request is for, from their verified JWT.
type caller struct {
	Subject string
	Email   string
}

// Handler serves one vendor: the JWT check around a stateless streamable
// HTTP MCP handler whose server is built per request for the caller.
func (g *Gateway) Handler(vendor string) http.Handler {
	v, _ := g.Vendors.Get(vendor)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		who, _ := r.Context().Value(ctxKey{}).(caller)
		return g.server(r.Context(), v, who)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, ok := bearer(r)
		if !ok {
			g.log().Info("mcp request refused", "vendor", vendor, "reason", "no bearer token")
			w.Header().Set("WWW-Authenticate", `Bearer realm="access-broker"`)
			http.Error(w, "bearer token required", http.StatusUnauthorized)
			return
		}
		c, err := g.Verifier.VerifyAccess(r.Context(), raw)
		if err != nil {
			// go-oidc errors name the failed check, never the token.
			g.log().Info("mcp request refused", "vendor", vendor, "reason", err.Error())
			w.Header().Set("WWW-Authenticate", `Bearer realm="access-broker", error="invalid_token"`)
			http.Error(w, "invalid bearer token", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, caller{Subject: c.Subject, Email: c.Email})
		mcpHandler.ServeHTTP(w, r.WithContext(ctx))
	})
}

// bearer returns the token of an "Authorization: Bearer <token>" header.
func bearer(r *http.Request) (secret.Secret, bool) {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	tok = strings.TrimSpace(tok)
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return secret.Secret{}, false
	}
	return secret.New(tok), true
}

// server builds the MCP server for one request: one tool per catalog entry,
// each calling upstream as the caller.
func (g *Gateway) server(ctx context.Context, v vendors.Vendor, who caller) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "access-broker-" + v.Name(), Title: v.DisplayName() + " (as you)", Version: "0.3.0"}, nil)
	tools, err := g.Catalogs.Get(ctx, v.Name())
	if err != nil {
		g.log().Error("no catalog", "vendor", v.Name(), "error", err)
		return s
	}
	for _, t := range tools {
		if !t.objectSchema() {
			g.log().Warn("catalog tool skipped: input schema is not an object", "vendor", v.Name(), "tool", t.Name)
			continue
		}
		tool := &mcp.Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema}
		if len(t.Annotations) > 0 {
			var a mcp.ToolAnnotations
			if json.Unmarshal(t.Annotations, &a) == nil {
				tool.Annotations = &a
			}
		}
		name := t.Name
		s.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return g.call(ctx, who, v, name, req.Params.Arguments)
		})
	}
	return s
}

// call makes one tool call upstream as the caller.
func (g *Gateway) call(ctx context.Context, who caller, v vendors.Vendor, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	start := time.Now()
	outcome := "ok"
	defer func() {
		g.log().Info("mcp call", "vendor", v.Name(), "tool", tool, "subject", who.Subject, "outcome", outcome, "ms", time.Since(start).Milliseconds())
		g.audit(ctx, store.AuditEntry{Subject: who.Subject, Action: store.ActionMCPCall, Vendor: v.Name(), Detail: tool + ": " + outcome})
	}()

	// Ask the vault first: a person who never connected needs no network.
	if _, _, err := g.Vault.TokenVersion(ctx, who.Subject, v.Name()); err != nil {
		if errors.Is(err, vault.ErrNotConnected) {
			outcome = "not_connected"
			g.missing(ctx, who, v)
			return notConnected(v, who.Email), nil
		}
		outcome = "token_unavailable"
		g.log().Warn("vendor token unavailable", "vendor", v.Name(), "subject", who.Subject, "error", err)
		return toolError(v.DisplayName() + " could not be reached just now. Try again in a minute."), nil
	}
	res, err := g.Upstreams.Call(ctx, who.Subject, v.Name(), tool, args)
	var rpc *jsonrpc.Error
	switch {
	case err == nil:
		if res.IsError {
			outcome = "tool_error"
		}
		return res, nil // the vendor's result, unchanged
	case errors.Is(err, ErrUnauthorized):
		outcome = "vendor_401"
		var ue *UnauthorizedError
		var used vault.Version
		if errors.As(err, &ue) {
			used = ue.Version
		}
		g.Vault.Invalidate(ctx, who.Subject, v.Name(), used)
		g.missing(ctx, who, v)
		return notConnected(v, who.Email), nil
	case errors.Is(err, vault.ErrNotConnected):
		outcome = "not_connected"
		g.missing(ctx, who, v)
		return notConnected(v, who.Email), nil
	case errors.As(err, &rpc):
		outcome = "vendor_rpc_error"
		return nil, rpc
	default:
		outcome = "upstream_error"
		g.log().Warn("vendor call failed", "vendor", v.Name(), "tool", tool, "subject", who.Subject, "error", err)
		return toolError(v.DisplayName() + " did not answer. Try again in a minute."), nil
	}
}

func (g *Gateway) missing(ctx context.Context, who caller, v vendors.Vendor) {
	if err := g.Missing.RecordMissing(ctx, who.Subject, v.Name()); err != nil {
		g.log().Error("record missing vendor", "vendor", v.Name(), "subject", who.Subject, "error", err)
	}
}

func (g *Gateway) audit(ctx context.Context, e store.AuditEntry) {
	if err := g.Missing.Audit(context.WithoutCancel(ctx), e); err != nil {
		g.log().Warn("audit write failed", "action", e.Action, "error", err)
	}
}

// notConnected is the answer to a tool call for a person who has not
// connected the vendor. It is built in this one function so that a later
// change can answer with a URL elicitation instead without touching the
// call path.
func notConnected(v vendors.Vendor, email string) *mcp.CallToolResult {
	who := email
	if who == "" {
		who = "you"
	}
	return toolError(v.DisplayName() + " isn't connected for " + who + ". Press Connect " + v.DisplayName() + " in Slack, then run this again.")
}

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
