package main

import (
	"context"
	"strings"
	"testing"

	"github.com/slack-go/slack"
)

// fakeAgents records which /agents reply was built, and for whom.
type fakeAgents struct{ calls []string }

func (f *fakeAgents) reply(call string) []slack.Block {
	f.calls = append(f.calls, call)
	return []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, call, false, false), nil, nil)}
}

func (f *fakeAgents) AgentMenu() []slack.Block { return f.reply("menu") }
func (f *fakeAgents) Connections(_ context.Context, user string) []slack.Block {
	return f.reply("connections " + user)
}
func (f *fakeAgents) ConnectCommand(_ context.Context, user, vendor string) []slack.Block {
	return f.reply("connect " + user + " " + vendor)
}
func (f *fakeAgents) SignOutCommand(_ context.Context, user string) []slack.Block {
	return f.reply("signout " + user)
}

func TestAgentsCommandParsesSubcommands(t *testing.T) {
	for text, want := range map[string]string{
		"":                  "menu",
		"   ":               "menu",
		"connections":       "connections U1",
		" Connections ":     "connections U1",
		"connect linear":    "connect U1 linear",
		"connect   LINEAR ": "connect U1 linear",
		"signout":           "signout U1",
		"sign-out":          "signout U1",
	} {
		f := &fakeAgents{}
		agentsCommand(context.Background(), f, true, "U1", text)
		if len(f.calls) != 1 || f.calls[0] != want {
			t.Errorf("/agents %q -> %q, want %q", text, f.calls, want)
		}
	}
}

func TestAgentsCommandUnknownShowsUsage(t *testing.T) {
	for _, text := range []string{"help", "connect", "connect linear now", "connections please", "signout now", "disconnect linear"} {
		f := &fakeAgents{}
		blocks := agentsCommand(context.Background(), f, true, "U1", text)
		if len(f.calls) != 0 {
			t.Errorf("/agents %q ran %q", text, f.calls)
		}
		s, ok := blocks[0].(*slack.SectionBlock)
		if !ok || !strings.HasPrefix(s.Text.Text, "Usage:") || !strings.Contains(s.Text.Text, "/agents connect linear") {
			t.Errorf("/agents %q -> %+v, want usage", text, blocks)
		}
	}
}

// With LAB_IDENTITY unset there are no subcommands: /agents with any text
// shows the agent menu, as on main.
func TestAgentsCommandOutsideIdentityModeIsTheMenu(t *testing.T) {
	for _, text := range []string{"", "help", "connections", "connect linear", "signout", "anything at all"} {
		f := &fakeAgents{}
		blocks := agentsCommand(context.Background(), f, false, "U1", text)
		if len(f.calls) != 1 || f.calls[0] != "menu" || len(blocks) != 1 {
			t.Errorf("/agents %q -> %q, want the menu", text, f.calls)
		}
	}
}
