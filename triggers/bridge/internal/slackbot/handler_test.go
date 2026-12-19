package slackbot

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

type posted struct{ channel, thread, text, as string }

type fakeSlack struct {
	mu        sync.Mutex
	replies   []posted
	reactions []string
	titles    []string
	statuses  []string
}

func (f *fakeSlack) Reply(_ context.Context, channel, threadTS, text, as string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, posted{channel, threadTS, text, as})
	return nil
}

func (f *fakeSlack) SetTitle(_ context.Context, channel, threadTS, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.titles = append(f.titles, channel+"/"+threadTS+" "+title)
	return nil
}

func (f *fakeSlack) SetStatus(_ context.Context, channel, threadTS, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, channel+"/"+threadTS+" "+status)
	return nil
}

func (f *fakeSlack) React(_ context.Context, _, _, emoji string, add bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	sign := "-"
	if add {
		sign = "+"
	}
	f.reactions = append(f.reactions, sign+emoji)
	return nil
}

// fakeKagent is an A2A server built on the same a2a-go handler kagent uses.
// A message without a contextId starts a new "session"; one with a contextId
// must match a session it created.
type fakeKagent struct {
	a2asrv.RequestHandler
	mu       sync.Mutex
	calls    []*a2atypes.SendMessageRequest
	paths    []string
	users    []string
	sessions int
	state    a2atypes.TaskState
}

func (f *fakeKagent) SendMessage(_ context.Context, req *a2atypes.SendMessageRequest) (a2atypes.SendMessageResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	ctxID := req.Message.ContextID
	if ctxID == "" {
		f.sessions++
		ctxID = "ctx-" + string(rune('0'+f.sessions))
	}
	state := f.state
	if state == "" {
		state = a2atypes.TaskStateCompleted
	}
	text := ""
	for _, p := range req.Message.Parts {
		if t, ok := p.Content.(a2atypes.Text); ok {
			text += string(t)
		}
	}
	return &a2atypes.Task{ID: "t", ContextID: ctxID, Status: a2atypes.TaskStatus{State: state},
		Artifacts: []*a2atypes.Artifact{{Parts: a2atypes.ContentParts{a2atypes.NewTextPart("**Answer** to: " + text)}}}}, nil
}

func setup(t *testing.T) (*Handler, *fakeSlack, *fakeKagent) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "slack", "deploy", "slack.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("triggers/slack/deploy/slack.yaml: %v", err)
	}
	cfg.Channels = map[string]string{"CHR": "kagent/people-ops"}
	fk := &fakeKagent{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.paths = append(fk.paths, r.URL.Path)
		fk.users = append(fk.users, r.Header.Get("X-User-Id"))
		fk.mu.Unlock()
		a2asrv.NewJSONRPCHandler(fk).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	fs := &fakeSlack{}
	h := &Handler{
		Config:    cfg,
		Slack:     fs,
		BotUserID: "UBOT",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Send: func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error) {
			return (&a2a.Client{GatewayURL: srv.URL, UserID: userID}).Send(ctx, req)
		},
	}
	return h, fs, fk
}

func TestMentionRoutesToConciergeAndThreadContinues(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()

	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> how many PTO days carry over?", TS: "100.1", Mention: true})
	// Slack also sends the same channel @mention as a message event: ignored.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> how many PTO days carry over?", TS: "100.1"})
	// A follow-up in the thread, without a mention, continues the Session.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "and for new hires?", TS: "100.2", ThreadTS: "100.1"})
	// A message in another channel thread the bot never joined is ignored.
	h.Handle(ctx, Inbound{Channel: "COTHER", User: "U1", Text: "unrelated chatter", TS: "5.1", ThreadTS: "5.0"})

	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want 2", len(fk.calls))
	}
	if fk.paths[0] != "/agents/kagent/concierge" || fk.paths[1] != "/agents/kagent/concierge" {
		t.Errorf("paths = %v", fk.paths)
	}
	first, second := fk.calls[0].Message, fk.calls[1].Message
	if first.ContextID != "" || second.ContextID != "ctx-1" {
		t.Errorf("context ids = %q, %q; want a new session then ctx-1", first.ContextID, second.ContextID)
	}
	if got := first.Parts[0].Content; got != a2atypes.Text("how many PTO days carry over?") {
		t.Errorf("mention not stripped: %q", got)
	}
	if fk.calls[0].Config == nil || fk.calls[0].Config.ReturnImmediately {
		t.Errorf("slack calls should wait for the answer")
	}
	if fk.users[0] != "admin@kagent.dev" {
		t.Errorf("user = %q", fk.users[0])
	}
	if len(fs.replies) != 2 || fs.replies[0].thread != "100.1" || fs.replies[1].thread != "100.1" {
		t.Fatalf("replies = %+v", fs.replies)
	}
	if !strings.HasPrefix(fs.replies[0].text, "*Answer* to:") || !strings.HasSuffix(fs.replies[0].text, "_— concierge_") {
		t.Errorf("reply not converted to mrkdwn / signed: %q", fs.replies[0].text)
	}
	if fs.replies[0].as != "concierge" {
		t.Errorf("reply posted as %q, want the agent's name", fs.replies[0].as)
	}
	if len(fs.titles) != 0 {
		t.Errorf("channel threads have no title, got %v", fs.titles)
	}
	if len(fs.statuses) != 0 {
		t.Errorf("channel threads have no status, got %v", fs.statuses)
	}
	if strings.Join(fs.reactions[:3], ",") != "+eyes,-eyes,+white_check_mark" {
		t.Errorf("reactions = %v", fs.reactions)
	}
}

// Slack sends a channel @mention as an app_mention event and a message event,
// in no fixed order. The message event is ignored, and must not stop the
// app_mention that follows it from being answered.
func TestMentionAnsweredWhenMessageEventArrivesFirst(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1", Mention: true})
	// A redelivery of the app_mention is still answered only once.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1", Mention: true})
	if len(fk.calls) != 1 || len(fs.replies) != 1 {
		t.Fatalf("kagent calls = %d, replies = %d; want 1 and 1", len(fk.calls), len(fs.replies))
	}
}

func TestDMThreadIsTitledWithItsAgent(t *testing.T) {
	h, fs, _ := setup(t)
	ctx := context.Background()
	dm := func(text, ts string) {
		h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: text, TS: ts, ThreadTS: "1.0"})
	}
	dm("how many PTO days   carry over?", "1.1")
	dm("and for new hires?", "1.2") // same agent: the title stays
	dm("finance: "+strings.Repeat("long question ", 10), "1.3")
	dm("help", "1.4") // answered by the bot itself

	want := []string{
		"D1/1.0 concierge: how many PTO days carry over?",
		"D1/1.0 finance-ops: long question long question long question long question lon…",
	}
	if strings.Join(fs.titles, "|") != strings.Join(want, "|") {
		t.Errorf("titles = %q\n   want %q", fs.titles, want)
	}
	// Three agent calls, each set then cleared; "help" never reaches an agent.
	wantStatus := []string{"D1/1.0 is thinking...", "D1/1.0 "}
	if len(fs.statuses) != 6 || strings.Join(fs.statuses[:2], "|") != strings.Join(wantStatus, "|") {
		t.Errorf("statuses = %q, want 3 pairs of %q", fs.statuses, wantStatus)
	}
	as := []string{}
	for _, r := range fs.replies {
		as = append(as, r.as)
	}
	if strings.Join(as, ",") != "concierge,concierge,finance-ops," {
		t.Errorf("replies posted as %q", as)
	}
}

func TestAliasChannelAndDMRouting(t *testing.T) {
	h, _, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: "finance: hotel limit in NYC?", TS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CHR", User: "U2", Text: "<@UBOT> parental leave length?", TS: "2.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: "ratio: 3:1 is fine", TS: "3.1"})
	want := []string{"/agents/kagent/finance-ops", "/agents/kagent/people-ops", "/agents/kagent/concierge"}
	if strings.Join(fk.paths, ",") != strings.Join(want, ",") {
		t.Errorf("paths = %v, want %v", fk.paths, want)
	}
	if got := fk.calls[0].Message.Parts[0].Content; got != a2atypes.Text("hotel limit in NYC?") {
		t.Errorf("alias prefix not stripped: %q", got)
	}
	if got := fk.calls[2].Message.Parts[0].Content; got != a2atypes.Text("ratio: 3:1 is fine") {
		t.Errorf("non-alias colon should be kept: %q", got)
	}
}

func TestApprovalHelpAndPerUser(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	fk.state = a2atypes.TaskStateInputRequired
	h.Config.UserIDMode = "perSlackUser"
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "k8s: restart the flaky api", TS: "9.1"})
	if !strings.Contains(fs.replies[0].text, "waiting for an approval in the kagent UI: http://localhost:8082") {
		t.Errorf("approval note missing: %q", fs.replies[0].text)
	}
	if fk.users[0] != "slack:U9" {
		t.Errorf("user = %q", fk.users[0])
	}
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "help", TS: "9.2"})
	if len(fk.calls) != 1 || !strings.Contains(fs.replies[1].text, "`finance:` → kagent/finance-ops") {
		t.Errorf("help reply = %q (calls %d)", fs.replies[1].text, len(fk.calls))
	}
}

func TestConfigValidation(t *testing.T) {
	for name, bad := range map[string]string{
		"no default":   "aliases: {a: kagent/x}\n",
		"bad ref":      "defaultAgent: concierge\n",
		"bad alias":    "defaultAgent: kagent/x\naliases: {a: nope}\n",
		"bad mode":     "defaultAgent: kagent/x\nuserIDMode: everyone\n",
		"unknown key":  "defaultAgent: kagent/x\ndefualtAgent: y\n",
		"bad duration": "defaultAgent: kagent/x\nthreadTTL: forever\n",
	} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if got := toMrkdwn("## Title\nSee [the policy](https://acme.example/pto) and **this**"); got != "*Title*\nSee <https://acme.example/pto|the policy> and *this*" {
		t.Errorf("toMrkdwn = %q", got)
	}
}
