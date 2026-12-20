package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
)

const (
	botToken  = "bot-token-for-tests-0123456789"
	publicURL = "http://localhost:8093"
)

type fakeNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (n *fakeNotifier) Send(_ context.Context, ev notify.Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
	return nil
}

func (n *fakeNotifier) Events() []notify.Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]notify.Event(nil), n.events...)
}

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

type clock struct {
	mu sync.Mutex
	d  time.Duration
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.d) }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.d += d; c.mu.Unlock() }

type harness struct {
	t      *testing.T
	idp    *idptest.Server
	srv    *httptest.Server
	store  *store.SQLite
	box    *secretbox.Box
	notes  *fakeNotifier
	logs   *syncBuffer
	clock  *clock
	tokens *tokens.Service
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{t: t, idp: idptest.New(t), notes: &fakeNotifier{}, logs: &syncBuffer{}, clock: &clock{}}
	log := slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "broker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.Now = h.clock.Now
	h.store = st

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	h.box, _ = secretbox.New(key)

	prov, err := idp.New(idp.Config{
		Issuer: h.idp.Issuer, InternalURL: h.idp.InternalURL(), ClientID: h.idp.ClientID,
		ClientSecret: secret.New(h.idp.ClientSecret), RedirectURL: publicURL + "/signin/callback", Audience: "access-broker",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.tokens = &tokens.Service{Store: st, IdP: prov, Box: h.box, Log: log, Now: h.clock.Now}
	stateKey := make([]byte, 32)
	_, _ = rand.Read(stateKey)
	s, err := New(Config{
		Store: st, Tokens: h.tokens, IdP: prov, Box: h.box, StateKey: stateKey, BotToken: botToken,
		PublicURL: publicURL, Notifier: h.notes, Log: log, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(s.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

// api calls a /v1 route with the bot token and decodes a JSON answer.
func (h *harness) api(method, path string, body any, out any) int {
	h.t.Helper()
	return h.apiAs(botToken, method, path, body, out)
}

func (h *harness) apiAs(bearer, method, path string, body any, out any) int {
	h.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

// link asks for a sign-in link and returns its URL.
func (h *harness) link(user, email, ref string) string {
	h.t.Helper()
	var out struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	code := h.api("POST", "/v1/signin-links", map[string]string{"slackTeam": "T1", "slackUser": user, "slackEmail": email, "ref": ref}, &out)
	if code != http.StatusCreated {
		h.t.Fatalf("signin-links: HTTP %d", code)
	}
	if !strings.HasPrefix(out.URL, publicURL+"/signin/start?state=") {
		h.t.Fatalf("link URL = %s", out.URL)
	}
	return out.URL
}

// get fetches a broker URL (given on PUBLIC_URL) without following redirects.
func (h *harness) get(public string) (*http.Response, string) {
	h.t.Helper()
	u, err := url.Parse(public)
	if err != nil {
		h.t.Fatal(err)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(h.srv.URL + u.RequestURI())
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// start opens a sign-in link and returns where the browser is sent.
func (h *harness) start(link string) string {
	h.t.Helper()
	resp, body := h.get(link)
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("start: HTTP %d: %s", resp.StatusCode, body)
	}
	return resp.Header.Get("Location")
}

// signIn runs the browser part: open the link, sign in at the IdP, and
// return the callback response.
func (h *harness) signIn(link string) (*http.Response, string) {
	h.t.Helper()
	back := h.idp.Browse(h.t, h.start(link))
	return h.get(back.String())
}
