package main

import (
	"testing"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/slackbot"
)

func TestToActionRunAgainKeepsSlacksResponseURL(t *testing.T) {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions, User: slack.User{ID: "U1"}, ResponseURL: "https://hooks.slack.com/actions/T1/1/abc"}
	cb.Channel.ID = "C1"
	cb.Container.MessageTs, cb.Container.ThreadTs = "5.5", "5.0"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: slackbot.ActionRerun, Value: "ref1"}}
	a, ok := toAction(cb)
	if !ok || a.ActionID != slackbot.ActionRerun || a.Value != "ref1" || a.ResponseURL != cb.ResponseURL {
		t.Errorf("action = %+v %v", a, ok)
	}
	// The Connect button is a link: Slack opens it, and the click needs nothing.
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: slackbot.ActionConnect}}
	if _, ok := toAction(cb); ok {
		t.Error("a Connect click should be ignored")
	}
}

func TestSlackResponseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://hooks.slack.com/actions/T1/1/abc": "https://hooks.slack.com/actions/T1/1/abc",
		"http://hooks.slack.com/actions/T1/1/abc":  "",
		"https://hooks.slack.com.evil.dev/x":       "",
		"https://example.com/actions":              "",
		"":                                         "",
	} {
		if got := slackResponseURL(raw); got != want {
			t.Errorf("slackResponseURL(%q) = %q, want %q", raw, got, want)
		}
	}
}
