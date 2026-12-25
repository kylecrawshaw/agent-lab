package config

import (
	"strings"
	"testing"
)

func TestGitHubDefaults(t *testing.T) {
	c, err := Parse([]byte(`
github:
  events:
    - name: e
      agent: kagent/a
      prompt: hi
`))
	if err != nil {
		t.Fatal(err)
	}
	g := c.GitHub
	if g.Issuer != DefaultActionsIssuer || g.Audience != DefaultActionsAudience || g.MaxBodyBytes != 5<<20 {
		t.Fatalf("defaults not applied: %+v", g)
	}
	if !g.Enabled() {
		t.Fatal("Enabled() = false with an event rule")
	}
	empty, _ := Parse([]byte(`webhooks: []`))
	if empty.GitHub.Enabled() {
		t.Fatal("Enabled() = true with no github rules")
	}
}

func TestGitHubValidation(t *testing.T) {
	cases := map[string]string{
		"actions rule without repositories": `
github:
  actions:
    - name: a
      agent: kagent/x
      prompt: hi`,
		"owner wildcard": `
github:
  actions:
    - name: a
      agent: kagent/x
      allow: {repositories: ["*/*"]}
      prompt: hi`,
		"bad pattern": `
github:
  events:
    - name: e
      agent: kagent/x
      match: {repositories: ["kylecrawshaw/["]}
      prompt: hi`,
		"duplicate actions rule": `
github:
  actions:
    - {name: a, agent: kagent/x, allow: {repositories: [o/r]}, prompt: hi}
    - {name: a, agent: kagent/x, allow: {repositories: [o/r]}, prompt: hi}`,
		"bad agent": `
github:
  events:
    - {name: e, agent: x, prompt: hi}`,
		"unknown field": `
github:
  events:
    - {name: e, agent: kagent/x, prompt: hi, match: {event: [push]}}`,
	}
	for name, raw := range cases {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestGitHubEventMatch(t *testing.T) {
	m := GitHubEventMatch{
		Events:       []string{"pull_request"},
		Actions:      []string{"opened"},
		Repositories: []string{"KyleCrawshaw/*"},
		IgnoreBots:   true,
	}
	if !m.Matches("pull_request", "opened", "kylecrawshaw/agent-lab", "User", "") {
		t.Error("should match (repository match is case-insensitive)")
	}
	for _, c := range [][4]string{
		{"issues", "opened", "kylecrawshaw/agent-lab", "User"},
		{"pull_request", "closed", "kylecrawshaw/agent-lab", "User"},
		{"pull_request", "opened", "other/agent-lab", "User"},
		{"pull_request", "opened", "kylecrawshaw/a/b", "User"},
		{"pull_request", "opened", "", "User"},
		{"pull_request", "opened", "kylecrawshaw/agent-lab", "Bot"},
	} {
		if m.Matches(c[0], c[1], c[2], c[3], "") {
			t.Errorf("unexpected match for %v", c)
		}
	}
	if !(GitHubEventMatch{}).Matches("push", "", "", "Bot", "") {
		t.Error("an empty match should match everything")
	}
}

func TestGitHubEventMatchLabels(t *testing.T) {
	m := GitHubEventMatch{Events: []string{"pull_request"}, Actions: []string{"labeled"}, Labels: []string{"review/auto-approve"}}
	if !m.Matches("pull_request", "labeled", "o/r", "User", "Review/Auto-Approve") {
		t.Error("label match should ignore case")
	}
	for _, l := range []string{"", "bug", "review/serious-human"} {
		if m.Matches("pull_request", "labeled", "o/r", "User", l) {
			t.Errorf("label %q should not match", l)
		}
	}
	if !(GitHubEventMatch{}).Matches("pull_request", "labeled", "o/r", "User", "bug") {
		t.Error("a rule without labels matches any label")
	}
}

func TestGitHubActionAllow(t *testing.T) {
	a := GitHubActionAllow{
		Repositories: []string{"kylecrawshaw/agent-lab"},
		Refs:         []string{"refs/heads/main", "refs/tags/v*"},
		Workflows:    []string{"kylecrawshaw/agent-lab/.github/workflows/*.yaml"},
	}
	ok := ActionClaims{
		Repository:  "kylecrawshaw/agent-lab",
		Ref:         "refs/tags/v1.2.0",
		WorkflowRef: "kylecrawshaw/agent-lab/.github/workflows/release.yaml@refs/tags/v1.2.0",
	}
	if !a.Allows(ok) {
		t.Fatal("should allow")
	}
	bad := ok
	bad.WorkflowRef = "attacker/agent-lab/.github/workflows/release.yaml@refs/tags/v1.2.0"
	if a.Allows(bad) {
		t.Fatal("workflow from another repository allowed")
	}
	bad = ok
	bad.Repository = "kylecrawshaw/agent-lab-fork"
	if a.Allows(bad) {
		t.Fatal("another repository allowed")
	}
	if (GitHubActionAllow{}).Allows(ok) {
		t.Fatal("an empty allow list must allow nothing")
	}
	if !strings.Contains(DefaultActionsIssuer, "token.actions.githubusercontent.com") {
		t.Fatal("issuer")
	}
}
