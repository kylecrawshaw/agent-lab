// Package events turns Kubernetes Events into agent invocations.
//
// It watches events.k8s.io/v1 Events cluster-wide, matches them against the
// configured rules, applies a per-object cooldown, and dispatches a prompt to
// the rule's Agent. The A2A message id is derived from the rule and the Event
// UID, so a restart that replays the informer cache cannot start a second
// Session for the same Event.
package events

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

// Dispatcher sends one agent request; the bridge supplies a bounded one.
type Dispatcher func(ctx context.Context, req a2a.Request) (*a2a.Result, error)

// PromptData is what an event rule's prompt template sees.
type PromptData struct {
	Rule      string
	Type      string
	Reason    string
	Note      string
	Kind      string
	Namespace string
	Name      string
	FieldPath string
	Count     int32
	Reporter  string
	Time      string
}

// Watcher matches Events against rules.
type Watcher struct {
	Rules    []config.EventRule
	Dispatch Dispatcher
	Log      *slog.Logger
	// MaxAge ignores Events older than this when they are first seen, so a
	// fresh start does not replay the cluster's history into your model bill.
	MaxAge time.Duration

	mu   sync.Mutex
	last map[string]time.Time
	now  func() time.Time
}

// Run blocks until ctx is done.
func (w *Watcher) Run(ctx context.Context, client kubernetes.Interface) error {
	if w.now == nil {
		w.now = time.Now
	}
	if w.last == nil {
		w.last = map[string]time.Time{}
	}
	factory := informers.NewSharedInformerFactory(client, 0)
	inf := factory.Events().V1().Events().Informer()
	handler := func(obj any) {
		if ev, ok := obj.(*eventsv1.Event); ok {
			w.Handle(ctx, ev)
		}
	}
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    handler,
		UpdateFunc: func(_, obj any) { handler(obj) },
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
		return fmt.Errorf("event informer did not sync")
	}
	w.Log.Info("watching events", "rules", len(w.Rules))
	<-ctx.Done()
	return nil
}

// Handle evaluates one Event against every rule.
func (w *Watcher) Handle(ctx context.Context, ev *eventsv1.Event) {
	if w.now == nil {
		w.now = time.Now
	}
	data := toPromptData(ev)
	if w.MaxAge > 0 {
		if t := eventTime(ev); !t.IsZero() && w.now().Sub(t) > w.MaxAge {
			return
		}
	}
	for i := range w.Rules {
		rule := &w.Rules[i]
		if !rule.Match.Matches(data.Type, data.Reason, data.Kind, data.Namespace, data.Note) {
			continue
		}
		key := rule.Name + "|" + data.Kind + "|" + data.Namespace + "|" + data.Name
		if !w.claim(key, rule.Cooldown.Duration) {
			continue
		}
		data.Rule = rule.Name
		prompt, err := rule.Render(data)
		if err != nil {
			w.Log.Error("render prompt", "rule", rule.Name, "error", err)
			continue
		}
		ns, name, _ := rule.Agent.Split()
		req := a2a.Request{
			Namespace: ns,
			Agent:     name,
			MessageID: messageID(rule.Name, string(ev.UID), ev.ResourceVersion),
			Text:      prompt,
			Metadata: map[string]any{
				"trigger":     "kubernetes-event",
				"rule":        rule.Name,
				"eventReason": data.Reason,
				"regarding":   fmt.Sprintf("%s/%s/%s", data.Kind, data.Namespace, data.Name),
			},
		}
		w.Log.Info("event matched", "rule", rule.Name, "agent", rule.Agent, "regarding", req.Metadata["regarding"], "reason", data.Reason)
		go func() {
			res, err := w.Dispatch(ctx, req)
			if err != nil {
				w.Log.Error("dispatch failed", "rule", req.Metadata["rule"], "agent", rule.Agent, "error", err)
				w.release(key)
				return
			}
			w.Log.Info("agent invoked", "rule", req.Metadata["rule"], "agent", rule.Agent, "context", res.ContextID, "task", res.TaskID, "state", res.State)
		}()
	}
}

// claim reserves key for the cooldown window and reports whether the caller won.
func (w *Watcher) claim(key string, cooldown time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]time.Time{}
	}
	now := w.now()
	if t, ok := w.last[key]; ok && now.Sub(t) < cooldown {
		return false
	}
	w.last[key] = now
	return true
}

// release lets a failed dispatch retry on the next matching Event.
func (w *Watcher) release(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.last, key)
}

func toPromptData(ev *eventsv1.Event) PromptData {
	d := PromptData{
		Type:      ev.Type,
		Reason:    ev.Reason,
		Note:      ev.Note,
		Kind:      ev.Regarding.Kind,
		Namespace: ev.Regarding.Namespace,
		Name:      ev.Regarding.Name,
		FieldPath: ev.Regarding.FieldPath,
		Reporter:  ev.ReportingController,
	}
	if d.Namespace == "" {
		d.Namespace = ev.Namespace
	}
	if ev.Series != nil {
		d.Count = ev.Series.Count
	} else if ev.DeprecatedCount > 0 {
		d.Count = ev.DeprecatedCount
	}
	if t := eventTime(ev); !t.IsZero() {
		d.Time = t.UTC().Format(time.RFC3339)
	}
	return d
}

func eventTime(ev *eventsv1.Event) time.Time {
	switch {
	case ev.Series != nil && !ev.Series.LastObservedTime.IsZero():
		return ev.Series.LastObservedTime.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	case !ev.DeprecatedLastTimestamp.IsZero():
		return ev.DeprecatedLastTimestamp.Time
	default:
		return ev.CreationTimestamp.Time
	}
}

func messageID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "evt-" + hex.EncodeToString(h.Sum(nil))[:32]
}
