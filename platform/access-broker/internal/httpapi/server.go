// Package httpapi is the broker's HTTP surface: the bot-facing /v1 API
// (bot.go), the browser sign-in pages (signin.go), the vendor connect pages
// (connect.go, step 3), and the probe. The MCP gateway (package mcpgw) is
// mounted beside them through Handler's extra routes.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

// LinkTTL is how long a sign-in or connect link stays usable.
const LinkTTL = 10 * time.Minute

// IdP is the part of idp.Provider the sign-in pages use.
type IdP interface {
	AuthURL(ctx context.Context, state, nonce, challenge, loginHint string) (string, error)
	Exchange(ctx context.Context, code, verifier string) (idp.Tokens, error)
	Logout(ctx context.Context, refresh secret.Secret) error
}

// Config wires a Server. Every field but Vault, Vendors, Notifier, Log and
// Now is required. Without Vault and Vendors the broker has no connect
// pages: connect links answer unknown_vendor.
type Config struct {
	Store    store.Store
	Tokens   *tokens.Service
	IdP      IdP
	Box      *secretbox.Box
	StateKey []byte // HMAC key for link states (STATE_KEY)
	BotToken string // bearer the bot presents (BROKER_BOT_TOKEN)
	// PublicURL is where browsers reach the broker (http://localhost:8093).
	PublicURL string
	Notifier  notify.Notifier
	Log       *slog.Logger
	Now       func() time.Time
	// Vault and Vendors (step 3) keep people's vendor connections.
	Vault   *vault.Vault
	Vendors vendors.Registry
	// Missing (step 3) is where the MCP gateway records vendors a
	// person's tool calls needed; without it claims return nothing.
	Missing MissingClaimer
	// Sessions (step 3) are the MCP gateway's upstream sessions: a
	// person's are dropped when they connect, disconnect or sign out, so a
	// session opened with one vendor account is not reused for another.
	Sessions SessionDropper
}

// SessionDropper closes a person's upstream MCP session with a vendor.
type SessionDropper interface {
	Drop(subject, vendor string)
}

// MissingClaimer hands the bot the vendors a person's tool calls needed.
type MissingClaimer interface {
	ClaimMissing(ctx context.Context, subject string, since time.Time) ([]string, error)
}

// Server serves every broker route.
type Server struct {
	store     store.Store
	tokens    *tokens.Service
	idp       IdP
	box       *secretbox.Box
	states    stateSigner
	botToken  string
	publicURL string
	notifier  notify.Notifier
	log       *slog.Logger
	now       func() time.Time
	vault     *vault.Vault
	vendors   vendors.Registry
	missing   MissingClaimer
	sessions  SessionDropper
}

// New checks the configuration. In particular it refuses an empty bot
// token: without it anyone in the cluster could fetch people's tokens.
func New(cfg Config) (*Server, error) {
	switch {
	case strings.TrimSpace(cfg.BotToken) == "":
		return nil, errors.New("httpapi: BROKER_BOT_TOKEN is required")
	case len(cfg.StateKey) < 32:
		return nil, errors.New("httpapi: STATE_KEY must be at least 32 bytes")
	case cfg.Store == nil || cfg.Tokens == nil || cfg.IdP == nil || cfg.Box == nil:
		return nil, errors.New("httpapi: store, tokens, idp and box are required")
	case cfg.PublicURL == "":
		return nil, errors.New("httpapi: PUBLIC_URL is required")
	}
	s := &Server{
		store: cfg.Store, tokens: cfg.Tokens, idp: cfg.IdP, box: cfg.Box,
		states: stateSigner{key: cfg.StateKey}, botToken: strings.TrimSpace(cfg.BotToken),
		publicURL: strings.TrimSuffix(cfg.PublicURL, "/"), notifier: cfg.Notifier, log: cfg.Log, now: cfg.Now,
		vault: cfg.Vault, vendors: cfg.Vendors, missing: cfg.Missing, sessions: cfg.Sessions,
	}
	if s.vault == nil {
		s.vendors = nil // nothing to connect to without a vault
	}
	if s.notifier == nil {
		s.notifier = notify.Discard{}
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.sessions == nil {
		s.sessions = noSessions{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Routes registers every route on mux.
func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	s.botRoutes(mux)
	s.signinRoutes(mux)
	s.connectRoutes(mux)
}

// Handler is the whole broker: Routes, plus any extra route groups (the MCP
// gateway), behind a request log that records the method and path only,
// never the query (it carries codes and states) or headers (they carry
// bearers).
func (s *Server) Handler(extra ...func(*http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	s.Routes(mux)
	for _, add := range extra {
		add(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		mux.ServeHTTP(rec, r)
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// apiError is the error body of the /v1 API.
type apiError struct {
	Error  string `json:"error"`
	Reason string `json:"reason,omitempty"`
}

func (s *Server) audit(ctx context.Context, e store.AuditEntry) {
	if err := s.store.Audit(ctx, e); err != nil {
		s.log.Warn("audit write failed", "action", e.Action, "error", err)
	}
}

type noSessions struct{}

func (noSessions) Drop(string, string) {}
