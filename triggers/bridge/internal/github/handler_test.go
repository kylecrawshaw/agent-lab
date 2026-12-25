package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

const testSecret = "webhook-secret"

const testRules = `
github:
  audience: test-audience
  events:
    - name: pr-opened
      agent: kagent/coder
      match:
        events: [pull_request]
        actions: [opened, reopened]
        repositories: ["kylecrawshaw/*"]
        ignoreBots: true
      prompt: |
        {{ .Sender }} opened #{{ .Payload.number }} in {{ .Repository }}: {{ .Payload.pull_request.title }}
    - name: any-pr
      agent: kagent/hello
      match:
        events: [pull_request]
      prompt: "{{ .Event }}/{{ .Action }} {{ .Delivery }}"
    - name: issues
      agent: kagent/concierge
      match:
        events: [issues]
      prompt: "issue {{ .Payload.issue.title }}"
  actions:
    - name: ci-failed
      agent: kagent/k8s-triage
      allow:
        repositories: [kylecrawshaw/agent-lab]
        refs: [refs/heads/main]
        workflows: [kylecrawshaw/agent-lab/.github/workflows/*.yaml]
        events: [push, workflow_dispatch]
      prompt: |
        {{ .Claims.Repository }}@{{ .Claims.SHA }} failed in {{ .RunURL }}: {{ .Body.job }}
    - name: release
      agent: kagent/release-notes-writer
      allow:
        repositories: [kylecrawshaw/agent-lab]
        repositoryIDs: ["42"]
        environments: [release]
      prompt: "release {{ .Raw }}"
`

type recorder struct {
	mu   sync.Mutex
	sent []a2a.Request
	fail map[string]bool // agent name -> fail
}

func (r *recorder) dispatch(_ context.Context, req a2a.Request) (*a2a.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail[req.Agent] {
		return nil, errors.New("kagent unavailable")
	}
	r.sent = append(r.sent, req)
	return &a2a.Result{ContextID: "ctx-" + req.Agent, TaskID: "task"}, nil
}

func (r *recorder) requests() []a2a.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]a2a.Request(nil), r.sent...)
}

type issuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &issuer{srv: srv, key: key}
}

func (i *issuer) token(t *testing.T, claims map[string]any, mutate ...func(*jwt.Claims)) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: i.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	std := jwt.Claims{
		Issuer:   i.srv.URL,
		Audience: jwt.Audience{"test-audience"},
		Subject:  "repo:kylecrawshaw/agent-lab:ref:refs/heads/main",
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(5 * time.Minute)),
		ID:       "jti-" + time.Now().Format(time.RFC3339Nano),
	}
	for _, m := range mutate {
		m(&std)
	}
	raw, err := jwt.Signed(sig).Claims(std).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mainClaims() map[string]any {
	return map[string]any{
		"repository":       "kylecrawshaw/agent-lab",
		"repository_id":    "42",
		"repository_owner": "kylecrawshaw",
		"ref":              "refs/heads/main",
		"sha":              "abc123",
		"workflow_ref":     "kylecrawshaw/agent-lab/.github/workflows/test.yaml@refs/heads/main",
		"event_name":       "push",
		"actor":            "kylecrawshaw",
		"run_id":           "777",
	}
}

func newHandler(t *testing.T, iss *issuer, secrets ...string) (*httptest.Server, *recorder) {
	t.Helper()
	cfg, err := config.Parse([]byte(testRules))
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{fail: map[string]bool{}}
	h := &Handler{
		Config:   &cfg.GitHub,
		Dispatch: rec.dispatch,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	var keys [][]byte
	for _, s := range secrets {
		keys = append(keys, []byte(s))
	}
	h.WebhookSecrets = func() [][]byte { return keys }
	if iss != nil {
		cfg.GitHub.Issuer = iss.srv.URL
		h.Tokens = NewOIDCVerifier(t.Context(), iss.srv.URL, cfg.GitHub.Audience)
	}
	mux := http.NewServeMux()
	h.Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, rec
}

func prPayload(action, senderType string) []byte {
	b, _ := json.Marshal(map[string]any{
		"action":       action,
		"number":       7,
		"pull_request": map[string]any{"title": "Add GitHub bridge"},
		"repository":   map[string]any{"full_name": "kylecrawshaw/agent-lab"},
		"sender":       map[string]any{"login": "kylecrawshaw", "type": senderType},
	})
	return b
}

func deliver(t *testing.T, srv *httptest.Server, event, delivery string, body []byte, sig string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/github/webhook", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if event != "" {
		req.Header.Set("X-GitHub-Event", event)
	}
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	if sig != "" {
		req.Header.Set("X-Hub-Signature-256", sig)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestWebhookRejectsUnsignedAndBadSignatures(t *testing.T) {
	srv, rec := newHandler(t, nil, testSecret)
	body := prPayload("opened", "User")
	for name, sig := range map[string]string{
		"unsigned":     "",
		"wrong secret": Sign(body, []byte("nope")),
		"sha1 only":    "sha1=0123456789012345678901234567890123456789",
		"other body":   Sign(prPayload("closed", "User"), []byte(testSecret)),
	} {
		if code, _ := deliver(t, srv, "pull_request", "d-"+name, body, sig); code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, code)
		}
	}
	if n := len(rec.requests()); n != 0 {
		t.Fatalf("dispatched %d requests for bad signatures", n)
	}
}

func TestWebhookFailsClosedWithoutSecret(t *testing.T) {
	srv, rec := newHandler(t, nil)
	body := prPayload("opened", "User")
	if code, _ := deliver(t, srv, "pull_request", "d1", body, Sign(body, []byte(""))); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
	if len(rec.requests()) != 0 {
		t.Fatal("dispatched without a secret")
	}
}

func TestWebhookRoutesToMatchingRules(t *testing.T) {
	srv, rec := newHandler(t, nil, testSecret)
	body := prPayload("opened", "User")
	code, out := deliver(t, srv, "pull_request", "d-route", body, Sign(body, []byte(testSecret)))
	if code != http.StatusAccepted {
		t.Fatalf("status = %d (%v)", code, out)
	}
	sent := rec.requests()
	if len(sent) != 2 {
		t.Fatalf("sent %d requests, want 2 (pr-opened and any-pr)", len(sent))
	}
	byAgent := map[string]a2a.Request{}
	for _, r := range sent {
		byAgent[r.Agent] = r
	}
	coder := byAgent["coder"]
	if coder.Namespace != "kagent" || coder.Text != "kylecrawshaw opened #7 in kylecrawshaw/agent-lab: Add GitHub bridge" {
		t.Fatalf("coder request = %+v", coder)
	}
	if coder.Wait {
		t.Fatal("webhook dispatch must not wait")
	}
	if coder.Metadata["trigger"] != "github-webhook" || coder.Metadata["delivery"] != "d-route" {
		t.Fatalf("metadata = %v", coder.Metadata)
	}
	if byAgent["hello"].Text != "pull_request/opened d-route" {
		t.Fatalf("hello prompt = %q", byAgent["hello"].Text)
	}
	if coder.MessageID == byAgent["hello"].MessageID || !strings.HasPrefix(coder.MessageID, "gh-") {
		t.Fatalf("message ids must be per rule: %q %q", coder.MessageID, byAgent["hello"].MessageID)
	}
}

func TestWebhookMatching(t *testing.T) {
	srv, rec := newHandler(t, nil, testSecret)
	sign := func(b []byte) string { return Sign(b, []byte(testSecret)) }

	// A bot opening a PR skips the ignoreBots rule but still hits any-pr.
	b := prPayload("opened", "Bot")
	deliver(t, srv, "pull_request", "d-bot", b, sign(b))
	// An action outside the list hits only any-pr.
	b = prPayload("closed", "User")
	deliver(t, srv, "pull_request", "d-closed", b, sign(b))
	// Another owner's repository.
	other, _ := json.Marshal(map[string]any{"action": "opened", "repository": map[string]any{"full_name": "someone/else"}, "sender": map[string]any{"type": "User"}})
	deliver(t, srv, "pull_request", "d-other", other, sign(other))
	// An event no rule wants.
	push := []byte(`{"ref":"refs/heads/main"}`)
	code, out := deliver(t, srv, "push", "d-push", push, sign(push))
	if code != http.StatusAccepted || out["matched"] != float64(0) {
		t.Fatalf("push: %d %v", code, out)
	}

	for _, r := range rec.requests() {
		if r.Agent == "coder" {
			t.Fatalf("pr-opened fired for %v", r.Metadata)
		}
	}
	if n := len(rec.requests()); n != 3 {
		t.Fatalf("sent %d, want 3 any-pr runs", n)
	}
}

func TestWebhookPingAndFormEncoding(t *testing.T) {
	srv, rec := newHandler(t, nil, testSecret)
	ping := []byte(`{"zen":"Keep it logically awesome.","hook_id":123}`)
	code, out := deliver(t, srv, "ping", "d-ping", ping, Sign(ping, []byte(testSecret)))
	if code != http.StatusOK || out["pong"] != true {
		t.Fatalf("ping: %d %v", code, out)
	}

	form := []byte("payload=" + url.QueryEscape(`{"action":"opened","issue":{"title":"Hi"}}`))
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/github/webhook", strings.NewReader(string(form)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-GitHub-Event", "issues")
	req.Header.Set("X-GitHub-Delivery", "d-form")
	req.Header.Set("X-Hub-Signature-256", Sign(form, []byte(testSecret)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("form status = %d", resp.StatusCode)
	}
	if sent := rec.requests(); len(sent) != 1 || sent[0].Text != "issue Hi" {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestWebhookReplayAndRedelivery(t *testing.T) {
	srv, rec := newHandler(t, nil, testSecret)
	b := []byte(`{"action":"opened","issue":{"title":"Hi"}}`)
	sig := Sign(b, []byte(testSecret))

	// kagent is down: the delivery fails and is not remembered.
	rec.fail["concierge"] = true
	if code, _ := deliver(t, srv, "issues", "d-replay", b, sig); code != http.StatusBadGateway {
		t.Fatalf("failed dispatch status = %d, want 502", code)
	}
	// Redelivery from GitHub (same GUID) goes through once kagent is back.
	rec.fail["concierge"] = false
	if code, _ := deliver(t, srv, "issues", "d-replay", b, sig); code != http.StatusAccepted {
		t.Fatalf("redelivery status = %d, want 202", code)
	}
	// A replay of a delivery that already ran is a no-op.
	code, out := deliver(t, srv, "issues", "d-replay", b, sig)
	if code != http.StatusOK || out["duplicate"] != true {
		t.Fatalf("replay: %d %v", code, out)
	}
	if n := len(rec.requests()); n != 1 {
		t.Fatalf("sent %d, want 1", n)
	}
}

func TestWebhookRequiresHeadersAndJSON(t *testing.T) {
	srv, _ := newHandler(t, nil, testSecret)
	b := prPayload("opened", "User")
	sig := Sign(b, []byte(testSecret))
	if code, _ := deliver(t, srv, "", "d", b, sig); code != http.StatusBadRequest {
		t.Errorf("no event header: %d", code)
	}
	if code, _ := deliver(t, srv, "pull_request", "", b, sig); code != http.StatusBadRequest {
		t.Errorf("no delivery header: %d", code)
	}
	nj := []byte("not json")
	if code, _ := deliver(t, srv, "pull_request", "d", nj, Sign(nj, []byte(testSecret))); code != http.StatusBadRequest {
		t.Errorf("non-JSON: %d", code)
	}
}

func TestWebhookBodyLimit(t *testing.T) {
	cfg, _ := config.Parse([]byte(testRules))
	cfg.GitHub.MaxBodyBytes = 64
	h := &Handler{Config: &cfg.GitHub, WebhookSecrets: func() [][]byte { return [][]byte{[]byte(testSecret)} },
		Dispatch: (&recorder{}).dispatch, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	h.Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := []byte(`{"action":"opened","pad":"` + strings.Repeat("x", 100) + `"}`)
	if code, _ := deliver(t, srv, "issues", "d", b, Sign(b, []byte(testSecret))); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", code)
	}
}

func callAction(t *testing.T, srv *httptest.Server, rule, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/github/actions/"+rule, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestActionsCallWithValidToken(t *testing.T) {
	iss := newIssuer(t)
	srv, rec := newHandler(t, iss)
	tok := iss.token(t, mainClaims())
	code, out := callAction(t, srv, "ci-failed", tok, `{"job":"go (triggers/bridge)"}`)
	if code != http.StatusAccepted {
		t.Fatalf("status = %d %v", code, out)
	}
	sent := rec.requests()
	if len(sent) != 1 {
		t.Fatalf("sent %d", len(sent))
	}
	want := "kylecrawshaw/agent-lab@abc123 failed in " + iss.srv.URL + "/kylecrawshaw/agent-lab/actions/runs/777: go (triggers/bridge)"
	if sent[0].Agent != "k8s-triage" || sent[0].Text != want {
		t.Fatalf("request = %+v\nwant text %q", sent[0], want)
	}
	if sent[0].Metadata["trigger"] != "github-actions" || sent[0].Metadata["runId"] != "777" {
		t.Fatalf("metadata = %v", sent[0].Metadata)
	}

	// The same token cannot start a second run.
	if code, _ := callAction(t, srv, "ci-failed", tok, `{"job":"again"}`); code != http.StatusConflict {
		t.Fatalf("replayed token: %d, want 409", code)
	}
}

func TestActionsRefusals(t *testing.T) {
	iss := newIssuer(t)
	other := newIssuer(t)
	srv, rec := newHandler(t, iss)

	with := func(k, v string) map[string]any {
		c := mainClaims()
		c[k] = v
		return c
	}
	cases := []struct {
		name  string
		rule  string
		token string
		want  int
	}{
		{"no token", "ci-failed", "", http.StatusUnauthorized},
		{"garbage token", "ci-failed", "not.a.jwt", http.StatusUnauthorized},
		{"wrong audience", "ci-failed", iss.token(t, mainClaims(), func(c *jwt.Claims) { c.Audience = jwt.Audience{"sts.amazonaws.com"} }), http.StatusUnauthorized},
		{"expired", "ci-failed", iss.token(t, mainClaims(), func(c *jwt.Claims) {
			c.IssuedAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
			c.Expiry = jwt.NewNumericDate(time.Now().Add(-30 * time.Minute))
		}), http.StatusUnauthorized},
		{"signed by another key", "ci-failed", other.token(t, mainClaims(), func(c *jwt.Claims) { c.Issuer = iss.srv.URL }), http.StatusUnauthorized},
		{"another repository", "ci-failed", iss.token(t, with("repository", "attacker/agent-lab")), http.StatusForbidden},
		{"another branch", "ci-failed", iss.token(t, with("ref", "refs/heads/feature")), http.StatusForbidden},
		{"another workflow", "ci-failed", iss.token(t, with("workflow_ref", "kylecrawshaw/agent-lab/.github/other/x.yaml@refs/heads/main")), http.StatusForbidden},
		{"pull_request event", "ci-failed", iss.token(t, with("event_name", "pull_request_target")), http.StatusForbidden},
		{"wrong repository id", "release", iss.token(t, func() map[string]any {
			c := with("environment", "release")
			c["repository_id"] = "43"
			return c
		}()), http.StatusForbidden},
		{"no environment", "release", iss.token(t, with("repository_id", "42")), http.StatusForbidden},
		{"unknown rule looks the same as refused", "nope", iss.token(t, mainClaims()), http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := callAction(t, srv, tc.rule, tc.token, `{}`); code != tc.want {
				t.Fatalf("status = %d (%v), want %d", code, out, tc.want)
			}
		})
	}
	if n := len(rec.requests()); n != 0 {
		t.Fatalf("dispatched %d refused calls", n)
	}

	// repositoryIDs and environments both satisfied.
	c := mainClaims()
	c["environment"] = "release"
	if code, out := callAction(t, srv, "release", iss.token(t, c), "v1.2.3"); code != http.StatusAccepted {
		t.Fatalf("release: %d %v", code, out)
	}
}

func TestActionsTokenReusableAfterFailedDispatch(t *testing.T) {
	iss := newIssuer(t)
	srv, rec := newHandler(t, iss)
	tok := iss.token(t, mainClaims())
	rec.fail["k8s-triage"] = true
	if code, _ := callAction(t, srv, "ci-failed", tok, `{"job":"x"}`); code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", code)
	}
	rec.fail["k8s-triage"] = false
	if code, _ := callAction(t, srv, "ci-failed", tok, `{"job":"x"}`); code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202", code)
	}
}

func TestActionsDisabledWithoutVerifier(t *testing.T) {
	srv, _ := newHandler(t, nil, testSecret)
	if code, _ := callAction(t, srv, "ci-failed", "x", "{}"); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
}
