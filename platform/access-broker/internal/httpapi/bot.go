package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
)

// maxRefLen bounds the bot's opaque reference.
const maxRefLen = 128

func (s *Server) botRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/token", s.botAuth(s.token))
	mux.Handle("POST /v1/signin-links", s.botAuth(s.signinLink))
	mux.Handle("POST /v1/signout", s.botAuth(s.signout))
	mux.Handle("POST /v1/connect-links", s.botAuth(s.connectLink))
	mux.Handle("GET /v1/users/{team}/{user}/connections", s.botAuth(s.connections))
	mux.Handle("DELETE /v1/users/{team}/{user}/connections/{vendor}", s.botAuth(s.disconnect))
	mux.Handle("POST /v1/users/{team}/{user}/missing/claim", s.botAuth(s.claimMissing))
}

// botAuth admits only requests carrying BROKER_BOT_TOKEN as a bearer. Both
// sides are hashed first so the comparison takes the same time whatever the
// length of the presented value.
func (s *Server) botAuth(next http.HandlerFunc) http.Handler {
	want := sha256.Sum256([]byte(s.botToken))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(strings.TrimSpace(got)))
		if !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, apiError{Error: "unauthorized"})
			return
		}
		next(w, r)
	})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return false
	}
	return true
}

type personRequest struct {
	SlackTeam string `json:"slackTeam"`
	SlackUser string `json:"slackUser"`
}

func (p personRequest) valid() bool { return p.SlackTeam != "" && p.SlackUser != "" }

type tokenResponse struct {
	AccessToken string    `json:"accessToken"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Subject     string    `json:"subject"`
	Email       string    `json:"email"`
	Groups      []string  `json:"groups"`
}

// token is POST /v1/token: a short access token for a Slack person.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	var req personRequest
	if !decode(w, r, &req) {
		return
	}
	if !req.valid() {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return
	}
	a, err := s.tokens.Token(r.Context(), req.SlackTeam, req.SlackUser)
	var ns tokens.ErrNotSignedIn
	switch {
	case errors.As(err, &ns):
		writeJSON(w, http.StatusNotFound, apiError{Error: "not_signed_in", Reason: string(ns.Reason)})
		return
	case err != nil:
		s.log.Warn("token unavailable", "slackUser", req.SlackUser, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "idp_unavailable"})
		return
	}
	groups := a.Groups
	if groups == nil {
		groups = []string{}
	}
	writeJSON(w, http.StatusOK, tokenResponse{
		AccessToken: a.Token.Reveal(), // the one place a token leaves the broker
		ExpiresAt:   a.ExpiresAt.UTC().Truncate(time.Second),
		Subject:     a.Subject,
		Email:       a.Email,
		Groups:      groups,
	})
}

type linkRequest struct {
	personRequest
	SlackEmail string `json:"slackEmail"`
	Ref        string `json:"ref"`
}

type linkResponse struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// signinLink is POST /v1/signin-links: a single-use sign-in link.
func (s *Server) signinLink(w http.ResponseWriter, r *http.Request) {
	var req linkRequest
	if !decode(w, r, &req) {
		return
	}
	req.SlackEmail = strings.TrimSpace(req.SlackEmail)
	if !req.valid() || req.SlackEmail == "" || len(req.Ref) > maxRefLen {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return
	}
	st := store.State{
		ID:           randomID(),
		Kind:         store.KindSignIn,
		SlackTeam:    req.SlackTeam,
		SlackUser:    req.SlackUser,
		SlackEmail:   req.SlackEmail,
		Ref:          req.Ref,
		PKCEVerifier: oauth2.GenerateVerifier(),
		Nonce:        randomID(),
		ExpiresAt:    s.now().Add(LinkTTL),
	}
	if err := s.store.PutState(r.Context(), st); err != nil {
		s.log.Error("save sign-in state", "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	s.log.Info("sign-in link issued", "slackUser", req.SlackUser, "expiresAt", st.ExpiresAt)
	writeJSON(w, http.StatusCreated, linkResponse{
		URL:       s.publicURL + "/signin/start?state=" + s.states.sign(store.KindSignIn, st.ID),
		ExpiresAt: st.ExpiresAt.UTC().Truncate(time.Second),
	})
}

// signout is POST /v1/signout: end the person's company sign-in and remove
// every vendor connection they have. It is the person's own explicit action,
// unlike an expired sign-in, which keeps vendor tokens.
func (s *Server) signout(w http.ResponseWriter, r *http.Request) {
	var req personRequest
	if !decode(w, r, &req) {
		return
	}
	if !req.valid() {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return
	}
	if err := s.tokens.SignOut(r.Context(), req.SlackTeam, req.SlackUser); err != nil {
		s.log.Error("sign out", "slackUser", req.SlackUser, "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	if s.vault != nil {
		u, err := s.store.UserBySlack(r.Context(), req.SlackTeam, req.SlackUser)
		if err == nil {
			err = s.vault.Forget(r.Context(), u.Subject)
			for _, name := range s.vendors.Names() {
				s.sessions.Drop(u.Subject, name)
			}
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("remove vendor connections at sign-out", "slackUser", req.SlackUser, "error", err)
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type connectLinkRequest struct {
	personRequest
	Vendor string `json:"vendor"`
	Ref    string `json:"ref"`
}

// connectLink is POST /v1/connect-links: a single-use link for a signed-in
// person to connect a vendor.
func (s *Server) connectLink(w http.ResponseWriter, r *http.Request) {
	var req connectLinkRequest
	if !decode(w, r, &req) {
		return
	}
	if !req.valid() || req.Vendor == "" || len(req.Ref) > maxRefLen {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return
	}
	v, ok := s.vendors.Get(req.Vendor)
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError{Error: "unknown_vendor"})
		return
	}
	u, reason, err := s.signedIn(r, req.SlackTeam, req.SlackUser)
	if err != nil {
		s.log.Error("read person", "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	if reason != "" {
		writeJSON(w, http.StatusNotFound, apiError{Error: "not_signed_in", Reason: string(reason)})
		return
	}
	st := store.State{
		ID:           randomID(),
		Kind:         store.KindConnect,
		SlackTeam:    req.SlackTeam,
		SlackUser:    req.SlackUser,
		Subject:      u.Subject,
		Vendor:       v.Name(),
		Ref:          req.Ref,
		PKCEVerifier: oauth2.GenerateVerifier(),
		ExpiresAt:    s.now().Add(LinkTTL),
	}
	if err := s.store.PutState(r.Context(), st); err != nil {
		s.log.Error("save connect state", "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	s.log.Info("connect link issued", "vendor", v.Name(), "slackUser", req.SlackUser, "expiresAt", st.ExpiresAt)
	writeJSON(w, http.StatusCreated, linkResponse{
		URL:       s.publicURL + "/connect/" + url.PathEscape(v.Name()) + "/start?state=" + s.states.sign(store.KindConnect, st.ID),
		ExpiresAt: st.ExpiresAt.UTC().Truncate(time.Second),
	})
}

// signedIn returns the person bound to a Slack user, or why they are not
// signed in (the same reasons /v1/token gives).
func (s *Server) signedIn(r *http.Request, team, user string) (store.User, tokens.Reason, error) {
	u, err := s.store.UserBySlack(r.Context(), team, user)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return store.User{}, tokens.ReasonNone, nil
	case err != nil:
		return store.User{}, "", err
	case u.RefreshEnc != nil:
		return u, "", nil
	case u.RefreshExpiresAt.IsZero():
		return u, tokens.ReasonSignedOut, nil
	default:
		return u, tokens.ReasonExpired, nil
	}
}

type vendorStatus struct {
	Vendor      string     `json:"vendor"`
	Name        string     `json:"name"`
	Connected   bool       `json:"connected"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	Scopes      []string   `json:"scopes"`
}

type connectionsResponse struct {
	SignedIn bool           `json:"signedIn"`
	Email    string         `json:"email,omitempty"`
	Vendors  []vendorStatus `json:"vendors"`
}

// connections is GET /v1/users/{team}/{user}/connections: what
// /agents connections shows. It never returns token material.
func (s *Server) connections(w http.ResponseWriter, r *http.Request) {
	u, reason, err := s.signedIn(r, r.PathValue("team"), r.PathValue("user"))
	if err != nil {
		s.log.Error("read person", "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	resp := connectionsResponse{SignedIn: reason == "", Email: u.Email, Vendors: []vendorStatus{}}
	have := map[string]store.Connection{}
	if u.Subject != "" && s.vault != nil {
		conns, err := s.vault.Connections(r.Context(), u.Subject)
		if err != nil {
			s.log.Error("list connections", "error", err)
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
			return
		}
		for _, c := range conns {
			have[c.Vendor] = c
		}
	}
	for _, name := range s.vendors.Names() {
		v := s.vendors[name]
		st := vendorStatus{Vendor: name, Name: v.DisplayName(), Scopes: []string{}}
		if c, ok := have[name]; ok {
			at := c.ConnectedAt.UTC().Truncate(time.Second)
			st.Connected, st.ConnectedAt, st.Scopes = true, &at, c.Scopes
		}
		resp.Vendors = append(resp.Vendors, st)
	}
	writeJSON(w, http.StatusOK, resp)
}

// disconnect is DELETE /v1/users/{team}/{user}/connections/{vendor}: revoke
// at the vendor when it supports that, then delete. Disconnecting what is
// not connected succeeds.
func (s *Server) disconnect(w http.ResponseWriter, r *http.Request) {
	v, ok := s.vendors.Get(r.PathValue("vendor"))
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError{Error: "unknown_vendor"})
		return
	}
	u, err := s.store.UserBySlack(r.Context(), r.PathValue("team"), r.PathValue("user"))
	if err == nil {
		err = s.vault.Disconnect(r.Context(), u.Subject, v.Name())
		s.sessions.Drop(u.Subject, v.Name())
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("disconnect", "vendor", v.Name(), "slackUser", r.PathValue("user"), "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type claimRequest struct {
	Since time.Time `json:"since"`
}

type claimResponse struct {
	Vendors []string `json:"vendors"`
}

// claimMissing is POST /v1/users/{team}/{user}/missing/claim: the vendors
// the person's tool calls needed but did not have since a time (the start
// of the bot's turn), each returned once; claimed rows are not returned
// again.
func (s *Server) claimMissing(w http.ResponseWriter, r *http.Request) {
	var req claimRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Since.IsZero() {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "bad_request"})
		return
	}
	out := claimResponse{Vendors: []string{}}
	u, err := s.store.UserBySlack(r.Context(), r.PathValue("team"), r.PathValue("user"))
	switch {
	case errors.Is(err, store.ErrNotFound) || s.missing == nil:
		writeJSON(w, http.StatusOK, out)
		return
	case err != nil:
		s.log.Error("read person", "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	vs, err := s.missing.ClaimMissing(r.Context(), u.Subject, req.Since)
	if err != nil {
		s.log.Error("claim missing vendors", "slackUser", u.SlackUser, "error", err)
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal"})
		return
	}
	out.Vendors = append(out.Vendors, vs...)
	if len(vs) > 0 {
		s.log.Info("missing vendors claimed", "slackUser", u.SlackUser, "vendors", vs)
	}
	writeJSON(w, http.StatusOK, out)
}
