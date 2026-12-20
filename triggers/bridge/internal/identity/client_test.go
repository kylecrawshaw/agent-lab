package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBroker answers the bot-facing API the way the access broker's
// "Access broker HTTP API" describes it.
type fakeBroker struct {
	mu       sync.Mutex
	auth     []string
	bodies   []map[string]string
	signedIn map[string]bool // slackUser -> has a sign-in
	status   int             // when set, every call answers with it
	// Step 3: requests as "METHOD path", Linear connections by slackUser
	// (the connect date), and vendors still to be claimed by slackUser.
	requests  []string
	connected map[string]string
	missing   map[string][]string
}

func (f *fakeBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.requests = append(f.requests, r.Method+" "+r.URL.EscapedPath())
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.bodies = append(f.bodies, body)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer bot-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"error":"idp_unavailable"}`))
		return
	}
	switch r.URL.Path {
	case "/v1/token":
		if !f.signedIn[body["slackUser"]] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_signed_in","reason":"expired"}`))
			return
		}
		_, _ = w.Write([]byte(`{"accessToken":"eyJ.secret.sig","expiresAt":"2026-12-20T12:15:00Z","subject":"sub-alice","email":"alice@example.com","groups":["people-ops"]}`))
	case "/v1/signin-links":
		if body["slackEmail"] == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"missing_email"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"url":"http://localhost:8093/signin/start?state=abc","expiresAt":"2026-12-20T12:10:00Z"}`))
	case "/v1/signout":
		w.WriteHeader(http.StatusNoContent)
	case "/v1/connect-links":
		switch {
		case !f.signedIn[body["slackUser"]]:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_signed_in","reason":"none"}`))
		case body["vendor"] != "linear":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown_vendor"}`))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"url":"http://localhost:8093/connect/linear/start?state=def","expiresAt":"2026-12-20T12:10:00Z"}`))
		}
	case "/v1/users/T1/UALICE/missing/claim", "/v1/users/T1/UBOB/missing/claim":
		user := strings.Split(r.URL.Path, "/")[4]
		if _, err := time.Parse(time.RFC3339, body["since"]); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad_since"}`))
			return
		}
		vendors := f.missing[user]
		delete(f.missing, user)
		if vendors == nil {
			vendors = []string{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"vendors": vendors})
	case "/v1/users/T1/UALICE/connections", "/v1/users/T1/UBOB/connections":
		user := strings.Split(r.URL.Path, "/")[4]
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		at, ok := f.connected[user]
		_, _ = fmt.Fprintf(w, `{"signedIn":%t,"email":"alice@example.com","vendors":[{"vendor":"linear","name":"Linear","connected":%t,"connectedAt":%q,"scopes":["read"]}]}`,
			f.signedIn[user], ok, at)
	case "/v1/users/T1/UALICE/connections/linear":
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		delete(f.connected, "UALICE")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}`))
	}
}

func setup(t *testing.T) (*Client, *fakeBroker) {
	t.Helper()
	fb := &fakeBroker{signedIn: map[string]bool{"UALICE": true}}
	srv := httptest.NewServer(fb)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL + "/", BotToken: "bot-secret"}, fb
}

func TestTokenDecodesAndSendsBotToken(t *testing.T) {
	c, fb := setup(t)
	tok, err := c.Token(context.Background(), "T1", "UALICE")
	if err != nil {
		t.Fatal(err)
	}
	if tok.Access != "eyJ.secret.sig" || tok.Email != "alice@example.com" || tok.Subject != "sub-alice" ||
		len(tok.Groups) != 1 || tok.Groups[0] != "people-ops" || !tok.ExpiresAt.Equal(time.Date(2026, 12, 20, 12, 15, 0, 0, time.UTC)) {
		t.Errorf("token = %+v", tok)
	}
	if fb.auth[0] != "Bearer bot-secret" {
		t.Errorf("Authorization = %q, want the bot token as bearer", fb.auth[0])
	}
	if fb.bodies[0]["slackTeam"] != "T1" || fb.bodies[0]["slackUser"] != "UALICE" {
		t.Errorf("body = %v", fb.bodies[0])
	}
}

func TestTokenNotSignedIn(t *testing.T) {
	c, _ := setup(t)
	_, err := c.Token(context.Background(), "T1", "UBOB")
	e, ok := IsNotSignedIn(err)
	if !ok || e.Reason != ReasonExpired {
		t.Fatalf("error = %v, want ErrNotSignedIn{expired}", err)
	}
	wrapped := fmt.Errorf("call: %w", err)
	if _, ok := IsNotSignedIn(wrapped); !ok {
		t.Error("a wrapped ErrNotSignedIn should still be recognised")
	}
}

func TestBrokerErrorsAreNotSignInPrompts(t *testing.T) {
	c, fb := setup(t)
	fb.status = http.StatusServiceUnavailable
	_, err := c.Token(context.Background(), "T1", "UALICE")
	if err == nil {
		t.Fatal("want an error for a 503")
	}
	if _, ok := IsNotSignedIn(err); ok {
		t.Errorf("a 503 is not a sign-in prompt: %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("error = %v", err)
	}
	c.BotToken = "wrong"
	fb.status = 0
	if _, err := c.Token(context.Background(), "T1", "UALICE"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("wrong bot token: error = %v", err)
	}
}

func TestSignInLinkAndSignOut(t *testing.T) {
	c, fb := setup(t)
	ctx := context.Background()
	link, err := c.SignInLink(ctx, LinkRequest{Team: "T1", User: "UBOB", Email: "bob@example.com", Ref: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if link.URL != "http://localhost:8093/signin/start?state=abc" || link.ExpiresAt.IsZero() {
		t.Errorf("link = %+v", link)
	}
	want := map[string]string{"slackTeam": "T1", "slackUser": "UBOB", "slackEmail": "bob@example.com", "ref": "r1"}
	if fmt.Sprint(fb.bodies[0]) != fmt.Sprint(want) {
		t.Errorf("body = %v, want %v", fb.bodies[0], want)
	}
	if _, err := c.SignInLink(ctx, LinkRequest{Team: "T1", User: "UBOB"}); err == nil {
		t.Error("a link without an email should be refused before calling the broker")
	}
	if err := c.SignOut(ctx, "T1", "UALICE"); err != nil {
		t.Fatal(err)
	}
	if len(fb.bodies) != 2 || fb.bodies[1]["slackUser"] != "UALICE" {
		t.Errorf("sign out body = %v", fb.bodies)
	}
}

func TestTokenNeverPrinted(t *testing.T) {
	tok := Token{Access: "eyJ.secret.sig", Email: "alice@example.com"}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("token", "token", tok)
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%+v", tok), fmt.Sprintf("%#v", tok), buf.String()} {
		if strings.Contains(s, "secret") {
			t.Errorf("access token printed: %s", s)
		}
	}
}

func TestConnectLink(t *testing.T) {
	c, fb := setup(t)
	ctx := context.Background()
	link, err := c.ConnectLink(ctx, "T1", "UALICE", "linear", "r2")
	if err != nil {
		t.Fatal(err)
	}
	if link.URL != "http://localhost:8093/connect/linear/start?state=def" || link.ExpiresAt.IsZero() {
		t.Errorf("link = %+v", link)
	}
	want := map[string]string{"slackTeam": "T1", "slackUser": "UALICE", "vendor": "linear", "ref": "r2"}
	if fmt.Sprint(fb.bodies[0]) != fmt.Sprint(want) || fb.requests[0] != "POST /v1/connect-links" || fb.auth[0] != "Bearer bot-secret" {
		t.Errorf("request = %s %v %q, want %v", fb.requests[0], fb.bodies[0], fb.auth[0], want)
	}
	if _, err := c.ConnectLink(ctx, "T1", "UBOB", "linear", ""); err == nil {
		t.Error("want an error for a person who is not signed in")
	} else if _, ok := IsNotSignedIn(err); !ok {
		t.Errorf("error = %v, want ErrNotSignedIn", err)
	}
	if _, err := c.ConnectLink(ctx, "T1", "UALICE", "jira", ""); !errors.Is(err, ErrUnknownVendor) {
		t.Errorf("error = %v, want ErrUnknownVendor", err)
	}
}

func TestClaimMissing(t *testing.T) {
	c, fb := setup(t)
	fb.missing = map[string][]string{"UALICE": {"linear"}}
	ctx := context.Background()
	since := time.Date(2026, 12, 20, 7, 30, 0, 0, time.FixedZone("ET", -5*3600))
	got, err := c.ClaimMissing(ctx, "T1", "UALICE", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "linear" {
		t.Errorf("vendors = %v, want [linear]", got)
	}
	if fb.requests[0] != "POST /v1/users/T1/UALICE/missing/claim" || fb.bodies[0]["since"] != "2026-12-20T12:30:00Z" {
		t.Errorf("request = %s %v, want the time in UTC RFC 3339", fb.requests[0], fb.bodies[0])
	}
	// Claimed: the next call returns an empty list, not an error.
	got, err = c.ClaimMissing(ctx, "T1", "UALICE", since)
	if err != nil || len(got) != 0 {
		t.Errorf("second claim = %v, %v; want nothing", got, err)
	}
}

func TestConnectionsAndDisconnect(t *testing.T) {
	c, fb := setup(t)
	fb.connected = map[string]string{"UALICE": "2026-12-19T15:04:05Z"}
	ctx := context.Background()
	conns, err := c.Connections(ctx, "T1", "UALICE")
	if err != nil {
		t.Fatal(err)
	}
	want := Connections{SignedIn: true, Email: "alice@example.com", Vendors: []Connection{{
		Vendor: "linear", Name: "Linear", Connected: true, ConnectedAt: time.Date(2026, 12, 19, 15, 4, 5, 0, time.UTC), Scopes: []string{"read"},
	}}}
	if fmt.Sprintf("%+v", conns) != fmt.Sprintf("%+v", want) {
		t.Errorf("connections = %+v, want %+v", conns, want)
	}
	if fb.requests[0] != "GET /v1/users/T1/UALICE/connections" {
		t.Errorf("request = %s", fb.requests[0])
	}
	if err := c.Disconnect(ctx, "T1", "UALICE", "linear"); err != nil {
		t.Fatal(err)
	}
	if fb.requests[1] != "DELETE /v1/users/T1/UALICE/connections/linear" || fb.auth[1] != "Bearer bot-secret" {
		t.Errorf("request = %s %q", fb.requests[1], fb.auth[1])
	}
	conns, err = c.Connections(ctx, "T1", "UALICE")
	if err != nil || conns.Vendors[0].Connected || !conns.Vendors[0].ConnectedAt.IsZero() {
		t.Errorf("after Disconnect: %+v, %v", conns, err)
	}
	// Someone the broker has not signed in reads as not signed in.
	conns, err = c.Connections(ctx, "T1", "UBOB")
	if err != nil || conns.SignedIn {
		t.Errorf("Bob = %+v, %v", conns, err)
	}
}

func TestUserPathEscapesSegments(t *testing.T) {
	if got := userPath("T1", "U/../x", "connections"); got != "/v1/users/T1/U%2F..%2Fx/connections" {
		t.Errorf("userPath = %q", got)
	}
}
