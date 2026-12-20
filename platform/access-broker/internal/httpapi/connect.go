package httpapi

import (
	"crypto/hmac"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

// Browser routes for connecting a vendor (step 3). A connect link from the
// bot carries a signed state of kind "connect" bound to one person (IdP
// subject and Slack user) and one vendor. start shows whose account is about
// to be linked and does not use the link up (link scanners fetch it); it
// also sets a cookie for that link in the browser. Continue (a POST from
// that page) goes to the vendor with PKCE; the callback uses the link up,
// exchanges the code and stores the tokens for the state's person only.
// Continue and the callback refuse a browser without the link's cookie, so
// a link, a Continue or a vendor authorization URL passed to someone else
// cannot store their account under the link's person without them seeing
// the page that names that person.
func (s *Server) connectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /connect/{vendor}/start", s.connectStart)
	mux.HandleFunc("POST /connect/{vendor}/continue", s.connectContinue)
	mux.HandleFunc("GET /connect/{vendor}/cancel", s.connectCancel)
	mux.HandleFunc("GET /connect/{vendor}/callback", s.connectCallback)
	mux.HandleFunc("GET /connected", func(w http.ResponseWriter, _ *http.Request) {
		s.render(w, http.StatusOK, "connected_static", pageData{Title: "Connected"})
	})
}

func (s *Server) notice(w http.ResponseWriter, status int, heading, message string) {
	s.render(w, status, "notice", pageData{Title: heading, Heading: heading, Message: message})
}

func (s *Server) badConnectLink(w http.ResponseWriter, err error) {
	msg := "This connect link is not valid. Ask again in Slack for a new one."
	switch {
	case errors.Is(err, store.ErrStateUsed):
		msg = "This connect link has already been used. Ask again in Slack for a new one."
	case errors.Is(err, store.ErrStateExpired):
		msg = "This connect link has expired. Links work for 10 minutes; ask again in Slack for a new one."
	}
	s.notice(w, http.StatusBadRequest, "Connect link not usable", msg)
}

// connectCookie is the name of the cookie that binds a connect link (by its
// states row id) to the browser that opened its start page.
func connectCookie(id string) string { return "connect_" + id }

// connectCookieValue is an HMAC of the row id under STATE_KEY, of another
// kind than the link's own state, so it cannot be read off the link.
func (s *Server) connectCookieValue(id string) string { return s.states.mac("connect-browser", id) }

func (s *Server) setConnectCookie(w http.ResponseWriter, v vendors.Vendor, st store.State) {
	http.SetCookie(w, &http.Cookie{
		Name: connectCookie(st.ID), Value: s.connectCookieValue(st.ID),
		Path: "/connect/" + v.Name() + "/", MaxAge: int(st.ExpiresAt.Sub(s.now()) / time.Second),
		HttpOnly: true, Secure: strings.HasPrefix(s.publicURL, "https://"),
		// Lax: sent on the top-level redirect back from the vendor, not on
		// a POST from another site.
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearConnectCookie(w http.ResponseWriter, v vendors.Vendor, id string) {
	http.SetCookie(w, &http.Cookie{Name: connectCookie(id), Value: "", Path: "/connect/" + v.Name() + "/", MaxAge: -1,
		HttpOnly: true, Secure: strings.HasPrefix(s.publicURL, "https://"), SameSite: http.SameSiteLaxMode})
}

// hasConnectCookie reports whether this browser opened the link's start page.
func (s *Server) hasConnectCookie(r *http.Request, id string) bool {
	c, err := r.Cookie(connectCookie(id))
	return err == nil && hmac.Equal([]byte(c.Value), []byte(s.connectCookieValue(id)))
}

func (s *Server) otherBrowser(w http.ResponseWriter, v vendors.Vendor) {
	s.notice(w, http.StatusForbidden, "Open the link yourself",
		"This connect link was started in another browser, or its page was skipped. Nothing was stored. Open the link from Slack in your own browser, check the account it names, and press Continue there.")
}

// connectState checks a connect link (its state value) for the vendor in
// the path without using it up. It writes the error page and returns false
// when the link is not usable.
func (s *Server) connectState(w http.ResponseWriter, r *http.Request, value string) (vendors.Vendor, store.State, store.User, bool) {
	v, ok := s.vendors.Get(r.PathValue("vendor"))
	if !ok {
		s.notice(w, http.StatusNotFound, "Unknown service", "There is nothing to connect at this address.")
		return nil, store.State{}, store.User{}, false
	}
	id, ok := s.states.verify(store.KindConnect, value)
	if !ok {
		s.badConnectLink(w, nil)
		return nil, store.State{}, store.User{}, false
	}
	st, err := s.store.GetState(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && (st.Kind != store.KindConnect || st.Vendor != v.Name())):
		s.badConnectLink(w, nil)
		return nil, store.State{}, store.User{}, false
	case err != nil:
		s.log.Error("read connect state", "error", err)
		s.notice(w, http.StatusInternalServerError, "Something went wrong", "The broker could not read this link. Try again in a minute.")
		return nil, store.State{}, store.User{}, false
	case !st.UsedAt.IsZero():
		s.badConnectLink(w, store.ErrStateUsed)
		return nil, store.State{}, store.User{}, false
	case !s.now().Before(st.ExpiresAt):
		s.badConnectLink(w, store.ErrStateExpired)
		return nil, store.State{}, store.User{}, false
	}
	u, ok := s.connectPerson(w, r, st)
	return v, st, u, ok
}

// connectPerson finds the person a connect state was made for and checks
// they are still bound to the same Slack user and still signed in: a link
// made before a sign-out stores nothing after it.
func (s *Server) connectPerson(w http.ResponseWriter, r *http.Request, st store.State) (store.User, bool) {
	u, err := s.store.UserBySubject(r.Context(), st.Subject)
	if err == nil && (u.SlackTeam != st.SlackTeam || u.SlackUser != st.SlackUser) {
		err = store.ErrNotFound
	}
	if err == nil && u.RefreshEnc == nil {
		s.log.Info("connect link used after its person signed out", "slackUser", st.SlackUser)
		s.notice(w, http.StatusForbidden, "Link not usable", "This link was made before you signed out. Sign in again in Slack, then ask for a new link.")
		return store.User{}, false
	}
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Error("read person for connect", "error", err)
		}
		s.notice(w, http.StatusForbidden, "Link not usable", "This link was made for someone whose sign-in has changed. Ask again in Slack for a new one.")
		return store.User{}, false
	}
	return u, true
}

// vendorOAuth returns the vendor's client configuration, or writes the
// "unavailable" page.
func (s *Server) vendorOAuth(w http.ResponseWriter, r *http.Request, v vendors.Vendor) (*oauth2.Config, bool) {
	cfg, err := v.OAuth(r.Context())
	if err != nil {
		s.log.Warn("vendor authorization unavailable", "vendor", v.Name(), "error", err)
		s.notice(w, http.StatusServiceUnavailable, v.DisplayName()+" is unavailable",
			"The broker could not reach "+v.DisplayName()+"'s sign-in. Try the link again in a minute.")
		return nil, false
	}
	return cfg, true
}

// connectStart shows "Connect Linear for alice@acme.dev" with Continue and
// Cancel, and sets the link's cookie in this browser.
func (s *Server) connectStart(w http.ResponseWriter, r *http.Request) {
	value := r.URL.Query().Get("state")
	v, st, u, ok := s.connectState(w, r, value)
	if !ok {
		return
	}
	cfg, ok := s.vendorOAuth(w, r, v)
	if !ok {
		return
	}
	// Continue posts to the broker, which redirects to the vendor; the
	// page's form-action must admit that redirect's target too.
	formAction := ""
	if a, err := url.Parse(cfg.Endpoint.AuthURL); err == nil && a.Host != "" {
		formAction = a.Scheme + "://" + a.Host
	}
	base := "/connect/" + url.PathEscape(v.Name())
	s.setConnectCookie(w, v, st)
	s.render(w, http.StatusOK, "connect", pageData{
		Title: "Connect " + v.DisplayName(), Vendor: v.DisplayName(), Email: u.Email,
		Scopes:      "scope " + strings.Join(v.Scopes(), ", "),
		ContinueURL: base + "/continue", State: value,
		CancelURL:  base + "/cancel?" + url.Values{"state": {value}}.Encode(),
		formAction: formAction,
	})
}

// connectContinue sends the browser that opened the start page to the
// vendor.
func (s *Server) connectContinue(w http.ResponseWriter, r *http.Request) {
	value := r.PostFormValue("state")
	v, st, _, ok := s.connectState(w, r, value)
	if !ok {
		return
	}
	if !s.hasConnectCookie(r, st.ID) {
		s.log.Info("connect continue without the link's cookie", "vendor", v.Name(), "slackUser", st.SlackUser)
		s.otherBrowser(w, v)
		return
	}
	cfg, ok := s.vendorOAuth(w, r, v)
	if !ok {
		return
	}
	opts := append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(st.PKCEVerifier)}, vendors.AuthOptions(v)...)
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, cfg.AuthCodeURL(value, opts...), http.StatusSeeOther)
}

// connectCancel uses the link up and stores nothing.
func (s *Server) connectCancel(w http.ResponseWriter, r *http.Request) {
	v, st, _, ok := s.connectState(w, r, r.URL.Query().Get("state"))
	if !ok {
		return
	}
	_, _ = s.store.ConsumeState(r.Context(), st.ID)
	s.notice(w, http.StatusOK, "Not connected", v.DisplayName()+" was not connected. Nothing was stored.")
}

// connectCallback finishes a connect: it uses up the link, exchanges the
// code with the PKCE verifier, stores the tokens encrypted for the link's
// person, and tells the bot.
func (s *Server) connectCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	v, ok := s.vendors.Get(r.PathValue("vendor"))
	if !ok {
		s.notice(w, http.StatusNotFound, "Unknown service", "There is nothing to connect at this address.")
		return
	}
	id, ok := s.states.verify(store.KindConnect, q.Get("state"))
	if !ok {
		s.badConnectLink(w, nil)
		return
	}
	if e := q.Get("error"); e != "" {
		// Refused or cancelled at the vendor. Nothing is stored and the
		// link is not used up, so the person can open it again.
		if !oauthCode.MatchString(e) {
			e = "other"
		}
		entry := store.AuditEntry{Action: store.ActionConnect, Vendor: v.Name(), Detail: "not connected: vendor answered " + e}
		if st, err := s.store.GetState(ctx, id); err == nil {
			entry.Subject, entry.SlackUser = st.Subject, st.SlackUser
		}
		s.audit(ctx, entry)
		if e == "access_denied" {
			s.notice(w, http.StatusOK, "Not connected", v.DisplayName()+" was not connected because access was not allowed. Nothing was stored.")
			return
		}
		s.notice(w, http.StatusBadRequest, "Not connected", v.DisplayName()+"'s sign-in did not finish ("+e+"). Nothing was stored. Open the link from Slack again to retry.")
		return
	}
	// Only the browser that saw the page naming the account may finish the
	// link. The link is not used up, so its person can still finish it.
	if !s.hasConnectCookie(r, id) {
		entry := store.AuditEntry{Action: store.ActionConnect, Vendor: v.Name(), Detail: "not connected: callback in a browser without the link's cookie"}
		if st, err := s.store.GetState(ctx, id); err == nil {
			entry.Subject, entry.SlackUser = st.Subject, st.SlackUser
		}
		s.audit(ctx, entry)
		s.log.Info("connect callback without the link's cookie", "vendor", v.Name(), "slackUser", entry.SlackUser)
		s.otherBrowser(w, v)
		return
	}
	st, err := s.store.ConsumeState(ctx, id)
	if err == nil && (st.Kind != store.KindConnect || st.Vendor != v.Name()) {
		err = store.ErrNotFound
	}
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrStateUsed) && !errors.Is(err, store.ErrStateExpired) {
			s.log.Error("consume connect state", "error", err)
		}
		s.badConnectLink(w, err)
		return
	}
	u, ok := s.connectPerson(w, r, st)
	if !ok {
		return
	}
	tok, err := s.vault.Exchange(ctx, v, u.Subject, q.Get("code"), st.PKCEVerifier)
	if err != nil {
		s.log.Warn("vendor code exchange failed", "vendor", v.Name(), "subject", u.Subject, "error", err)
		s.notice(w, http.StatusBadGateway, "Not connected", v.DisplayName()+" did not accept the sign-in. Nothing was stored. Ask again in Slack for a new link.")
		return
	}
	if err := s.vault.Save(ctx, u.Subject, v.Name(), tok); err != nil {
		s.log.Error("store vendor tokens", "vendor", v.Name(), "subject", u.Subject, "error", err)
		s.notice(w, http.StatusInternalServerError, "Something went wrong", "The broker could not save the connection. Ask again in Slack.")
		return
	}
	s.clearConnectCookie(w, v, st.ID)
	// A session opened with an earlier connection's account goes.
	s.sessions.Drop(u.Subject, v.Name())
	s.audit(ctx, store.AuditEntry{Subject: u.Subject, SlackUser: u.SlackUser, Action: store.ActionConnect, Vendor: v.Name(),
		Detail: "scopes: " + strings.Join(tok.Scopes, " ")})
	s.log.Info("vendor connected", "vendor", v.Name(), "subject", u.Subject, "slackUser", u.SlackUser, "scopes", tok.Scopes)
	ev := notify.Event{Type: notify.VendorConnected, SlackTeam: u.SlackTeam, SlackUser: u.SlackUser, Vendor: v.Name(), Ref: st.Ref}
	if err := s.notifier.Send(ctx, ev); err != nil {
		// /agents connections shows the truth; the person can ask again.
		s.log.Warn("vendor_connected event not delivered", "slackUser", u.SlackUser, "error", err)
	}
	s.render(w, http.StatusOK, "connected", pageData{Title: v.DisplayName() + " connected", Vendor: v.DisplayName(), Email: u.Email,
		Script: template.JS(replaceConnectedURL)})
}
