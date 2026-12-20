package slackbot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// liveInterval is the least time between two writes to a live message, so a
// chatty run stays inside Slack's rate limits.
var liveInterval = 2 * time.Second

// stopAfter is how long a run works before the thread gets a Stop button.
// Quick answers never show one.
var stopAfter = 15 * time.Second

// ActionStop is the Block Kit action ID of the Stop button.
const ActionStop = "turn_stop"

// liveView follows a streaming run in its Slack thread: one step card per
// tool call (Slack's streaming message), the working status naming the
// current step, and after stopAfter a Stop button. It writes nothing for a
// run that calls no tools, so a quick answer is just the answer.
type liveView struct {
	h                      *Handler
	channel, thread, agent string
	requester              string
	mu                     sync.Mutex
	steps                  []a2a.Step
	sent                   map[string]string // step id -> status last sent
	dirty                  bool
	streamTS               string // the streaming message, once started
	fallbackTS             string // a plain message, when streaming is refused
	noStream               bool
	stopTS                 string // the Stop button message
	done                   chan struct{}
	wg                     sync.WaitGroup
	lastLine               string
	ctx                    context.Context
}

func (h *Handler) newLiveView(ctx context.Context, channel, thread, agent, requester string) *liveView {
	v := &liveView{h: h, channel: channel, thread: thread, agent: agent, requester: requester,
		sent: map[string]string{}, done: make(chan struct{}), ctx: context.WithoutCancel(ctx)}
	v.wg.Add(1)
	go v.loop()
	return v
}

// observe takes the run's progress; the loop writes it out.
func (v *liveView) observe(p a2a.Progress) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(p.Steps) != len(v.steps) {
		v.dirty = true
	} else {
		for i := range p.Steps {
			if p.Steps[i] != v.steps[i] {
				v.dirty = true
				break
			}
		}
	}
	v.steps = p.Steps
}

func (v *liveView) loop() {
	defer v.wg.Done()
	tick := time.NewTicker(liveInterval)
	defer tick.Stop()
	stopTimer := time.NewTimer(stopAfter)
	defer stopTimer.Stop()
	for {
		select {
		case <-v.done:
			return
		case <-stopTimer.C:
			v.postStop()
		case <-tick.C:
			v.flush(false)
		}
	}
}

// finish writes the last state of the steps, adds a card for a pause, and
// removes the Stop button. pause is "approval", "question" or "".
func (v *liveView) finish(state, pause string) {
	close(v.done)
	v.wg.Wait()
	v.mu.Lock()
	switch pause {
	case "approval":
		v.steps = append(v.steps, a2a.Step{ID: "pause", Name: "Waiting for your approval"})
		v.dirty = true
	case "question":
		v.steps = append(v.steps, a2a.Step{ID: "pause", Name: "Waiting for your answer"})
		v.dirty = true
	}
	// A run that ended mid-call leaves no step spinning.
	for i := range v.steps {
		if v.steps[i].ID != "pause" && !v.steps[i].Done {
			v.steps[i].Done = true
			v.steps[i].Error = state != "TASK_STATE_COMPLETED"
			v.dirty = true
		}
	}
	v.mu.Unlock()
	v.flush(true)
	if v.stopTS != "" {
		if err := v.h.Slack.DeleteMessage(v.ctx, v.channel, v.stopTS); err != nil {
			v.h.Log.Debug("remove stop button", "channel", v.channel, "error", err)
		}
	}
}

func stepTitle(s a2a.Step) string {
	switch {
	case s.ID == "pause":
		return s.Name
	case s.Agent != "":
		return "Asking " + s.Agent
	default:
		return "Calling " + s.Name
	}
}

func stepStatus(s a2a.Step) slack.TaskCardStatus {
	switch {
	case s.ID == "pause":
		return slack.TaskCardStatusPending
	case s.Error:
		return slack.TaskCardStatusError
	case s.Done:
		return slack.TaskCardStatusComplete
	default:
		return slack.TaskCardStatusInProgress
	}
}

// flush writes what changed since the last write. final also closes the
// streaming message.
func (v *liveView) flush(final bool) {
	v.mu.Lock()
	if !v.dirty && !(final && v.streamTS != "") {
		v.mu.Unlock()
		return
	}
	v.dirty = false
	steps := append([]a2a.Step(nil), v.steps...)
	var chunks []slack.StreamChunk
	for _, s := range steps {
		st := string(stepStatus(s))
		if v.sent[s.ID] == st {
			continue
		}
		v.sent[s.ID] = st
		c := slack.NewTaskUpdateChunk(s.ID, stepTitle(s))
		c.Status = stepStatus(s)
		chunks = append(chunks, c)
	}
	line := ""
	for _, s := range steps {
		if !s.Done && s.ID != "pause" {
			line = stepTitle(s) + "..."
		}
	}
	v.mu.Unlock()

	if len(steps) == 0 {
		return
	}
	ctx := v.ctx
	switch {
	case v.noStream:
		v.writeFallback(ctx, steps)
	case v.streamTS == "":
		ts, err := v.h.Slack.StartStream(ctx, v.channel, v.thread, v.requester, chunks)
		if err != nil {
			v.h.slackWarn("streaming message", v.channel, err)
			v.noStream = true
			v.writeFallback(ctx, steps)
		} else {
			v.streamTS = ts
		}
	case len(chunks) > 0 && !final:
		if err := v.h.Slack.AppendStream(ctx, v.channel, v.streamTS, chunks); err != nil {
			v.h.slackWarn("streaming message", v.channel, err)
		}
	}
	if final && v.streamTS != "" {
		if err := v.h.Slack.StopStream(ctx, v.channel, v.streamTS, chunks); err != nil {
			v.h.slackWarn("streaming message", v.channel, err)
		}
	}
	// Name the current step in the thread's status too.
	if !final && line != "" && line != v.lastLine {
		v.lastLine = line
		v.h.setStatus(ctx, v.channel, v.thread, statusText, []string{line})
	}
}

// writeFallback shows the steps as a plain message, edited in place, where
// Slack refuses a streaming message.
func (v *liveView) writeFallback(ctx context.Context, steps []a2a.Step) {
	var b strings.Builder
	for _, s := range steps {
		mark := ":hourglass_flowing_sand:"
		switch stepStatus(s) {
		case slack.TaskCardStatusComplete:
			mark = ":white_check_mark:"
		case slack.TaskCardStatusError:
			mark = ":x:"
		case slack.TaskCardStatusPending:
			mark = ":raised_hand:"
		}
		fmt.Fprintf(&b, "%s %s\n", mark, escape(stepTitle(s)))
	}
	text := clip(strings.TrimSpace(b.String()), maxTextLen)
	blocks := []slack.Block{slack.NewContextBlock("steps", slack.NewTextBlockObject(slack.MarkdownType, text, false, false))}
	if v.fallbackTS == "" {
		_, name, _ := splitRef(v.agent)
		ts, err := v.h.Slack.ReplyBlocks(ctx, v.channel, v.thread, text, name, blocks)
		if err != nil {
			v.h.Log.Error("post steps", "channel", v.channel, "error", err)
			return
		}
		v.fallbackTS = ts
		return
	}
	if err := v.h.Slack.UpdateMessage(ctx, v.channel, v.fallbackTS, text, blocks); err != nil {
		v.h.Log.Debug("update steps", "channel", v.channel, "error", err)
	}
}

// postStop offers a Stop button once a run has worked for stopAfter.
func (v *liveView) postStop() {
	text := ":hourglass_flowing_sand: Still working. You can stop this run."
	btn := slack.NewButtonBlockElement(ActionStop, v.thread, slack.NewTextBlockObject(slack.PlainTextType, "Stop", false, false))
	btn.Style = slack.StyleDanger
	blocks := []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
		slack.NewActionBlock("turn_controls", btn),
	}
	ts, err := v.h.Slack.ReplyBlocks(v.ctx, v.channel, v.thread, text, "", blocks)
	if err != nil {
		v.h.Log.Error("post stop button", "channel", v.channel, "error", err)
		return
	}
	v.mu.Lock()
	v.stopTS = ts
	v.mu.Unlock()
}
