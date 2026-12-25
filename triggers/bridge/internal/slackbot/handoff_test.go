package slackbot

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/slack-go/slack"
)

// Demo mode: kagent is insecure and the runtime sends no X-User-Id, so a
// hand-off Session belongs to the shared user. Its task is read and decided
// as Config.UserID, even after the requester signed out.
func TestHandoffRunsAsTheSharedUserInDemoMode(t *testing.T) {
	h, fs, fk, fb, seen := identitySetup(t)
	fk.child = pausedChild()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UALICE", Text: "code: add a branch", TS: "9.1"})
	if len(*seen) != 2 || (*seen)[0] != "alice@example.com|Bearer jwt-UALICE" || (*seen)[1] != "admin@kagent.dev|" {
		t.Fatalf("headers = %q; the hand-off task should be read as the shared user", *seen)
	}
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want the approval buttons, got %+v", fs.replies)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	fb.signOut("UALICE")
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UALICE", ActionID: ActionApprove, Value: approve.Value})
	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "child-t" || (*seen)[len(*seen)-1] != "admin@kagent.dev|" {
		t.Errorf("decision = %q as %q", last.TaskID, (*seen)[len(*seen)-1])
	}
	if len(fs.signIns) != 0 {
		t.Errorf("a hand-off decision needs no sign-in: %+v", fs.signIns)
	}
}

// Locked mode (identity.tokenOnly): the concierge's kagent-agents server
// passes the person's token through the proxy and kagent, in trusted-proxy
// mode, makes them the owner of the hand-off Session (PR 2c). The bot reads
// it, and sends the decision, with the requester's own token alone.
func TestHandoffReadsAsTheRequesterWithTokenOnly(t *testing.T) {
	h, fs, fk, _, seen := identitySetup(t)
	h.Config.Identity.TokenOnly = true
	fk.child = pausedChild()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UALICE", Text: "code: add a branch", TS: "9.1"})
	if len(*seen) != 2 || (*seen)[0] != "|Bearer jwt-UALICE" || (*seen)[1] != "|Bearer jwt-UALICE" {
		t.Fatalf("headers = %q; the hand-off task should be read as Alice, by token alone", *seen)
	}
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want the approval buttons, got %+v", fs.replies)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UALICE", ActionID: ActionApprove, Value: approve.Value})
	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "child-t" || (*seen)[len(*seen)-1] != "|Bearer jwt-UALICE" {
		t.Errorf("decision = %q as %q, want child-t as Alice", last.TaskID, (*seen)[len(*seen)-1])
	}
	for _, s := range *seen {
		if s == "admin@kagent.dev|" {
			t.Errorf("a request went as the shared user: %q", *seen)
		}
	}
}

// With tokenOnly the decision needs the requester's sign-in, since it is
// sent as them.
func TestHandoffDecisionWaitsForTheRequestersSignIn(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	h.Config.Identity.TokenOnly = true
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

// The identity overlay (demo) leaves tokenOnly off; the locked component
// turns it on.
func TestShippedOverlaysTokenOnly(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	deploy := filepath.Join(filepath.Dir(file), "..", "..", "..", "slack", "deploy")
	base := filepath.Join(deploy, "base", "slack.yaml")
	demo, err := LoadConfig(base, filepath.Join(deploy, "identity", "identity.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if demo.Identity.TokenOnly {
		t.Error("identity.yaml alone (demo) must keep X-User-Id and hand-offs as the shared user")
	}
	locked, err := LoadConfig(base, filepath.Join(deploy, "identity", "identity.yaml"), filepath.Join(deploy, "locked", "locked.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !locked.Identity.TokenOnly || locked.UserIDMode != "identity" || locked.Identity.BrokerURL == "" || locked.Identity.GatewayURL == "" {
		t.Errorf("locked config = %+v", locked.Identity)
	}
}
