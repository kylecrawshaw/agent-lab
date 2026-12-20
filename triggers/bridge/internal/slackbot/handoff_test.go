package slackbot

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/slack-go/slack"
)

// PR 2c: the concierge's kagent-agents server passes the person's token
// through the proxy, so the hand-off Session is the person's. With
// identity.handoffAsRequester the bot reads it, and sends the decision, with
// the requester's own token.
func TestHandoffReadsAsTheRequesterWithHandoffAsRequester(t *testing.T) {
	h, fs, fk, _, seen := identitySetup(t)
	h.Config.Identity.HandoffAsRequester = true
	fk.child = pausedChild()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UALICE", Text: "code: add a branch", TS: "9.1"})
	if len(*seen) != 2 || (*seen)[1] != "alice@example.com|Bearer jwt-UALICE" {
		t.Fatalf("headers = %q; the hand-off task should be read as Alice", *seen)
	}
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want the approval buttons, got %+v", fs.replies)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UALICE", ActionID: ActionApprove, Value: approve.Value})
	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "child-t" || (*seen)[len(*seen)-1] != "alice@example.com|Bearer jwt-UALICE" {
		t.Errorf("decision = %q as %q, want child-t as Alice", last.TaskID, (*seen)[len(*seen)-1])
	}
	for _, s := range *seen {
		if s == "admin@kagent.dev|" {
			t.Errorf("a request went as the shared user: %q", *seen)
		}
	}
}

// The decision needs the requester's sign-in now that it is sent as them.
func TestHandoffDecisionWaitsForTheRequestersSignIn(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	h.Config.Identity.HandoffAsRequester = true
	h.Config.Approvers = []string{"UBOB"}
	fk.child = pausedChild()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UALICE", Text: "code: add a branch", TS: "9.1"})
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	fb.signOut("UALICE")
	calls := len(fk.calls)
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UBOB", ActionID: ActionApprove, Value: approve.Value})
	if len(fk.calls) != calls {
		t.Fatalf("a decision was sent without the requester's sign-in")
	}
	if n := len(fs.ephemerals); n == 0 || fs.ephemerals[n-1].text != "<@UALICE> needs to sign in again before this can be decided." {
		t.Errorf("ephemerals = %+v", fs.ephemerals)
	}
}

// The identity overlay (demo mode, kagent insecure) keeps hand-offs as the
// shared user: kagent files the child Session under its default user.
func TestShippedOverlayKeepsHandoffsAsTheSharedUser(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	deploy := filepath.Join(filepath.Dir(file), "..", "..", "..", "slack", "deploy")
	c, err := LoadConfig(filepath.Join(deploy, "base", "slack.yaml"), filepath.Join(deploy, "identity", "identity.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Identity.HandoffAsRequester {
		t.Error("identity.yaml must not set identity.handoffAsRequester in demo mode")
	}
	if h := (&Handler{Config: c}); c.UserIDMode != "identity" || h.runAs("UALICE", true) != c.UserID {
		t.Errorf("a hand-off should run as %q", c.UserID)
	}
}
