package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idptest"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
)

func TestSignInHappyPath(t *testing.T) {
	h := newHarness(t)
	link := h.link("U1", "Alice@Acme.dev", "ref-1")

	// The browser goes to the IdP's public address with PKCE and a nonce.
	auth, err := url.Parse(h.start(link))
	if err != nil {
		t.Fatal(err)
	}
	if auth.Host != "localhost:8094" || auth.Query().Get("code_challenge_method") != "S256" || auth.Query().Get("nonce") == "" {
		t.Fatalf("authorization URL = %s", auth)
	}
	if auth.Query().Get("redirect_uri") != publicURL+"/signin/callback" {
		t.Fatalf("redirect_uri = %s", auth.Query().Get("redirect_uri"))
	}

	resp, body := h.get(h.idp.Browse(t, auth.String()).String())
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "signed in as alice@acme.dev") {
		t.Fatalf("callback: HTTP %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), scriptHash(replaceURL)) {
		t.Fatal("pages must carry a CSP that admits only the address-bar script")
	}
	if !strings.Contains(body, "<script>"+replaceURL+"</script>") {
		t.Fatalf("the script must render verbatim for its CSP hash to match: %s", body)
	}

	u, err := h.store.UserBySlack(context.Background(), "T1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	if u.Subject != "sub-alice" || u.Email != "alice@acme.dev" || u.Issuer != h.idp.Issuer || u.RefreshEnc == nil {
		t.Fatalf("stored user = %+v", u)
	}
	rt, err := h.box.Open(u.RefreshEnc, tokens.RefreshAAD(u.Subject))
	if err != nil || !strings.HasPrefix(rt.Reveal(), "refresh-") {
		t.Fatalf("refresh token not stored encrypted: %v", err)
	}
	ev := h.notes.Events()
	if len(ev) != 1 || ev[0] != (notify.Event{Type: notify.SignedIn, SlackTeam: "T1", SlackUser: "U1", Ref: "ref-1"}) {
		t.Fatalf("events = %+v", ev)
	}

	// The token API now answers from the sign-in's own access token.
	var tok struct {
		AccessToken string    `json:"accessToken"`
		ExpiresAt   time.Time `json:"expiresAt"`
		Subject     string    `json:"subject"`
		Email       string    `json:"email"`
		Groups      []string  `json:"groups"`
	}
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, &tok); code != http.StatusOK {
		t.Fatalf("token: HTTP %d", code)
	}
	if tok.Subject != "sub-alice" || tok.Email != "alice@acme.dev" || len(tok.Groups) != 1 || tok.Groups[0] != "people-ops" {
		t.Fatalf("token response = %+v", tok)
	}
	if d := time.Until(tok.ExpiresAt); d < 14*time.Minute || d > 16*time.Minute {
		t.Fatalf("expiresAt %v away, want about 15 minutes", d)
	}
	if h.idp.RefreshCalls() != 0 {
		t.Fatal("the first token after sign-in must not need a refresh")
	}

	// The callback cannot be replayed; /signed-in is the reload target.
	resp, body = h.get(h.idp.Browse(t, auth.String()).String())
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "already been used") {
		t.Fatalf("reused callback: HTTP %d: %s", resp.StatusCode, body)
	}
	if resp, _ := h.get(publicURL + "/signed-in"); resp.StatusCode != http.StatusOK {
		t.Fatalf("/signed-in: HTTP %d", resp.StatusCode)
	}
}

func TestStartDoesNotConsume(t *testing.T) {
	h := newHarness(t)
	link := h.link("U1", "alice@acme.dev", "r")
	h.start(link) // a link scanner
	h.start(link) // the person
	if resp, body := h.signIn(link); resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if resp, _ := h.get(link); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("start after use: HTTP %d", resp.StatusCode)
	}
}

func assertNothingStored(t *testing.T, h *harness, user string) {
	t.Helper()
	if _, err := h.store.UserBySlack(context.Background(), "T1", user); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s must not be stored: %v", user, err)
	}
	if len(h.notes.Events()) != 0 {
		t.Fatalf("no event expected, got %+v", h.notes.Events())
	}
}

func TestEmailMismatchRefused(t *testing.T) {
	h := newHarness(t)
	h.idp.SetUser(idptest.User{Subject: "sub-bob", Email: "bob@acme.dev", EmailVerified: true, Groups: []string{"finance"}})
	resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "alice@acme.dev") || !strings.Contains(body, "This link is for") {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	assertNothingStored(t, h, "U1")
	if h.idp.Logouts() != 1 {
		t.Fatal("the wrong account's IdP session must be ended")
	}
}

func TestUnverifiedEmailRefused(t *testing.T) {
	h := newHarness(t)
	h.idp.SetUser(idptest.User{Subject: "sub-alice", Email: "alice@acme.dev", EmailVerified: false})
	resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not verified") {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	assertNothingStored(t, h, "U1")
}

func TestNonceMismatchRefused(t *testing.T) {
	h := newHarness(t)
	h.idp.ForceNonce("someone-elses-nonce")
	resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "did not match") {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	assertNothingStored(t, h, "U1")
}

func TestExpiredLinkRefused(t *testing.T) {
	h := newHarness(t)
	link := h.link("U1", "alice@acme.dev", "r")
	auth := h.start(link)
	h.clock.Add(LinkTTL + time.Second)
	if resp, body := h.get(link); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "expired") {
		t.Fatalf("start: HTTP %d: %s", resp.StatusCode, body)
	}
	resp, body := h.get(h.idp.Browse(t, auth).String())
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "expired") {
		t.Fatalf("callback: HTTP %d: %s", resp.StatusCode, body)
	}
	assertNothingStored(t, h, "U1")
}

func TestForgedStateRefused(t *testing.T) {
	h := newHarness(t)
	link := h.link("U1", "alice@acme.dev", "r")
	u, _ := url.Parse(link)
	id, _, _ := strings.Cut(u.Query().Get("state"), ".")
	for _, state := range []string{"", "nodot", id + ".forged", id, "x." + strings.Repeat("A", 43)} {
		if resp, _ := h.get(publicURL + "/signin/start?state=" + url.QueryEscape(state)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("state %q: HTTP %d", state, resp.StatusCode)
		}
		if resp, _ := h.get(publicURL + "/signin/callback?code=c&state=" + url.QueryEscape(state)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("callback state %q: HTTP %d", state, resp.StatusCode)
		}
	}
	// A signin state does not verify as a connect state.
	var s stateSigner
	s.key = []byte(strings.Repeat("k", 32))
	if _, ok := s.verify(store.KindConnect, s.sign(store.KindSignIn, "id1")); ok {
		t.Fatal("state kinds must not be interchangeable")
	}
}

func TestIdPErrorKeepsLink(t *testing.T) {
	h := newHarness(t)
	link := h.link("U1", "alice@acme.dev", "r")
	u, _ := url.Parse(link)
	resp, body := h.get(publicURL + "/signin/callback?error=access_denied&state=" + url.QueryEscape(u.Query().Get("state")))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "access_denied") {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if resp, body := h.signIn(link); resp.StatusCode != http.StatusOK {
		t.Fatalf("retry after cancel: HTTP %d: %s", resp.StatusCode, body)
	}
}

func TestSubjectBoundToOneSlackUser(t *testing.T) {
	h := newHarness(t)
	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r1")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first: HTTP %d: %s", resp.StatusCode, body)
	}
	// A second Slack user whose profile shows the same email cannot take
	// over Alice's account.
	resp, body := h.signIn(h.link("U2", "alice@acme.dev", "r2"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "already linked to another Slack account") {
		t.Fatalf("second: HTTP %d: %s", resp.StatusCode, body)
	}
	if _, err := h.store.UserBySlack(context.Background(), "T1", "U2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("U2 must not be bound: %v", err)
	}
	// And a Slack user already bound cannot switch to another account.
	h.idp.SetUser(idptest.User{Subject: "sub-other", Email: "alice@acme.dev", EmailVerified: true})
	resp, body = h.signIn(h.link("U1", "alice@acme.dev", "r3"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "linked to a different company account") {
		t.Fatalf("rebind: HTTP %d: %s", resp.StatusCode, body)
	}
	if n := len(h.notes.Events()); n != 1 {
		t.Fatalf("%d events, want 1", n)
	}
}

func TestSignInAgainReplacesRefresh(t *testing.T) {
	h := newHarness(t)
	h.signIn(h.link("U1", "alice@acme.dev", "r1"))
	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout: HTTP %d", code)
	}
	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r2")); resp.StatusCode != http.StatusOK {
		t.Fatalf("sign in again: HTTP %d: %s", resp.StatusCode, body)
	}
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusOK {
		t.Fatalf("token after signing in again: HTTP %d", code)
	}
}

// TestRefusalKeepsAnotherPersonsSession (review F1): the link asks the IdP
// for a fresh login with the Slack email as the hint, and a refused sign-in
// as an account that already has a stored sign-in (a browser still holding
// Alice's IdP session opening Bob's link) does not end that session.
func TestRefusalKeepsAnotherPersonsSession(t *testing.T) {
	h := newHarness(t)
	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r1")); resp.StatusCode != http.StatusOK {
		t.Fatalf("alice: HTTP %d: %s", resp.StatusCode, body)
	}
	before, err := h.store.UserBySubject(context.Background(), "sub-alice")
	if err != nil {
		t.Fatal(err)
	}

	bobLink := h.link("U2", "bob@acme.dev", "r2")
	auth, err := url.Parse(h.start(bobLink))
	if err != nil {
		t.Fatal(err)
	}
	if q := auth.Query(); q.Get("prompt") != "login" || q.Get("login_hint") != "bob@acme.dev" {
		t.Fatalf("authorization URL = %s", auth)
	}
	// The fake IdP still signs Alice in.
	resp, body := h.signIn(bobLink)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "bob@acme.dev") {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if n := h.idp.Logouts(); n != 0 {
		t.Fatalf("%d IdP logouts: Alice's session must stay", n)
	}
	after, err := h.store.UserBySubject(context.Background(), "sub-alice")
	if err != nil || string(after.RefreshEnc) != string(before.RefreshEnc) || after.SlackUser != "U1" {
		t.Fatalf("Alice's sign-in changed: %+v, %v", after, err)
	}
	if _, err := h.store.UserBySlack(context.Background(), "T1", "U2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("U2 must not be bound: %v", err)
	}
}

// TestSignedOutSlackUserRebinds (review F2): after an IdP reset the same
// person comes back with a new subject; once the old sign-in has ended
// they can sign in again.
func TestSignedOutSlackUserRebinds(t *testing.T) {
	h := newHarness(t)
	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r1")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first: HTTP %d: %s", resp.StatusCode, body)
	}
	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout: HTTP %d", code)
	}
	h.idp.SetUser(idptest.User{Subject: "sub-alice-new", Email: "alice@acme.dev", EmailVerified: true, Groups: []string{"people-ops"}})
	if resp, body := h.signIn(h.link("U1", "alice@acme.dev", "r2")); resp.StatusCode != http.StatusOK {
		t.Fatalf("after reset: HTTP %d: %s", resp.StatusCode, body)
	}
	u, err := h.store.UserBySlack(context.Background(), "T1", "U1")
	if err != nil || u.Subject != "sub-alice-new" {
		t.Fatalf("UserBySlack = %+v, %v", u, err)
	}
	if code := h.api("POST", "/v1/token", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusOK {
		t.Fatalf("token after rebinding: HTTP %d", code)
	}
}
