package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

// Dispatcher sends one agent request.
type Dispatcher func(ctx context.Context, req a2a.Request) (*a2a.Result, error)

// webhookDeadline keeps a delivery's dispatch inside GitHub's 10 second
// response window. Calls are fire-and-forget, so this is only the time kagent
// takes to accept them.
const webhookDeadline = 9 * time.Second

// EventData is what a github.events rule's prompt template sees.
type EventData struct {
	Rule string
	// Event is the X-GitHub-Event header: pull_request, issues, check_run...
	Event string
	// Action is the payload's "action" field, if it has one.
	Action string
	// Delivery is the X-GitHub-Delivery GUID.
	Delivery string
	// Repository is "owner/name", or empty for events without one.
	Repository string
	// Label is the name of the label a labeled/unlabeled delivery is about.
	Label string
	// Sender is the login of the user or bot that caused the event.
	Sender string
	// Payload is the whole event payload, decoded from JSON.
	Payload map[string]any
}

// ActionData is what a github.actions rule's prompt template sees.
type ActionData struct {
	Rule string
	// Claims are the verified OIDC token claims: .Claims.Repository,
	// .Claims.Ref, .Claims.SHA, .Claims.WorkflowRef, .Claims.Actor...
	Claims config.ActionClaims
	// RunURL links to the workflow run that called.
	RunURL string
	// Body is the request body decoded as JSON, or nil if it was not JSON.
	Body any
	// Raw is the request body as text.
	Raw string
}

// Handler serves the GitHub routes. Mount it on a listener of its own: it is
// the only part of the bridge meant to be reachable from the internet.
type Handler struct {
	Config *config.GitHubConfig
	// WebhookSecrets returns the GitHub App webhook secrets that may sign a
	// delivery: the current one and, while rotating, the previous one. It is
	// called per delivery, so a mounted Secret that changes takes effect
	// without a restart. With none, /github/webhook refuses every delivery.
	WebhookSecrets func() [][]byte
	// Tokens verifies Actions OIDC tokens. Nil refuses every Actions call.
	Tokens   TokenVerifier
	Dispatch Dispatcher
	Log      *slog.Logger

	once       sync.Once
	deliveries *seen
	tokens     *seen
	// Now is replaceable in tests.
	Now func() time.Time
}

func (h *Handler) init() {
	h.once.Do(func() {
		if h.Now == nil {
			h.Now = time.Now
		}
		// GitHub lets you redeliver a delivery for three days.
		h.deliveries = newSeen(72*time.Hour, 50_000, h.Now)
		// Actions tokens live minutes; the jti is kept until the token expires.
		h.tokens = newSeen(time.Hour, 50_000, h.Now)
	})
}

// Routes registers the handlers on mux.
func (h *Handler) Routes(mux *http.ServeMux) {
	h.init()
	mux.HandleFunc("POST /github/webhook", h.webhook)
	mux.HandleFunc("POST /github/actions/{rule}", h.action)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
}

func (h *Handler) webhook(w http.ResponseWriter, r *http.Request) {
	var secrets [][]byte
	if h.WebhookSecrets != nil {
		secrets = h.WebhookSecrets()
	}
	if !hasSecret(secrets) {
		h.Log.Warn("github webhook refused: no webhook secret configured")
		writeError(w, http.StatusServiceUnavailable, "webhook secret not configured")
		return
	}
	raw, ok := h.readBody(w, r)
	if !ok {
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if err := VerifySignature(raw, r.Header.Get("X-Hub-Signature-256"), secrets...); err != nil {
		h.Log.Warn("github webhook refused", "delivery", delivery, "reason", err.Error(), "remote", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	event := r.Header.Get("X-GitHub-Event")
	if event == "" || delivery == "" {
		writeError(w, http.StatusBadRequest, "missing X-GitHub-Event or X-GitHub-Delivery")
		return
	}
	payload, err := decodePayload(r.Header.Get("Content-Type"), raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if event == "ping" {
		h.Log.Info("github ping", "delivery", delivery, "hook", str(payload, "hook_id"))
		writeJSON(w, http.StatusOK, map[string]any{"pong": true})
		return
	}

	data := EventData{
		Event:      event,
		Action:     str(payload, "action"),
		Delivery:   delivery,
		Repository: str(payload, "repository", "full_name"),
		Sender:     str(payload, "sender", "login"),
		Label:      str(payload, "label", "name"),
		Payload:    payload,
	}
	senderType := str(payload, "sender", "type")

	var matched []*config.GitHubEventRule
	for i := range h.Config.Events {
		rule := &h.Config.Events[i]
		if rule.Match.Matches(data.Event, data.Action, data.Repository, senderType, data.Label) {
			matched = append(matched, rule)
		}
	}
	if len(matched) == 0 {
		writeJSON(w, http.StatusAccepted, map[string]any{"matched": 0})
		return
	}
	if !h.deliveries.claim(delivery, time.Time{}) {
		h.Log.Info("github delivery already handled", "delivery", delivery)
		writeJSON(w, http.StatusOK, map[string]any{"duplicate": true})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), webhookDeadline)
	defer cancel()
	type outcome struct {
		Rule      string `json:"rule"`
		Agent     string `json:"agent"`
		ContextID string `json:"contextId,omitempty"`
		Error     string `json:"error,omitempty"`
	}
	out := make([]outcome, len(matched))
	var wg sync.WaitGroup
	for i, rule := range matched {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = outcome{Rule: rule.Name, Agent: string(rule.Agent)}
			d := data
			d.Rule = rule.Name
			prompt, err := rule.Render(d)
			if err == nil && prompt == "" {
				err = errors.New("rendered prompt is empty")
			}
			if err != nil {
				// A template that cannot render this payload will not render it
				// on redelivery either; log it and do not fail the delivery.
				h.Log.Error("github rule render", "rule", rule.Name, "delivery", delivery, "error", err)
				out[i].Error = "render: " + err.Error()
				return
			}
			ns, agent, _ := rule.Agent.Split()
			req := a2a.Request{
				Namespace: ns,
				Agent:     agent,
				MessageID: messageID("gh", rule.Name, delivery),
				Text:      prompt,
				Metadata: map[string]any{
					"trigger":    "github-webhook",
					"rule":       rule.Name,
					"event":      data.Event,
					"action":     data.Action,
					"repository": data.Repository,
					"delivery":   delivery,
				},
			}
			res, err := h.Dispatch(ctx, req)
			if err != nil {
				h.Log.Error("github dispatch failed", "rule", rule.Name, "agent", rule.Agent, "delivery", delivery, "error", err)
				// The detail (internal addresses) stays in the log.
				out[i].Error = "dispatch: failed"
				return
			}
			out[i].ContextID = res.ContextID
		}()
	}
	wg.Wait()

	failed := false
	for _, o := range out {
		if strings.HasPrefix(o.Error, "dispatch: ") {
			failed = true
		}
	}
	h.deliveries.finish(delivery, !failed)
	h.Log.Info("github delivery", "delivery", delivery, "event", data.Event, "action", data.Action,
		"repository", data.Repository, "rules", len(matched), "failed", failed)
	status := http.StatusAccepted
	if failed {
		// GitHub marks the delivery failed, and redelivering it from the App's
		// Advanced tab retries. Rules that did start are not started twice:
		// their messageId is the same.
		status = http.StatusBadGateway
	}
	writeJSON(w, status, map[string]any{"matched": len(matched), "runs": out})
}

func (h *Handler) action(w http.ResponseWriter, r *http.Request) {
	if h.Tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "actions sign-in not configured")
		return
	}
	token, ok := bearer(r.Header.Get("Authorization"))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="trigger-bridge"`)
		writeError(w, http.StatusUnauthorized, "missing bearer token")
		return
	}
	claims, expiry, err := h.Tokens.Verify(r.Context(), token)
	if err != nil {
		h.Log.Warn("github actions token refused", "reason", err.Error(), "remote", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", `Bearer realm="trigger-bridge", error="invalid_token"`)
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}
	if claims.JTI == "" || claims.Repository == "" {
		writeError(w, http.StatusUnauthorized, "token lacks jti or repository claim")
		return
	}

	name := r.PathValue("rule")
	var rule *config.GitHubActionRule
	for i := range h.Config.Actions {
		if h.Config.Actions[i].Name == name {
			rule = &h.Config.Actions[i]
			break
		}
	}
	// Answer an unknown rule and a refused one the same way, so a caller
	// that is not allowed cannot list rule names.
	if rule == nil || !rule.Allow.Allows(*claims) {
		h.Log.Warn("github actions call refused", "rule", name, "known", rule != nil,
			"repository", claims.Repository, "ref", claims.Ref, "workflow", claims.WorkflowRef,
			"event", claims.EventName, "run", claims.RunID)
		writeError(w, http.StatusForbidden, "this workflow may not call rule "+name)
		return
	}

	raw, ok := h.readBody(w, r)
	if !ok {
		return
	}
	data := ActionData{Rule: name, Claims: *claims, Raw: string(raw), RunURL: h.runURL(claims)}
	var body any
	if json.Unmarshal(raw, &body) == nil {
		data.Body = body
	}
	prompt, err := rule.Render(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "render prompt: "+err.Error())
		return
	}
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "rendered prompt is empty")
		return
	}

	// One token, one run: a token replayed within its lifetime is refused.
	if !h.tokens.claim(claims.JTI, expiry) {
		writeError(w, http.StatusConflict, "this token was already used")
		return
	}
	ns, agent, _ := rule.Agent.Split()
	req := a2a.Request{
		Namespace: ns,
		Agent:     agent,
		MessageID: messageID("gha", rule.Name, claims.JTI),
		Text:      prompt,
		Wait:      r.URL.Query().Get("wait") == "true",
		Metadata: map[string]any{
			"trigger":     "github-actions",
			"rule":        rule.Name,
			"repository":  claims.Repository,
			"ref":         claims.Ref,
			"sha":         claims.SHA,
			"workflowRef": claims.WorkflowRef,
			"runId":       claims.RunID,
			"actor":       claims.Actor,
		},
	}
	h.Log.Info("github actions dispatch", "rule", rule.Name, "agent", rule.Agent,
		"repository", claims.Repository, "ref", claims.Ref, "run", claims.RunID, "wait", req.Wait)
	res, err := h.Dispatch(r.Context(), req)
	h.tokens.finish(claims.JTI, err == nil)
	if err != nil {
		h.Log.Error("github actions dispatch failed", "rule", rule.Name, "error", err)
		writeError(w, http.StatusBadGateway, "agent call failed; see the bridge log")
		return
	}
	status := http.StatusAccepted
	if req.Wait {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *Handler) runURL(c *config.ActionClaims) string {
	if c.RunID == "" {
		return ""
	}
	server := "https://github.com"
	if h.Config.Issuer != config.DefaultActionsIssuer {
		server = strings.TrimSuffix(h.Config.Issuer, "/_services/token")
	}
	return server + "/" + c.Repository + "/actions/runs/" + c.RunID
}

func (h *Handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	limit := h.Config.MaxBodyBytes
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body")
		return nil, false
	}
	if int64(len(raw)) > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		return nil, false
	}
	return raw, true
}

// decodePayload accepts both content types a GitHub webhook can be set to.
// The signature covers the raw body either way.
func decodePayload(contentType string, raw []byte) (map[string]any, error) {
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			return nil, errors.New("bad form body")
		}
		raw = []byte(form.Get("payload"))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("payload is not a JSON object")
	}
	return payload, nil
}

// str walks nested objects and returns a string (or a whole number as text).
func str(m map[string]any, keys ...string) string {
	var v any = m
	for _, k := range keys {
		obj, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = obj[k]
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func bearer(h string) (string, bool) {
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(tok) == "" {
		return "", false
	}
	return strings.TrimSpace(tok), true
}

func hasSecret(s [][]byte) bool {
	for _, k := range s {
		if len(k) > 0 {
			return true
		}
	}
	return false
}

func messageID(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + "-" + hex.EncodeToString(sum[:])[:32]
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
