// trigger-bridge starts kagent Agent runs from Kubernetes Events and webhooks.
//
// It serves two listeners. --listen carries the in-cluster routes
// (/webhooks, /invoke), which check no credential and must stay private.
// --github-listen carries only the GitHub routes, which authenticate every
// request (an App webhook signature or an Actions OIDC token); that is the one
// port a tunnel may publish.
//
// It exists because khook, kagent's own event trigger, still calls the kagent
// 0.x A2A route (/api/a2a/...), which kagent 1.0 no longer serves. When khook
// supports 1.0, swap it in; the rule file maps closely onto its Hook CRD.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/events"
	ghinput "github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/github"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/poll"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/webhook"
)

func main() {
	var (
		configPath = flag.String("config", "/etc/trigger-bridge/rules.yaml", "rule file")
		listen     = flag.String("listen", ":8080", "HTTP listen address")
		kubeconfig = flag.String("kubeconfig", "", "kubeconfig for running outside the cluster (default: in-cluster)")
		maxAge     = flag.Duration("max-event-age", 5*time.Minute, "ignore Events older than this when first seen")
		noEvents   = flag.Bool("no-events", false, "serve webhooks only; do not watch Kubernetes Events")
		ghListen   = flag.String("github-listen", ":8081", "listen address for the GitHub routes (served only when the rules have a github section)")
		ghSecrets  = flag.String("github-secret-dir", "/etc/trigger-bridge-github", "directory holding the mounted github-webhook Secret; GITHUB_WEBHOOK_SECRET from the environment is used when it is absent")
	)
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := &a2a.Client{
		GatewayURL: cfg.GatewayURL,
		UserID:     cfg.UserID,
		HTTP:       &http.Client{Timeout: 15 * time.Minute},
	}
	slots := make(chan struct{}, cfg.MaxInFlight)
	dispatch := func(ctx context.Context, req a2a.Request) (*a2a.Result, error) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-slots }()
		timeout := cfg.RequestTimeout.Duration
		if req.Wait {
			timeout = 15 * time.Minute
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return client.Send(ctx, req)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	(&webhook.Handler{Rules: cfg.Webhooks, Dispatch: dispatch, Log: log}).Routes(mux)
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	servers := []*http.Server{srv}

	if cfg.GitHub.Enabled() {
		gh := &ghinput.Handler{
			Config:   &cfg.GitHub,
			Dispatch: dispatch,
			Log:      log,
			// Rotation: put the new secret in GITHUB_WEBHOOK_SECRET and keep the
			// old one in GITHUB_WEBHOOK_SECRET_PREVIOUS until GitHub uses the new one.
			WebhookSecrets: ghinput.SecretSource(*ghSecrets),
		}
		if len(cfg.GitHub.Actions) > 0 {
			gh.Tokens = ghinput.NewOIDCVerifier(ctx, cfg.GitHub.Issuer, cfg.GitHub.Audience)
		}
		if len(cfg.GitHub.Events) > 0 && len(gh.WebhookSecrets()) == 0 {
			log.Warn("github event rules are set but no webhook secret is configured; deliveries are refused until one is")
		}
		ghMux := http.NewServeMux()
		gh.Routes(ghMux)
		ghSrv := &http.Server{
			Addr:              *ghListen,
			Handler:           ghMux,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			MaxHeaderBytes:    32 << 10,
		}
		servers = append(servers, ghSrv)
		go func() {
			log.Info("github listener", "addr", *ghListen, "eventRules", len(cfg.GitHub.Events),
				"actionRules", len(cfg.GitHub.Actions), "issuer", cfg.GitHub.Issuer, "audience", cfg.GitHub.Audience)
			if err := ghSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("github http server", "error", err)
				stop()
			}
		}()
	}

	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, s := range servers {
			_ = s.Shutdown(shutdown)
		}
	}()

	if !*noEvents && len(cfg.Events) > 0 {
		kube, err := kubeClient(*kubeconfig)
		if err != nil {
			log.Error("kubernetes client", "error", err)
			os.Exit(1)
		}
		w := &events.Watcher{Rules: cfg.Events, Dispatch: dispatch, Log: log, MaxAge: *maxAge}
		go func() {
			if err := w.Run(ctx, kube); err != nil {
				log.Error("event watcher stopped", "error", err)
				stop()
			}
		}()
	}

	if len(cfg.Polls) > 0 {
		p := &poll.Poller{Rules: cfg.Polls, Dispatch: dispatch, Log: log}
		go p.Run(ctx)
	}

	log.Info("trigger-bridge listening", "addr", *listen, "gateway", cfg.GatewayURL,
		"eventRules", len(cfg.Events), "webhookRules", len(cfg.Webhooks), "pollRules", len(cfg.Polls))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("http server", "error", err)
		os.Exit(1)
	}
}

func kubeClient(kubeconfig string) (kubernetes.Interface, error) {
	var (
		rc  *rest.Config
		err error
	)
	if kubeconfig != "" {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		rc, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(rc)
}
