package poll

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

func TestFireDispatchesRenderedPrompt(t *testing.T) {
	c, err := config.Parse([]byte(`
polls:
- name: pr-checks
  agent: kagent/pr-checks-watcher
  interval: 1m
  prompt: "check {{.Rule}} at {{.Time}}"
`))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan a2a.Request, 2)
	p := &Poller{
		Rules: c.Polls,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dispatch: func(_ context.Context, r a2a.Request) (*a2a.Result, error) {
			got <- r
			return &a2a.Result{}, nil
		},
	}
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p.Fire(context.Background(), &p.Rules[0], t0)
	p.Fire(context.Background(), &p.Rules[0], t0.Add(time.Minute))
	a, b := <-got, <-got
	if a.Agent != "pr-checks-watcher" || !strings.HasPrefix(a.Text, "check pr-checks at 2026-01-02T03:0") {
		t.Errorf("unexpected request %+v", a)
	}
	if a.MessageID == b.MessageID {
		t.Errorf("different ticks must have different message ids")
	}
}

func TestIntervalDefaultAndMinimum(t *testing.T) {
	c, err := config.Parse([]byte("polls:\n- {name: x, agent: a/b, prompt: hi}\n"))
	if err != nil || c.Polls[0].Interval.Duration != 5*time.Minute {
		t.Fatalf("default interval: %v %v", c, err)
	}
	if _, err := config.Parse([]byte("polls:\n- {name: x, agent: a/b, prompt: hi, interval: 5s}\n")); err == nil {
		t.Error("expected an error for an interval below the minimum")
	}
}
