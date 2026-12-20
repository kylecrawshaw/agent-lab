// access-broker signs Slack people in to the company identity provider and
// hands the Slack bot short access tokens for them.
//
// It keeps each person's refresh token encrypted in SQLite and never logs a
// token. Routes: the bot-facing /v1 API (bearer BROKER_BOT_TOKEN), the
// browser sign-in pages under /signin, and /healthz. See docs/identity.md.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/httpapi"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		slog.New(slog.NewJSONHandler(os.Stdout, nil)).Error("access-broker", "error", err)
		os.Exit(1)
	}
}

// config is everything the broker reads at start. Plain settings come from
// flags whose defaults are the environment; secrets come only from the
// environment (the access-broker Secret), never from argv.
type config struct {
	Listen       string
	PublicURL    string
	Issuer       string
	InternalURL  string
	ClientID     string
	DBPath       string
	EventsURL    string
	Audience     string
	AllowedAZP   []string
	LogLevel     slog.Level
	ClientSecret secret.Secret
	BotToken     string
	EventsToken  string
	StateKey     []byte
	VaultKey     []byte
}

func loadConfig(args []string, getenv func(string) string) (config, error) {
	env := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	var c config
	fs := flag.NewFlagSet("access-broker", flag.ContinueOnError)
	fs.StringVar(&c.Listen, "listen", env("LISTEN", ":8080"), "HTTP listen address (LISTEN)")
	fs.StringVar(&c.PublicURL, "public-url", env("PUBLIC_URL", "http://localhost:8093"), "where browsers reach the broker (PUBLIC_URL)")
	fs.StringVar(&c.Issuer, "oidc-issuer", env("OIDC_ISSUER", ""), "issuer that tokens name (OIDC_ISSUER)")
	fs.StringVar(&c.InternalURL, "oidc-internal-url", env("OIDC_INTERNAL_URL", ""), "the same realm as this pod reaches it (OIDC_INTERNAL_URL)")
	fs.StringVar(&c.ClientID, "oidc-client-id", env("OIDC_CLIENT_ID", "slack-bot"), "OIDC client (OIDC_CLIENT_ID)")
	fs.StringVar(&c.DBPath, "db", env("DB_PATH", "/var/lib/access-broker/broker.db"), "SQLite file (DB_PATH)")
	fs.StringVar(&c.EventsURL, "events-url", env("SLACK_BOT_EVENTS_URL", ""), "the bot's /identity/events URL; empty sends no events (SLACK_BOT_EVENTS_URL)")
	fs.StringVar(&c.Audience, "token-audience", env("TOKEN_AUDIENCE", "access-broker"), "audience access tokens must carry (TOKEN_AUDIENCE)")
	azp := fs.String("allowed-azp", env("ACCESS_BROKER_ALLOWED_AZP", ""), "comma-separated clients (azp) access tokens may be issued to; empty means the OIDC client (ACCESS_BROKER_ALLOWED_AZP)")
	level := fs.String("log-level", env("LOG_LEVEL", "info"), "debug, info, warn or error (LOG_LEVEL)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	for _, a := range strings.Split(*azp, ",") {
		if a = strings.TrimSpace(a); a != "" {
			c.AllowedAZP = append(c.AllowedAZP, a)
		}
	}
	if len(c.AllowedAZP) == 0 {
		c.AllowedAZP = []string{c.ClientID}
	}
	// The bot token comes first: without it anyone who can reach the
	// Service could fetch people's tokens, so the broker does not start.
	c.BotToken = strings.TrimSpace(getenv("BROKER_BOT_TOKEN"))
	if c.BotToken == "" {
		return c, errors.New("BROKER_BOT_TOKEN is empty; refusing to start")
	}
	c.EventsToken = strings.TrimSpace(getenv("SLACK_BOT_EVENTS_TOKEN"))
	c.ClientSecret = secret.New(strings.TrimSpace(getenv("OIDC_CLIENT_SECRET")))
	if c.ClientSecret.IsZero() {
		return c, errors.New("OIDC_CLIENT_SECRET is empty (hack/keycloak.sh sets it)")
	}
	if c.Issuer == "" {
		return c, errors.New("OIDC_ISSUER is required")
	}
	var err error
	if c.StateKey, err = key("STATE_KEY", getenv, 32, false); err != nil {
		return c, err
	}
	if c.VaultKey, err = key("VAULT_KEY", getenv, secretbox.KeySize, true); err != nil {
		return c, err
	}
	if err := c.LogLevel.UnmarshalText([]byte(*level)); err != nil {
		return c, fmt.Errorf("log level: %w", err)
	}
	return c, nil
}

// key decodes a base64 key from the environment.
func key(name string, getenv func(string) string, size int, exact bool) ([]byte, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return nil, fmt.Errorf("%s is empty (hack/secrets.sh generates it)", name)
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not base64", name)
	}
	if len(b) < size || (exact && len(b) != size) {
		return nil, fmt.Errorf("%s is %d bytes, want %d", name, len(b), size)
	}
	return b, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	cfg, err := loadConfig(args, getenv)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: cfg.LogLevel}))

	db, err := store.OpenSQLite(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	box, err := secretbox.New(cfg.VaultKey)
	if err != nil {
		return err
	}
	provider, err := idp.New(idp.Config{
		Issuer: cfg.Issuer, InternalURL: cfg.InternalURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
		RedirectURL: strings.TrimSuffix(cfg.PublicURL, "/") + "/signin/callback", Audience: cfg.Audience,
		AllowedAZP: cfg.AllowedAZP,
	})
	if err != nil {
		return err
	}
	var notifier notify.Notifier = notify.Discard{}
	if cfg.EventsURL != "" {
		notifier = &notify.HTTP{URL: cfg.EventsURL, Token: cfg.EventsToken}
	}
	api, err := httpapi.New(httpapi.Config{
		Store:     db,
		Tokens:    &tokens.Service{Store: db, IdP: provider, Box: box, Log: log},
		IdP:       provider,
		Box:       box,
		StateKey:  cfg.StateKey,
		BotToken:  cfg.BotToken,
		PublicURL: cfg.PublicURL,
		Notifier:  notifier,
		Log:       log,
	})
	if err != nil {
		return err
	}

	go purge(ctx, db, log)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("access-broker listening", "addr", ln.Addr().String(), "publicURL", cfg.PublicURL, "issuer", cfg.Issuer,
		"internalURL", cfg.InternalURL, "clientID", cfg.ClientID, "db", cfg.DBPath, "events", cfg.EventsURL != "")
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// purge deletes link states that expired more than a day ago, at start and
// hourly.
func purge(ctx context.Context, db store.Store, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := db.PurgeStates(ctx, time.Now().Add(-24*time.Hour)); err != nil {
			if ctx.Err() == nil {
				log.Warn("purge states", "error", err)
			}
		} else if n > 0 {
			log.Info("purged old link states", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
