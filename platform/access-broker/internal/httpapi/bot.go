package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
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

// signout is POST /v1/signout: end the person's company sign-in.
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
	w.WriteHeader(http.StatusNoContent)
}
