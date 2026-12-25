package slackbot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// serviceSetup is identitySetup with the bot's ServiceAccount token (PR 2a):
// the credentials hook sends the empty subject, a run with no Slack
// requester, as that account, the way cmd/slack-bot wires it. seen records
// "<X-User-Id>|<Authorization>" of every request kagent gets.
func serviceSetup(t *testing.T) (*Handler, *fakeSlack, *fakeKagent, *fakeBroker, func() []string) {
	t.Helper()
	h, fs, fk, fb, _ := identitySetup(t)
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-User-Id")+"|"+r.Header.Get("Authorization"))
		mu.Unlock()
		a2asrv.NewJSONRPCHandler(fk).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	hook := func(ctx context.Context, subject string) (a2a.Credentials, error) {
		if subject == "" {
			return a2a.Credentials{Bearer: "sa-token"}, nil
		}
		return fb.credentials(ctx, subject)
	}
	client := func(userID string) *a2a.Client {
		return &a2a.Client{GatewayURL: srv.URL, UserID: userID, Credentials: hook}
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
	h.Follow = Follower(h.Task)
	return h, fs, fk, fb, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// A run the trigger bridge started belongs to its ServiceAccount, so the bot
// follows it and sends the fallback owner's decision with that account's
// token, never as a person and never as the shared user.
func TestUnownedRunFollowedAndDecidedAsTheServiceAccount(t *testing.T) {
	h, fs, fk, fb, seen := serviceSetup(t)
	h.Config.FallbackChannel, h.Config.FallbackOwner = "COPS", "UOWNER"
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = approvalPayload()
	_, _ = fk.SendMessage(context.Background(), &a2atypes.SendMessageRequest{Message: a2atypes.NewMessage(a2atypes.MessageRoleUser, a2atypes.NewTextPart("scale it"))})
	if err := h.WatchUnowned(context.Background(), "kagent/k8s-triage", "t"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the approval", func() bool { r, _ := fs.counts(); return r == 1 })
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	h.HandleAction(context.Background(), Action{Channel: "COPS", MessageTS: "5.1", User: "UOWNER", ActionID: ActionApprove, Value: approve.Value})
	got := seen()
	if len(got) < 2 {
		t.Fatalf("requests = %q, want the follow and the decision", got)
	}
	for _, s := range got {
		if s != "|Bearer sa-token" {
			t.Errorf("request sent as %q, want only the ServiceAccount token", s)
		}
	}
	if last := fk.calls[len(fk.calls)-1].Message; last.TaskID != "t" {
		t.Errorf("decision went to task %q", last.TaskID)
	}
	if len(fb.asked) != 0 || len(fs.signIns) != 0 {
		t.Errorf("an unowned run asked the broker (%v) or for a sign-in (%v)", fb.asked, fs.signIns)
	}
}

// A person's own run still goes as the person, next to the service identity.
func TestPersonStillSendsTheirOwnTokenWithAServiceAccount(t *testing.T) {
	h, _, _, _, seen := serviceSetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> hi", TS: "1.1", Mention: true})
	if got := strings.Join(seen(), ","); got != "alice@example.com|Bearer jwt-UALICE" {
		t.Errorf("headers = %q", got)
	}
}
