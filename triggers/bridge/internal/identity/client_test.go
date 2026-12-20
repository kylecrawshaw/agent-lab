package identity

import (
	"bytes"
	"context"
	"encoding/json"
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
}

func (f *fakeBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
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
