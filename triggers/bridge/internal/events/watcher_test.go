package events

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

func TestHandleMatchesAndCoolsDown(t *testing.T) {
	cfg, err := config.Parse([]byte(`
events:
- name: crashloop
  agent: kagent/k8s-triage
  cooldown: 10m
  match: {types: [Warning], reasons: [BackOff], kinds: [Pod], namespaces: [demo]}
  prompt: "{{.Kind}} {{.Namespace}}/{{.Name}}: {{.Reason}} ({{.Note}})"
`))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var sent []a2a.Request
	done := make(chan struct{}, 10)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	w := &Watcher{
		Rules: cfg.Events,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dispatch: func(_ context.Context, r a2a.Request) (*a2a.Result, error) {
			mu.Lock()
			sent = append(sent, r)
			mu.Unlock()
			done <- struct{}{}
			return &a2a.Result{}, nil
		},
		MaxAge: 5 * time.Minute,
		now:    func() time.Time { return now },
	}
	ev := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "crashloop.1", Namespace: "demo", UID: "u1", ResourceVersion: "1"},
		EventTime:  metav1.NewMicroTime(now.Add(-time.Minute)),
		Type:       "Warning", Reason: "BackOff", Note: "Back-off restarting failed container",
		Regarding: corev1.ObjectReference{Kind: "Pod", Namespace: "demo", Name: "crashloop"},
	}
	w.Handle(context.Background(), ev)
	<-done
	w.Handle(context.Background(), ev) // within cooldown: ignored
	other := ev.DeepCopy()
	other.Reason = "Pulled"
	w.Handle(context.Background(), other) // no rule: ignored
	old := ev.DeepCopy()
	old.Regarding.Name = "other"
	old.EventTime = metav1.NewMicroTime(now.Add(-time.Hour))
	w.Handle(context.Background(), old) // too old: ignored

	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	got := append([]a2a.Request(nil), sent...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("sent %d requests, want 1", len(got))
	}
	r := got[0]
	if r.Namespace != "kagent" || r.Agent != "k8s-triage" {
		t.Errorf("agent = %s/%s", r.Namespace, r.Agent)
	}
	if r.Text != "Pod demo/crashloop: BackOff (Back-off restarting failed container)" {
		t.Errorf("prompt = %q", r.Text)
	}
	if r.MessageID == "" || r.MessageID != messageID("crashloop", "u1", "1") {
		t.Errorf("message id = %q", r.MessageID)
	}

	// After the cooldown the same object fires again.
	now = now.Add(11 * time.Minute)
	ev2 := ev.DeepCopy()
	ev2.ResourceVersion = "2"
	ev2.EventTime = metav1.NewMicroTime(now)
	w.Handle(context.Background(), ev2)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected a second dispatch after the cooldown")
	}
}
