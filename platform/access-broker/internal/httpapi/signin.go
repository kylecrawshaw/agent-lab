package httpapi

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
)

//go:embed pages/*.html
var pageFiles embed.FS

var pages = map[string]*template.Template{
	"signed_in":        template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/signed_in.html")),
	"signed_in_static": template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/signed_in_static.html")),
	"error":            template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/error.html")),
	"connect":          template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/connect.html")),
	"connected":        template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/connected.html")),
	"connected_static": template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/connected_static.html")),
	"notice":           template.Must(template.ParseFS(pageFiles, "pages/layout.html", "pages/notice.html")),
}

// replaceURL swaps the callback URL in the address bar for /signed-in, so a
// reload shows the static page instead of replaying a used link.
const replaceURL = `history.replaceState(null, "", "/signed-in");`

// replaceConnectedURL does the same for the connect callback.
const replaceConnectedURL = `history.replaceState(null, "", "/connected");`

func scriptHash(script string) string {
	sum := sha256.Sum256([]byte(script))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// scriptHashes are the only inline scripts the pages' CSP allows.
var scriptHashes = scriptHash(replaceURL) + " " + scriptHash(replaceConnectedURL)

type pageData struct {
	Title    string
	Heading  string
	Message  string
	Email    string
	Expected string
	Script   template.JS
	// Connect pages.
	Vendor      string
	Scopes      string
	ContinueURL string // where the Continue form posts
	State       string // the link's state, posted with Continue
	CancelURL   string
	// formAction is one more origin the page's forms may lead to (the
	// vendor's authorization endpoint, which Continue redirects to).
	formAction string
}

func (s *Server) render(w http.ResponseWriter, status int, name string, d pageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	formAction := "'self'"
	if d.formAction != "" {
		formAction += " " + d.formAction
	}
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src "+scriptHashes+"; frame-ancestors 'none'; form-action "+formAction)
	w.WriteHeader(status)
	if err := pages[name].ExecuteTemplate(w, "layout", d); err != nil {
		s.log.Error("render page", "page", name, "error", err)
	}
}

func (s *Server) failPage(w http.ResponseWriter, status int, heading, message string) {
	s.render(w, status, "error", pageData{Title: heading, Heading: heading, Message: message})
}

func (s *Server) badLink(w http.ResponseWriter, err error) {
	msg := "This sign-in link is not valid."
	switch {
	case errors.Is(err, store.ErrStateUsed):
		msg = "This sign-in link has already been used."
	case errors.Is(err, store.ErrStateExpired):
		msg = "This sign-in link has expired. Links work for 10 minutes."
	}
	s.failPage(w, http.StatusBadRequest, "Sign-in link not usable", msg)
}

func (s *Server) signinRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /signin/start", s.signinStart)
	mux.HandleFunc("GET /signin/callback", s.signinCallback)
	mux.HandleFunc("GET /signed-in", func(w http.ResponseWriter, _ *http.Request) {
		s.render(w, http.StatusOK, "signed_in_static", pageData{Title: "Signed in"})
	})
}

// signinStart sends the browser to the IdP. It checks the link but does not
// use it up: chat apps and mail scanners fetch links before people click.
func (s *Server) signinStart(w http.ResponseWriter, r *http.Request) {
	value := r.URL.Query().Get("state")
	id, ok := s.states.verify(store.KindSignIn, value)
	if !ok {
		s.badLink(w, nil)
		return
	}
	st, err := s.store.GetState(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && st.Kind != store.KindSignIn):
		s.badLink(w, nil)
		return
	case err != nil:
		s.log.Error("read sign-in state", "error", err)
		s.failPage(w, http.StatusInternalServerError, "Something went wrong", "The broker could not read this link. Try again in a minute.")
		return
	case !st.UsedAt.IsZero():
		s.badLink(w, store.ErrStateUsed)
		return
	case !s.now().Before(st.ExpiresAt):
		s.badLink(w, store.ErrStateExpired)
		return
	}
	authURL, err := s.idp.AuthURL(r.Context(), value, st.Nonce, oauth2.S256ChallengeFromVerifier(st.PKCEVerifier), st.SlackEmail)
	if err != nil {
		s.log.Warn("identity provider unavailable", "error", err)
		s.failPage(w, http.StatusServiceUnavailable, "Sign-in is unavailable", "The company sign-in service did not answer. Try the link again in a minute.")
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, authURL, http.StatusFound)
}

var oauthCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

// signinCallback finishes sign-in: it uses up the link, exchanges the code,
// checks the nonce, the verified email against the Slack email the link was
// made for, and the binding between Slack person and IdP account, stores the
// encrypted refresh token, and tells the bot.
func (s *Server) signinCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	id, ok := s.states.verify(store.KindSignIn, q.Get("state"))
	if !ok {
		s.badLink(w, nil)
		return
	}
	if e := q.Get("error"); e != "" {
		// Cancelled or refused at the IdP. The link is not used up, so the
		// person can open it again while it lasts.
		if !oauthCode.MatchString(e) {
			e = "other"
		}
		entry := store.AuditEntry{Action: store.ActionSignInRefused, Detail: "identity provider: " + e}
		if st, err := s.store.GetState(ctx, id); err == nil {
			entry.SlackUser = st.SlackUser
		}
		s.audit(ctx, entry)
		s.failPage(w, http.StatusBadRequest, "Sign-in did not finish", "The company sign-in page did not complete ("+e+"). Open the link from Slack again to retry.")
		return
	}
	st, err := s.store.ConsumeState(ctx, id)
	if err == nil && st.Kind != store.KindSignIn {
		err = store.ErrNotFound
	}
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrStateUsed) && !errors.Is(err, store.ErrStateExpired) {
			s.log.Error("consume sign-in state", "error", err)
		}
		s.badLink(w, err)
		return
	}
	refuse := func(status int, why, heading, message, expected string) {
		s.audit(ctx, store.AuditEntry{SlackUser: st.SlackUser, Action: store.ActionSignInRefused, Detail: why})
		s.log.Info("sign-in refused", "slackUser", st.SlackUser, "reason", why)
		s.render(w, status, "error", pageData{Title: heading, Heading: heading, Message: message, Expected: expected})
	}

	tok, err := s.idp.Exchange(ctx, q.Get("code"), st.PKCEVerifier)
	if err != nil {
		s.log.Warn("code exchange failed", "slackUser", st.SlackUser, "error", err)
		refuse(http.StatusBadGateway, "code exchange failed", "Sign-in did not finish",
			"The company sign-in service did not accept the sign-in. Ask again in Slack for a new link.", "")
		return
	}
	c := tok.ID
	// Whatever is refused below, end the IdP session just made, so the
	// browser is not silently signed in as the wrong account next time.
	// Not when that account already has a stored sign-in: the session may
	// be the one its refresh token lives in (a browser that still held that
	// person's IdP session), and ending it would sign them out of Slack too.
	logout := func() {
		if u, err := s.store.UserBySubject(ctx, c.Subject); err == nil && u.RefreshEnc != nil {
			s.log.Info("identity provider session kept: the account has a stored sign-in", "subject", c.Subject)
			return
		}
		if err := s.idp.Logout(ctx, tok.Refresh); err != nil {
			s.log.Warn("identity provider logout failed", "error", err)
		}
	}
	switch {
	case c.Nonce != st.Nonce:
		logout()
		refuse(http.StatusBadRequest, "nonce mismatch", "Sign-in did not finish",
			"The sign-in answer did not match this link. Ask again in Slack for a new link.", "")
		return
	case !c.EmailVerified:
		logout()
		refuse(http.StatusForbidden, "email not verified", "Email not verified",
			"Your company account's email address is not verified, so it cannot be matched to Slack.", "")
		return
	case !strings.EqualFold(strings.TrimSpace(c.Email), st.SlackEmail):
		logout()
		refuse(http.StatusForbidden, "email differs from slack", "Wrong account",
			"You signed in as "+c.Email+", but your Slack profile says "+st.SlackEmail+".", st.SlackEmail)
		return
	}

	u := store.User{
		Subject: c.Subject, Issuer: c.Issuer, Email: c.Email, SlackTeam: st.SlackTeam, SlackUser: st.SlackUser,
		RefreshEnc: s.box.Seal(tok.Refresh, tokens.RefreshAAD(c.Subject)), RefreshExpiresAt: tok.RefreshExpiry,
		SignedInAt: s.now(),
	}
	switch err := s.store.UpsertUser(ctx, u); {
	case errors.Is(err, store.ErrSlackUserBound):
		logout()
		refuse(http.StatusForbidden, "slack user bound to another account", "Slack account already linked",
			"Your Slack account is linked to a different company account that is still signed in. That sign-in has to end before another account can take its place.", "")
		return
	case errors.Is(err, store.ErrSubjectBound):
		logout()
		refuse(http.StatusForbidden, "account bound to another slack user", "Company account already linked",
			"The company account "+c.Email+" is already linked to another Slack account.", "")
		return
	case err != nil:
		s.log.Error("store user", "error", err)
		s.failPage(w, http.StatusInternalServerError, "Something went wrong", "The broker could not save your sign-in. Ask again in Slack.")
		return
	}
	s.audit(ctx, store.AuditEntry{Subject: u.Subject, SlackUser: u.SlackUser, Action: store.ActionSignIn})
	s.tokens.Seed(ctx, u, tok)
	s.log.Info("signed in", "subject", u.Subject, "slackUser", u.SlackUser)

	if err := s.notifier.Send(ctx, notify.Event{Type: notify.SignedIn, SlackTeam: u.SlackTeam, SlackUser: u.SlackUser, Ref: st.Ref}); err != nil {
		// The person's next message passes the gate anyway.
		s.log.Warn("signed_in event not delivered", "slackUser", u.SlackUser, "error", err)
	}
	s.render(w, http.StatusOK, "signed_in", pageData{Title: "Signed in", Email: c.Email, Script: template.JS(replaceURL)})
}
