package a2a

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// fakeAgent serves SendMessage with the same a2a-go JSON-RPC handler kagent's
// gateway uses, so this test checks the wire format the bridge sends.
type fakeAgent struct {
	a2asrv.RequestHandler
	mu  sync.Mutex
	got *a2a.SendMessageRequest
}

func (f *fakeAgent) SendMessage(_ context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	f.mu.Lock()
	f.got = req
	f.mu.Unlock()
	return &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{{Parts: a2a.ContentParts{a2a.NewTextPart("all pods healthy")}}},
	}, nil
}

func TestSendRoundTrip(t *testing.T) {
	agent := &fakeAgent{}
	var path, user, version string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, user, version = r.URL.Path, r.Header.Get("X-User-Id"), r.Header.Get("A2A-Version")
		a2asrv.NewJSONRPCHandler(agent).ServeHTTP(w, r)
	}))
	defer srv.Close()

	c := &Client{GatewayURL: srv.URL, UserID: "admin@kagent.dev"}
	res, err := c.Send(context.Background(), Request{
		Namespace: "kagent", Agent: "k8s-triage", MessageID: "evt-123",
		Text: "why is demo/crashloop restarting?", Metadata: map[string]any{"rule": "crashloop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/agents/kagent/k8s-triage" {
		t.Errorf("path = %q", path)
	}
	if user != "admin@kagent.dev" {
		t.Errorf("X-User-Id = %q", user)
	}
	if version != "1.0" {
		t.Errorf("A2A-Version = %q, kagent 1.0 refuses anything else", version)
	}
	got := agent.got
	if got == nil || got.Message == nil {
		t.Fatal("agent got no message")
	}
	if got.Message.ID != "evt-123" || got.Message.Role != a2a.MessageRoleUser {
		t.Errorf("message id/role = %q/%q", got.Message.ID, got.Message.Role)
	}
	if len(got.Message.Parts) != 1 || got.Message.Parts[0].Content != a2a.Text("why is demo/crashloop restarting?") {
		t.Errorf("parts = %#v", got.Message.Parts)
	}
	if got.Config == nil || !got.Config.ReturnImmediately {
		t.Errorf("expected returnImmediately for a non-waiting call")
	}
	if got.Message.Metadata["rule"] != "crashloop" {
		t.Errorf("metadata = %#v", got.Message.Metadata)
	}
	if res.TaskID != "task-1" || res.ContextID != "ctx-1" || res.Text != "all pods healthy" {
		t.Errorf("result = %#v", res)
	}
	if res.State != string(a2a.TaskStateCompleted) {
		t.Errorf("state = %q", res.State)
	}
}

func TestSendHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "a", Agent: "b", Text: "x"})
	if err == nil {
		t.Fatal("expected an error")
	}
}

// The Claude and Codex harnesses stream one answer as many small text parts.
func TestSummariseJoinsStreamedParts(t *testing.T) {
	task := &a2a.Task{Artifacts: []*a2a.Artifact{
		{Parts: a2a.ContentParts{a2a.NewTextPart("Hel"), a2a.NewTextPart("lo,\n"), a2a.NewTextPart(" "), a2a.NewTextPart("world")}},
		{Parts: a2a.ContentParts{}},
		{Parts: a2a.ContentParts{a2a.NewTextPart("second artifact")}},
	}}
	if got, want := summarise(task).Text, "Hello,\n world\nsecond artifact"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}
