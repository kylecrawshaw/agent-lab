package slackbot

import (
	"context"
	"errors"
	"iter"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// ownerKagent is fakeKagent with a gate in front of sends: refuse answers a
// request with an error before it reaches the fake, the way kagent refuses a
// Session the caller does not own.
type ownerKagent struct {
	*fakeKagent
	mu     sync.Mutex
	n      int
	refuse func(n int, req *a2atypes.SendMessageRequest) error
}

func (o *ownerKagent) SendMessage(ctx context.Context, req *a2atypes.SendMessageRequest) (a2atypes.SendMessageResult, error) {
	o.mu.Lock()
	n := o.n
	o.n++
	o.mu.Unlock()
	if err := o.refuse(n, req); err != nil {
		o.fakeKagent.mu.Lock()
		o.fakeKagent.calls = append(o.fakeKagent.calls, req)
		o.fakeKagent.mu.Unlock()
		return nil, err
	}
	return o.fakeKagent.SendMessage(ctx, req)
}

// gateSends routes the handler's sends through ok, with the credentials hook
// cred (nil: X-User-Id only, as in shared mode).
func gateSends(t *testing.T, h *Handler, ok *ownerKagent, cred func(context.Context, string) (a2a.Credentials, error)) {
	t.Helper()
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(ok))
	t.Cleanup(srv.Close)
	h.Send = func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error) {
		return (&a2a.Client{GatewayURL: srv.URL, UserID: userID, Credentials: cred}).Send(ctx, req)
	}
}

func lastTurnOf(fs *fakeSlack, key, user string) Turn {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	log := fs.turnLog[key]
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].User == user {
			return log[i]
		}
	}
	return Turn{}
}

// After the switch to trusted-proxy (PR 2d) kagent no longer lets Alice
// continue the Session she started before it. Her next message in the
// thread starts a new Session, once, with the thread so far, a new
// messageId, a one-line notice to her, and a new tag on the answer.
func TestRefusedSessionStartsANewOneOnce(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	ok := &ownerKagent{fakeKagent: fk, refuse: func(_ int, req *a2atypes.SendMessageRequest) error {
		if req.Message.ContextID == "ctx-1" {
			return a2atypes.ErrTaskNotFound // someone else's Session, to kagent
		}
		return nil
	}}
	gateSends(t, h, ok, fb.credentials)
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/1.1": {
		{TS: "1.1", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?"},
		{TS: "1.3", User: "UALICE", Text: "and sick days?"},
	}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?", TS: "1.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "and sick days?", TS: "1.3", ThreadTS: "1.1"})

	if len(fk.calls) != 3 {
		t.Fatalf("kagent calls = %d, want the first question, the refused follow-up and one new Session", len(fk.calls))
	}
	refused, again := fk.calls[1].Message, fk.calls[2].Message
	if refused.ContextID != "ctx-1" || again.ContextID != "" {
		t.Fatalf("context ids = %q then %q, want ctx-1 then a new Session", refused.ContextID, again.ContextID)
	}
	if again.ID == refused.ID || again.ID != messageID("CGEN", "1.3/new-session") {
		t.Errorf("message ids = %q then %q; the new Session needs a new, stable id", refused.ID, again.ID)
	}
	text := requestText(fk, 2)
	if !strings.HasPrefix(text, prefaceHeader) || !strings.Contains(text, "> <@UALICE>: how many PTO days do I get?") {
		t.Errorf("the new Session should start with the thread so far: %q", text)
	}
	if !strings.HasSuffix(text, "\n\nand sick days?") || strings.Contains(text, "> <@UALICE>: and sick days?") {
		t.Errorf("the question should follow the preface once: %q", text)
	}
	var notes []string
	for _, e := range fs.ephemerals {
		if e.as == "UALICE" {
			notes = append(notes, e.text)
		}
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], ":information_source: I couldn't continue your earlier conversation with `concierge`") {
		t.Errorf("Alice's notices = %q", notes)
	}
	if got := lastTurnOf(fs, "CGEN/1.1", "UALICE"); got.ContextID != "ctx-2" {
		t.Errorf("thread tag = %+v, want the new Session", got)
	}
	if th := h.thread(h.sessionKey("CGEN", "1.1", "UALICE")); th == nil || th.contextID != "ctx-2" {
		t.Errorf("remembered = %+v, want ctx-2", th)
	}
	if strings.Contains(fs.replies[len(fs.replies)-1].text, "couldn't reach") {
		t.Errorf("an error was posted: %q", fs.replies[len(fs.replies)-1].text)
	}
}

// Any other error is the usual error with Retry: the Session is kept.
func TestOtherErrorsDoNotStartANewSession(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	ok := &ownerKagent{fakeKagent: fk, refuse: func(n int, _ *a2atypes.SendMessageRequest) error {
		if n == 1 {
			return a2atypes.NewError(a2atypes.ErrUnsupportedOperation, "Session cannot accept work during a lifecycle operation")
		}
		return nil
	}}
	gateSends(t, h, ok, fb.credentials)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "hi", TS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "more", TS: "1.2", ThreadTS: "1.1"})
	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want no new-Session retry", len(fk.calls))
	}
	if !strings.Contains(fs.replies[len(fs.replies)-1].text, "couldn't reach") {
		t.Errorf("want the error with Retry, got %+v", fs.replies[len(fs.replies)-1])
	}
	if th := h.thread(h.sessionKey("D1", "1.1", "UALICE")); th == nil || th.contextID != "ctx-1" {
		t.Errorf("the Session should be kept: %+v", th)
	}
}

// The new Session is tried once; if kagent refuses it too, the person gets
// the usual error and nothing loops.
func TestNewSessionIsTriedOnce(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	ok := &ownerKagent{fakeKagent: fk, refuse: func(n int, _ *a2atypes.SendMessageRequest) error {
		if n >= 1 {
			return a2atypes.ErrUnauthorized
		}
		return nil
	}}
	gateSends(t, h, ok, fb.credentials)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "hi", TS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "more", TS: "1.2", ThreadTS: "1.1"})
	if len(fk.calls) != 3 || fk.calls[2].Message.ContextID != "" {
		t.Fatalf("kagent calls = %d, want one new-Session try", len(fk.calls))
	}
	if !strings.Contains(fs.replies[len(fs.replies)-1].text, "couldn't reach") {
		t.Errorf("want the error, got %+v", fs.replies[len(fs.replies)-1])
	}
}

// Outside identity mode nothing changes: a refused Session is an error.
func TestSharedModeDoesNotStartOver(t *testing.T) {
	h, fs, fk := setup(t)
	ok := &ownerKagent{fakeKagent: fk, refuse: func(n int, _ *a2atypes.SendMessageRequest) error {
		if n == 1 {
			return a2atypes.ErrTaskNotFound
		}
		return nil
	}}
	gateSends(t, h, ok, nil)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "hi", TS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "more", TS: "1.2", ThreadTS: "1.1"})
	if len(fk.calls) != 2 || !strings.Contains(fs.replies[len(fs.replies)-1].text, "couldn't reach") {
		t.Errorf("calls %d, last reply %+v", len(fk.calls), fs.replies[len(fs.replies)-1])
	}
	if !a2a.IsNotOwner(&a2a.RPCError{Code: -32001}) || a2a.IsNotOwner(errors.New("x")) {
		t.Error("IsNotOwner")
	}
}

// refusingStream is streamKagent refusing to continue one Session, the way
// kagent refuses a Session the caller does not own.
type refusingStream struct {
	*streamKagent
	refused string
}

func (r *refusingStream) SendStreamingMessage(ctx context.Context, req *a2atypes.SendMessageRequest) iter.Seq2[a2atypes.Event, error] {
	if req.Message.ContextID != "" && req.Message.ContextID == r.refused {
		return func(yield func(a2atypes.Event, error) bool) {
			r.fakeKagent.mu.Lock()
			r.fakeKagent.calls = append(r.fakeKagent.calls, req)
			r.fakeKagent.mu.Unlock()
			yield(nil, a2atypes.ErrTaskNotFound)
		}
	}
	return r.streamKagent.SendStreamingMessage(ctx, req)
}

// Production streams every turn: the new-Session retry works there too.
func TestRefusedSessionStartsANewOneWhenStreaming(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	rs := &refusingStream{streamKagent: &streamKagent{fakeKagent: fk, canceled: make(chan struct{})}, refused: "ctx-s"}
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(rs))
	t.Cleanup(srv.Close)
	h.Stream = func(ctx context.Context, userID string, req a2a.Request, obs a2a.Observer) (*a2a.Result, error) {
		return (&a2a.Client{GatewayURL: srv.URL, UserID: userID, Credentials: fb.credentials}).Stream(ctx, req, obs)
	}
	ctx := context.Background()
	fs.thread = map[string][]ThreadMessage{"CGEN/1.1": {
		{TS: "1.1", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?"},
		{TS: "1.3", User: "UALICE", Text: "and sick days?"},
	}}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days do I get?", TS: "1.1", Mention: true})
	if th := h.thread(h.sessionKey("CGEN", "1.1", "UALICE")); th == nil || th.contextID != "ctx-s" {
		t.Fatalf("first Session = %+v", th)
	}
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "and sick days?", TS: "1.3", ThreadTS: "1.1"})
	if len(fk.calls) != 3 {
		t.Fatalf("kagent calls = %d, want the first question, the refused follow-up and one new Session", len(fk.calls))
	}
	if fk.calls[1].Message.ContextID != "ctx-s" || fk.calls[2].Message.ContextID != "" {
		t.Fatalf("context ids = %q then %q", fk.calls[1].Message.ContextID, fk.calls[2].Message.ContextID)
	}
	if fk.calls[2].Message.ID != messageID("CGEN", "1.3/new-session") || !strings.HasPrefix(requestText(fk, 2), prefaceHeader) {
		t.Errorf("new Session message = %q: %q", fk.calls[2].Message.ID, requestText(fk, 2))
	}
	if th := h.thread(h.sessionKey("CGEN", "1.1", "UALICE")); th == nil || th.contextID == "ctx-s" || th.contextID == "" {
		t.Errorf("remembered = %+v, want the new Session", th)
	}
	for _, r := range fs.replies {
		if strings.Contains(r.text, "couldn't reach") {
			t.Errorf("an error was posted: %q", r.text)
		}
	}
}

// notOwner is kagent's answer to a caller that may not use a Session.
var notOwner = &a2a.RPCError{Code: -32001, Message: "task not found"}

// An approval posted before a switch of identity mode belongs to another
// kagent owner: the decision is refused, and the card says so in one line
// instead of showing kagent's error.
func TestApprovalOfAnEarlierConversation(t *testing.T) {
	h, fs, _, act := pausedRun(t)
	h.Config.UserIDMode = "identity" // the bot restarted in identity mode
	h.Respond = func(context.Context, string, a2a.Response) (*a2a.Result, error) { return nil, notOwner }
	replies := len(fs.replies)
	h.HandleAction(context.Background(), act)
	last := fs.updates[len(fs.updates)-1]
	if last.thread != act.MessageTS || last.text != earlierConversationNote || len(last.blocks) != 1 {
		t.Errorf("card = %+v, want it replaced with the earlier-conversation line", last)
	}
	if len(fs.replies) != replies {
		t.Errorf("an error was posted: %+v", fs.replies[replies:])
	}
	// The arguments modal and the reminder find the same and close the card.
	h2, fs2, _, act2 := pausedRun(t)
	h2.Config.UserIDMode = "identity"
	h2.Task = func(context.Context, string, string, string, string) (*a2a.Result, error) { return nil, notOwner }
	act2.ActionID, act2.TriggerID = ActionShowArgs, "trig"
	h2.HandleAction(context.Background(), act2)
	if n := len(fs2.updates); n == 0 || fs2.updates[n-1].text != earlierConversationNote {
		t.Errorf("show arguments: updates = %+v", fs2.updates)
	}
}

// The same for a question form: the answer cannot be sent, and the form
// becomes the earlier-conversation line.
func TestQuestionOfAnEarlierConversation(t *testing.T) {
	h, fs, _, act := askedRun(t, askPayload())
	h.Config.UserIDMode = "identity"
	h.Task = func(context.Context, string, string, string, string) (*a2a.Result, error) { return nil, notOwner }
	act.Values = map[string][]string{"q0": {"1"}, "q1": {"0"}, "q2": {"x"}}
	replies := len(fs.replies)
	h.HandleAction(context.Background(), act)
	if n := len(fs.updates); n == 0 || fs.updates[n-1].text != earlierConversationNote || fs.updates[n-1].thread != act.MessageTS {
		t.Errorf("form = %+v", fs.updates)
	}
	if len(fs.replies) != replies {
		t.Errorf("an error was posted: %+v", fs.replies[replies:])
	}
	// Outside identity mode the error is shown as before.
	h2, fs2, _, act2 := askedRun(t, askPayload())
	h2.Task = h.Task
	act2.Values = act.Values
	h2.HandleAction(context.Background(), act2)
	if len(fs2.updates) != 0 || !strings.Contains(fs2.replies[len(fs2.replies)-1].text, "couldn't read the question") {
		t.Errorf("shared mode: updates %+v, replies %+v", fs2.updates, fs2.replies)
	}
}
