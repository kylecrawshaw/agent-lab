package vendortest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Call is one tools/call the fake MCP server answered.
type Call struct {
	Account string // whose token it was
	Token   string // the bearer it carried
	Tool    string
	Args    string // raw JSON arguments
}

// MCP is a fake vendor MCP server built from the same SDK: streamable HTTP,
// stateful like Linear's, behind a bearer check against the tokens the fake
// authorization server issued. A missing, unknown, expired or revoked token
// gets HTTP 401. Its tools answer with data that names the account, so a
// test can tell whose token reached it.
type MCP struct {
	srv *Server

	mu          sync.Mutex
	calls       []Call
	initializes int
	extra       []string // extra tool names, to tell a refreshed catalog
}

// ServeMCP mounts the fake MCP server at MCPPath.
func (s *Server) ServeMCP() *MCP {
	m := &MCP{srv: s}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m.server() }, nil)
	s.Handle(MCPPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		account, ok := s.AccountOf(tok)
		if !strings.EqualFold(scheme, "Bearer") || !ok {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.URL+`/.well-known/oauth-protected-resource`+MCPPath+`"`)
			http.Error(w, "invalid_token", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && strings.Contains(peekMethod(r), `"initialize"`) {
			m.mu.Lock()
			m.initializes++
			m.mu.Unlock()
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey{}, [2]string{account, tok})))
	}))
	return m
}

type tokenKey struct{}

// peekMethod reads the JSON-RPC method and puts the body back.
func peekMethod(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	var msg struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &msg)
	return `"` + msg.Method + `"`
}

// AddTool adds a tool name to the fake's list (to tell a refreshed catalog).
func (m *MCP) AddTool(name string) { m.mu.Lock(); m.extra = append(m.extra, name); m.mu.Unlock() }

// Calls lists the tools/calls answered.
func (m *MCP) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// Initializes counts initialize requests (one per upstream session).
func (m *MCP) Initializes() int { m.mu.Lock(); defer m.mu.Unlock(); return m.initializes }

func (m *MCP) record(ctx context.Context, tool string, args json.RawMessage) string {
	who, _ := ctx.Value(tokenKey{}).([2]string)
	m.mu.Lock()
	m.calls = append(m.calls, Call{Account: who[0], Token: who[1], Tool: tool, Args: string(args)})
	m.mu.Unlock()
	return who[0]
}

var objectSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"number"}},"additionalProperties":false}`)

func (m *MCP) server() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "fake-linear", Version: "1.0.0"}, nil)
	s.AddTool(&mcp.Tool{Name: "list_issues", Description: "List issues in the user's Linear workspace", InputSchema: objectSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			account := m.record(ctx, "list_issues", req.Params.Arguments)
			issues := []map[string]any{{"identifier": strings.ToUpper(account[:min(3, len(account))]) + "-1", "title": "Mobile login for " + account, "assignee": account}}
			text, _ := json.Marshal(map[string]any{"issues": issues})
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: string(text)}},
				StructuredContent: map[string]any{"issues": issues},
				Meta:              mcp.Meta{"linear/account": account},
			}, nil
		})
	s.AddTool(&mcp.Tool{Name: "get_issue", Description: "Retrieve an issue", InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			m.record(ctx, "get_issue", req.Params.Arguments)
			var in struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params.Arguments, &in)
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Entity not found: Issue %s", in.ID)}}}, nil
		})
	m.mu.Lock()
	extra := append([]string(nil), m.extra...)
	m.mu.Unlock()
	for _, name := range extra {
		s.AddTool(&mcp.Tool{Name: name, Description: "added later", InputSchema: objectSchema},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
	}
	return s
}
