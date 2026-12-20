package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
)

func (h *harness) vendorRow(subject string) (store.VendorTokens, bool) {
	h.t.Helper()
	row, err := h.store.GetVendorTokens(context.Background(), subject, "linear")
	if errors.Is(err, store.ErrNotFound) {
		return store.VendorTokens{}, false
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return row, true
}

// vendorAccount opens a stored access token and asks the fake whose it is.
func (h *harness) vendorAccount(subject string) string {
	h.t.Helper()
	row, ok := h.vendorRow(subject)
	if !ok {
		h.t.Fatalf("%s has no linear row", subject)
	}
	tok, err := h.box.Open(row.AccessEnc, vault.AccessAAD(subject, "linear"))
	if err != nil {
		h.t.Fatal(err)
	}
	a, ok := h.vendor.AccountOf(tok.Reveal())
	if !ok {
		h.t.Fatal("stored token is not live at the vendor")
	}
	return a
}

func TestConnectStoresEncryptedTokens(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	link := h.connectLink("U1", "linear", "rerun-7")

	// The first page names the account about to be linked and does not send
	// the browser anywhere (link scanners fetch it).
	resp, body := h.get(link)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Connect Linear for alice@acme.dev") ||
		!strings.Contains(body, `<form class="actions" method="post" action="/connect/linear/continue">`) ||
		!strings.Contains(body, "/connect/linear/cancel?") {
		t.Fatalf("start page: HTTP %d: %s", resp.StatusCode, body)
	}
	// Continue posts to the broker, which redirects to the vendor: the
	// page admits that redirect in form-action.
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+h.vendor.URL) {
		t.Fatalf("CSP = %s", csp)
	}
	// The page sets the link's cookie: HttpOnly, SameSite=Lax, on the
	// vendor's connect paths, for the life of the link.
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, "connect_") {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/connect/linear/" ||
		cookie.MaxAge <= 0 || cookie.MaxAge > 600 || strings.Contains(link, cookie.Value) {
		t.Fatalf("connect cookie = %+v", cookie)
	}
	resp, _ = h.cont(h.jar, link)
	auth, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.HasPrefix(auth.String(), h.vendor.URL+"/authorize?") || auth.Query().Get("code_challenge_method") != "S256" ||
		auth.Query().Get("redirect_uri") != publicURL+"/connect/linear/callback" || auth.Query().Get("scope") != "read" ||
		auth.Query().Get("resource") != h.vendor.MCPURL() {
		t.Fatalf("authorize URL = %s", auth)
	}

	resp, body = h.connect(link, "alice")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Linear is connected") || !strings.Contains(body, "alice@acme.dev") {
		t.Fatalf("callback: HTTP %d: %s", resp.StatusCode, body)
	}
	if h.vendorAccount("sub-alice") != "alice" {
		t.Fatal("stored token is not alice's")
	}
	row, _ := h.vendorRow("sub-alice")
	for _, v := range h.vendor.Issued() {
		if strings.Contains(string(row.AccessEnc)+string(row.RefreshEnc), v) {
			t.Fatal("a token is stored in the clear")
		}
	}
	if row.RefreshEnc == nil || strings.Join(row.Scopes, " ") != "read" {
		t.Fatalf("row %+v", row)
	}
	var connected []notify.Event
	for _, ev := range h.notes.Events() {
		if ev.Type == notify.VendorConnected {
			connected = append(connected, ev)
		}
	}
	if len(connected) != 1 || connected[0] != (notify.Event{Type: notify.VendorConnected, SlackTeam: "T1", SlackUser: "U1", Vendor: "linear", Ref: "rerun-7"}) {
		t.Fatalf("events %+v", connected)
	}
	// The link is used up.
	if resp, body := h.cont(h.jar, link); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "already been used") {
		t.Fatalf("reused link: HTTP %d: %s", resp.StatusCode, body)
	}
	if resp, _ := h.get(publicURL + "/connected"); resp.StatusCode != http.StatusOK {
		t.Fatal("static page")
	}
}

func TestSignInStateCannotConnect(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	signin, _ := url.Parse(h.link("U1", "alice@acme.dev", "r"))
	state := signin.Query().Get("state")
	for _, path := range []string{
		"/connect/linear/start?state=" + url.QueryEscape(state),
		"/connect/linear/callback?code=x&state=" + url.QueryEscape(state),
	} {
		if resp, body := h.get(publicURL + path); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "not valid") {
			t.Fatalf("%s: HTTP %d: %s", path, resp.StatusCode, body)
		}
	}
	if resp, body := h.postIn(h.jar, publicURL+"/connect/linear/continue", url.Values{"state": {state}}); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "not valid") {
		t.Fatalf("continue: HTTP %d: %s", resp.StatusCode, body)
	}
	// And the other way round: a connect state does not finish a sign-in.
	link, _ := url.Parse(h.connectLink("U1", "linear", "r"))
	if resp, _ := h.get(publicURL + "/signin/callback?code=x&state=" + url.QueryEscape(link.Query().Get("state"))); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("connect state at sign-in callback: HTTP %d", resp.StatusCode)
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("something was stored")
	}
}

func TestConnectStateBoundToItsPerson(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	h.signedIn("U2", bob)
	aliceLink, _ := url.Parse(h.connectLink("U1", "linear", "ra"))
	bobLink, _ := url.Parse(h.connectLink("U2", "linear", "rb"))

	// Bob cannot point Alice's state at himself: the MAC covers the row id.
	aliceID, _, _ := strings.Cut(aliceLink.Query().Get("state"), ".")
	_, bobMAC, _ := strings.Cut(bobLink.Query().Get("state"), ".")
	forged := publicURL + "/connect/linear/start?state=" + url.QueryEscape(aliceID+"."+bobMAC)
	if resp, _ := h.get(forged); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged state: HTTP %d", resp.StatusCode)
	}
	// Whoever's browser finishes Alice's link, the tokens are stored for
	// Alice (the page told them whose account it was), never for Bob.
	if resp, body := h.connect(aliceLink.String(), "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: HTTP %d: %s", resp.StatusCode, body)
	}
	if _, ok := h.vendorRow("sub-bob"); ok {
		t.Fatal("bob got tokens from alice's link")
	}
	if h.vendorAccount("sub-alice") != "alice" {
		t.Fatal("alice's row")
	}
	// A link for another vendor path is refused.
	if resp, _ := h.get(publicURL + "/connect/github/start?state=" + url.QueryEscape(bobLink.Query().Get("state"))); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown vendor path: HTTP %d", resp.StatusCode)
	}
}

func TestConnectAccessDenied(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	link := h.connectLink("U1", "linear", "r")
	h.vendor.Deny(true)
	resp, body := h.connect(link, "alice")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Not connected") || !strings.Contains(body, "Nothing was stored") {
		t.Fatalf("denied: HTTP %d: %s", resp.StatusCode, body)
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("tokens stored after access_denied")
	}
	for _, ev := range h.notes.Events() {
		if ev.Type == notify.VendorConnected {
			t.Fatal("vendor_connected sent after access_denied")
		}
	}
	// The link was not used up: the person can try again.
	h.vendor.Deny(false)
	if resp, body := h.connect(link, "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("retry: HTTP %d: %s", resp.StatusCode, body)
	}
}

func TestConnectCancel(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	link, _ := url.Parse(h.connectLink("U1", "linear", "r"))
	resp, body := h.get(publicURL + "/connect/linear/cancel?state=" + url.QueryEscape(link.Query().Get("state")))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Not connected") {
		t.Fatalf("cancel: HTTP %d: %s", resp.StatusCode, body)
	}
	if resp, _ := h.get(link.String()); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("a cancelled link must be used up")
	}
}

func TestConnectLinkAPI(t *testing.T) {
	h := newHarness(t)
	var e apiError
	if code := h.api("POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "vendor": "linear"}, &e); code != http.StatusNotFound || e.Error != "not_signed_in" || e.Reason != "none" {
		t.Fatalf("unknown person: %d %+v", code, e)
	}
	h.signedIn("U1", alice)
	if code := h.api("POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "vendor": "stripe"}, &e); code != http.StatusNotFound || e.Error != "unknown_vendor" {
		t.Fatalf("unknown vendor: %d %+v", code, e)
	}
	if code := h.api("POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusBadRequest {
		t.Fatalf("no vendor: %d", code)
	}
	if code := h.apiAs("wrong", "POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "vendor": "linear"}, nil); code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: %d", code)
	}
	h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil)
	e = apiError{}
	if code := h.api("POST", "/v1/connect-links", map[string]string{"slackTeam": "T1", "slackUser": "U1", "vendor": "linear"}, &e); code != http.StatusNotFound || e.Reason != "signed_out" {
		t.Fatalf("signed out: %d %+v", code, e)
	}
	// Links expire after 10 minutes.
	h.signedIn("U1", alice)
	link := h.connectLink("U1", "linear", "r")
	h.clock.Add(11 * time.Minute)
	if resp, body := h.get(link); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "expired") {
		t.Fatalf("expired: HTTP %d: %s", resp.StatusCode, body)
	}
}

// TestConnectLinkDiesAtSignOut: a connect link made before a sign-out
// stores nothing after it, at any of its steps.
func TestConnectLinkDiesAtSignOut(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	link := h.connectLink("U1", "linear", "r")
	if resp, body := h.get(link); resp.StatusCode != http.StatusOK {
		t.Fatalf("start: HTTP %d: %s", resp.StatusCode, body)
	}
	resp, body := h.cont(h.jar, link)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("continue: HTTP %d: %s", resp.StatusCode, body)
	}
	h.vendor.SetAccount("alice")
	back := h.vendor.Browse(h.t, resp.Header.Get("Location")).String()

	if code := h.api("POST", "/v1/signout", map[string]string{"slackTeam": "T1", "slackUser": "U1"}, nil); code != http.StatusNoContent {
		t.Fatalf("signout: %d", code)
	}
	// In this order: the callback uses the link up.
	for i, step := range []func() (*http.Response, string){
		func() (*http.Response, string) { return h.get(link) },
		func() (*http.Response, string) { return h.cont(h.jar, link) },
		func() (*http.Response, string) { return h.get(back) },
	} {
		if resp, body := step(); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Link not usable") {
			t.Fatalf("step %d after sign-out: HTTP %d: %s", i, resp.StatusCode, body)
		}
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("tokens stored after sign-out")
	}
}

type connectionsBody struct {
	SignedIn bool   `json:"signedIn"`
	Email    string `json:"email"`
	Vendors  []struct {
		Vendor      string     `json:"vendor"`
		Name        string     `json:"name"`
		Connected   bool       `json:"connected"`
		ConnectedAt *time.Time `json:"connectedAt"`
		Scopes      []string   `json:"scopes"`
	} `json:"vendors"`
}

func TestConnectionsAndDisconnect(t *testing.T) {
	h := newHarness(t)
	var c connectionsBody
	if code := h.api("GET", "/v1/users/T1/U1/connections", nil, &c); code != http.StatusOK || c.SignedIn || len(c.Vendors) != 1 || c.Vendors[0].Connected {
		t.Fatalf("nobody: %d %+v", code, c)
	}
	h.signedIn("U1", alice)
	c = connectionsBody{}
	h.api("GET", "/v1/users/T1/U1/connections", nil, &c)
	if !c.SignedIn || c.Email != "alice@acme.dev" || c.Vendors[0].Vendor != "linear" || c.Vendors[0].Name != "Linear" || c.Vendors[0].Connected {
		t.Fatalf("signed in, not connected: %+v", c)
	}
	h.connect(h.connectLink("U1", "linear", "r"), "alice")
	c = connectionsBody{}
	resp := h.rawAPI("GET", "/v1/users/T1/U1/connections")
	if err := json.Unmarshal([]byte(resp), &c); err != nil {
		t.Fatal(err)
	}
	if !c.Vendors[0].Connected || c.Vendors[0].ConnectedAt == nil || strings.Join(c.Vendors[0].Scopes, ",") != "read" {
		t.Fatalf("connected: %+v", c)
	}
	for _, v := range h.vendor.Issued() {
		if strings.Contains(resp, v) {
			t.Fatal("connections answer holds a token")
		}
	}

	if code := h.api("DELETE", "/v1/users/T1/U1/connections/stripe", nil, nil); code != http.StatusNotFound {
		t.Fatalf("unknown vendor: %d", code)
	}
	if code := h.apiAs("", "DELETE", "/v1/users/T1/U1/connections/linear", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", code)
	}
	if code := h.api("DELETE", "/v1/users/T1/U1/connections/linear", nil, nil); code != http.StatusNoContent {
		t.Fatalf("disconnect: %d", code)
	}
	if len(h.vendor.Revoked()) != 1 {
		t.Fatal("not revoked at the vendor")
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("row left after disconnect")
	}
	if code := h.api("DELETE", "/v1/users/T1/U1/connections/linear", nil, nil); code != http.StatusNoContent {
		t.Fatalf("second disconnect: %d", code)
	}
	if code := h.api("DELETE", "/v1/users/T1/U9/connections/linear", nil, nil); code != http.StatusNoContent {
		t.Fatalf("unknown person: %d", code)
	}
}

// TestVendorTokenDeletionRules (reviewer M6): an expired or refused company
// sign-in keeps the vendor tokens; Disconnect and Sign out remove them.
func TestVendorTokenDeletionRules(t *testing.T) {
	h := newHarness(t)
	who := map[string]string{"slackTeam": "T1", "slackUser": "U1"}
	h.signedIn("U1", alice)
	h.signedIn("U2", bob)
	h.connect(h.connectLink("U1", "linear", "r1"), "alice")
	h.connect(h.connectLink("U2", "linear", "r2"), "bob")

	// The company refresh token is refused: Alice must sign in again, but
	// her Linear connection stays.
	h.clock.Add(20 * time.Minute) // past the cached access token
	h.idp.FailRefresh("invalid_grant", http.StatusBadRequest)
	var e apiError
	if code := h.api("POST", "/v1/token", who, &e); code != http.StatusNotFound || e.Reason != "expired" {
		t.Fatalf("token: %d %+v", code, e)
	}
	if _, ok := h.vendorRow("sub-alice"); !ok {
		t.Fatal("an expired sign-in deleted vendor tokens")
	}
	var c connectionsBody
	h.api("GET", "/v1/users/T1/U1/connections", nil, &c)
	if c.SignedIn || !c.Vendors[0].Connected {
		t.Fatalf("expired sign-in: %+v", c)
	}
	h.idp.FailRefresh("", 0)

	// Sign out removes every vendor connection of that person only.
	if code := h.api("POST", "/v1/signout", who, nil); code != http.StatusNoContent {
		t.Fatalf("signout: %d", code)
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("sign out left vendor tokens")
	}
	if _, ok := h.vendorRow("sub-bob"); !ok {
		t.Fatal("alice's sign-out removed bob's tokens")
	}
}

func (h *harness) rawAPI(method, path string) string {
	h.t.Helper()
	return h.rawAPIBody(method, path, "")
}

func (h *harness) rawAPIBody(method, path, body string) string {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+botToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestConnectBoundToBrowser (review step3 F7): a connect link finishes only
// in the browser that opened its page. Alice's Continue, or the vendor URL
// her Continue leads to, sent to Bob, cannot store Bob's Linear under
// Alice's account without Bob seeing the page that names her.
func TestConnectBoundToBrowser(t *testing.T) {
	h := newHarness(t)
	h.signedIn("U1", alice)
	link := h.connectLink("U1", "linear", "r")
	bobBrowser := newJar()

	// Continue without having opened the page (a forwarded form, or a
	// cross-site POST, which does not carry a SameSite=Lax cookie).
	if resp, body := h.cont(bobBrowser, link); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "another browser") {
		t.Fatalf("continue in another browser: HTTP %d: %s", resp.StatusCode, body)
	}

	// Alice's browser opens the page and presses Continue; the vendor URL
	// it is sent to is finished in Bob's browser, as Bob.
	if resp, body := h.get(link); resp.StatusCode != http.StatusOK {
		t.Fatalf("start: HTTP %d: %s", resp.StatusCode, body)
	}
	resp, body := h.cont(h.jar, link)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("continue: HTTP %d: %s", resp.StatusCode, body)
	}
	authURL := resp.Header.Get("Location")
	h.vendor.SetAccount("bob")
	back := h.vendor.Browse(t, authURL)
	resp, body = h.getIn(bobBrowser, back.String())
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Nothing was stored") {
		t.Fatalf("callback in another browser: HTTP %d: %s", resp.StatusCode, body)
	}
	if _, ok := h.vendorRow("sub-alice"); ok {
		t.Fatal("bob's account was stored under alice")
	}

	// A browser holding another link's cookie does not pass either.
	other := h.connectLink("U1", "linear", "r2")
	if resp, _ := h.getIn(bobBrowser, other); resp.StatusCode != http.StatusOK {
		t.Fatal("start of the other link")
	}
	if resp, _ := h.getIn(bobBrowser, h.vendor.Browse(t, authURL).String()); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("callback with another link's cookie: HTTP %d", resp.StatusCode)
	}

	// The link was not used up: Alice finishes it in her own browser, and
	// her cookie is cleared afterwards.
	h.vendor.SetAccount("alice")
	resp, body = h.get(h.vendor.Browse(t, authURL).String())
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "alice@acme.dev") {
		t.Fatalf("callback in alice's browser: HTTP %d: %s", resp.StatusCode, body)
	}
	if h.vendorAccount("sub-alice") != "alice" {
		t.Fatal("alice's row")
	}
	cleared := false
	for _, c := range resp.Cookies() {
		cleared = cleared || (strings.HasPrefix(c.Name, "connect_") && c.MaxAge < 0)
	}
	if !cleared {
		t.Fatal("the link's cookie must be cleared after connecting")
	}
}
