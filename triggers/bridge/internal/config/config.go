// Package config loads the trigger-bridge rule file.
//
// The file maps inputs (Kubernetes Events, HTTP webhooks and timers) to kagent
// Agents and a Go text/template prompt. It is mounted from a ConfigMap, so editing
// triggers/bridge/deploy/rules.yaml and letting Tilt re-apply it is the whole
// workflow for adding a trigger.
package config

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"text/template"
	"time"

	"sigs.k8s.io/yaml"
)

// Config is the root of the rule file.
type Config struct {
	// GatewayURL is kagent's A2A gateway, normally the kagent-controller Service.
	GatewayURL string `json:"gatewayURL"`
	// UserID is sent as X-User-Id. In kagent's insecure auth mode, the
	// default, the header names the caller, so Sessions are attributed to
	// this user and show up in the UI for it. In trusted-proxy mode
	// (LAB_IDENTITY=locked) kagent ignores the header and needs a verified
	// token: set TokenFile. Ignored when TokenFile is set.
	UserID string `json:"userID"`
	// TokenFile is a projected ServiceAccount token (audience
	// kagent-invocation), read before every request and sent as the bearer
	// instead of X-User-Id; kagent then owns the bridge's runs by that
	// ServiceAccount. The KAGENT_SA_TOKEN_FILE environment variable overrides
	// it. Empty sends UserID, as before.
	TokenFile string `json:"tokenFile"`
	// RequestTimeout bounds one A2A call.
	RequestTimeout Duration `json:"requestTimeout"`
	// MaxInFlight caps concurrent agent invocations across all rules.
	MaxInFlight int `json:"maxInFlight"`

	Events   []EventRule   `json:"events"`
	Webhooks []WebhookRule `json:"webhooks"`
	Polls    []PollRule    `json:"polls"`
}

// AgentRef is "namespace/name".
type AgentRef string

// Split returns the namespace and name.
func (a AgentRef) Split() (string, string, error) {
	ns, name, ok := strings.Cut(string(a), "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("agent %q must be namespace/name", a)
	}
	return ns, name, nil
}

// EventRule fires an Agent when a Kubernetes Event matches.
type EventRule struct {
	Name   string     `json:"name"`
	Agent  AgentRef   `json:"agent"`
	Match  EventMatch `json:"match"`
	Prompt string     `json:"prompt"`
	// Cooldown suppresses repeat firings for the same rule and regarding object.
	Cooldown Duration `json:"cooldown"`

	tmpl *template.Template
}

// EventMatch selects Events. Empty lists match everything.
type EventMatch struct {
	Types      []string `json:"types"`
	Reasons    []string `json:"reasons"`
	Kinds      []string `json:"kinds"`
	Namespaces []string `json:"namespaces"`
	// MessageContains requires a substring of the Event note.
	MessageContains string `json:"messageContains"`
}

// WebhookRule exposes POST /webhooks/{name}.
type WebhookRule struct {
	Name   string   `json:"name"`
	Agent  AgentRef `json:"agent"`
	Prompt string   `json:"prompt"`

	tmpl *template.Template
}

// PollRule fires an Agent on a fixed interval. The agent does the polling
// itself, with its own tools (for example GitHub PR checks), so the prompt is
// the whole input.
type PollRule struct {
	Name   string   `json:"name"`
	Agent  AgentRef `json:"agent"`
	Prompt string   `json:"prompt"`
	// Interval is the time between runs. Default 5m, minimum 30s.
	Interval Duration `json:"interval"`

	tmpl *template.Template
}

// MinPollInterval keeps a typo from turning into a model-bill and API-rate problem.
const MinPollInterval = 30 * time.Second

// Duration accepts Go duration strings in YAML.
type Duration struct{ time.Duration }

// UnmarshalJSON parses "30s", "15m" and so on.
func (d *Duration) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		d.Duration = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = v
	return nil
}

// Load reads and validates the file at path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

// Parse validates a rule file and compiles its templates.
func Parse(raw []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.GatewayURL == "" {
		c.GatewayURL = "http://kagent-controller.kagent.svc.cluster.local:8083"
	}
	c.GatewayURL = strings.TrimRight(c.GatewayURL, "/")
	if c.UserID == "" {
		c.UserID = "admin@kagent.dev"
	}
	if c.RequestTimeout.Duration == 0 {
		c.RequestTimeout.Duration = 30 * time.Second
	}
	if c.MaxInFlight <= 0 {
		c.MaxInFlight = 4
	}

	seen := map[string]bool{}
	for i := range c.Events {
		r := &c.Events[i]
		if err := checkRule("events", r.Name, r.Agent, r.Prompt, seen); err != nil {
			return nil, err
		}
		if r.Cooldown.Duration == 0 {
			r.Cooldown.Duration = 10 * time.Minute
		}
		t, err := compile(r.Name, r.Prompt)
		if err != nil {
			return nil, err
		}
		r.tmpl = t
	}
	seen = map[string]bool{}
	for i := range c.Webhooks {
		r := &c.Webhooks[i]
		if err := checkRule("webhooks", r.Name, r.Agent, r.Prompt, seen); err != nil {
			return nil, err
		}
		t, err := compile(r.Name, r.Prompt)
		if err != nil {
			return nil, err
		}
		r.tmpl = t
	}
	seen = map[string]bool{}
	for i := range c.Polls {
		r := &c.Polls[i]
		if err := checkRule("polls", r.Name, r.Agent, r.Prompt, seen); err != nil {
			return nil, err
		}
		if r.Interval.Duration == 0 {
			r.Interval.Duration = 5 * time.Minute
		}
		if r.Interval.Duration < MinPollInterval {
			return nil, fmt.Errorf("polls/%s: interval %v is below the %v minimum", r.Name, r.Interval.Duration, MinPollInterval)
		}
		t, err := compile(r.Name, r.Prompt)
		if err != nil {
			return nil, err
		}
		r.tmpl = t
	}
	return &c, nil
}

func checkRule(kind, name string, agent AgentRef, prompt string, seen map[string]bool) error {
	if name == "" {
		return fmt.Errorf("%s: every rule needs a name", kind)
	}
	if seen[name] {
		return fmt.Errorf("%s: duplicate rule name %q", kind, name)
	}
	seen[name] = true
	if _, _, err := agent.Split(); err != nil {
		return fmt.Errorf("%s/%s: %w", kind, name, err)
	}
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("%s/%s: prompt is empty", kind, name)
	}
	return nil
}

func compile(name, prompt string) (*template.Template, error) {
	t, err := template.New(name).Option("missingkey=zero").Parse(prompt)
	if err != nil {
		return nil, fmt.Errorf("rule %s: prompt template: %w", name, err)
	}
	return t, nil
}

// Render executes the rule's prompt template.
func (r *EventRule) Render(data any) (string, error) { return render(r.tmpl, data) }

// Render executes the rule's prompt template.
func (r *PollRule) Render(data any) (string, error) { return render(r.tmpl, data) }

// Render executes the rule's prompt template.
func (r *WebhookRule) Render(data any) (string, error) { return render(r.tmpl, data) }

func render(t *template.Template, data any) (string, error) {
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(b.String()), nil
}

// Matches reports whether an Event with these fields satisfies the rule.
func (m EventMatch) Matches(typ, reason, kind, namespace, note string) bool {
	return in(m.Types, typ) && in(m.Reasons, reason) && in(m.Kinds, kind) &&
		in(m.Namespaces, namespace) &&
		(m.MessageContains == "" || strings.Contains(note, m.MessageContains))
}

func in(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
