package main

import (
	"testing"

	"github.com/slack-go/slack/slackevents"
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
