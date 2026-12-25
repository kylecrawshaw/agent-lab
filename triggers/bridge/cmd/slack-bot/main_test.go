package main

import (
	"context"
	"errors"
	"testing"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/slackbot"
)

func TestToInbound(t *testing.T) {
	if in, ok := toInbound(&slackevents.AppMentionEvent{Channel: "C1", User: "U1", Text: "<@UB> hi", TimeStamp: "1.1"}, "UB"); !ok || !in.Mention || in.Channel != "C1" {
		t.Errorf("app mention: %+v %v", in, ok)
	}
	if in, ok := toInbound(&slackevents.MessageEvent{Channel: "D1", ChannelType: "im", User: "U1", Text: "hi", TimeStamp: "2.1"}, "UB"); !ok || in.Mention || in.ChannelType != "im" {
		t.Errorf("dm: %+v %v", in, ok)
	}
	for name, ev := range map[string]any{
		"bot message":  &slackevents.MessageEvent{Channel: "D1", User: "U2", BotID: "B1", TimeStamp: "3.1"},
		"own message":  &slackevents.MessageEvent{Channel: "D1", User: "UB", TimeStamp: "3.2"},
		"edit":         &slackevents.MessageEvent{Channel: "D1", User: "U1", SubType: "message_changed", TimeStamp: "3.3"},
		"bot mention":  &slackevents.AppMentionEvent{Channel: "C1", User: "U3", BotID: "B2", TimeStamp: "3.4"},
		"other events": &slackevents.ReactionAddedEvent{},
	} {
		if _, ok := toInbound(ev, "UB"); ok {
			t.Errorf("%s should be ignored", name)
		}
	}
}

func TestToAction(t *testing.T) {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions}
	cb.User.ID = "U1"
	cb.Channel.ID = "C1"
	cb.Container.MessageTs, cb.Container.ThreadTs = "5.5", "5.0"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: "other"}, {ActionID: slackbot.ActionReject, Value: `{"t":"x"}`}}
	a, ok := toAction(cb)
	if !ok || a.Channel != "C1" || a.MessageTS != "5.5" || a.ThreadTS != "5.0" || a.User != "U1" || a.ActionID != slackbot.ActionReject || a.Value != `{"t":"x"}` {
		t.Errorf("action = %+v %v", a, ok)
	}
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: "other"}}
	if _, ok := toAction(cb); ok {
		t.Error("an unrelated button should be ignored")
	}
	if _, ok := toAction(slack.InteractionCallback{Type: slack.InteractionTypeViewSubmission}); ok {
		t.Error("only block_actions carry the buttons")
	}
}

type fakeTokens struct {
	calls []string
	err   error
}

func (f *fakeTokens) Token(_ context.Context, team, user string) (identity.Token, error) {
	f.calls = append(f.calls, team+"/"+user)
	if f.err != nil {
		return identity.Token{}, f.err
	}
	return identity.Token{Access: "jwt-" + user, Email: "alice@example.com"}, nil
}

func TestBrokerCredentials(t *testing.T) {
	ctx := context.Background()
	ft := &fakeTokens{}
	hook := brokerCredentials(ft, "T1", "admin@kagent.dev")

	// The shared user (no Slack requester, hand-offs) never asks the broker.
	for _, subject := range []string{"admin@kagent.dev", ""} {
		c, err := hook(ctx, subject)
		if err != nil || c.UserID != "admin@kagent.dev" || c.Bearer != "" {
			t.Errorf("shared %q: %+v %v", subject, c, err)
		}
	}
	if len(ft.calls) != 0 {
		t.Errorf("broker called for the shared user: %v", ft.calls)
	}
	c, err := hook(ctx, "UALICE")
	if err != nil || c.UserID != "alice@example.com" || c.Bearer != "jwt-UALICE" {
		t.Errorf("person: %+v %v", c, err)
	}
	if len(ft.calls) != 1 || ft.calls[0] != "T1/UALICE" {
		t.Errorf("broker calls = %v", ft.calls)
	}

	ft.err = identity.ErrNotSignedIn{Reason: identity.ReasonNone}
	_, err = hook(ctx, "UBOB")
	if !errors.Is(err, a2a.ErrNoCredentials) {
		t.Errorf("not signed in: %v, want a2a.ErrNoCredentials", err)
	}
	if e, ok := identity.IsNotSignedIn(err); !ok || e.Reason != identity.ReasonNone {
		t.Errorf("not signed in: %v, want the broker's reason kept", err)
	}
	ft.err = errors.New("access broker /v1/token: HTTP 503")
	if _, err = hook(ctx, "UBOB"); err == nil || errors.Is(err, a2a.ErrNoCredentials) {
		t.Errorf("broker down: %v, want a plain error, not a sign-in", err)
	}
}
