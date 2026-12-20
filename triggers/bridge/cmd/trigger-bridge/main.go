// trigger-bridge starts kagent Agent runs from Kubernetes Events and webhooks.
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
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/events"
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
	// With a ServiceAccount token (LAB_IDENTITY), kagent knows the bridge by
	// that account instead of trusting a header.
	tokenFile := serviceTokenFile(cfg, os.Getenv("KAGENT_SA_TOKEN_FILE"))
	if tokenFile != "" {
		client.Credentials = a2a.FileBearer(tokenFile)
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
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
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

	log.Info("trigger-bridge listening", "addr", *listen, "gateway", cfg.GatewayURL, "serviceAccountToken", tokenFile != "",
		"eventRules", len(cfg.Events), "webhookRules", len(cfg.Webhooks), "pollRules", len(cfg.Polls))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("http server", "error", err)
		os.Exit(1)
	}
}

// serviceTokenFile is the ServiceAccount token to send: env
// (KAGENT_SA_TOKEN_FILE) when set, else the rule file's tokenFile. Empty
// sends the rule file's userID as X-User-Id.
func serviceTokenFile(cfg *config.Config, env string) string {
	if v := strings.TrimSpace(env); v != "" {
		return v
	}
	return cfg.TokenFile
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
