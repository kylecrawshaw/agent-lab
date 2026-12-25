package config

import (
	"fmt"
	"path"
	"strings"
	"text/template"
)

// DefaultActionsIssuer is the OIDC issuer of GitHub-hosted Actions tokens.
// GitHub Enterprise Server uses https://HOSTNAME/_services/token instead.
const DefaultActionsIssuer = "https://token.actions.githubusercontent.com"

// DefaultActionsAudience is the audience a workflow asks for when it requests
// its OIDC token for the bridge. Any value works as long as both sides agree.
const DefaultActionsAudience = "agent-lab-trigger-bridge"

// GitHubConfig is the `github:` section of the rule file. It drives the
// bridge's public listener, which serves two inputs:
//
//	POST /github/webhook          GitHub App (or repository) webhooks, HMAC-signed
//	POST /github/actions/{rule}   GitHub Actions jobs, signed in with their OIDC token
type GitHubConfig struct {
	// Issuer is the OIDC issuer Actions tokens must come from.
	Issuer string `json:"issuer"`
	// Audience is the `aud` claim Actions tokens must carry.
	Audience string `json:"audience"`
	// MaxBodyBytes caps a request body. GitHub's own webhook limit is 25 MB;
	// the default (5 MB) covers every event this lab routes.
	MaxBodyBytes int64 `json:"maxBodyBytes"`

	Events  []GitHubEventRule  `json:"events"`
	Actions []GitHubActionRule `json:"actions"`
}

// Enabled reports whether any GitHub rule is configured.
func (g GitHubConfig) Enabled() bool { return len(g.Events)+len(g.Actions) > 0 }

// GitHubEventRule starts an Agent when a signed webhook delivery matches. One
// delivery can match several rules; each gets its own Session.
type GitHubEventRule struct {
	Name   string           `json:"name"`
	Agent  AgentRef         `json:"agent"`
	Match  GitHubEventMatch `json:"match"`
	Prompt string           `json:"prompt"`

	tmpl *template.Template
}

// GitHubEventMatch selects deliveries. Empty lists match everything.
type GitHubEventMatch struct {
	// Events are X-GitHub-Event values: pull_request, issues, check_run...
	Events []string `json:"events"`
	// Actions are the payload's "action" field: opened, completed...
	Actions []string `json:"actions"`
	// Repositories are "owner/name" patterns; "*" matches one path segment,
	// so "kylecrawshaw/*" is every repository of that owner.
	Repositories []string `json:"repositories"`
	// Labels are label names (case-insensitive) matched against the label that
	// a `labeled` or `unlabeled` delivery is about (payload label.name). A
	// delivery with no label never matches a rule that sets this.
	Labels []string `json:"labels"`
	// IgnoreBots skips deliveries whose sender is a bot (sender.type "Bot"),
	// which keeps an agent that comments on a pull request from triggering
	// itself through the App.
	IgnoreBots bool `json:"ignoreBots"`
}

// Matches reports whether a delivery with these fields satisfies the rule.
func (m GitHubEventMatch) Matches(event, action, repository, senderType, label string) bool {
	if m.IgnoreBots && strings.EqualFold(senderType, "Bot") {
		return false
	}
	if len(m.Repositories) > 0 && !MatchRepository(m.Repositories, repository) {
		return false
	}
	if len(m.Labels) > 0 && !hasFold(m.Labels, label) {
		return false
	}
	return in(m.Events, event) && in(m.Actions, action)
}

func hasFold(list []string, v string) bool {
	for _, x := range list {
		if v != "" && strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// GitHubActionRule exposes POST /github/actions/{name} to GitHub Actions jobs
// whose OIDC token satisfies Allow.
type GitHubActionRule struct {
	Name   string            `json:"name"`
	Agent  AgentRef          `json:"agent"`
	Allow  GitHubActionAllow `json:"allow"`
	Prompt string            `json:"prompt"`

	tmpl *template.Template
}

// GitHubActionAllow lists the token claims a caller must have. Repositories
// is required: the audience alone proves nothing, because any workflow on
// GitHub can ask for a token with any audience.
type GitHubActionAllow struct {
	// Repositories are "owner/name" patterns matched against the
	// `repository` claim. Required.
	Repositories []string `json:"repositories"`
	// RepositoryIDs, when set, must contain the `repository_id` claim. Names
	// can be reused after a repository is deleted or renamed; ids cannot.
	RepositoryIDs []string `json:"repositoryIDs"`
	// Refs are patterns matched against the `ref` claim, for example
	// "refs/heads/main" or "refs/tags/v*".
	Refs []string `json:"refs"`
	// Workflows are patterns matched against the `workflow_ref` claim without
	// its "@ref" suffix, for example "kylecrawshaw/agent-lab/.github/workflows/ci.yaml".
	Workflows []string `json:"workflows"`
	// Environments must contain the `environment` claim. Use this with a
	// protected environment to require a reviewer before a job can call.
	Environments []string `json:"environments"`
	// Events must contain the `event_name` claim: push, pull_request,
	// workflow_dispatch... Leave pull_request_target out unless you mean it.
	Events []string `json:"events"`
}

// Allows reports whether a token's claims satisfy the rule.
func (a GitHubActionAllow) Allows(c ActionClaims) bool {
	if !MatchRepository(a.Repositories, c.Repository) {
		return false
	}
	if len(a.RepositoryIDs) > 0 && !in(a.RepositoryIDs, c.RepositoryID) {
		return false
	}
	if len(a.Refs) > 0 && !matchAny(a.Refs, c.Ref) {
		return false
	}
	if len(a.Workflows) > 0 {
		wf, _, _ := strings.Cut(c.WorkflowRef, "@")
		if !matchAny(a.Workflows, wf) {
			return false
		}
	}
	return in(a.Environments, c.Environment) && in(a.Events, c.EventName)
}

// ActionClaims are the GitHub Actions OIDC claims the rules can match on.
// See https://docs.github.com/actions/reference/openid-connect-reference.
type ActionClaims struct {
	Subject         string `json:"sub"`
	Repository      string `json:"repository"`
	RepositoryID    string `json:"repository_id"`
	RepositoryOwner string `json:"repository_owner"`
	Ref             string `json:"ref"`
	SHA             string `json:"sha"`
	WorkflowRef     string `json:"workflow_ref"`
	JobWorkflowRef  string `json:"job_workflow_ref"`
	Environment     string `json:"environment"`
	EventName       string `json:"event_name"`
	Actor           string `json:"actor"`
	RunID           string `json:"run_id"`
	RunAttempt      string `json:"run_attempt"`
	JTI             string `json:"jti"`
}

// MatchRepository reports whether repo matches any "owner/name" pattern.
// Matching is case-insensitive, as GitHub repository names are.
func MatchRepository(patterns []string, repo string) bool {
	return repo != "" && matchAny(patterns, strings.ToLower(repo), strings.ToLower)
}

func matchAny(patterns []string, v string, norm ...func(string) string) bool {
	for _, p := range patterns {
		for _, f := range norm {
			p = f(p)
		}
		if ok, err := path.Match(p, v); err == nil && ok {
			return true
		}
	}
	return false
}

// Render executes the rule's prompt template.
func (r *GitHubEventRule) Render(data any) (string, error) { return render(r.tmpl, data) }

// Render executes the rule's prompt template.
func (r *GitHubActionRule) Render(data any) (string, error) { return render(r.tmpl, data) }

func (g *GitHubConfig) parse() error {
	if g.Issuer == "" {
		g.Issuer = DefaultActionsIssuer
	}
	g.Issuer = strings.TrimRight(g.Issuer, "/")
	if g.Audience == "" {
		g.Audience = DefaultActionsAudience
	}
	if g.MaxBodyBytes <= 0 {
		g.MaxBodyBytes = 5 << 20
	}

	seen := map[string]bool{}
	for i := range g.Events {
		r := &g.Events[i]
		if err := checkRule("github.events", r.Name, r.Agent, r.Prompt, seen); err != nil {
			return err
		}
		if err := checkPatterns("github.events/"+r.Name, r.Match.Repositories); err != nil {
			return err
		}
		t, err := compile(r.Name, r.Prompt)
		if err != nil {
			return err
		}
		r.tmpl = t
	}
	seen = map[string]bool{}
	for i := range g.Actions {
		r := &g.Actions[i]
		where := "github.actions/" + r.Name
		if err := checkRule("github.actions", r.Name, r.Agent, r.Prompt, seen); err != nil {
			return err
		}
		if len(r.Allow.Repositories) == 0 {
			return fmt.Errorf("%s: allow.repositories is required (any workflow on GitHub can request a token for this audience)", where)
		}
		for _, p := range r.Allow.Repositories {
			owner, _, _ := strings.Cut(p, "/")
			if owner == "" || strings.ContainsAny(owner, "*?[") {
				return fmt.Errorf("%s: repository pattern %q must name its owner", where, p)
			}
		}
		for _, list := range [][]string{r.Allow.Repositories, r.Allow.Refs, r.Allow.Workflows} {
			if err := checkPatterns(where, list); err != nil {
				return err
			}
		}
		t, err := compile(r.Name, r.Prompt)
		if err != nil {
			return err
		}
		r.tmpl = t
	}
	return nil
}

func checkPatterns(where string, patterns []string) error {
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("%s: bad pattern %q: %w", where, p, err)
		}
	}
	return nil
}
