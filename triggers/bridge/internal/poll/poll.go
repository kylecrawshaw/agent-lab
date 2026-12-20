// Package poll starts agent runs on a fixed interval.
//
// Each rule gets a ticker. On every tick the rule's prompt is sent to its
// Agent in a new Session; the agent reads whatever it is asked to watch (for
// example GitHub PR checks) with its own tools. The first run happens one
// interval after start, so a restart does not immediately spend a model call.
package poll

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

// Dispatcher sends one agent request; the bridge supplies a bounded one.
type Dispatcher func(ctx context.Context, req a2a.Request) (*a2a.Result, error)

// PromptData is what a poll rule's prompt template sees.
type PromptData struct {
	Rule string
	Time string
}

// Poller runs the rules until the context is done.
type Poller struct {
	Rules    []config.PollRule
	Dispatch Dispatcher
	Log      *slog.Logger
}

// Run blocks until ctx is done.
func (p *Poller) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := range p.Rules {
		rule := &p.Rules[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(rule.Interval.Duration)
			defer t.Stop()
			p.Log.Info("polling", "rule", rule.Name, "agent", rule.Agent, "interval", rule.Interval.Duration)
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-t.C:
					p.Fire(ctx, rule, now)
				}
			}
		}()
	}
	wg.Wait()
}

// Fire sends the rule's prompt once. The message id is derived from the rule
// and the tick time, so a retried call cannot start a second Session.
func (p *Poller) Fire(ctx context.Context, rule *config.PollRule, now time.Time) {
	now = now.UTC().Truncate(time.Second)
	prompt, err := rule.Render(PromptData{Rule: rule.Name, Time: now.Format(time.RFC3339)})
	if err != nil {
		p.Log.Error("render prompt", "rule", rule.Name, "error", err)
		return
	}
	ns, name, _ := rule.Agent.Split()
	sum := sha256.Sum256([]byte(rule.Name + "|" + now.Format(time.RFC3339)))
	req := a2a.Request{
		Namespace: ns,
		Agent:     name,
		MessageID: "poll-" + hex.EncodeToString(sum[:])[:32],
		Text:      prompt,
		Metadata:  map[string]any{"trigger": "poll", "rule": rule.Name},
	}
	// A slow run must not delay the next tick, and a failure is retried by it.
	go func() {
		res, err := p.Dispatch(ctx, req)
		if err != nil {
			p.Log.Error("dispatch failed", "rule", rule.Name, "agent", rule.Agent, "error", err)
			return
		}
		p.Log.Info("agent invoked", "rule", rule.Name, "agent", rule.Agent, "context", res.ContextID, "task", res.TaskID, "state", res.State)
	}()
}
