package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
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
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendortest"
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
	vendor *vendortest.Server // the fake Linear
	vault  *vault.Vault
	jar    http.CookieJar // the browser's cookies (get and post)
	drops  *dropRecorder  // the MCP gateway's upstream sessions
}

// dropRecorder stands in for the gateway's Upstreams and records drops.
type dropRecorder struct {
	mu    sync.Mutex
	drops []string // "subject/vendor"
}

func (d *dropRecorder) Drop(subject, vendor string) {
	d.mu.Lock()
	d.drops = append(d.drops, subject+"/"+vendor)
	d.mu.Unlock()
}

// take returns the drops so far and forgets them.
func (d *dropRecorder) take() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.drops
	d.drops = nil
	return out
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{t: t, idp: idptest.New(t), notes: &fakeNotifier{}, logs: &syncBuffer{}, clock: &clock{}, jar: newJar(), drops: &dropRecorder{}}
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
	h.vendor = vendortest.New(t)
	lin, err := linear.New(linear.Config{MCPURL: h.vendor.MCPURL(), RedirectURL: publicURL + "/connect/linear/callback", Store: st, Box: h.box, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	h.vault = &vault.Vault{Store: st, Box: h.box, Vendors: vendors.NewRegistry(lin), Log: log, Now: h.clock.Now}
	stateKey := make([]byte, 32)
	_, _ = rand.Read(stateKey)
	s, err := New(Config{
		Store: st, Tokens: h.tokens, IdP: prov, Box: h.box, StateKey: stateKey, BotToken: botToken,
		PublicURL: publicURL, Notifier: h.notes, Log: log, Now: h.clock.Now,
		Vault: h.vault, Vendors: h.vault.Vendors, Missing: st, Sessions: h.drops,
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

func newJar() http.CookieJar {
	j, _ := cookiejar.New(nil)
	return j
}

// get fetches a broker URL (given on PUBLIC_URL) in the harness's browser,
// without following redirects.
func (h *harness) get(public string) (*http.Response, string) {
	h.t.Helper()
	return h.getIn(h.jar, public)
}

// getIn is get in another browser (its own cookie jar).
func (h *harness) getIn(jar http.CookieJar, public string) (*http.Response, string) {
	h.t.Helper()
	return h.do(jar, http.MethodGet, public, nil)
}

// postIn posts a form to a broker path in the browser with jar.
func (h *harness) postIn(jar http.CookieJar, public string, form url.Values) (*http.Response, string) {
	h.t.Helper()
	return h.do(jar, http.MethodPost, public, form)
}

func (h *harness) do(jar http.CookieJar, method, public string, form url.Values) (*http.Response, string) {
	h.t.Helper()
	u, err := url.Parse(public)
	if err != nil {
		h.t.Fatal(err)
	}
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, h.srv.URL+u.RequestURI(), body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.Do(req)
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

// signedIn signs a Slack user in as the fake IdP person given.
func (h *harness) signedIn(user string, who idptest.User) {
	h.t.Helper()
	h.idp.SetUser(who)
	if resp, body := h.signIn(h.link(user, who.Email, "r-"+user)); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("sign-in %s: HTTP %d: %s", user, resp.StatusCode, body)
	}
}

var (
	alice = idptest.User{Subject: "sub-alice", Email: "alice@acme.dev", EmailVerified: true, Groups: []string{"people-ops"}}
	bob   = idptest.User{Subject: "sub-bob", Email: "bob@acme.dev", EmailVerified: true, Groups: []string{"finance"}}
)

// connectLink asks for a connect link and returns its URL.
func (h *harness) connectLink(user, vendor, ref string) string {
	h.t.Helper()
	var out struct {
		URL string `json:"url"`
	}
	code := h.api("POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": user, "vendor": vendor, "ref": ref}, &out)
	if code != http.StatusCreated {
		h.t.Fatalf("connect-links: HTTP %d", code)
	}
	if !strings.HasPrefix(out.URL, publicURL+"/connect/"+vendor+"/start?state=") {
		h.t.Fatalf("connect URL = %s", out.URL)
	}
	return out.URL
}

// connect plays the browser through a connect link as the vendor account
// given: the confirmation page, Continue, the vendor, and the callback.
func (h *harness) connect(link, account string) (*http.Response, string) {
	h.t.Helper()
	if resp, body := h.get(link); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("connect start: HTTP %d: %s", resp.StatusCode, body)
	}
	resp, body := h.cont(h.jar, link)
	if resp.StatusCode != http.StatusSeeOther {
		h.t.Fatalf("continue: HTTP %d: %s", resp.StatusCode, body)
	}
	h.vendor.SetAccount(account)
	return h.get(h.vendor.Browse(h.t, resp.Header.Get("Location")).String())
}

// cont presses Continue on a connect link's page in the browser with jar.
func (h *harness) cont(jar http.CookieJar, link string) (*http.Response, string) {
	h.t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.postIn(jar, publicURL+strings.TrimSuffix(u.Path, "/start")+"/continue", url.Values{"state": {u.Query().Get("state")}})
}
