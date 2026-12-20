package slackbot

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"
)

// requestText is the text part of the n-th message kagent was sent.
func requestText(fk *fakeKagent, n int) string {
	fk.mu.Lock()
	defer fk.mu.Unlock()
	t, _ := fk.calls[n].Message.Parts[0].Content.(a2atypes.Text)
	return string(t)
}

func contextOf(fk *fakeKagent, n int) string {
	fk.mu.Lock()
	defer fk.mu.Unlock()
	return fk.calls[n].Message.ContextID
}

// aliceThenBob: Alice asks in a channel, then Bob @mentions the bot in her
// thread. Returns after both answers.
func aliceThenBob(t *testing.T) (*Handler, *fakeSlack, *fakeKagent, *[]string) {
	t.Helper()
	h, fs, fk, _, seen := identitySetup(t)
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/1.1": {
		{TS: "1.1", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?"},
		{TS: "1.2", User: "UBOB", Text: "<@UBOT> and for me?"},
	}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?", TS: "1.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> and for me?", TS: "1.2", ThreadTS: "1.1", Mention: true})
	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want 2", len(fk.calls))
	}
	return h, fs, fk, seen
}

func TestEachPersonHasTheirOwnSessionInAThread(t *testing.T) {
	h, fs, fk, seen := aliceThenBob(t)
	if contextOf(fk, 0) != "" || contextOf(fk, 1) != "" {
		t.Fatalf("context ids = %q, %q; both should start a Session", contextOf(fk, 0), contextOf(fk, 1))
	}
	if (*seen)[0] != "alice@example.com|Bearer jwt-UALICE" || (*seen)[1] != "bob@example.com|Bearer jwt-UBOB" {
		t.Errorf("headers = %q", *seen)
	}
	// Bob's Session starts with the thread so far, Alice's question included.
	bob := requestText(fk, 1)
	if !strings.HasPrefix(bob, prefaceHeader) || !strings.Contains(bob, "> <@UALICE>: how many PTO days do I get?") {
		t.Fatalf("Bob's first request = %q", bob)
	}
	if !strings.HasSuffix(bob, "\n\nand for me?") || strings.Contains(bob, "> <@UBOB>: and for me?") {
		t.Errorf("Bob's question should follow the preface once: %q", bob)
	}
	if !strings.Contains(bob, "concierge: *Answer* to: how many PTO days do I get?") {
		t.Errorf("the agent's answer to Alice should be in the preface: %q", bob)
	}
	if strings.Contains(requestText(fk, 0), prefaceHeader) {
		t.Errorf("the thread's first person gets no preface: %q", requestText(fk, 0))
	}
	var note string
	for _, e := range fs.ephemerals {
		if e.as == "UBOB" {
			note = e.text
		}
	}
	if note != "You're joining <@UALICE>'s thread. I've given the agent the thread so far; your answers use your own access." {
		t.Errorf("Bob's notice = %q", note)
	}
	// Two Sessions, each tagged with its owner.
	h.mu.Lock()
	keys := make([]string, 0, len(h.threads))
	for k, v := range h.threads {
		keys = append(keys, k+"="+v.contextID)
	}
	h.mu.Unlock()
	sort.Strings(keys)
	if strings.Join(keys, ",") != "CGEN/1.1/UALICE=ctx-1,CGEN/1.1/UBOB=ctx-2" {
		t.Errorf("sessions = %v", keys)
	}
	log := fs.turnLog["CGEN/1.1"]
	if len(log) != 2 || log[0] != (Turn{Agent: "kagent/concierge", ContextID: "ctx-1", User: "UALICE"}) || log[1] != (Turn{Agent: "kagent/concierge", ContextID: "ctx-2", User: "UBOB"}) {
		t.Errorf("tags = %+v", log)
	}
}

func TestFollowUpsContinueTheirOwnSessions(t *testing.T) {
	h, _, fk, seen := aliceThenBob(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "and next year?", TS: "1.3", ThreadTS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "thanks, and sick days?", TS: "1.4", ThreadTS: "1.1"})
	if len(fk.calls) != 4 || contextOf(fk, 2) != "ctx-1" || contextOf(fk, 3) != "ctx-2" {
		t.Fatalf("calls = %d, contexts = %q, %q", len(fk.calls), contextOf(fk, 2), contextOf(fk, 3))
	}
	if (*seen)[2] != "alice@example.com|Bearer jwt-UALICE" || (*seen)[3] != "bob@example.com|Bearer jwt-UBOB" {
		t.Errorf("a Session was continued with someone else's token: %q", *seen)
	}
	if strings.Contains(requestText(fk, 3), prefaceHeader) {
		t.Errorf("only the first message of a newcomer gets the preface")
	}
}

// Bob replies without a mention in a thread only Alice has used: the bot is
// part of the thread, so it answers, in a Session of Bob's own.
func TestReplyInSomeoneElsesThreadIsAnswered(t *testing.T) {
	h, fs, fk, _, _ := identitySetup(t)
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/2.1": {{TS: "2.1", User: "UALICE", Text: "<@UBOT> hotel limit?"}}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> hotel limit?", TS: "2.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "same question for London", TS: "2.2", ThreadTS: "2.1"})
	if len(fk.calls) != 2 || contextOf(fk, 1) != "" {
		t.Fatalf("calls = %d; Bob's reply should be answered in a new Session", len(fk.calls))
	}
	if !strings.Contains(requestText(fk, 1), "<@UALICE>: hotel limit?") {
		t.Errorf("Bob's request = %q", requestText(fk, 1))
	}
	// A reply in a thread nobody asked the bot in is still ignored.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "lunch?", TS: "3.2", ThreadTS: "3.1"})
	if len(fk.calls) != 2 {
		t.Errorf("an unrelated thread was answered")
	}
}

// Alice talks to people-ops by its alias; Bob's reply in her thread goes to
// people-ops too, in a Session of his own, both while the bot remembers her
// Session and after a restart, when only the thread's tags say which agent.
func TestNewcomerGoesToTheThreadsAgent(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	fb.signedIn["UCAROL"] = "carol@example.com"
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/4.1": {{TS: "4.1", User: "UALICE", Text: "<@UBOT> people: PTO days?"}}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> people: PTO days?", TS: "4.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "and for me?", TS: "4.2", ThreadTS: "4.1"})
	h.mu.Lock()
	h.threads, h.noTurn = nil, nil // a restart
	h.mu.Unlock()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UCAROL", Text: "<@UBOT> me too?", TS: "4.3", ThreadTS: "4.1", Mention: true})
	if len(fk.calls) != 3 {
		t.Fatalf("kagent calls = %d, want 3", len(fk.calls))
	}
	want := "/agents/kagent/people-ops,/agents/kagent/people-ops,/agents/kagent/people-ops"
	if got := strings.Join(fk.paths, ","); got != want {
		t.Errorf("paths = %s, want %s", got, want)
	}
	if contextOf(fk, 1) != "" || contextOf(fk, 2) != "" {
		t.Errorf("a newcomer must start a Session of their own, got %q, %q", contextOf(fk, 1), contextOf(fk, 2))
	}
	if !strings.HasPrefix(requestText(fk, 1), prefaceHeader) {
		t.Errorf("Bob still gets the thread so far: %q", requestText(fk, 1))
	}
	// In a thread the bot is not part of, a mention goes to the default agent.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> hello", TS: "5.2", ThreadTS: "5.1", Mention: true})
	if n := len(fk.paths); fk.paths[n-1] != "/agents/kagent/concierge" {
		t.Errorf("unrelated thread went to %s", fk.paths[n-1])
	}
}

func TestEachPersonRecoversTheirOwnSessionAfterARestart(t *testing.T) {
	h, fs, fk, seen := aliceThenBob(t)
	h.mu.Lock()
	h.threads, h.noTurn = nil, nil // a restart
	h.mu.Unlock()
	lookups := fs.lookups
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "and sick days?", TS: "1.5", ThreadTS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "and next year?", TS: "1.6", ThreadTS: "1.1"})
	if len(fk.calls) != 4 || contextOf(fk, 2) != "ctx-2" || contextOf(fk, 3) != "ctx-1" {
		t.Fatalf("contexts after restart = %q, %q; want each person's own", contextOf(fk, 2), contextOf(fk, 3))
	}
	if (*seen)[2] != "bob@example.com|Bearer jwt-UBOB" || (*seen)[3] != "alice@example.com|Bearer jwt-UALICE" {
		t.Errorf("headers = %q", *seen)
	}
	if fs.lookups-lookups != 2 {
		t.Errorf("tag lookups = %d, want one per person", fs.lookups-lookups)
	}
	if strings.Contains(requestText(fk, 2), prefaceHeader) {
		t.Errorf("a recovered Session gets no preface")
	}
}

func TestNewResetsOnlyTheCallersSession(t *testing.T) {
	h, _, fk, _ := aliceThenBob(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "new", TS: "1.7", ThreadTS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "start again", TS: "1.8", ThreadTS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "still me", TS: "1.9", ThreadTS: "1.1"})
	if len(fk.calls) != 4 || contextOf(fk, 2) != "" || contextOf(fk, 3) != "ctx-1" {
		t.Fatalf("contexts = %q, %q; Bob starts over, Alice continues", contextOf(fk, 2), contextOf(fk, 3))
	}
	if strings.Contains(requestText(fk, 2), prefaceHeader) {
		t.Errorf("starting over is not joining: %q", requestText(fk, 2))
	}
}

// In shared mode the keys and tags are what they were before per-person
// Sessions: one Session per thread, tags with no user.
func TestSharedModeKeysAndTagsUnchanged(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/1.1": {{TS: "1.1", User: "UALICE", Text: "<@UBOT> q"}}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> q", TS: "1.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> and me?", TS: "1.2", ThreadTS: "1.1", Mention: true})
	if contextOf(fk, 1) != "ctx-1" || requestText(fk, 1) != "and me?" {
		t.Fatalf("shared mode: Bob continues the thread's Session as before, got %q / %q", contextOf(fk, 1), requestText(fk, 1))
	}
	h.mu.Lock()
	var keys []string
	for k := range h.threads {
		keys = append(keys, k)
	}
	h.mu.Unlock()
	if fmt.Sprint(keys) != "[CGEN/1.1]" {
		t.Errorf("keys = %v", keys)
	}
	for _, tag := range fs.turnLog["CGEN/1.1"] {
		if tag != (Turn{Agent: "kagent/concierge", ContextID: "ctx-1"}) {
			t.Errorf("tag = %+v, want no user", tag)
		}
	}
	h.reset(ctx, "CGEN", "1.1", "UBOB", h.thread("CGEN/1.1"))
	if got := fs.turns["CGEN/1.1"]; got != (Turn{Agent: "kagent/concierge"}) {
		t.Errorf("reset tag = %+v", got)
	}
	h.StartWith(ctx, "CGEN", "UBOB", "kagent/concierge")
	if got := fs.turns["CGEN/77.7"]; got != (Turn{Agent: "kagent/concierge"}) {
		t.Errorf("start tag = %+v", got)
	}
	if h.thread("CGEN/77.7") == nil {
		t.Error("the started thread should be remembered under channel/ts")
	}
	if len(fs.ephemerals) != 0 {
		t.Errorf("no joining notice outside identity mode: %+v", fs.ephemerals)
	}
}

// In identity mode a hand-off Session belongs to the shared user (the
// concierge's kagent-agents server sends no identity yet), so its task is
// read and decided as Config.UserID, even after the requester signed out.
func TestHandoffApprovalRunsAsTheSharedUserInIdentityMode(t *testing.T) {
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
