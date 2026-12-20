package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSendRetries(t *testing.T) {
	var calls atomic.Int32
	var got Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer events-token" {
			t.Errorf("bearer = %q", r.Header.Get("Authorization"))
		}
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	n := &HTTP{URL: srv.URL, Token: "events-token", Backoff: time.Millisecond}
	ev := Event{Type: SignedIn, SlackTeam: "T1", SlackUser: "U1", Ref: "r1"}
	if err := n.Send(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || got != ev {
		t.Fatalf("calls %d, got %+v", calls.Load(), got)
	}
}

func TestSendGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := (&HTTP{URL: srv.URL, Backoff: time.Millisecond}).Send(context.Background(), Event{Type: SignedIn}); err == nil {
		t.Fatal("want an error")
	}
	if calls.Load() != Attempts {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestClientErrorIsFinal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	if err := (&HTTP{URL: srv.URL, Backoff: time.Millisecond}).Send(context.Background(), Event{Type: SignedIn}); err == nil || calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, calls.Load())
	}
}

func TestEventJSON(t *testing.T) {
	b, _ := json.Marshal(Event{Type: SignedIn, SlackTeam: "T", SlackUser: "U", Ref: "r"})
	if string(b) != `{"type":"signed_in","slackTeam":"T","slackUser":"U","ref":"r"}` {
		t.Fatalf("json = %s", b)
	}
}
