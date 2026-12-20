package slackbot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// people stands in for the access broker behind the a2a client's
// credentials hook: Slack user ID -> email, for the people who are signed in.
type people struct {
	mu       sync.Mutex
	signedIn map[string]string
	asked    []string
}

func (p *people) credentials(_ context.Context, subject string) (a2a.Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if subject == "admin@kagent.dev" {
		return a2a.Credentials{UserID: subject}, nil
	}
	p.asked = append(p.asked, subject)
	email, ok := p.signedIn[subject]
	if !ok {
		return a2a.Credentials{}, a2a.ErrNoCredentials
	}
	return a2a.Credentials{UserID: email, Bearer: "jwt-" + subject}, nil
}

// identitySetup is setup in identity mode: every A2A call goes through a
// client with a credentials hook, and the gateway records what it was sent.
func identitySetup(t *testing.T) (*Handler, *fakeSlack, *fakeKagent, *people, *[]string) {
	t.Helper()
	h, fs, fk := setup(t)
	h.Config.UserIDMode = "identity"
	h.Config.Identity = IdentityConfig{BrokerURL: "http://broker", Team: "T1"}
	ppl := &people{signedIn: map[string]string{"UALICE": "alice@example.com", "UBOB": "bob@example.com"}}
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
		return &a2a.Client{GatewayURL: srv.URL, UserID: userID, Credentials: ppl.credentials}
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
	return h, fs, fk, ppl, &seen
}

func TestIdentityModeSendsThePersonsCredentials(t *testing.T) {
	h, fs, fk, ppl, seen := identitySetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days?", TS: "1.1", Mention: true})
	if len(fk.calls) != 1 {
		t.Fatalf("kagent calls = %d, want 1", len(fk.calls))
	}
	if got := strings.Join(*seen, ","); got != "alice@example.com|Bearer jwt-UALICE" {
		t.Errorf("headers = %q, want Alice's email and bearer", got)
	}
	if strings.Join(ppl.asked, ",") != "UALICE" {
		t.Errorf("credentials asked for %v, want the bare Slack user ID", ppl.asked)
	}
	if len(fs.replies) != 1 || !strings.Contains(fs.replies[0].text, "how many PTO days?") {
		t.Errorf("replies = %+v", fs.replies)
	}
}

// Without a sign-in nothing reaches kagent, and (until the sign-in gate)
// the person sees the plain error.
func TestIdentityModeWithoutSignInSendsNothing(t *testing.T) {
	h, fs, fk, _, seen := identitySetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UCAROL", Text: "<@UBOT> hello", TS: "2.1", Mention: true})
	if len(fk.calls) != 0 || len(*seen) != 0 {
		t.Fatalf("calls = %d, requests = %q; want none", len(fk.calls), *seen)
	}
	if len(fs.replies) != 1 || !strings.Contains(fs.replies[0].text, "couldn't reach") {
		t.Errorf("replies = %+v, want the error with Retry", fs.replies)
	}
}
