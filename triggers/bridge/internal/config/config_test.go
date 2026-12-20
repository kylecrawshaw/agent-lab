package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestShippedRulesParse(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "deploy", "rules.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(raw)
	if err != nil {
		t.Fatalf("deploy/rules.yaml: %v", err)
	}
	if len(c.Events) == 0 || len(c.Webhooks) == 0 {
		t.Fatalf("expected event and webhook rules, got %d/%d", len(c.Events), len(c.Webhooks))
	}
}

func TestParseDefaultsAndValidation(t *testing.T) {
	c, err := Parse([]byte(`
events:
- name: r1
  agent: kagent/a
  prompt: "{{.Reason}} on {{.Namespace}}/{{.Name}}"
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.GatewayURL == "" || c.UserID == "" || c.MaxInFlight != 4 {
		t.Errorf("defaults not applied: %+v", c)
	}
	if c.Events[0].Cooldown.Duration != 10*time.Minute {
		t.Errorf("cooldown default = %v", c.Events[0].Cooldown)
	}
	out, err := c.Events[0].Render(map[string]string{"Reason": "BackOff", "Namespace": "demo", "Name": "p"})
	if err != nil || out != "BackOff on demo/p" {
		t.Errorf("render = %q, %v", out, err)
	}

	for name, bad := range map[string]string{
		"no slash":      "events:\n- {name: x, agent: a, prompt: hi}\n",
		"dup":           "webhooks:\n- {name: x, agent: a/b, prompt: hi}\n- {name: x, agent: a/b, prompt: hi}\n",
		"empty prompt":  "webhooks:\n- {name: x, agent: a/b, prompt: ' '}\n",
		"unknown field": "events:\n- {name: x, agent: a/b, prompt: hi, agnet: typo}\n",
		"bad template":  "events:\n- {name: x, agent: a/b, prompt: '{{.Foo'}\n",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestMatch(t *testing.T) {
	m := EventMatch{Types: []string{"Warning"}, Reasons: []string{"BackOff"}, Namespaces: []string{"demo"}}
	if !m.Matches("Warning", "BackOff", "Pod", "demo", "") {
		t.Error("should match")
	}
	if m.Matches("Normal", "BackOff", "Pod", "demo", "") || m.Matches("Warning", "BackOff", "Pod", "kube-system", "") {
		t.Error("should not match")
	}
	if !(EventMatch{}).Matches("Normal", "Pulled", "Pod", "x", "") {
		t.Error("empty match should match everything")
	}
}

func TestTokenFile(t *testing.T) {
	c, err := Parse([]byte("tokenFile: /var/run/secrets/kagent/token\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenFile != "/var/run/secrets/kagent/token" {
		t.Errorf("tokenFile = %q", c.TokenFile)
	}
	// Without it the bridge sends userID as before.
	c, err = Parse([]byte("userID: someone@example.com\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenFile != "" || c.UserID != "someone@example.com" {
		t.Errorf("defaults: tokenFile %q, userID %q", c.TokenFile, c.UserID)
	}
}
