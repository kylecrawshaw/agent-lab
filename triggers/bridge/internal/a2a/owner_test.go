package a2a

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http/httptest"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// notOwnerBody is kagent 1.1.0's answer when Bob continues Alice's Session:
// the Session is looked up by id and owner (database/sessions.go GetSession),
// so it reads as missing and the gateway returns a2a.ErrTaskNotFound
// (service/session/interactions.go interactionError), which a2a-go encodes
// like this.
const notOwnerBody = `{"jsonrpc":"2.0","id":"slack-1","error":{"code":-32001,"message":"task not found",
	"data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TASK_NOT_FOUND","domain":"a2a-protocol.org",
	"metadata":{"timestamp":"2026-12-20T10:00:00Z"}}]}}`

// failingStreamAgent answers streaming sends with err, as kagent's gateway
// does before a run starts.
type failingStreamAgent struct {
	a2asrv.RequestHandler
	err error
}

func (f failingStreamAgent) SendStreamingMessage(context.Context, *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { yield(nil, f.err) }
}

func TestIsNotOwner(t *testing.T) {
	srv := rawServer(notOwnerBody)
	defer srv.Close()
	_, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "concierge", ContextID: "ctx-alice", Text: "x", Wait: true})
	if !IsNotOwner(err) {
		t.Fatalf("recorded body: %v", err)
	}
	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Reason() != "TASK_NOT_FOUND" {
		t.Errorf("reason = %q", rpc.Reason())
	}

	send := func(err error) error {
		srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(failingAgent{err: err}))
		defer srv.Close()
		_, got := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "a", ContextID: "c", Text: "x", Wait: true})
		return got
	}
	stream := func(err error) error {
		srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(failingStreamAgent{err: err}))
		defer srv.Close()
		_, got := (&Client{GatewayURL: srv.URL}).Stream(context.Background(), Request{Namespace: "kagent", Agent: "a", ContextID: "c", Text: "x"}, nil)
		return got
	}
	// The errors kagent 1.1.0 builds for a Session the caller may not use
	// (service/session/interactions.go): someone else's or deleted, a
	// refusal by the authorizer, a Session of another Agent.
	for name, e := range map[string]error{
		"not found":     a2a.ErrTaskNotFound,
		"unauthorized":  a2a.ErrUnauthorized,
		"another agent": a2a.NewError(a2a.ErrUnauthorized, "context does not belong to this Agent"),
	} {
		if got := send(e); !IsNotOwner(got) {
			t.Errorf("%s (send): %v", name, got)
		}
		if got := stream(e); !IsNotOwner(got) {
			t.Errorf("%s (stream): %v", name, got)
		}
	}
	// Anything else is not a reason to start over.
	for name, e := range map[string]error{
		"unauthenticated": a2a.ErrUnauthenticated,
		"busy": a2a.NewError(a2a.ErrUnsupportedOperation, "input was not accepted; retry after the session becomes available").
			WithErrorInfoMeta(map[string]string{"reason": "KAGENT_SEND_NOT_ACCEPTED"}),
		"replayed id":     a2a.NewError(a2a.ErrInvalidRequest, "message ID was already used with a different request"),
		"internal":        errors.New("boom"),
		"lifecycle":       a2a.NewError(a2a.ErrUnsupportedOperation, "Session cannot accept work during a lifecycle operation"),
		"invalid request": a2a.NewError(a2a.ErrInvalidRequest, "message context does not match task"),
	} {
		if got := send(e); IsNotOwner(got) {
			t.Errorf("%s: %v reads as not-owner", name, got)
		}
	}
	if IsNotOwner(nil) || IsNotOwner(errors.New("a2a x: HTTP 404: not found")) || IsNotOwner(ErrNoCredentials) {
		t.Error("only kagent's JSON-RPC errors count")
	}
}

// A newer a2a-go that renumbers the codes still carries the reason.
func TestIsNotOwnerByReason(t *testing.T) {
	srv := rawServer(`{"jsonrpc":"2.0","id":"1","error":{"code":-32099,"message":"permission denied",
		"data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNAUTHORIZED","domain":"a2a-protocol.org"}]}}`)
	defer srv.Close()
	_, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "a", Text: "x", Wait: true})
	if !IsNotOwner(err) {
		t.Errorf("%v", err)
	}
}

// With TokenOnly (locked mode) a request with a bearer carries no
// X-User-Id; without TokenOnly (demo mode) it carries both, because kagent in
// insecure mode reads only the header. Without a bearer the hook's user
// goes as X-User-Id either way (the shared user in identity mode).
func TestNoUserHeaderBesideABearer(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		tokenOnly bool
		want      []string
	}{
		{true, []string{"|Bearer jwt-alice", "admin@kagent.dev|", "|Bearer sa"}},
		{false, []string{"alice@example.com|Bearer jwt-alice", "admin@kagent.dev|", "|Bearer sa"}},
	} {
		var log headerLog
		srv := log.server(t)
		for _, cred := range []Credentials{
			{UserID: "alice@example.com", Bearer: "jwt-alice"},
			{UserID: "admin@kagent.dev"},
			{Bearer: "sa"},
		} {
			c := &Client{GatewayURL: srv.URL, UserID: "U1", TokenOnly: tc.tokenOnly, Credentials: func(context.Context, string) (Credentials, error) { return cred, nil }}
			if _, err := c.Task(ctx, "kagent", "hello", "task-1"); err != nil {
				t.Fatal(err)
			}
		}
		if got := log.all(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("tokenOnly %v: headers = %q, want %q", tc.tokenOnly, got, tc.want)
		}
	}
}
