package slackbot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// Streamer sends a message and follows the run (normally (*a2a.Client).Stream).
type Streamer func(ctx context.Context, userID string, req a2a.Request, observe a2a.Observer) (*a2a.Result, error)

// ResponseStreamer answers a tool approval and follows the run.
type ResponseStreamer func(ctx context.Context, userID string, req a2a.Response, observe a2a.Observer) (*a2a.Result, error)

// AnswerStreamer answers an ask_user pause and follows the run.
type AnswerStreamer func(ctx context.Context, userID string, req a2a.Answer, observe a2a.Observer) (*a2a.Result, error)

// Canceler stops a task (normally (*a2a.Client).Cancel).
type Canceler func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error)

// activeTurn is the run a thread is working on now. Messages that arrive
// meanwhile wait in queue and run, in order, once it settles.
type activeTurn struct {
	agent     string
	requester string
	taskID    string
	stoppedBy string
	queue     []queued
}

type queued struct {
	in   Inbound
	text string
}

// stopWords stop the thread's run when typed on their own.
var stopWords = map[string]bool{"stop": true, "cancel": true}

// begin marks the thread busy. It returns false, and queues in, when a run
// is already going there.
func (h *Handler) begin(key, agent, requester string, in *Inbound, text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active == nil {
		h.active = map[string]*activeTurn{}
	}
	if t, busy := h.active[key]; busy {
		if in != nil {
			t.queue = append(t.queue, queued{in: *in, text: text})
		}
		return false
	}
	h.active[key] = &activeTurn{agent: agent, requester: requester}
	return true
}

// end marks the thread free and returns the messages that waited.
func (h *Handler) end(key string) []queued {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.active[key]
	delete(h.active, key)
	if t == nil {
		return nil
	}
	return t.queue
}

func (h *Handler) setTask(key, taskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.active[key]; t != nil && taskID != "" {
		t.taskID = taskID
	}
}

func (h *Handler) stoppedBy(key string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.active[key]; t != nil {
		return t.stoppedBy
	}
	return ""
}

// follow runs call with a live view of the run in the thread, and records
// the task id so the run can be stopped. It returns the result and who
// stopped it, if anyone did.
func (h *Handler) follow(ctx context.Context, channel, thread, agent, requester string, call func(a2a.Observer) (*a2a.Result, error)) (*a2a.Result, string, error) {
	key := channel + "/" + thread
	view := h.newLiveView(ctx, channel, thread, agent, requester)
	res, err := call(func(p a2a.Progress) {
		h.setTask(key, p.TaskID)
		view.observe(p)
	})
	state, pause := "", ""
	if res != nil {
		state = res.State
		switch {
		case res.Approval != nil || len(res.Paused) > 0:
			pause = "approval"
		case res.Question != nil:
			pause = "question"
		}
	}
	view.finish(state, pause)
	return res, h.stoppedBy(key), err
}

// Stop cancels the run in a thread, for the Stop button, a typed "stop" or
// Slack's own stop control. Only someone who may decide the run's approvals
// may stop it.
func (h *Handler) Stop(ctx context.Context, channel, thread, user string) {
	key := channel + "/" + thread
	h.mu.Lock()
	t := h.active[key]
	var agent, requester, taskID string
	if t != nil {
		agent, requester, taskID = t.agent, t.requester, t.taskID
	}
	h.mu.Unlock()
	if t == nil {
		if err := h.Slack.Ephemeral(ctx, channel, user, thread, "Nothing is running in this thread."); err != nil {
			h.Log.Debug("post ephemeral", "error", err)
		}
		return
	}
	if !h.allowed(ctx, agent, requester, user) {
		msg := fmt.Sprintf("You can't stop this run. It needs %s.", h.Config.whoMay(agent, requester))
		if err := h.Slack.Ephemeral(ctx, channel, user, thread, msg); err != nil {
			h.Log.Debug("post ephemeral", "error", err)
		}
		return
	}
	if h.Cancel == nil || taskID == "" {
		_ = h.Slack.Ephemeral(ctx, channel, user, thread, "This run can't be stopped yet. Try again in a moment.")
		return
	}
	ns, name, err := splitRef(agent)
	if err != nil {
		return
	}
	h.mu.Lock()
	t.stoppedBy = user
	h.mu.Unlock()
	h.Log.Info("run stopped", "user", user, "requester", requester, "agent", agent, "task_id", taskID)
	if _, err := h.Cancel(ctx, h.userID(requester), ns, name, taskID); err != nil {
		h.Log.Error("cancel task", "agent", agent, "task", taskID, "error", err)
		h.mu.Lock()
		t.stoppedBy = ""
		h.mu.Unlock()
		h.reply(ctx, channel, thread, fmt.Sprintf(":warning: I couldn't stop `%s`: %s", agent, err), "")
	}
}

// isStop reports a message that only asks to stop the run.
func isStop(text string) bool {
	return stopWords[strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!"))]
}

// stoppedNote replaces the answer of a run someone stopped.
func stoppedNote(user string) string {
	return fmt.Sprintf(":octagonal_sign: Stopped by <@%s>.", user)
}

// retryValue is what a Retry button carries: enough to send the message again.
type retryValue struct {
	Agent string `json:"a"`
	Text  string `json:"x"`
	User  string `json:"u"`
	TS    string `json:"t"`
	N     int    `json:"n,omitempty"`
}

// postError posts an error in the thread, with a Retry button when the
// message fits in one.
func (h *Handler) postError(ctx context.Context, channel, thread, text string, rv retryValue) {
	val, _ := json.Marshal(rv)
	if len(val) > 1900 { // Slack caps a button value at 2000 characters
		h.reply(ctx, channel, thread, text, "")
		return
	}
	if _, err := h.Slack.ReplyBlocks(ctx, channel, thread, text, "", retryBlocks(text, string(val))); err != nil {
		h.Log.Error("post error", "channel", channel, "error", err)
	}
}

// retry sends a failed message again, for the person who sent it.
func (h *Handler) retry(ctx context.Context, a Action) {
	var rv retryValue
	if json.Unmarshal([]byte(a.Value), &rv) != nil || rv.Agent == "" || rv.Text == "" {
		return
	}
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	if a.User != rv.User {
		_ = h.Slack.Ephemeral(ctx, a.Channel, a.User, thread, "Only the person who asked can retry this.")
		return
	}
	if !h.claim("retry/" + a.Channel + "/" + a.MessageTS) {
		return
	}
	note := ":repeat: Retrying..."
	_ = h.Slack.UpdateMessage(ctx, a.Channel, a.MessageTS, note, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
	})
	h.runAgain(ctx, a.Channel, thread, rv)
}

// runAgain sends rv's text again to the agent it went to, in the same thread
// and Session, for Retry and Run again. Each run gets a message ID of its own,
// the /retry-N suffix: kagent 1.1.0 returns the earlier task for a repeated
// messageId in a Session, which would show the earlier answer again.
func (h *Handler) runAgain(ctx context.Context, channel, thread string, rv retryValue) {
	rv.N++
	in := Inbound{Channel: channel, User: rv.User, Text: rv.Text, TS: fmt.Sprintf("%s/retry-%d", rv.TS, rv.N), ThreadTS: thread}
	if !h.gate(ctx, in, thread, heldRecord{Text: rv.Text, Kind: heldRetry, Agent: rv.Agent}, rv) {
		return
	}
	h.runRetry(ctx, in, thread, rv.Agent, rv.Text)
}

// runRetry sends a retried message to the agent it went to the first time.
func (h *Handler) runRetry(ctx context.Context, in Inbound, thread, agent, text string) {
	key := in.Channel + "/" + thread
	if !h.begin(key, agent, in.User, &in, text) {
		return
	}
	h.turn(ctx, in, thread, agent, text, h.thread(h.sessionKey(in.Channel, thread, in.User)))
	for _, q := range h.end(key) {
		h.react(ctx, q.in, "hourglass_flowing_sand", false)
		h.process(ctx, q.in, q.text, h.thread(h.sessionKey(q.in.Channel, thread, q.in.User)))
	}
}

// resume follows a run that continues after an approval or an answer. It
// marks the thread busy, so the run can be stopped and new messages wait.
func (h *Handler) resume(ctx context.Context, channel, thread, agent, requester string,
	stream func(a2a.Observer) (*a2a.Result, error), unary func() (*a2a.Result, error)) (*a2a.Result, string, error) {
	key := channel + "/" + thread
	owned := h.begin(key, agent, requester, nil, "")
	defer func() {
		if !owned {
			return
		}
		for _, q := range h.end(key) {
			h.react(ctx, q.in, "hourglass_flowing_sand", false)
			go h.process(context.WithoutCancel(ctx), q.in, q.text, h.thread(h.sessionKey(q.in.Channel, thread, q.in.User)))
		}
	}()
	if stream == nil {
		res, err := unary()
		return res, "", err
	}
	return h.follow(ctx, channel, thread, agent, requester, stream)
}

// retryBlocks offers Retry under an error, with the original text in the
// button so the click needs no state.
func retryBlocks(text, retryValue string) []slack.Block {
	btn := slack.NewButtonBlockElement(ActionRetry, retryValue, slack.NewTextBlockObject(slack.PlainTextType, "Retry", false, false))
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
		slack.NewActionBlock("turn_retry", btn),
	}
}

// ActionRetry is the Block Kit action ID of the Retry button on an error.
const ActionRetry = "turn_retry"
