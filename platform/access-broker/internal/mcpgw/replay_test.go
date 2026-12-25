package mcpgw

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
)

const replayDir = "testdata/linear_replay"

func readReplay(t *testing.T, name string) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(replayDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// replayServer answers MCP JSON-RPC from recorded result bodies, the way
// Linear's endpoint does: a stateful session with Mcp-Session-Id, no
// server/discover, plain JSON answers.
type replayServer struct {
	t        *testing.T
	mu       sync.Mutex
	sessions int
	auth     []string
}

func (s *replayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	s.mu.Unlock()
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.Method != "initialize" && !strings.HasPrefix(req.Method, "notifications/") && r.Header.Get("Mcp-Session-Id") != "replay-session" {
		http.Error(w, "missing session", http.StatusBadRequest)
		return
	}
	var result json.RawMessage
	switch req.Method {
	case "initialize":
		s.mu.Lock()
		s.sessions++
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", "replay-session")
		result = readReplay(s.t, "initialize.json")
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/list":
		result = readReplay(s.t, "tools_list.json")
	case "tools/call":
		result = readReplay(s.t, "tools_call_"+req.Params.Name+".json")
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
			"error": map[string]any{"code": -32601, "message": "Method not found: " + req.Method}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

// replayVendor points at the replay server; it needs no OAuth here.
type replayVendor struct{ url string }

func (replayVendor) Name() string                                  { return "linear" }
func (replayVendor) DisplayName() string                           { return "Linear" }
func (v replayVendor) MCPURL() string                              { return v.url }
func (replayVendor) Scopes() []string                              { return []string{"read"} }
func (replayVendor) OAuth(context.Context) (*oauth2.Config, error) { return &oauth2.Config{}, nil }
func (replayVendor) Revoke(context.Context, secret.Secret) error   { return vendors.ErrRevokeUnsupported }

// fixedVault hands out one token for everyone.
type fixedVault struct{}

func (fixedVault) TokenVersion(context.Context, string, string) (secret.Secret, vault.Version, error) {
	return secret.New("lin_replay_token"), vault.Version("v1"), nil
}
func (fixedVault) Invalidate(context.Context, string, string, vault.Version) {}

func asAny(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestReplayLinearShapes serves recorded Linear bodies upstream and checks
// that the gateway hands kagent the same results and stores the same tools.
func TestReplayLinearShapes(t *testing.T) {
	ctx := context.Background()
	rs := &replayServer{t: t}
	upstream := httptest.NewServer(rs)
	defer upstream.Close()

	fake := idptest.New(t)
	prov, _ := idp.New(idp.Config{Issuer: fake.Issuer, InternalURL: fake.InternalURL(), ClientID: fake.ClientID,
		ClientSecret: secret.New(fake.ClientSecret), RedirectURL: "http://localhost:8093/signin/callback", Audience: "access-broker"})
	cats, st, _ := catalogs(t)
	// The recording lists two tools; pin to those, so the stored catalog
	// can be compared with it.
	cats.Seeds = map[string][]byte{"linear": readReplay(t, "tools_list.json")}
	reg := vendors.NewRegistry(replayVendor{url: upstream.URL + "/mcp/readonly"})
	ups := &Upstreams{Tokens: fixedVault{}, Vendors: reg, OnOpen: cats.OnOpen}
	defer ups.Close()
	g := &Gateway{Verifier: prov, Vault: fixedVault{}, Catalogs: cats, Upstreams: ups, Missing: st, Vendors: reg}
	mux := http.NewServeMux()
	g.Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	jwt := "Bearer " + fake.Sign(fake.AccessClaims(idptest.User{Subject: "sub-bob", Email: "bob@acme.dev"}, 5*time.Minute))
	_ = st.UpsertUser(ctx, store.User{Subject: "sub-bob", Issuer: fake.Issuer, Email: "bob@acme.dev", SlackTeam: "T1", SlackUser: "U2"})

	for _, tc := range []struct{ tool, file string }{
		{"list_issues", "tools_call_list_issues.json"},
		{"get_issue", "tools_call_get_issue.json"},
	} {
		resp := post(t, srv.URL+"/mcp/linear", jwt,
			`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+tc.tool+`","arguments":{"query":"late"}}}`)
		var out struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Error != nil {
			t.Fatalf("%s: %v %s", tc.tool, err, out.Error)
		}
		if got, want := asAny(t, out.Result), asAny(t, readReplay(t, tc.file)); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s result changed:\n got %s\nwant %s", tc.tool, out.Result, readReplay(t, tc.file))
		}
	}
	if rs.sessions != 1 {
		t.Fatalf("upstream sessions = %d", rs.sessions)
	}
	for _, a := range rs.auth {
		if a != "Bearer lin_replay_token" {
			t.Fatalf("upstream Authorization = %q", a)
		}
	}

	// The catalog the first session stored is Linear's list, verbatim in
	// names, descriptions and schemas.
	stored, err := st.GetCatalog(ctx, "linear")
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := ParseTools(stored.ToolsJSON)
	var recorded struct {
		Tools []Tool `json:"tools"`
	}
	_ = json.Unmarshal(readReplay(t, "tools_list.json"), &recorded)
	if len(tools) != len(recorded.Tools) {
		t.Fatalf("stored %d tools", len(tools))
	}
	for i := range tools {
		if tools[i].Name != recorded.Tools[i].Name || tools[i].Description != recorded.Tools[i].Description ||
			!reflect.DeepEqual(asAny(t, tools[i].InputSchema), asAny(t, recorded.Tools[i].InputSchema)) {
			t.Fatalf("tool %d differs: %+v", i, tools[i])
		}
	}
	// The seed's names cover the recorded ones, so 3e's allowlist works
	// before the first refresh.
	seed, _ := ParseTools(linear.Catalog)
	for _, r := range recorded.Tools {
		if indexOf(seed, r.Name) < 0 {
			t.Fatalf("seed lacks %s", r.Name)
		}
	}
}
