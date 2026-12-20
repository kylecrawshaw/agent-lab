package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
)

func (f *fakeSlack) EphemeralBlocks(_ context.Context, channel, user, threadTS, text string, blocks []slack.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signIns = append(f.signIns, posted{channel: channel, thread: threadTS, text: text, as: user, blocks: blocks})
	return nil
}

func (f *fakeSlack) UserEmail(_ context.Context, user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.emails[user]; ok {
		return e, nil
	}
	return "", errors.New("users_not_found")
}

// fakeBroker stands in for the access broker, both behind the a2a client's
// credentials hook and as the handler's Identity.
type fakeBroker struct {
	mu       sync.Mutex
	signedIn map[string]string // Slack user -> email, for people signed in
	reason   string            // why the others are not
	down     bool
	asked    []string // credentials asked for, by subject
	links    []string // "user|email|ref"
}

func (b *fakeBroker) credentials(_ context.Context, subject string) (a2a.Credentials, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if subject == "admin@kagent.dev" {
		return a2a.Credentials{UserID: subject}, nil
	}
	b.asked = append(b.asked, subject)
	email, ok := b.signedIn[subject]
	if !ok {
		return a2a.Credentials{}, a2a.ErrNoCredentials
	}
	return a2a.Credentials{UserID: email, Bearer: "jwt-" + subject}, nil
}

func (b *fakeBroker) Token(_ context.Context, user string) (identity.Token, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.down {
		return identity.Token{}, errors.New("access broker /v1/token: HTTP 503")
	}
	email, ok := b.signedIn[user]
	if !ok {
		reason := b.reason
		if reason == "" {
			reason = identity.ReasonNone
		}
		return identity.Token{}, identity.ErrNotSignedIn{Reason: reason}
	}
	return identity.Token{Access: "jwt-" + user, Email: email}, nil
}

func (b *fakeBroker) SignInLink(_ context.Context, user, email, ref string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.links = append(b.links, user+"|"+email+"|"+ref)
	return "http://localhost:8093/signin/start?state=" + ref, nil
}

func (b *fakeBroker) signIn(user, email string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.signedIn[user] = email
}

func (b *fakeBroker) signOut(user string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.signedIn, user)
}

func (b *fakeBroker) refOf(i int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.SplitN(b.links[i], "|", 3)[2]
}

// identitySetup is setup in identity mode: every A2A call goes through a
// client with a credentials hook, the gateway records what it was sent, and
// the handler has the broker as its Identity.
func identitySetup(t *testing.T) (*Handler, *fakeSlack, *fakeKagent, *fakeBroker, *[]string) {
	t.Helper()
	h, fs, fk := setup(t)
	h.Config.UserIDMode = "identity"
	h.Config.Identity = IdentityConfig{BrokerURL: "http://broker", Team: "T1"}
	fb := &fakeBroker{signedIn: map[string]string{"UALICE": "alice@example.com", "UBOB": "bob@example.com"}}
	fs.emails = map[string]string{"UALICE": "alice@example.com", "UBOB": "bob@example.com", "UCAROL": "carol@example.com"}
	h.Identity = fb
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-User-Id")+"|"+r.Header.Get("Authorization"))
		mu.Unlock()
		fk.mu.Lock()
		fk.paths = append(fk.paths, r.URL.Path)
		fk.users = append(fk.users, r.Header.Get("X-User-Id"))
		fk.mu.Unlock()
		a2asrv.NewJSONRPCHandler(fk).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	client := func(userID string) *a2a.Client {
		return &a2a.Client{GatewayURL: srv.URL, UserID: userID, Credentials: fb.credentials, TokenOnly: h.Config.Identity.TokenOnly}
	}
	h.Send = func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error) {
		return client(userID).Send(ctx, req)
	}
	h.Respond = func(ctx context.Context, userID string, req a2a.Response) (*a2a.Result, error) {
		return client(userID).Respond(ctx, req)
	}
	h.Task = func(ctx context.Context, userID, ns, agent, taskID string) (*a2a.Result, error) {
		return client(userID).Task(ctx, ns, agent, taskID)
	}
	h.Answer = func(ctx context.Context, userID string, req a2a.Answer) (*a2a.Result, error) {
		return client(userID).Answer(ctx, req)
	}
	return h, fs, fk, fb, &seen
}

func TestIdentityModeSendsThePersonsCredentials(t *testing.T) {
	h, fs, fk, fb, seen := identitySetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days?", TS: "1.1", Mention: true})
	if len(fk.calls) != 1 {
		t.Fatalf("kagent calls = %d, want 1", len(fk.calls))
	}
	if got := strings.Join(*seen, ","); got != "alice@example.com|Bearer jwt-UALICE" {
		t.Errorf("headers = %q, want Alice's email and bearer", got)
	}
	if strings.Join(fb.asked, ",") != "UALICE" {
		t.Errorf("credentials asked for %v, want the bare Slack user ID", fb.asked)
	}
	if len(fs.replies) != 1 || !strings.Contains(fs.replies[0].text, "how many PTO days?") {
		t.Errorf("replies = %+v", fs.replies)
	}
	if len(fs.signIns) != 0 || len(fb.links) != 0 {
		t.Errorf("a signed-in person was asked to sign in: %+v", fs.signIns)
	}
}

// signInURL returns the URL of the Sign in button in an ephemeral message.
func signInURL(t *testing.T, p posted) string {
	t.Helper()
	for _, el := range actionsOf(t, p.blocks) {
		if b, ok := el.(*slack.ButtonBlockElement); ok && b.ActionID == ActionSignIn {
			return b.URL
		}
	}
	t.Fatalf("no Sign in button in %+v", p)
	return ""
}

func TestUnknownPersonGetsOneSignInButtonAndNoAgentCall(t *testing.T) {
	h, fs, fk, fb, seen := identitySetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UCAROL", Text: "<@UBOT> how many PTO days?", TS: "2.1", Mention: true})
	if len(fk.calls) != 0 || len(*seen) != 0 {
		t.Fatalf("calls = %d, requests = %q; nothing should reach kagent", len(fk.calls), *seen)
	}
	if len(fs.signIns) != 1 || fs.signIns[0].as != "UCAROL" || fs.signIns[0].thread != "2.1" {
		t.Fatalf("sign-in messages = %+v, want one, to Carol, in her thread", fs.signIns)
	}
	ref := fb.refOf(0)
	if url := signInURL(t, fs.signIns[0]); url != "http://localhost:8093/signin/start?state="+ref || ref == "" {
		t.Errorf("button URL = %q, ref = %q", url, ref)
	}
	if fb.links[0] != "UCAROL|carol@example.com|"+ref {
		t.Errorf("link request = %q, want Carol's Slack email", fb.links[0])
	}
	if !strings.Contains(fs.signIns[0].text, "Sign in to Acme") {
		t.Errorf("text = %q", fs.signIns[0].text)
	}
	if len(fs.replies) != 0 {
		t.Errorf("nothing should be posted in the thread: %+v", fs.replies)
	}
}

func TestSignedInEventReplaysOnce(t *testing.T) {
	h, fs, fk, fb, seen := identitySetup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UCAROL", Text: "<@UBOT> how many PTO days?", TS: "3.1", Mention: true})
	ref := fb.refOf(0)
	// A forged or early event changes nothing: the broker does not confirm it.
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL", Ref: ref})
	if len(fk.calls) != 0 {
		t.Fatalf("replayed before the broker confirmed the sign-in")
	}
	fb.signIn("UCAROL", "carol@example.com")
	ev := IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL", Ref: ref}
	h.IdentityEvent(ctx, ev)
	h.IdentityEvent(ctx, ev) // delivered again
	if len(fk.calls) != 1 {
		t.Fatalf("kagent calls = %d, want the held message replayed once", len(fk.calls))
	}
	if got := fk.calls[0].Message.Parts[0].Content; got != a2atypes.Text("how many PTO days?") {
		t.Errorf("replayed text = %q", got)
	}
	if fk.calls[0].Message.ID != messageID("CGEN", "3.1") {
		t.Errorf("message id = %q, want the original message's", fk.calls[0].Message.ID)
	}
	if (*seen)[0] != "carol@example.com|Bearer jwt-UCAROL" {
		t.Errorf("headers = %q", (*seen)[0])
	}
	if len(fs.replies) != 1 || fs.replies[0].thread != "3.1" {
		t.Errorf("replies = %+v, want the answer in Carol's thread", fs.replies)
	}
	confirmed := false
	for _, e := range fs.ephemerals {
		confirmed = confirmed || (e.as == "UCAROL" && strings.Contains(e.text, "signed in as carol@example.com"))
	}
	if !confirmed {
		t.Errorf("no sign-in confirmation: %+v", fs.ephemerals)
	}
	// Another event, with no ref, finds nothing to replay either.
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL"})
	if len(fk.calls) != 1 {
		t.Errorf("kagent calls = %d after another event", len(fk.calls))
	}
}

func TestTwoHeldMessagesReplayInOrder(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "first question", TS: "4.1"})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "second question", TS: "4.2"})
	if len(fs.signIns) != 2 {
		t.Fatalf("sign-in messages = %d, want one per message", len(fs.signIns))
	}
	fb.signIn("UCAROL", "carol@example.com")
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL", Ref: fb.refOf(1)})
	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want both held messages", len(fk.calls))
	}
	if fk.calls[0].Message.Parts[0].Content != a2atypes.Text("first question") || fk.calls[1].Message.Parts[0].Content != a2atypes.Text("second question") {
		t.Errorf("order = %q, %q", fk.calls[0].Message.Parts[0].Content, fk.calls[1].Message.Parts[0].Content)
	}
}

func TestSignedInEventForAnotherWorkspaceIgnored(t *testing.T) {
	h, _, fk, fb, _ := identitySetup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "hello", TS: "4.5"})
	fb.signIn("UCAROL", "carol@example.com")
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "TOTHER", SlackUser: "UCAROL", Ref: fb.refOf(0)})
	h.IdentityEvent(ctx, IdentityEvent{Type: "vendor_connected", SlackTeam: "T1", SlackUser: "UCAROL", Ref: fb.refOf(0)})
	if len(fk.calls) != 0 {
		t.Fatalf("replayed on an event that is not this workspace's signed_in")
	}
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL", Ref: fb.refOf(0)})
	if len(fk.calls) != 1 {
		t.Fatalf("kagent calls = %d, want the held message once", len(fk.calls))
	}
}

func TestHeldMessageExpires(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	h.now = clock
	h.Held = &HeldStore{mem: map[string]heldRecord{}, now: clock}
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "an old question", TS: "5.1"})
	mu.Lock()
	now = now.Add(11 * time.Minute)
	mu.Unlock()
	fb.signIn("UCAROL", "carol@example.com")
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UCAROL", Ref: fb.refOf(0)})
	if len(fk.calls) != 0 {
		t.Fatalf("an expired message was replayed")
	}
	told := false
	for _, e := range fs.ephemerals {
		told = told || (e.as == "UCAROL" && strings.Contains(e.text, "ask again") && strings.Contains(e.text, "an old question"))
	}
	if !told {
		t.Errorf("Carol was not told to ask again: %+v", fs.ephemerals)
	}
}

func TestMissingSlackEmail(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	delete(fs.emails, "UCAROL")
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "hello", TS: "6.1"})
	if len(fk.calls) != 0 || len(fb.links) != 0 || len(fs.signIns) != 0 {
		t.Fatalf("calls = %d, links = %v, sign-ins = %d; want none", len(fk.calls), fb.links, len(fs.signIns))
	}
	if len(fs.ephemerals) != 1 || !strings.Contains(fs.ephemerals[0].text, "email") || fs.ephemerals[0].as != "UCAROL" {
		t.Errorf("ephemerals = %+v, want one clear error about the email", fs.ephemerals)
	}
	if fresh, _, _ := h.held().takeUser("UCAROL"); len(fresh) != 0 {
		t.Errorf("a message was held with no way to sign in: %+v", fresh)
	}
}

func TestExpiredSignInAsksToSignInAgain(t *testing.T) {
	h, fs, _, fb, _ := identitySetup(t)
	fb.reason = identity.ReasonExpired
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "hello", TS: "6.5"})
	if len(fs.signIns) != 1 || !strings.Contains(fs.signIns[0].text, "Your sign-in ended. Sign in again") {
		t.Fatalf("sign-ins = %+v", fs.signIns)
	}
}

// When the broker cannot answer, the person gets the usual error with Retry,
// not a sign-in prompt, and nothing reaches kagent.
func TestBrokerDownIsAnErrorNotASignIn(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	ctx := context.Background()
	fb.down = true
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "hello", TS: "7.1"})
	if len(fk.calls) != 0 || len(fs.signIns) != 0 {
		t.Fatalf("calls = %d, sign-ins = %d", len(fk.calls), len(fs.signIns))
	}
	if len(fs.replies) != 1 || !strings.Contains(fs.replies[0].text, "couldn't check your sign-in") {
		t.Fatalf("replies = %+v", fs.replies)
	}
	val := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement).Value
	var rv retryValue
	if err := json.Unmarshal([]byte(val), &rv); err != nil || rv.Text != "hello" {
		t.Fatalf("retry value = %+v %v", rv, err)
	}
	// Retry while Alice is signed out holds the retry and asks her to sign in.
	fb.down = false
	fb.signOut("UALICE")
	h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "7.9", ThreadTS: "7.1", User: "UALICE", ActionID: ActionRetry, Value: val})
	if len(fs.signIns) != 1 || len(fk.calls) != 0 {
		t.Fatalf("sign-ins = %d, calls = %d after Retry", len(fs.signIns), len(fk.calls))
	}
	fb.signIn("UALICE", "alice@example.com")
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UALICE", Ref: fb.refOf(0)})
	if len(fk.calls) != 1 || fk.calls[0].Message.ID != messageID("D1", "7.1/retry-1") {
		t.Fatalf("calls = %d; the held retry should run once with its retry message id", len(fk.calls))
	}
}

func TestHeldMessagesCappedPerPerson(t *testing.T) {
	h, fs, _, _, _ := identitySetup(t)
	for i := 0; i < maxHeld+1; i++ {
		h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "UCAROL", Text: "q", TS: "8." + string(rune('1'+i))})
	}
	if len(fs.signIns) != maxHeld {
		t.Errorf("sign-in buttons = %d, want %d", len(fs.signIns), maxHeld)
	}
	if len(fs.ephemerals) != 1 || !strings.Contains(fs.ephemerals[0].text, "already have") {
		t.Errorf("ephemerals = %+v", fs.ephemerals)
	}
}

// An approver who clicks for a requester whose sign-in ended is told so,
// and the buttons stay for later.
func TestApprovalWaitsForTheRequestersSignIn(t *testing.T) {
	h, fs, fk, fb, _ := identitySetup(t)
	h.Config.Approvers = []string{"UBOB"}
	fk.state = "TASK_STATE_INPUT_REQUIRED"
	fk.approval = map[string]any{"type": "tool_approval_request", "tools": []any{map[string]any{"id": "tool-1", "name": "deploy"}}}
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "UALICE", Text: "deploy it", TS: "9.1"})
	var approval posted
	for _, r := range fs.replies {
		if len(r.blocks) > 0 {
			approval = r
		}
	}
	if approval.text == "" {
		t.Fatalf("no approval posted: %+v", fs.replies)
	}
	val := actionsOf(t, approval.blocks)[0].(*slack.ButtonBlockElement).Value
	fb.signOut("UALICE")
	calls := len(fk.calls)
	h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "9.5", ThreadTS: "9.1", User: "UBOB", ActionID: ActionApprove, Value: val})
	if len(fk.calls) != calls || len(fs.updates) != 0 {
		t.Fatalf("decision sent or buttons removed without the requester's sign-in")
	}
	last := fs.ephemerals[len(fs.ephemerals)-1]
	if last.as != "UBOB" || !strings.Contains(last.text, "<@UALICE> needs to sign in again") {
		t.Errorf("ephemeral = %+v", last)
	}
	// Alice herself gets a Sign in button instead.
	h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "9.5", ThreadTS: "9.1", User: "UALICE", ActionID: ActionApprove, Value: val})
	if len(fs.signIns) != 1 || fs.signIns[0].as != "UALICE" || !strings.Contains(fs.signIns[0].text, "click again") {
		t.Fatalf("sign-ins = %+v", fs.signIns)
	}
	fb.signIn("UALICE", "alice@example.com")
	h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "9.5", ThreadTS: "9.1", User: "UBOB", ActionID: ActionApprove, Value: val})
	if len(fk.calls) != calls+1 {
		t.Errorf("the decision should go through once Alice is signed in")
	}
}

func (f *fakeSlack) logTurn(key string, turn Turn) {
	if f.turnLog == nil {
		f.turnLog = map[string][]Turn{}
	}
	f.turnLog[key] = append(f.turnLog[key], turn)
}

// ThreadText returns the people's messages a test put in the thread,
// followed by what the bot posted there.
func (f *fakeSlack) ThreadText(_ context.Context, channel, threadTS string) ([]ThreadMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]ThreadMessage(nil), f.thread[channel+"/"+threadTS]...)
	for _, r := range f.replies {
		if r.channel == channel && r.thread == threadTS {
			out = append(out, ThreadMessage{User: "UBOT", Bot: true, Name: r.as, Text: r.text, Blocks: len(r.blocks) > 0})
		}
	}
	return out, nil
}
