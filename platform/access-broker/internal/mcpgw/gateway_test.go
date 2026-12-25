package mcpgw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendortest"
)

var (
	alice = idptest.User{Subject: "sub-alice", Email: "alice@acme.dev", EmailVerified: true}
	bob   = idptest.User{Subject: "sub-bob", Email: "bob@acme.dev", EmailVerified: true}
	carol = idptest.User{Subject: "sub-carol", Email: "carol@acme.dev", EmailVerified: true}
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

// countingVault records whether the gateway asked the vault at all.
type countingVault struct {
	*vault.Vault
	calls atomic.Int32
}

func (c *countingVault) TokenVersion(ctx context.Context, subject, vendor string) (secret.Secret, vault.Version, error) {
	c.calls.Add(1)
	return c.Vault.TokenVersion(ctx, subject, vendor)
}

// countingRecorder counts missing rows written.
type countingRecorder struct {
	*store.SQLite
	mu      sync.Mutex
	missing []string
}

func (c *countingRecorder) RecordMissing(ctx context.Context, subject, vendor string) error {
	c.mu.Lock()
	c.missing = append(c.missing, subject+"/"+vendor)
	c.mu.Unlock()
	return c.SQLite.RecordMissing(ctx, subject, vendor)
}

func (c *countingRecorder) Missing() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.missing...)
}

type fixture struct {
	t      *testing.T
	idp    *idptest.Server
	vendor *vendortest.Server
	mcp    *vendortest.MCP
	st     *store.SQLite
	vault  *countingVault
	rec    *countingRecorder
	cats   *Catalogs
	ups    *Upstreams
	srv    *httptest.Server
	logs   *syncBuffer
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	fx := &fixture{t: t, idp: idptest.New(t), vendor: vendortest.New(t), logs: &syncBuffer{}}
	fx.mcp = fx.vendor.ServeMCP()
	log := slog.New(slog.NewJSONHandler(fx.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fx.st = st
	for i, u := range []idptest.User{alice, bob, carol} {
		if err := st.UpsertUser(ctx, store.User{Subject: u.Subject, Issuer: fx.idp.Issuer, Email: u.Email, SlackTeam: "T1", SlackUser: "U" + string(rune('1'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secretbox.New(key)
	lin, err := linear.New(linear.Config{MCPURL: fx.vendor.MCPURL(), RedirectURL: "http://localhost:8093/connect/linear/callback", Store: st, Box: box, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	reg := vendors.NewRegistry(lin)
	fx.vault = &countingVault{Vault: &vault.Vault{Store: st, Box: box, Vendors: reg, Log: log}}
	fx.rec = &countingRecorder{SQLite: st}
	prov, err := idp.New(idp.Config{Issuer: fx.idp.Issuer, InternalURL: fx.idp.InternalURL(), ClientID: fx.idp.ClientID,
		ClientSecret: secret.New(fx.idp.ClientSecret), RedirectURL: "http://localhost:8093/signin/callback", Audience: "access-broker"})
	if err != nil {
		t.Fatal(err)
	}
	fx.cats = &Catalogs{Store: st, Seeds: map[string][]byte{"linear": linear.Catalog}, Log: log}
	fx.ups = &Upstreams{Tokens: fx.vault, Vendors: reg, OnOpen: fx.cats.OnOpen, Log: log}
	t.Cleanup(fx.ups.Close)
	g := &Gateway{Verifier: prov, Vault: fx.vault, Catalogs: fx.cats, Upstreams: fx.ups, Missing: fx.rec, Vendors: reg, Log: log}
	mux := http.NewServeMux()
	g.Routes(mux)
	fx.srv = httptest.NewServer(mux)
	t.Cleanup(fx.srv.Close)
	return fx
}

// connect runs the vendor's code flow as account and stores the tokens for
// the person, as the connect pages do.
func (fx *fixture) connect(u idptest.User, account string) {
	fx.t.Helper()
	ctx := context.Background()
	v, _ := fx.vault.Vendors.Get("linear")
	cfg, err := v.OAuth(ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	fx.vendor.SetAccount(account)
	back := fx.vendor.Browse(fx.t, cfg.AuthCodeURL("s", oauth2.S256ChallengeOption(verifier)))
	tok, err := fx.vault.Exchange(ctx, v, u.Subject, back.Query().Get("code"), verifier)
	if err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.vault.Save(ctx, u.Subject, "linear", tok); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *fixture) jwt(u idptest.User) string {
	return fx.idp.Sign(fx.idp.AccessClaims(u, 5*time.Minute))
}

// bearerTransport is what kagent's tokenPassthrough does: the caller's
// token on every request to the RemoteMCPServer.
type bearerTransport struct{ tok string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r2)
}

// client connects to the gateway with the SDK's streamable client, as
// kagent's runtime does, carrying the person's JWT.
func (fx *fixture) client(u idptest.User) *mcp.ClientSession {
	fx.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "kagent-test", Version: "0"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: fx.srv.URL + "/mcp/linear", HTTPClient: &http.Client{Transport: bearerTransport{fx.jwt(u)}},
	}, nil)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func (fx *fixture) liveToken(u idptest.User) string {
	fx.t.Helper()
	tok, err := fx.vault.Vault.Token(context.Background(), u.Subject, "linear")
	if err != nil {
		fx.t.Fatal(err)
	}
	return tok.Reveal()
}

func TestConnectedCallsGoUpstreamAsThePerson(t *testing.T) {
	fx := setup(t)
	fx.connect(alice, "alice")
	fx.connect(bob, "bob")
	ac, bc := fx.client(alice), fx.client(bob)

	args := map[string]any{"query": "late", "limit": 5}
	a1 := callTool(t, ac, "list_issues", args)
	b1 := callTool(t, bc, "list_issues", args)
	a2 := callTool(t, ac, "list_issues", args)

	calls := fx.mcp.Calls()
	if len(calls) != 3 {
		t.Fatalf("upstream calls = %d", len(calls))
	}
	want := []struct{ account, token string }{{"alice", fx.liveToken(alice)}, {"bob", fx.liveToken(bob)}, {"alice", fx.liveToken(alice)}}
	for i, c := range calls {
		if c.Account != want[i].account || c.Token != want[i].token {
			t.Fatalf("call %d reached the vendor as %q", i, c.Account)
		}
		if c.Args != `{"limit":5,"query":"late"}` {
			t.Fatalf("arguments changed on the way: %s", c.Args)
		}
	}
	// One upstream session per person, reused.
	if fx.mcp.Initializes() != 2 || fx.ups.Len() != 2 {
		t.Fatalf("initializes %d, sessions %d", fx.mcp.Initializes(), fx.ups.Len())
	}
	// The vendor's result comes back unchanged: content, structured content
	// and _meta.
	if !strings.Contains(text(a1), `"assignee":"alice"`) || !strings.Contains(text(b1), `"assignee":"bob"`) || text(a1) != text(a2) {
		t.Fatalf("results: %s / %s", text(a1), text(b1))
	}
	if a1.Meta["linear/account"] != "alice" || a1.IsError {
		t.Fatalf("meta %v", a1.Meta)
	}
	sc, _ := json.Marshal(a1.StructuredContent)
	if !strings.Contains(string(sc), `"identifier":"ALI-1"`) {
		t.Fatalf("structured content %s", sc)
	}
	// A vendor tool error is passed through as the vendor's result.
	if r := callTool(t, ac, "get_issue", map[string]any{"id": "ENG-9"}); !r.IsError || text(r) != "Entity not found: Issue ENG-9" {
		t.Fatalf("tool error %+v", r)
	}
	if len(fx.rec.Missing()) != 0 {
		t.Fatal("missing recorded for a connected person")
	}
}

func TestNotConnectedListsCatalogAndRecordsMissing(t *testing.T) {
	fx := setup(t)
	cs := fx.client(carol)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := ParseTools(linear.Catalog)
	if len(tools.Tools) != len(seed) || len(seed) < 10 {
		t.Fatalf("tools = %d, seed = %d", len(tools.Tools), len(seed))
	}
	byName := map[string]*mcp.Tool{}
	for _, tl := range tools.Tools {
		byName[tl.Name] = tl
	}
	li := byName["list_issues"]
	if li == nil || li.Description != seed[indexOf(seed, "list_issues")].Description || li.Annotations == nil || !li.Annotations.ReadOnlyHint {
		t.Fatalf("list_issues = %+v", li)
	}
	var want map[string]any
	_ = json.Unmarshal(seed[indexOf(seed, "list_issues")].InputSchema, &want)
	got, _ := json.Marshal(li.InputSchema)
	var gotMap map[string]any
	_ = json.Unmarshal(got, &gotMap)
	if !reflect.DeepEqual(gotMap, want) {
		t.Fatalf("input schema not verbatim:\n%s", got)
	}

	start := time.Now().Add(-time.Second)
	res := callTool(t, cs, "list_issues", map[string]any{"query": "late"})
	if !res.IsError || text(res) != "Linear isn't connected for carol@acme.dev. Press Connect Linear in Slack, then run this again." {
		t.Fatalf("not connected: %+v %q", res, text(res))
	}
	if m := fx.rec.Missing(); len(m) != 1 || m[0] != "sub-carol/linear" {
		t.Fatalf("missing rows %v", m)
	}
	if v, _ := fx.st.ClaimMissing(context.Background(), "sub-carol", start); len(v) != 1 || v[0] != "linear" {
		t.Fatalf("claim %v", v)
	}
	if len(fx.mcp.Calls()) != 0 || fx.mcp.Initializes() != 0 {
		t.Fatal("the vendor was called for a person who has not connected")
	}
}

func indexOf(tools []Tool, name string) int {
	for i, t := range tools {
		if t.Name == name {
			return i
		}
	}
	return -1
}

func TestUpstream401DeletesTokenAndRecordsMissing(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(alice, "alice")
	cs := fx.client(alice)
	callTool(t, cs, "list_issues", nil)

	fx.vendor.RevokeAccount("alice") // Alice removes the app in Linear's settings
	res := callTool(t, cs, "list_issues", nil)
	if !res.IsError || !strings.Contains(text(res), "isn't connected for alice@acme.dev") {
		t.Fatalf("after revoke: %q", text(res))
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the refused token was kept")
	}
	if m := fx.rec.Missing(); len(m) != 1 {
		t.Fatalf("missing rows %v", m)
	}
	if fx.ups.Len() != 0 {
		t.Fatal("the refused session was kept")
	}
	// The next call needs no network: the vault says not connected.
	before := len(fx.mcp.Calls())
	callTool(t, cs, "list_issues", nil)
	if len(fx.mcp.Calls()) != before {
		t.Fatal("called the vendor again")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestLate401KeepsNewConnection: a 401 for the token a call carried does
// not delete a connection the person made while that call was in flight.
func TestLate401KeepsNewConnection(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	fx.connect(alice, "alice")
	var armed atomic.Bool
	fx.ups.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusUnauthorized && armed.CompareAndSwap(true, false) {
			fx.connect(alice, "alice") // Alice connects again meanwhile
		}
		return resp, err
	})}
	cs := fx.client(alice)
	callTool(t, cs, "list_issues", nil)

	fx.vendor.RevokeAccount("alice")
	armed.Store(true)
	if res := callTool(t, cs, "list_issues", nil); !res.IsError {
		t.Fatalf("the refused call: %q", text(res))
	}
	if _, err := fx.st.GetVendorTokens(ctx, "sub-alice", "linear"); err != nil {
		t.Fatalf("the late 401 deleted the new connection: %v", err)
	}
	if res := callTool(t, cs, "list_issues", nil); res.IsError {
		t.Fatalf("after reconnecting: %q", text(res))
	}
	if calls := fx.mcp.Calls(); calls[len(calls)-1].Account != "alice" {
		t.Fatal("call not made as alice")
	}
}

func TestExpiredAccessTokenRefreshedBeforeTheCall(t *testing.T) {
	fx := setup(t)
	fx.vendor.SetAccessTTL(30 * time.Second) // under the vault's 60s minimum
	fx.connect(alice, "alice")
	row, _ := fx.st.GetVendorTokens(context.Background(), "sub-alice", "linear")
	refreshes := fx.vendor.RefreshCalls()
	cs := fx.client(alice)
	callTool(t, cs, "list_issues", nil)
	if fx.vendor.RefreshCalls() <= refreshes {
		t.Fatal("no refresh before the call")
	}
	after, _ := fx.st.GetVendorTokens(context.Background(), "sub-alice", "linear")
	if bytes.Equal(row.AccessEnc, after.AccessEnc) {
		t.Fatal("the refreshed token was not saved")
	}
	calls := fx.mcp.Calls()
	if calls[len(calls)-1].Account != "alice" {
		t.Fatal("call not made as alice")
	}
}

func TestRefusedJWTNeverReachesTheVault(t *testing.T) {
	fx := setup(t)
	fx.connect(alice, "alice")
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	expired := fx.idp.AccessClaims(alice, time.Minute)
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	wrongAud := fx.idp.AccessClaims(alice, time.Minute)
	wrongAud["aud"] = []string{"kagent", "company-kb"}
	wrongIss := fx.idp.AccessClaims(alice, time.Minute)
	wrongIss["iss"] = "http://evil.test/realms/acme"
	cases := map[string]string{
		"none":         "",
		"garbage":      "Bearer not-a-jwt",
		"expired":      "Bearer " + fx.idp.Sign(expired),
		"wrong aud":    "Bearer " + fx.idp.Sign(wrongAud),
		"wrong issuer": "Bearer " + fx.idp.Sign(wrongIss),
		"basic":        "Basic YWxpY2U6eA==",
	}
	for name, auth := range cases {
		resp := post(t, fx.srv.URL+"/mcp/linear", auth, body)
		if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: HTTP %d %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	if fx.vault.calls.Load() != 0 || len(fx.mcp.Calls()) != 0 {
		t.Fatal("a refused request reached the vault or the vendor")
	}
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(m, fx.srv.URL+"/mcp/linear", nil)
		req.Header.Set("Authorization", "Bearer "+fx.jwt(alice))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: HTTP %d", m, resp.StatusCode)
		}
	}
	if resp := post(t, fx.srv.URL+"/mcp/github", "Bearer "+fx.jwt(alice), body); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown vendor: HTTP %d", resp.StatusCode)
	}
}

func post(t *testing.T, url, auth, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp
}

// TestPlainJSONRPC is the plan's curl check: tools/list without initialize,
// answered as JSON.
func TestPlainJSONRPC(t *testing.T) {
	fx := setup(t)
	resp := post(t, fx.srv.URL+"/mcp/linear", "Bearer "+fx.jwt(bob), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("HTTP %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var out struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Result.Tools) < 10 {
		t.Fatalf("tools %d, %v", len(out.Result.Tools), err)
	}
	resp = post(t, fx.srv.URL+"/mcp/linear", "Bearer "+fx.jwt(bob),
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_issues","arguments":{"query":"late"}}}`)
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), `"isError":true`) || !strings.Contains(string(b), "isn't connected for bob@acme.dev") {
		t.Fatalf("tools/call: %s", b)
	}
}

// TestCatalogFollowsTheVendor: the first session opened for a connected
// person lists the vendor's tools and stores them, pinned to the seed's
// names; everyone then sees them.
func TestCatalogFollowsTheVendor(t *testing.T) {
	ctx := context.Background()
	fx := setup(t)
	seed, _ := ParseTools(linear.Catalog)
	for _, s := range seed {
		if s.Name != "list_issues" && s.Name != "get_issue" {
			fx.mcp.AddTool(s.Name)
		}
	}
	fx.mcp.AddTool("list_initiatives") // not in the seed
	fx.connect(alice, "alice")
	callTool(t, fx.client(alice), "list_issues", nil)
	stored, err := fx.st.GetCatalog(ctx, "linear")
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := ParseTools(stored.ToolsJSON)
	if len(tools) != len(seed) || indexOf(tools, "list_initiatives") >= 0 {
		t.Fatalf("stored catalog %s", stored.ToolsJSON)
	}
	listed, err := fx.client(carol).ListTools(ctx, nil)
	if err != nil || len(listed.Tools) != len(seed) {
		t.Fatalf("carol sees %d tools, %v", len(listed.Tools), err)
	}
}

func TestVendorRPCErrorPassesThrough(t *testing.T) {
	fx := setup(t)
	fx.connect(alice, "alice")
	cs := fx.client(alice)
	// The request's server was built from the seed, which has get_document;
	// the fake vendor has no such tool.
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_document", Arguments: map[string]any{"id": "d1"}})
	if err == nil || !strings.Contains(err.Error(), `unknown tool "get_document"`) {
		t.Fatalf("want the vendor's error, got %v", err)
	}
	if len(fx.rec.Missing()) != 0 {
		t.Fatal("a vendor error is not a missing connection")
	}
}

// TestSDKPublishesRawSchemas answers the local part of spike S6: the
// go-sdk server publishes a tool from a raw JSON schema (Server.AddTool with
// a json.RawMessage) and hands its handler the raw arguments, with no Go
// types and no validation in between.
func TestSDKPublishesRawSchemas(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"when":{"type":"string","format":"date-time"},"n":{"type":"integer","minimum":1}},"required":["when"],"additionalProperties":false,"$schema":"http://json-schema.org/draft-07/schema#"}`)
	s := mcp.NewServer(&mcp.Implementation{Name: "s6", Version: "0"}, nil)
	var got json.RawMessage
	s.AddTool(&mcp.Tool{Name: "raw", InputSchema: raw}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		got = append(json.RawMessage(nil), req.Params.Arguments...)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	defer srv.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(tools.Tools[0].InputSchema)
	var a, b map[string]any
	_ = json.Unmarshal(raw, &a)
	_ = json.Unmarshal(listed, &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("schema changed: %s", listed)
	}
	// Arguments that the schema would refuse still reach the handler raw:
	// validation is the vendor's job.
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "raw", Arguments: json.RawMessage(`{"n":0,"extra":true}`)}); err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"n":0,"extra":true}` {
		t.Fatalf("arguments = %s", got)
	}
}

// TestDropClosesOnlyThatSession (review step3 F6): after Drop (connect,
// disconnect or sign-out), the person's next call opens a new upstream
// session; other people's sessions stay.
func TestDropClosesOnlyThatSession(t *testing.T) {
	fx := setup(t)
	fx.connect(alice, "alice")
	fx.connect(bob, "bob")
	ac, bc := fx.client(alice), fx.client(bob)
	callTool(t, ac, "list_issues", map[string]any{})
	callTool(t, bc, "list_issues", map[string]any{})
	if fx.mcp.Initializes() != 2 || fx.ups.Len() != 2 {
		t.Fatalf("initializes %d, sessions %d", fx.mcp.Initializes(), fx.ups.Len())
	}
	fx.ups.Drop("sub-alice", "linear")
	fx.ups.Drop("sub-nobody", "linear")
	if fx.ups.Len() != 1 {
		t.Fatalf("sessions after drop = %d", fx.ups.Len())
	}
	callTool(t, bc, "list_issues", map[string]any{})
	if fx.mcp.Initializes() != 2 {
		t.Fatal("bob's session must be kept")
	}
	if r := callTool(t, ac, "list_issues", map[string]any{}); r.IsError {
		t.Fatalf("after drop: %s", text(r))
	}
	if fx.mcp.Initializes() != 3 || fx.ups.Len() != 2 {
		t.Fatalf("alice's next call must open a new session: initializes %d, sessions %d", fx.mcp.Initializes(), fx.ups.Len())
	}
}
