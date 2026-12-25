package slackbot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// ActionAnswer is the Block Kit action ID of a question form's Submit button.
const ActionAnswer = "question_submit"

// Slack limits that shape a question form.
const (
	maxRadioChoices  = 10  // radio buttons and checkboxes take at most 10 options
	maxSelectChoices = 100 // a select menu takes at most 100
	maxOptionText    = 75  // characters of an option's label
	maxLabelText     = 2000
)

// Answerer answers a run that paused on ask_user (normally (*a2a.Client).Answer).
type Answerer func(ctx context.Context, userID string, req a2a.Answer) (*a2a.Result, error)

// pendingQuestion is what a question form's Submit button carries. The
// questions themselves are read again from kagent on submit, so the button
// stays small and the answer is checked against what kagent is waiting for.
type pendingQuestion struct {
	Agent     string `json:"a"`
	TaskID    string `json:"t"`
	ContextID string `json:"c"`
	Requester string `json:"r"`
	RequestID string `json:"q"`
	Handoff   bool   `json:"h,omitempty"`
	// Thread and MessageTS let a typed reply answer the form it belongs to.
	Thread    string `json:"-"`
	MessageTS string `json:"-"`
}

// questionBlockID names the input block of question i; Slack returns each
// answer in the submit payload's state under it.
func questionBlockID(i int) string { return "q" + strconv.Itoa(i) }

// questionBlocks renders an ask_user pause as an in-message form: one input
// per question and a Submit button. Free text gets a text box, one choice
// radio buttons, several choices checkboxes, and long lists a select menu.
// Option values are indexes into the question's choices.
func (h *Handler) questionBlocks(agent, requester string, res *a2a.Result, handoff bool) (string, []slack.Block, pendingQuestion) {
	q := res.Question
	_, name, _ := splitRef(agent)
	var head strings.Builder
	if requester != "" {
		fmt.Fprintf(&head, "<@%s> ", requester)
	}
	fmt.Fprintf(&head, ":question: *`%s` has a question*", escape(name))
	if q.Subagent != "" {
		fmt.Fprintf(&head, " (from `%s`)", escape(q.Subagent))
	}
	if len(q.Items) == 1 && len(q.Items[0].Choices) == 0 {
		head.WriteString("\nAnswer below, or just reply in this thread.")
	}
	blocks := []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, head.String(), false, false), nil, nil)}
	var fallback []string
	for i, item := range q.Items {
		fallback = append(fallback, item.Question)
		label := slack.NewTextBlockObject(slack.PlainTextType, clip(item.Question, maxLabelText), false, false)
		blocks = append(blocks, slack.NewInputBlock(questionBlockID(i), label, nil, questionElement(i, item)))
	}
	p := pendingQuestion{Agent: agent, TaskID: res.TaskID, ContextID: res.ContextID, Requester: requester, RequestID: q.ID, Handoff: handoff}
	val, _ := json.Marshal(p)
	submit := slack.NewButtonBlockElement(ActionAnswer, string(val), slack.NewTextBlockObject(slack.PlainTextType, "Submit", false, false))
	submit.Style = slack.StylePrimary
	blocks = append(blocks, slack.NewActionBlock("question_actions", submit))
	text := clip(name+" has a question: "+strings.Join(fallback, "; "), maxTextLen)
	return text, blocks, p
}

func questionElement(i int, item a2a.QuestionItem) slack.BlockElement {
	actionID := "a" + strconv.Itoa(i)
	if len(item.Choices) == 0 {
		in := slack.NewPlainTextInputBlockElement(slack.NewTextBlockObject(slack.PlainTextType, "Your answer", false, false), actionID)
		in.Multiline = true
		return in
	}
	opts := make([]*slack.OptionBlockObject, 0, len(item.Choices))
	for j, c := range item.Choices {
		if j == maxSelectChoices {
			break
		}
		opts = append(opts, slack.NewOptionBlockObject(strconv.Itoa(j), slack.NewTextBlockObject(slack.PlainTextType, clip(c, maxOptionText), false, false), nil))
	}
	switch {
	case len(opts) <= maxRadioChoices && item.Multiple:
		return slack.NewCheckboxGroupsBlockElement(actionID, opts...)
	case len(opts) <= maxRadioChoices:
		return slack.NewRadioButtonsBlockElement(actionID, opts...)
	case item.Multiple:
		return slack.NewOptionsMultiSelectBlockElement(slack.MultiOptTypeStatic, slack.NewTextBlockObject(slack.PlainTextType, "Choose", false, false), actionID, opts...)
	default:
		return slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, slack.NewTextBlockObject(slack.PlainTextType, "Choose one", false, false), actionID, opts...)
	}
}

// postQuestion posts the form and, for a single free-text question,
// remembers it so a typed reply in the thread can answer it. In identity mode
// it is kept per person (sessionKey), so two people's questions in one
// thread don't overwrite each other.
func (h *Handler) postQuestion(ctx context.Context, channel, thread, agent, requester string, res *a2a.Result, handoff bool) error {
	_, name, _ := splitRef(agent)
	text, blocks, p := h.questionBlocks(agent, requester, res, handoff)
	ts, err := h.Slack.ReplyBlocks(ctx, channel, thread, text, name, blocks)
	if err != nil {
		return err
	}
	q := res.Question
	if len(q.Items) == 1 && len(q.Items[0].Choices) == 0 {
		if thread == "" {
			thread = ts
		}
		p.Thread, p.MessageTS = thread, ts
		h.mu.Lock()
		if h.questions == nil {
			h.questions = map[string]pendingQuestion{}
		}
		h.questions[h.sessionKey(channel, thread, requester)] = p
		h.mu.Unlock()
	}
	return nil
}

// typedAnswer takes a plain reply in a thread whose run waits on one
// free-text question as the answer to it. It returns false when the thread
// has no such question or this person may not answer it, and the message is
// then handled as usual. A plain message is never forwarded to a paused run:
// kagent would drop the pending question. key is sessionKey for the person
// typing: in identity mode only their own question is answered this way, and
// approvers answer someone else's with the form's Submit button.
func (h *Handler) typedAnswer(ctx context.Context, in Inbound, key, text string) bool {
	h.mu.Lock()
	p, ok := h.questions[key]
	h.mu.Unlock()
	if !ok || text == "" || !h.allowed(ctx, p.Agent, p.Requester, in.User) {
		return false
	}
	h.answer(ctx, in.Channel, p.MessageTS, p.Thread, p, in.User, func(*a2a.Question) ([][]string, string) {
		return [][]string{{text}}, ""
	})
	return true
}

// handleAnswer submits a question form.
func (h *Handler) handleAnswer(ctx context.Context, a Action) {
	var p pendingQuestion
	if json.Unmarshal([]byte(a.Value), &p) != nil || p.TaskID == "" || p.RequestID == "" {
		h.Log.Warn("question submit with an unreadable value", "channel", a.Channel)
		return
	}
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	if !h.allowed(ctx, p.Agent, p.Requester, a.User) {
		msg := fmt.Sprintf("You can't answer this one. It needs %s.", h.Config.whoMay(p.Agent, p.Requester))
		if err := h.Slack.Ephemeral(ctx, a.Channel, a.User, thread, msg); err != nil {
			h.Log.Error("post ephemeral refusal", "channel", a.Channel, "error", err)
		}
		return
	}
	h.answer(ctx, a.Channel, a.MessageTS, thread, p, a.User, func(q *a2a.Question) ([][]string, string) {
		return formAnswers(q, a.Values)
	})
}

// formAnswers maps a form's state to answers in question order. It returns a
// message for the person when a question is unanswered or a value is unknown.
func formAnswers(q *a2a.Question, values map[string][]string) ([][]string, string) {
	out := make([][]string, 0, len(q.Items))
	for i, item := range q.Items {
		vals := values[questionBlockID(i)]
		var ans []string
		for _, v := range vals {
			if len(item.Choices) == 0 {
				if t := strings.TrimSpace(v); t != "" {
					ans = append(ans, t)
				}
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n >= len(item.Choices) {
				return nil, "That form is out of date. Ask again in the thread."
			}
			ans = append(ans, item.Choices[n])
		}
		if len(ans) == 0 {
			return nil, fmt.Sprintf("Please answer every question before submitting (%q is empty).", clip(item.Question, 60))
		}
		if !item.Multiple && len(ans) > 1 {
			ans = ans[:1]
		}
		out = append(out, ans)
	}
	return out, ""
}

// answer reads the paused question from kagent, builds the answers, and sends
// them on the same task. The first complete answer wins; the form becomes a
// record of who answered what.
func (h *Handler) answer(ctx context.Context, channel, messageTS, thread string, p pendingQuestion, by string, build func(*a2a.Question) ([][]string, string)) {
	if h.now == nil {
		h.now = time.Now
	}
	ns, name, err := splitRef(p.Agent)
	if err != nil || h.Task == nil || h.Answer == nil {
		h.Log.Error("cannot answer a question", "agent", p.Agent, "error", err)
		return
	}
	// The answer is sent with the requester's own sign-in in identity mode.
	if !h.requesterReady(ctx, channel, thread, by, p.Requester, p.Handoff) {
		return
	}
	cur, err := h.Task(ctx, h.runAs(p.Requester, p.Handoff), ns, name, p.TaskID)
	if h.orphaned(err) {
		h.forgetQuestion(channel, thread, p.Requester, p.RequestID)
		if h.claim("question/" + channel + "/" + messageTS) {
			h.closeOrphan(ctx, channel, messageTS, p.Agent, p.TaskID, err)
		}
		return
	}
	if err != nil {
		h.Log.Error("read paused task", "agent", p.Agent, "task", p.TaskID, "error", err)
		h.reply(ctx, channel, thread, fmt.Sprintf(":warning: I couldn't read the question from `%s`: %s", p.Agent, err), "")
		return
	}
	if cur.State != "TASK_STATE_INPUT_REQUIRED" || cur.Question == nil || cur.Question.ID != p.RequestID {
		h.forgetQuestion(channel, thread, p.Requester, p.RequestID)
		if h.claim("question/" + channel + "/" + messageTS) {
			note := ":information_source: This question was already answered."
			_ = h.Slack.UpdateMessage(ctx, channel, messageTS, note, []slack.Block{
				slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
			})
		}
		return
	}
	answers, problem := build(cur.Question)
	if problem != "" {
		if err := h.Slack.Ephemeral(ctx, channel, by, thread, problem); err != nil {
			h.Log.Error("post ephemeral", "channel", channel, "error", err)
		}
		return
	}
	if !h.claim("question/" + channel + "/" + messageTS) {
		return
	}
	h.forgetQuestion(channel, thread, p.Requester, p.RequestID)

	var b strings.Builder
	fmt.Fprintf(&b, ":white_check_mark: Answered by <@%s>", by)
	for i, item := range cur.Question.Items {
		fmt.Fprintf(&b, "\n• %s: *%s*", escape(clip(item.Question, 200)), escape(clip(strings.Join(answers[i], ", "), 500)))
	}
	note := clip(b.String(), maxTextLen)
	if err := h.Slack.UpdateMessage(ctx, channel, messageTS, note, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
	}); err != nil {
		h.Log.Error("update question message", "channel", channel, "error", err)
	}
	h.Log.Info("question answered", "user", by, "requester", p.Requester, "agent", p.Agent,
		"session_id", p.ContextID, "task_id", p.TaskID, "request_id", p.RequestID, "at", h.now().UTC().Format(time.RFC3339))

	done := h.working(ctx, channel, thread, name, "Passing on your answer...", "Working on it...")
	defer done()
	ans := a2a.Answer{
		Namespace: ns,
		Agent:     name,
		TaskID:    p.TaskID,
		ContextID: p.ContextID,
		RequestID: p.RequestID,
		MessageID: messageID(channel, messageTS+"/answer"),
		Answers:   answers,
		Metadata:  map[string]any{"trigger": "slack", "slackChannel": channel, "slackUser": by},
	}
	started := h.now()
	finish := h.startPersonRun(p.Requester)
	defer finish()
	var stream func(a2a.Observer) (*a2a.Result, error)
	if h.AnswerStream != nil {
		stream = func(obs a2a.Observer) (*a2a.Result, error) {
			return h.AnswerStream(ctx, h.runAs(p.Requester, p.Handoff), ans, obs)
		}
	}
	res, stopped, err := h.resume(ctx, channel, thread, p.Agent, p.Requester, stream, func() (*a2a.Result, error) {
		return h.Answer(ctx, h.runAs(p.Requester, p.Handoff), ans)
	})
	if h.orphaned(err) {
		h.closeOrphan(ctx, channel, messageTS, p.Agent, p.TaskID, err)
		return
	}
	if err != nil {
		h.Log.Error("question answer failed", "agent", p.Agent, "error", err)
		h.reply(ctx, channel, thread, fmt.Sprintf(":warning: I couldn't send your answer to `%s`: %s", p.Agent, err), "")
		return
	}
	if res.ContextID != "" && !p.Handoff {
		h.remember(h.sessionKey(channel, thread, p.Requester), p.Agent, res.ContextID)
	}
	if stopped != "" {
		h.reply(ctx, channel, thread, stoppedNote(stopped), "")
		return
	}
	h.present(ctx, channel, thread, p.Agent, p.Requester, res, p.Handoff)
	// Step 3: offer Connect for any vendor the resumed run needed but did not have.
	h.offerResumedConnect(ctx, channel, thread, p.Requester, started, finish)
}

func (h *Handler) forgetQuestion(channel, thread, requester, requestID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := h.sessionKey(channel, thread, requester)
	if p, ok := h.questions[key]; ok && p.RequestID == requestID {
		delete(h.questions, key)
	}
}
