package a2a

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// credAgent serves every call the bot makes and drops the first stream after
// one event, so the client has to subscribe again to see the run finish.
type credAgent struct {
	a2asrv.RequestHandler
}

func (credAgent) SendMessage(_ context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	return &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{{Parts: a2a.ContentParts{a2a.NewTextPart("ok")}}}}, nil
}

func (credAgent) GetTask(_ context.Context, req *a2a.GetTaskRequest) (*a2a.Task, error) {
	return &a2a.Task{ID: req.ID, ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}, nil
}

func (credAgent) SendStreamingMessage(_ context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		// The stream breaks while the run is still working.
		yield(&a2a.TaskStatusUpdateEvent{TaskID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}, nil)
	}
}

func (credAgent) SubscribeToTask(_ context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(&a2a.Task{ID: req.ID, ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted},
			Artifacts: []*a2a.Artifact{{Parts: a2a.ContentParts{a2a.NewTextPart("streamed")}}}}, nil)
	}
}

// headerLog records the identity headers of every request the gateway sees.
type headerLog struct {
	mu   sync.Mutex
	seen []string // "<X-User-Id>|<Authorization>"
}

func (l *headerLog) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.seen = append(l.seen, r.Header.Get("X-User-Id")+"|"+r.Header.Get("Authorization"))
		l.mu.Unlock()
		a2asrv.NewJSONRPCHandler(credAgent{}).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (l *headerLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen...)
}

func TestCredentialsHookOnEveryRequest(t *testing.T) {
	var log headerLog
	srv := log.server(t)
	var mu sync.Mutex
	var subjects []string
	c := &Client{GatewayURL: srv.URL, UserID: "U123", Credentials: func(_ context.Context, subject string) (Credentials, error) {
		mu.Lock()
		defer mu.Unlock()
		subjects = append(subjects, subject)
		return Credentials{UserID: "alice@example.com", Bearer: fmt.Sprintf("tok-%d", len(subjects))}, nil
	}}
	ctx := context.Background()
	if _, err := c.Send(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi", Wait: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Task(ctx, "kagent", "hello", "task-1"); err != nil {
		t.Fatal(err)
	}
	res, err := c.Stream(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != string(a2a.TaskStateCompleted) || res.Text != "streamed" {
		t.Fatalf("stream result = %+v, want the run picked up again after the stream broke", res)
	}
	// Send, Task, the stream and its reconnect: four requests, a fresh token each.
	want := []string{
		"alice@example.com|Bearer tok-1",
		"alice@example.com|Bearer tok-2",
		"alice@example.com|Bearer tok-3",
		"alice@example.com|Bearer tok-4",
	}
	got := log.all()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("headers = %q\n   want %q", got, want)
	}
	for _, s := range subjects {
		if s != "U123" {
			t.Errorf("hook subject = %q, want the client's UserID", s)
		}
	}
}

func TestCredentialsErrorSendsNothing(t *testing.T) {
	var log headerLog
	srv := log.server(t)
	notSignedIn := fmt.Errorf("%w: sign in first", ErrNoCredentials)
	c := &Client{GatewayURL: srv.URL, UserID: "U9", Credentials: func(context.Context, string) (Credentials, error) {
		return Credentials{}, notSignedIn
	}}
	ctx := context.Background()
	_, sendErr := c.Send(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"})
	_, taskErr := c.Task(ctx, "kagent", "hello", "task-1")
	_, streamErr := c.Stream(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}, nil)
	_, cancelErr := c.Cancel(ctx, "kagent", "hello", "task-1")
	for name, err := range map[string]error{"send": sendErr, "task": taskErr, "stream": streamErr, "cancel": cancelErr} {
		if err != notSignedIn || !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%s: error = %v, want the hook's error unwrapped", name, err)
		}
	}
	if got := log.all(); len(got) != 0 {
		t.Errorf("requests reached the gateway: %q", got)
	}
}

func TestNoCredentialsHookSendsUserID(t *testing.T) {
	var log headerLog
	srv := log.server(t)
	c := &Client{GatewayURL: srv.URL, UserID: "admin@kagent.dev"}
	ctx := context.Background()
	if _, err := c.Send(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Task(ctx, "kagent", "hello", "task-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stream(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}, nil); err != nil {
		t.Fatal(err)
	}
	got := log.all()
	if len(got) != 4 {
		t.Fatalf("requests = %q, want 4", got)
	}
	for _, h := range got {
		if h != "admin@kagent.dev|" {
			t.Errorf("headers = %q, want X-User-Id only, no Authorization", h)
		}
	}
}

// A person's credentials name the proxy as their gateway, the empty subject's
// (the ServiceAccount's) do not: each request goes where its credentials say,
// a stream's reconnect included.
func TestCredentialsChooseTheGateway(t *testing.T) {
	var proxy, controller headerLog
	a := proxy.server(t)
	b := controller.server(t)
	hook := func(_ context.Context, subject string) (Credentials, error) {
		if subject == "" {
			return Credentials{Bearer: "sa-token"}, nil
		}
		return Credentials{UserID: "alice@example.com", Bearer: "alice-token", GatewayURL: a.URL + "/"}, nil
	}
	person := &Client{GatewayURL: b.URL, UserID: "UALICE", Credentials: hook}
	service := &Client{GatewayURL: b.URL, Credentials: hook}
	ctx := context.Background()
	if _, err := person.Send(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi", Wait: true}); err != nil {
		t.Fatal(err)
	}
	// The stream breaks after one event; the reconnect goes to the proxy too.
	if res, err := person.Stream(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}, nil); err != nil || res.Text != "streamed" {
		t.Fatalf("stream = %+v, %v", res, err)
	}
	if _, err := service.Task(ctx, "kagent", "hello", "task-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Stream(ctx, Request{Namespace: "kagent", Agent: "hello", Text: "hi"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := proxy.all(); len(got) != 3 {
		t.Errorf("proxy saw %q, want the person's send, stream and reconnect", got)
	}
	for _, h := range proxy.all() {
		if !strings.HasSuffix(h, "|Bearer alice-token") {
			t.Errorf("proxy got %q", h)
		}
	}
	if got := controller.all(); fmt.Sprint(got) != fmt.Sprint([]string{"|Bearer sa-token", "|Bearer sa-token", "|Bearer sa-token"}) {
		t.Errorf("controller saw %q, want the ServiceAccount's task read, stream and reconnect", got)
	}
}
