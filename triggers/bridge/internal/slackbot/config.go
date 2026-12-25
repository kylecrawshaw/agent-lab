// Package slackbot lets people talk to kagent Agents from Slack.
//
// It runs over Socket Mode, so it needs no public URL: the bot opens an
// outbound WebSocket to Slack, which is what makes it usable from a laptop
// running minikube. Each Slack thread maps to one kagent Session, so a
// follow-up in the thread continues the same conversation (in identity mode,
// each person in a thread has their own Session).
package slackbot

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Config is the slack-bot rule file.
type Config struct {
	GatewayURL string `json:"gatewayURL"`
	// UserID is sent as X-User-Id. With "perSlackUser" mode each Slack user
	// gets their own kagent user ("slack:<id>"); the default shares one user so
	// every Slack conversation also shows up in the kagent UI. With "identity"
	// each person signs in through the access broker and is sent as their
	// own email with their own bearer token; UserID is then only used for
	// hand-offs without identity.tokenOnly (see runAs) and, when the bot has
	// no ServiceAccount token (KAGENT_SA_TOKEN_FILE), for runs that have no
	// Slack requester.
	UserID     string `json:"userID"`
	UserIDMode string `json:"userIDMode"`
	// Identity configures userIDMode: identity.
	Identity IdentityConfig `json:"identity"`
	// DefaultAgent answers anything that no alias or channel rule claims.
	DefaultAgent string `json:"defaultAgent"`
	// Aliases route "finance: how do I ..." to an agent ("namespace/name").
	Aliases map[string]string `json:"aliases"`
	// Channels route a whole channel (by ID, e.g. C0123ABC) to one agent.
	Channels map[string]string `json:"channels"`
	// UIURL is linked when a run waits for an approval it cannot show in Slack.
	UIURL string `json:"uiURL"`
	// Approvers are Slack user IDs, besides the person who asked, who may
	// approve or reject a tool call from the buttons.
	Approvers []string `json:"approvers"`
	// RequesterCanApprove lets the person who started a run decide its tool
	// calls (default true). Set it to false to require one of Approvers.
	RequesterCanApprove *bool `json:"requesterCanApprove"`
	// ApproverGroups are Slack user group IDs whose members may decide any run.
	ApproverGroups []string `json:"approverGroups"`
	// AgentApprovals replaces approvers, approverGroups and
	// requesterCanApprove for one agent ("namespace/name").
	AgentApprovals map[string]ApprovalPolicy `json:"agentApprovals"`
	// ApprovalReminderAfter is how long a pending approval waits before the
	// bot reminds whoever may decide it, in the thread. Empty turns it off.
	ApprovalReminderAfter string `json:"approvalReminderAfter"`
	// ApprovalTimeout is how long a pending approval waits before the bot
	// rejects it (fail closed) and removes the buttons. Empty turns it off.
	ApprovalTimeout string `json:"approvalTimeout"`
	// FallbackChannel and FallbackOwner take approvals for runs with no Slack
	// requester. Only FallbackOwner may decide those. The slack-bot binary
	// sets them from SLACK_APPROVAL_FALLBACK_CHANNEL and _OWNER.
	FallbackChannel string `json:"-"`
	FallbackOwner   string `json:"-"`
	// ThreadTTL is how long a thread keeps its Session mapping in memory.
	ThreadTTL string `json:"threadTTL"`
	// LoadingMessages are the lines Slack rotates under a thread while an
	// agent works (at most 10). "{agent}" is replaced with the agent's name.
	// Empty uses a short default.
	LoadingMessages []string `json:"loadingMessages"`

	threadTTL      time.Duration
	approvalRemind time.Duration
	approvalExpire time.Duration
}

// IdentityConfig is where the access broker is, for userIDMode: identity.
type IdentityConfig struct {
	// BrokerURL is the broker's bot-facing API (POST /v1/token and friends).
	BrokerURL string `json:"brokerURL"`
	// GatewayURL, when set, is where calls made as a person go instead of
	// gatewayURL: oauth2-proxy in front of kagent, so a person's traffic
	// reaches kagent only through it. Calls as the bot's ServiceAccount, and
	// as the shared user, keep going to gatewayURL, because the proxy
	// accepts only Keycloak tokens.
	GatewayURL string `json:"gatewayURL"`
	// TokenOnly sends a person's calls with their bearer token alone, no
	// X-User-Id beside it, and reads and decides a hand-off Session as the
	// requester. It is for kagent in trusted-proxy mode (LAB_IDENTITY=locked),
	// which knows a caller only from the token and makes the person the owner
	// of the child Session. Off (demo mode, kagent insecure), the email goes
	// as X-User-Id beside the token, so kagent files each person's Sessions
	// under them, and hand-offs, which kagent files under its default user,
	// are read and decided as userID.
	TokenOnly bool `json:"tokenOnly"`
	// Team is the Slack workspace ID. The slack-bot binary sets it from
	// Slack's auth.test; it is not read from the file.
	Team string `json:"-"`
}

// LoadConfig reads and validates the file at path. Each overlay, read in
// order, is laid over it key by key (maps merge, anything else replaces), so
// a kustomize overlay can change a few settings without copying the file.
func LoadConfig(path string, overlays ...string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(overlays) == 0 {
		return ParseConfig(raw)
	}
	base, err := yamlMap(raw, path)
	if err != nil {
		return nil, err
	}
	for _, o := range overlays {
		raw, err := os.ReadFile(o)
		if err != nil {
			return nil, err
		}
		over, err := yamlMap(raw, o)
		if err != nil {
			return nil, err
		}
		mergeMaps(base, over)
	}
	merged, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	return ParseConfig(merged)
}

func yamlMap(raw []byte, name string) (map[string]any, error) {
	m := map[string]any{}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	return m, nil
}

// mergeMaps lays over onto base: nested maps merge, other values replace.
func mergeMaps(base, over map[string]any) {
	for k, v := range over {
		if om, ok := v.(map[string]any); ok {
			if bm, ok := base[k].(map[string]any); ok {
				mergeMaps(bm, om)
				continue
			}
		}
		base[k] = v
	}
}

// ParseConfig validates a rule file.
func ParseConfig(raw []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("parse slack config: %w", err)
	}
	if c.GatewayURL == "" {
		c.GatewayURL = "http://kagent-controller.kagent.svc.cluster.local:8083"
	}
	c.GatewayURL = strings.TrimRight(c.GatewayURL, "/")
	if c.UserID == "" {
		c.UserID = "admin@kagent.dev"
	}
	switch c.UserIDMode {
	case "", "shared":
		c.UserIDMode = "shared"
	case "perSlackUser":
	case "identity":
		c.Identity.BrokerURL = strings.TrimRight(strings.TrimSpace(c.Identity.BrokerURL), "/")
		c.Identity.GatewayURL = strings.TrimRight(strings.TrimSpace(c.Identity.GatewayURL), "/")
		if c.Identity.BrokerURL == "" {
			return nil, fmt.Errorf("userIDMode identity needs identity.brokerURL")
		}
	default:
		return nil, fmt.Errorf("userIDMode must be shared, perSlackUser or identity, got %q", c.UserIDMode)
	}
	if c.DefaultAgent == "" {
		return nil, fmt.Errorf("defaultAgent is required")
	}
	refs := map[string]string{"defaultAgent": c.DefaultAgent}
	lower := map[string]string{}
	for k, v := range c.Aliases {
		refs["aliases."+k] = v
		lower[strings.ToLower(k)] = v
	}
	c.Aliases = lower
	for k, v := range c.Channels {
		refs["channels."+k] = v
	}
	for field, ref := range refs {
		if _, _, err := splitRef(ref); err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
	}
	if err := validatePolicy("approvers", ApprovalPolicy{Approvers: c.Approvers, ApproverGroups: c.ApproverGroups, RequesterCanApprove: c.RequesterCanApprove}); err != nil {
		return nil, err
	}
	for agent, p := range c.AgentApprovals {
		if _, _, err := splitRef(agent); err != nil {
			return nil, fmt.Errorf("agentApprovals: %w", err)
		}
		if err := validatePolicy("agentApprovals."+agent, p); err != nil {
			return nil, err
		}
	}
	var err error
	if c.approvalRemind, err = parseOptionalDuration(c.ApprovalReminderAfter); err != nil {
		return nil, fmt.Errorf("approvalReminderAfter: %w", err)
	}
	if c.approvalExpire, err = parseOptionalDuration(c.ApprovalTimeout); err != nil {
		return nil, fmt.Errorf("approvalTimeout: %w", err)
	}
	if c.approvalRemind > 0 && c.approvalExpire > 0 && c.approvalRemind >= c.approvalExpire {
		return nil, fmt.Errorf("approvalReminderAfter must be shorter than approvalTimeout")
	}
	if len(c.LoadingMessages) > 10 {
		return nil, fmt.Errorf("loadingMessages: Slack shows at most 10, got %d", len(c.LoadingMessages))
	}
	c.threadTTL = 24 * time.Hour
	if c.ThreadTTL != "" {
		d, err := time.ParseDuration(c.ThreadTTL)
		if err != nil {
			return nil, fmt.Errorf("threadTTL: %w", err)
		}
		c.threadTTL = d
	}
	return &c, nil
}

func parseOptionalDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err == nil && d < 0 {
		err = fmt.Errorf("must not be negative")
	}
	return d, err
}

func splitRef(ref string) (string, string, error) {
	ns, name, ok := strings.Cut(ref, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("agent %q must be namespace/name", ref)
	}
	return ns, name, nil
}

// defaultLoading is what Slack rotates under a thread while an agent works.
var defaultLoading = []string{"Asking {agent}...", "{agent} is working on it...", "Still working..."}

// loadingFor returns the rotating status lines for an agent.
func (c *Config) loadingFor(agent string) []string {
	lines := c.LoadingMessages
	if len(lines) == 0 {
		lines = defaultLoading
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.ReplaceAll(l, "{agent}", agent)
	}
	return out
}

// aliasNames returns the configured aliases, sorted, for the help text.
func (c *Config) aliasNames() []string {
	out := make([]string, 0, len(c.Aliases))
	for k := range c.Aliases {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
