// access-broker signs Slack people in to the company identity provider and
// hands the Slack bot short access tokens for them. From step 3 it also keeps
// each person's own vendor connections (Linear) and serves an MCP gateway
// that calls the vendor as the person whose JWT the agent passes through.
//
// It keeps refresh tokens and vendor tokens encrypted in SQLite and never
// logs a token. Routes: the bot-facing /v1 API (bearer BROKER_BOT_TOKEN), the
// browser sign-in pages under /signin, the connect pages under /connect, the
// agent-facing MCP gateway at /mcp/{vendor} (the person's company JWT), and
// /healthz. See docs/identity.md.
//
// Subcommands, for kubectl exec (the image has no shell):
//
//	access-broker inspect connections   who has connected which vendor (no tokens)
//	access-broker catalog refresh <vendor> --as <subject> [--print]
//	                                    list the vendor's tools as that person and store
//	                                    them as the gateway's catalog; --print writes them
//	                                    in the shape of the embedded seed catalog.json
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	"text/tabwriter"
	"time"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/httpapi"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/mcpgw"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/notify"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/tokens"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors/linear"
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
	// Linear (step 3). The client is optional: without it the broker
	// registers itself at Linear's authorization server.
	LinearMCPURL       string
	LinearClientID     string
	LinearClientSecret secret.Secret
	// The hand-made client's endpoints; empty means Linear's documented
	// ones. Not used without LinearClientID.
	LinearAuthorizeURL string
	LinearTokenURL     string
	LinearRevokeURL    string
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
	fs.StringVar(&c.LinearMCPURL, "linear-mcp-url", env("LINEAR_MCP_URL", linear.DefaultMCPURL), "Linear's MCP endpoint (LINEAR_MCP_URL)")
	fs.StringVar(&c.LinearAuthorizeURL, "linear-oauth-authorize-url", env("LINEAR_OAUTH_AUTHORIZE_URL", ""), "a hand-made Linear app's authorization endpoint; empty means "+linear.DefaultAuthorizeURL+" (LINEAR_OAUTH_AUTHORIZE_URL)")
	fs.StringVar(&c.LinearTokenURL, "linear-oauth-token-url", env("LINEAR_OAUTH_TOKEN_URL", ""), "a hand-made Linear app's token endpoint; empty means "+linear.DefaultTokenURL+" (LINEAR_OAUTH_TOKEN_URL)")
	fs.StringVar(&c.LinearRevokeURL, "linear-oauth-revoke-url", env("LINEAR_OAUTH_REVOKE_URL", ""), "a hand-made Linear app's revocation endpoint; empty means "+linear.DefaultRevokeURL+" (LINEAR_OAUTH_REVOKE_URL)")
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
	c.LinearClientID = strings.TrimSpace(getenv("LINEAR_OAUTH_CLIENT_ID"))
	c.LinearClientSecret = secret.New(strings.TrimSpace(getenv("LINEAR_OAUTH_CLIENT_SECRET")))
	if c.LinearClientID == "" && !c.LinearClientSecret.IsZero() {
		return c, errors.New("LINEAR_OAUTH_CLIENT_SECRET is set without LINEAR_OAUTH_CLIENT_ID")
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
	if len(args) > 0 && args[0] == "inspect" {
		return inspect(ctx, args[1:], getenv, out)
	}
	if len(args) > 0 && args[0] == "catalog" {
		return catalog(ctx, args[1:], getenv, out)
	}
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
	vlt, err := newVault(cfg, db, box, log)
	if err != nil {
		return err
	}
	var notifier notify.Notifier = notify.Discard{}
	if cfg.EventsURL != "" {
		notifier = &notify.HTTP{URL: cfg.EventsURL, Token: cfg.EventsToken}
	}
	gw := newGateway(db, provider, vlt, log)
	defer gw.Upstreams.Close()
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
		Vault:     vlt,
		Vendors:   vlt.Vendors,
		Missing:   db,
		Sessions:  gw.Upstreams,
	})
	if err != nil {
		return err
	}

	go purge(ctx, db, log)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: api.Handler(gw.Routes), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		// Past the gateway's 2-minute upstream timeout, so a slow vendor ends as a
		// tool error rather than a cut connection.
		WriteTimeout: 150 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("access-broker listening", "addr", ln.Addr().String(), "publicURL", cfg.PublicURL, "issuer", cfg.Issuer,
		"internalURL", cfg.InternalURL, "clientID", cfg.ClientID, "db", cfg.DBPath, "events", cfg.EventsURL != "",
		"vendors", vlt.Vendors.Names(), "linearMCP", cfg.LinearMCPURL, "linearStaticClient", cfg.LinearClientID != "")
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// purge deletes link states that expired more than a day ago and claimed
// missing-vendor rows older than a day, at start and hourly.
func purge(ctx context.Context, db *store.SQLite, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		dayAgo := time.Now().Add(-24 * time.Hour)
		if n, err := db.PurgeStates(ctx, dayAgo); err != nil {
			if ctx.Err() == nil {
				log.Warn("purge states", "error", err)
			}
		} else if n > 0 {
			log.Info("purged old link states", "count", n)
		}
		if n, err := db.PurgeMissing(ctx, dayAgo); err != nil {
			if ctx.Err() == nil {
				log.Warn("purge missing", "error", err)
			}
		} else if n > 0 {
			log.Info("purged old missing-vendor rows", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// newVault builds the vendor registry (Linear) and the vault over it.
func newVault(cfg config, db *store.SQLite, box *secretbox.Box, log *slog.Logger) (*vault.Vault, error) {
	lin, err := linear.New(linear.Config{
		MCPURL:       cfg.LinearMCPURL,
		RedirectURL:  strings.TrimSuffix(cfg.PublicURL, "/") + "/connect/" + linear.Name + "/callback",
		ClientID:     cfg.LinearClientID,
		ClientSecret: cfg.LinearClientSecret,
		AuthorizeURL: cfg.LinearAuthorizeURL,
		TokenURL:     cfg.LinearTokenURL,
		RevokeURL:    cfg.LinearRevokeURL,
		Store:        db,
		Box:          box,
		Log:          log,
	})
	if err != nil {
		return nil, err
	}
	return &vault.Vault{Store: db, Box: box, Vendors: vendors.NewRegistry(lin), Log: log}, nil
}

// inspect prints what the broker holds without any token material:
//
//	access-broker inspect connections
func inspect(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	dbPath := fs.String("db", getenv("DB_PATH"), "SQLite file (DB_PATH)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) != "connections" {
		return errors.New("usage: access-broker inspect [--db FILE] connections")
	}
	if *dbPath == "" {
		*dbPath = "/var/lib/access-broker/broker.db"
	}
	db, err := store.OpenSQLite(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	conns, err := db.AllConnections(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "EMAIL\tSLACK USER\tVENDOR\tSCOPES\tCONNECTED")
	for _, c := range conns {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Email, c.SlackUser, c.Vendor, strings.Join(c.Scopes, " "), c.ConnectedAt.UTC().Format(time.RFC3339))
	}
	if len(conns) == 0 {
		fmt.Fprintln(tw, "(no connections)")
	}
	return tw.Flush()
}

// newGateway builds the MCP gateway: the JWT check is the provider's (same
// issuer, audience TOKEN_AUDIENCE and expiry checks as the token API), the
// catalogs start from the embedded seeds.
func newGateway(db *store.SQLite, provider *idp.Provider, vlt *vault.Vault, log *slog.Logger) *mcpgw.Gateway {
	cats := &mcpgw.Catalogs{Store: db, Seeds: map[string][]byte{linear.Name: linear.Catalog}, Log: log}
	ups := &mcpgw.Upstreams{Tokens: vlt, Vendors: vlt.Vendors, OnOpen: cats.OnOpen, Log: log}
	return &mcpgw.Gateway{Verifier: provider, Vault: vlt, Catalogs: cats, Upstreams: ups, Missing: db, Vendors: vlt.Vendors, Log: log}
}

// catalog refreshes a vendor's catalog as one person:
//
//	access-broker catalog refresh linear --as <subject> [--print]
func catalog(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	const usage = "usage: access-broker catalog refresh <vendor> --as <subject> [--print]"
	if len(args) < 2 || args[0] != "refresh" {
		return errors.New(usage)
	}
	vendor := args[1]
	fs := flag.NewFlagSet("catalog refresh", flag.ContinueOnError)
	as := fs.String("as", "", "IdP subject of a person who has connected the vendor")
	printSeed := fs.Bool("print", false, "also write the tools in the shape of the seed catalog.json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if *as == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	cfg, err := loadConfig(nil, getenv)
	if err != nil {
		return err
	}
	log := slog.New(slog.DiscardHandler)
	db, err := store.OpenSQLite(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	box, err := secretbox.New(cfg.VaultKey)
	if err != nil {
		return err
	}
	vlt, err := newVault(cfg, db, box, log)
	if err != nil {
		return err
	}
	v, ok := vlt.Vendors.Get(vendor)
	if !ok {
		return fmt.Errorf("unknown vendor %q (known: %s)", vendor, strings.Join(vlt.Vendors.Names(), ", "))
	}
	ups := &mcpgw.Upstreams{Tokens: vlt, Vendors: vlt.Vendors, Log: log}
	defer ups.Close()
	tools, err := ups.ListTools(ctx, *as, vendor)
	if err != nil {
		return fmt.Errorf("list %s tools as %s: %w", vendor, *as, err)
	}
	cats := &mcpgw.Catalogs{Store: db, Log: log}
	if err := cats.Save(ctx, vendor, tools); err != nil {
		return err
	}
	if !*printSeed {
		fmt.Fprintf(out, "stored %d %s tools\n", len(tools), vendor)
		return nil
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(map[string]any{
		"source": fmt.Sprintf("captured from %s on %s by access-broker catalog refresh", v.MCPURL(), time.Now().UTC().Format("2006-01-02")),
		"tools":  tools,
	})
}
