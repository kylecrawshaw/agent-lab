package slackbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// Block Kit action IDs of the two approval buttons.
const (
	ActionApprove = "tool_approve"
	ActionReject  = "tool_reject"
)

const (
	maxArgsLen = 600  // per tool, so a big payload cannot fill the message
	maxTextLen = 2800 // Slack caps a section's text at 3000
)

// Action is a button click, flattened from a Slack block_actions payload.
type Action struct {
	Channel   string
	MessageTS string // the message that holds the buttons
	ThreadTS  string
	User      string // who clicked
	ActionID  string
	Value     string
}

// pending is what the buttons carry. Slack returns it verbatim on a click, so
// an approval needs no state in the bot and survives a restart.
type pending struct {
	Agent     string   `json:"a"`
	TaskID    string   `json:"t"`
	ContextID string   `json:"c"`
	Requester string   `json:"r"`
	ToolIDs   []string `json:"i"`
	// Handoff marks a run on an Agent that the thread's own agent started.
	// The thread stays with its own agent after the decision.
	Handoff bool `json:"h,omitempty"`
}

// approvalBlocks renders a pause for tool approval as text plus Approve and
// Reject buttons. Every pending call is decided together, so the message lists
// them all. The caller falls back to the kagent UI link when res.Approval is nil.
func (h *Handler) approvalBlocks(agent, requester string, res *a2a.Result, handoff bool) (string, []slack.Block) {
	ap := res.Approval
	var b strings.Builder
	b.WriteString(":raised_hand: *Approval needed*")
	if ap.Subagent != "" {
		fmt.Fprintf(&b, " (from `%s`)", escape(ap.Subagent))
	}
	b.WriteString("\n")
	if hint := strings.TrimSpace(ap.Hint); hint != "" {
		b.WriteString(escape(hint) + "\n")
	}
	ids := make([]string, 0, len(ap.Tools))
	for _, t := range ap.Tools {
		ids = append(ids, t.ID)
		fmt.Fprintf(&b, "• `%s`", escape(t.Name))
		if len(t.Args) > 0 {
			b.WriteString(" ```" + escape(strings.ReplaceAll(clip(compactJSON(t.Args), maxArgsLen), "```", "'''")) + "```")
		}
		b.WriteString("\n")
	}
	text := clip(strings.TrimSpace(b.String()), maxTextLen)
	val, _ := json.Marshal(pending{Agent: agent, TaskID: res.TaskID, ContextID: res.ContextID, Requester: requester, ToolIDs: ids, Handoff: handoff})
	approve := slack.NewButtonBlockElement(ActionApprove, string(val), slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false))
	approve.Style = slack.StylePrimary
	reject := slack.NewButtonBlockElement(ActionReject, string(val), slack.NewTextBlockObject(slack.PlainTextType, "Reject", false, false))
	reject.Style = slack.StyleDanger
	return text, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
		slack.NewActionBlock("tool_approval", approve, reject),
	}
}

// present posts a run's outcome: the approval buttons when it paused on a call
// that can be read, otherwise the plain reply (which links the kagent UI for a
// pause it cannot show). handoff says the run is on an Agent that the thread's
// own agent started.
func (h *Handler) present(ctx context.Context, channel, thread, agent, requester string, res *a2a.Result, handoff bool) {
	_, name, _ := splitRef(agent)
	// The agent handed work to other Agents that now wait for approval. Its
	// own reply only says so, so the buttons replace it when all can be shown.
	if len(res.Paused) > 0 && h.presentHandoffs(ctx, channel, thread, requester, res.Paused) {
		return
	}
	if res.State == "TASK_STATE_INPUT_REQUIRED" && res.Approval != nil && res.TaskID != "" {
		text, blocks := h.approvalBlocks(agent, requester, res, handoff)
		if err := h.Slack.ReplyBlocks(ctx, channel, thread, text, name, blocks); err != nil {
			h.Log.Error("post approval", "channel", channel, "error", err)
			// Without buttons nobody could answer: say where to approve instead.
			res.Approval = nil
			h.reply(ctx, channel, thread, h.format(agent, res), name)
		}
		return
	}
	h.reply(ctx, channel, thread, h.format(agent, res), name)
}

// presentHandoffs posts approval buttons for Sessions on other Agents that
// wait for a tool approval. Each pause is read from kagent, not taken from the
// reporting agent. It returns true when every one was posted with buttons.
func (h *Handler) presentHandoffs(ctx context.Context, channel, thread, requester string, paused []a2a.Handoff) bool {
	if h.Task == nil {
		return false
	}
	all := true
	for _, p := range paused {
		agent := h.handoffAgent(p)
		ns, name, err := splitRef(agent)
		if err != nil {
			h.Log.Warn("paused handoff without a known agent", "context", p.ContextID)
			all = false
			continue
		}
		res, err := h.Task(ctx, h.userID(requester), ns, name, p.TaskID)
		if err != nil {
			h.Log.Error("read handed-off task", "agent", agent, "task", p.TaskID, "error", err)
			all = false
			continue
		}
		if res.State != "TASK_STATE_INPUT_REQUIRED" {
			continue // decided elsewhere in the meantime
		}
		if res.Approval == nil || res.TaskID == "" {
			all = false // a pause the bot cannot show: leave it to the reply
			continue
		}
		if res.ContextID == "" {
			res.ContextID = p.ContextID
		}
		h.Log.Info("approval for a handed-off run", "agent", agent, "task", res.TaskID)
		text, blocks := h.approvalBlocks(agent, requester, res, true)
		if err := h.Slack.ReplyBlocks(ctx, channel, thread, text, name, blocks); err != nil {
			h.Log.Error("post approval", "channel", channel, "error", err)
			all = false
		}
	}
	return all
}

// handoffAgent names a handed-off Session's Agent as "namespace/name". A call
// that continued a Session by id does not name it, so it is remembered from
// the call that started the Session.
func (h *Handler) handoffAgent(p a2a.Handoff) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.Agent != "" {
		ns := p.Namespace
		if ns == "" {
			ns = "kagent"
		}
		if h.handoffs == nil {
			h.handoffs = map[string]string{}
		}
		if len(h.handoffs) > 2000 { // a lab bot: forget rather than grow
			h.handoffs = map[string]string{}
		}
		h.handoffs[p.ContextID] = ns + "/" + p.Agent
	}
	return h.handoffs[p.ContextID]
}

// HandleAction decides a paused run from an Approve or Reject click.
func (h *Handler) HandleAction(ctx context.Context, a Action) {
	if h.now == nil {
		h.now = time.Now
	}
	var p pending
	if json.Unmarshal([]byte(a.Value), &p) != nil || p.TaskID == "" || len(p.ToolIDs) == 0 {
		h.Log.Warn("approval click with an unreadable value", "channel", a.Channel)
		return
	}
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	if !h.Config.canApprove(p.Requester, a.User) {
		h.reply(ctx, a.Channel, thread, fmt.Sprintf("<@%s> can't decide this one. It needs %s.", a.User, h.Config.approverText(p.Requester)), "")
		return
	}
	// Two people can click at once, and Slack can redeliver: decide once.
	if !h.claim("approval/" + a.Channel + "/" + a.MessageTS) {
		return
	}
	approved := a.ActionID == ActionApprove
	verdict := "Rejected"
	if approved {
		verdict = "Approved"
	}
	note := fmt.Sprintf(":%s: %s by <@%s>", map[bool]string{true: "white_check_mark", false: "no_entry_sign"}[approved], verdict, a.User)
	// Drop the buttons first so the decision cannot be made twice.
	if err := h.Slack.UpdateMessage(ctx, a.Channel, a.MessageTS, note, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
	}); err != nil {
		h.Log.Error("update approval message", "channel", a.Channel, "error", err)
	}

	ns, name, err := splitRef(p.Agent)
	if err != nil {
		h.Log.Error("approval click with a bad agent", "agent", p.Agent)
		return
	}
	decisions := make([]a2a.Decision, 0, len(p.ToolIDs))
	for _, id := range p.ToolIDs {
		d := a2a.Decision{ID: id, Approved: approved}
		if !approved {
			d.RejectionReason = "Rejected in Slack by " + a.User
		}
		decisions = append(decisions, d)
	}
	h.Log.Info("approval decision", "agent", p.Agent, "task", p.TaskID, "approved", approved, "by", a.User)
	// The decision runs as the user who started the run: kagent ties a Session
	// to its user, and with perSlackUser that is the requester, not the clicker.
	res, err := h.Respond(ctx, h.userID(p.Requester), a2a.Response{
		Namespace: ns,
		Agent:     name,
		TaskID:    p.TaskID,
		ContextID: p.ContextID,
		MessageID: messageID(a.Channel, a.MessageTS+"/"+verdict),
		Decisions: decisions,
		Metadata:  map[string]any{"trigger": "slack", "slackChannel": a.Channel, "slackUser": a.User},
	})
	if err != nil {
		h.Log.Error("approval response failed", "agent", p.Agent, "error", err)
		msg := fmt.Sprintf(":warning: I couldn't send the decision to `%s`: %s", p.Agent, err)
		if h.Config.UIURL != "" {
			msg += "\nYou can still decide it in the kagent UI: " + h.Config.UIURL
		}
		h.reply(ctx, a.Channel, thread, msg, "")
		return
	}
	// A handed-off run is not the thread's Session: follow-ups still go to
	// the agent the thread belongs to.
	if res.ContextID != "" && !p.Handoff {
		h.remember(a.Channel+"/"+thread, p.Agent, res.ContextID)
	}
	h.present(ctx, a.Channel, thread, p.Agent, p.Requester, res, p.Handoff)
}

// canApprove reports whether clicker may decide a run that requester started.
func (c *Config) canApprove(requester, clicker string) bool {
	if clicker == "" {
		return false
	}
	if clicker == requester && (c.RequesterCanApprove == nil || *c.RequesterCanApprove) {
		return true
	}
	for _, u := range c.Approvers {
		if u == clicker {
			return true
		}
	}
	return false
}

func (c *Config) approverText(requester string) string {
	var who []string
	if c.RequesterCanApprove == nil || *c.RequesterCanApprove {
		who = append(who, fmt.Sprintf("<@%s>, who asked", requester))
	}
	approvers := append([]string(nil), c.Approvers...)
	sort.Strings(approvers)
	for _, u := range approvers {
		who = append(who, "<@"+u+">")
	}
	if len(who) == 0 {
		return "an approver, and none is configured"
	}
	return strings.Join(who, " or ")
}

// compactJSON renders v on one line and leaves <, > and & as they are, for
// escape to handle; json.Marshal would turn them into \u003c and so on.
func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSpace(b.String())
}

// escape neutralises what Slack would treat as markup (mentions, links).
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
