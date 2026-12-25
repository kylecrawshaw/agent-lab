package slackbot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// Inbound is a Slack message the bot was asked to handle, already flattened
// from an app_mention or message event.
type Inbound struct {
	Channel     string
	ChannelType string // "im" for direct messages
	User        string
	Text        string
	TS          string
	ThreadTS    string
	// Mention is true for app_mention events.
	Mention bool
	// Files are the files shared with the message.
	Files []InFile
}

// Slack is the part of the Slack Web API the handler uses.
type Slack interface {
	// Reply posts in a thread. A non-empty as is shown as the sender's name
	// in place of the bot's own (needs the chat:write.customize scope).
	Reply(ctx context.Context, channel, threadTS, text, as string) error
	// SetTitle names a thread in the app's assistant pane and its history.
	// It only works there, so callers treat an error as "not such a thread".
	SetTitle(ctx context.Context, channel, threadTS, title string) error
	// SetStatus shows a working indicator under a thread, in a DM or a
	// channel; an empty status clears it. loading, when set, is a list of
	// lines Slack rotates through while the status shows.
	SetStatus(ctx context.Context, channel, threadTS, status string, loading []string) error
	React(ctx context.Context, channel, ts, emoji string, add bool) error
	// ReplyBlocks posts a Block Kit message in a thread (top level when
	// threadTS is empty) and returns its ts; text is the fallback shown in
	// notifications.
	ReplyBlocks(ctx context.Context, channel, threadTS, text, as string, blocks []slack.Block) (string, error)
	// Ephemeral posts a message that only user can see.
	Ephemeral(ctx context.Context, channel, user, threadTS, text string) error
	// EphemeralBlocks posts a Block Kit message that only user can see.
	EphemeralBlocks(ctx context.Context, channel, user, threadTS, text string, blocks []slack.Block) error
	// UserEmail reads the email on a person's Slack profile (users:read.email).
	UserEmail(ctx context.Context, user string) (string, error)
	// UpdateMessage replaces a message the bot posted.
	UpdateMessage(ctx context.Context, channel, ts, text string, blocks []slack.Block) error
	// ReplyTurn posts an agent's answer in a thread, tagged with Slack message
	// metadata that names the agent and kagent Session, so the thread can be
	// picked up again after a restart.
	ReplyTurn(ctx context.Context, channel, threadTS, text, as string, turn Turn) error
	// ThreadTurn finds the newest Turn tag in a thread for user; an empty
	// user takes the newest tag of anyone. ok is false when there is none.
	// tagged reports, separately, whether the thread has any tag at all.
	ThreadTurn(ctx context.Context, channel, threadTS, user string) (turn Turn, ok, tagged bool, err error)
	// ThreadText reads up to the last 30 messages of a thread, oldest first.
	ThreadText(ctx context.Context, channel, threadTS string) ([]ThreadMessage, error)
	// StartStream starts a streaming message in a thread with the given
	// chunks and returns its ts; AppendStream adds chunks and StopStream ends
	// it. recipient is the user the run is for (Slack needs it in channels).
	StartStream(ctx context.Context, channel, threadTS, recipient string, chunks []slack.StreamChunk) (string, error)
	AppendStream(ctx context.Context, channel, ts string, chunks []slack.StreamChunk) error
	StopStream(ctx context.Context, channel, ts string, chunks []slack.StreamChunk) error
	// DeleteMessage removes a message the bot posted.
	DeleteMessage(ctx context.Context, channel, ts string) error
	// PostTurn posts a top-level message tagged with turn and returns its ts.
	PostTurn(ctx context.Context, channel, text string, turn Turn) (string, error)
	// UploadFile attaches a file in a thread.
	UploadFile(ctx context.Context, channel, threadTS, name string, data []byte) error
	// Download reads a file shared in Slack, up to limit bytes.
	Download(ctx context.Context, url string, limit int) ([]byte, error)
	// GroupMembers lists the user IDs in a Slack user group.
	GroupMembers(ctx context.Context, group string) ([]string, error)
	// OpenView opens a modal for the click that carried triggerID.
	OpenView(ctx context.Context, triggerID string, view slack.ModalViewRequest) error
}

// Turn is the metadata on each answer the bot posts: which agent answered
// and which kagent Session (A2A contextId) the thread continues. In identity
// mode each person in a thread has their own Session, and User says whose
// it is; in the other modes User is empty.
type Turn struct {
	Agent     string `json:"agent"`
	ContextID string `json:"context_id"`
	User      string `json:"user,omitempty"`
}

// TurnEventType is the Slack message metadata event type of a Turn.
const TurnEventType = "agentlab_turn"

// Sender delivers one A2A message (normally (*a2a.Client).Send).
type Sender func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error)

// Responder answers a run that paused for tool approval (normally (*a2a.Client).Respond).
type Responder func(ctx context.Context, userID string, req a2a.Response) (*a2a.Result, error)

// TaskReader reads a task from its Agent (normally (*a2a.Client).Task).
type TaskReader func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error)

type thread struct {
	agent     string
	contextID string
	seen      time.Time
}

// Handler routes Slack messages to Agents and posts their answers.
type Handler struct {
	Config  *Config
	Slack   Slack
	Send    Sender
	Respond Responder
	// Answer answers an ask_user pause. Nil leaves questions to the kagent UI.
	Answer Answerer
	// Stream, RespondStream and AnswerStream follow a run live (tool steps,
	// a Stop button). Each one that is nil falls back to the call above it.
	Stream        Streamer
	RespondStream ResponseStreamer
	AnswerStream  AnswerStreamer
	// Cancel stops a run. Nil turns the Stop controls off.
	Cancel Canceler
	// Follow watches runs that webhooks and Events start. Nil turns
	// WatchUnowned off.
	Follow Follower
	// Waits keeps pending approvals on disk so their reminders and timeouts
	// survive a restart. Nil keeps them in memory only.
	Waits *WaitStore
	// Task lets the bot show approval buttons for a Session that the agent it
	// asked started on another Agent. Nil leaves those to the agent's reply.
	Task TaskReader
	// Identity is the access broker in identity mode: a person who is not
	// signed in gets a Sign in button and their message waits in Held. Nil
	// outside identity mode.
	Identity Identity
	// Held keeps the messages that wait for a sign-in. Nil keeps them in memory.
	Held      *HeldStore
	BotUserID string
	Log       *slog.Logger

	mu      sync.Mutex
	threads map[string]*thread
	// handoffs maps a handed-off Session to its Agent, for a later turn that
	// continues it by id alone.
	handoffs map[string]string
	handled  map[string]time.Time
	// waiting holds the reminder and timeout timers of each pending approval,
	// by channel/ts of its message. A restart loses them; the buttons still work.
	waiting map[string]*waiter
	// questions holds the single free-text question each thread waits on, so
	// a typed reply can answer it. A restart forgets them; the form still works.
	questions map[string]pendingQuestion
	// active is the run each thread is working on, by channel/thread.
	active map[string]*activeTurn
	// personRuns are the runs (turns and resumed runs) of each person in
	// flight, by Slack user, for the Connect offer (startPersonRun).
	personRuns map[string]map[*personRun]bool
	// noTurn remembers threads (by session key) that had no Turn tag, so an
	// unrelated channel thread is looked up at most once in a while.
	noTurn map[string]noTurn
	// statusErrs remembers the Slack errors already logged for status and
	// title calls, so each one is reported once at Warn and not per message.
	statusErrs map[string]bool
	now        func() time.Time
}

var mentionRe = regexp.MustCompile(`<@[A-Z0-9]+>`)

// Handle processes one message. It is safe to call concurrently.
func (h *Handler) Handle(ctx context.Context, in Inbound) {
	if h.now == nil {
		h.now = time.Now
	}
	root := in.ThreadTS
	if root == "" {
		root = in.TS
	}
	key := in.Channel + "/" + root
	known := h.thread(h.sessionKey(in.Channel, root, in.User))
	tagged := false
	if known == nil && in.ThreadTS != "" {
		known, tagged = h.recover(ctx, in.Channel, in.ThreadTS, in.User)
	}

	// In channels, answer @mentions and follow-ups in threads the bot is
	// already part of (in identity mode, for anyone in the thread). In DMs,
	// answer everything.
	if !in.Mention && in.ChannelType != "im" && known == nil && !h.participating(in.Channel, root, tagged) {
		return
	}
	if !in.Mention && h.BotUserID != "" && strings.Contains(in.Text, "<@"+h.BotUserID+">") {
		return // the app_mention event for this message handles it
	}
	// Slack can deliver one message twice, and sends a channel @mention as
	// both app_mention and message, in either order. Claim it only now: an
	// event ignored above must not use up the claim its twin needs.
	if !h.claim(in.Channel + "/" + in.TS) {
		return
	}

	text := strings.TrimSpace(mentionRe.ReplaceAllString(in.Text, ""))
	// The run in this thread waits on one free-text question: this reply
	// is the answer, not a new turn.
	if h.typedAnswer(ctx, in, h.sessionKey(in.Channel, root, in.User), text) {
		return
	}
	if isStop(text) && h.busy(key) {
		h.Stop(ctx, in.Channel, root, in.User)
		return
	}
	if isReset(text) && len(in.Files) == 0 {
		h.reset(ctx, in.Channel, root, in.User, known)
		return
	}
	h.process(ctx, in, text, known)
}

// busy reports whether a run is going in the thread.
func (h *Handler) busy(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.active[key]
	return ok
}

// process routes one message and runs it, or queues it behind the run the
// thread is already working on. Queued messages run in order afterwards.
func (h *Handler) process(ctx context.Context, in Inbound, raw string, known *thread) {
	root := in.ThreadTS
	if root == "" {
		root = in.TS
	}
	key := in.Channel + "/" + root
	agent, text := h.route(in.Channel, raw, h.routeBy(ctx, in, root, known))
	if text == "" && len(in.Files) > 0 {
		text = "(See the attached files.)"
	}
	if text == "" || strings.EqualFold(text, "help") {
		h.reply(ctx, in.Channel, root, h.help(), "")
		return
	}
	// In identity mode nobody reaches an agent without a sign-in; the
	// message waits for it instead.
	if !h.gate(ctx, in, root, heldRecord{Text: raw, Kind: heldMessage}, retryValue{Agent: agent, Text: text, User: in.User, TS: in.TS}) {
		return
	}
	if !h.begin(key, agent, in.User, &in, raw) {
		h.react(ctx, in, "hourglass_flowing_sand", true)
		return
	}
	h.turn(ctx, in, root, agent, text, known)
	for _, q := range h.end(key) {
		h.react(ctx, q.in, "hourglass_flowing_sand", false)
		h.process(ctx, q.in, q.text, h.thread(h.sessionKey(q.in.Channel, root, q.in.User)))
	}
}

// turn sends one message to its agent and posts what comes back.
func (h *Handler) turn(ctx context.Context, in Inbound, root, agent, text string, known *thread) {
	key := h.sessionKey(in.Channel, root, in.User)
	started := h.now()
	finish := h.startPersonRun(in.User)
	defer finish()
	h.react(ctx, in, "eyes", true)
	req := a2a.Request{
		Text:      h.joinPreface(ctx, in, root, known) + text,
		MessageID: messageID(in.Channel, in.TS),
		Metadata:  map[string]any{"trigger": "slack", "slackChannel": in.Channel, "slackUser": in.User},
		Wait:      true,
		HITL:      true,
	}
	req.Namespace, req.Agent, _ = splitRef(agent)
	if known != nil && known.agent == agent {
		req.ContextID = known.contextID
	}
	if len(in.Files) > 0 {
		parts, note := h.fileParts(ctx, in.Files)
		req.Parts = parts
		if note != "" {
			if err := h.Slack.Ephemeral(ctx, in.Channel, in.User, root, note); err != nil {
				h.Log.Debug("post ephemeral", "error", err)
			}
		}
	}
	// Name the thread after the agent when it starts and when an alias hands
	// it to another agent. Only assistant-pane threads, which are DMs, have a title.
	if in.ChannelType == "im" && (known == nil || known.agent != agent) {
		if err := h.Slack.SetTitle(ctx, in.Channel, root, threadTitle(req.Agent, text)); err != nil {
			h.slackWarn("thread title", in.Channel, err)
		}
	}
	h.Log.Info("slack message", "agent", agent, "channel", in.Channel, "thread", root, "continuing", req.ContextID != "", "message_id", req.MessageID)

	// Show that the agent is working, in DMs and channel threads alike, and
	// clear it once the reply (or the error) is posted.
	done := h.working(ctx, in.Channel, root, req.Agent)
	defer done()

	call := func(req a2a.Request) (*a2a.Result, string, error) {
		if h.Stream != nil {
			return h.follow(ctx, in.Channel, root, agent, in.User, func(obs a2a.Observer) (*a2a.Result, error) {
				return h.Stream(ctx, h.userID(in.User), req, obs)
			})
		}
		res, err := h.Send(ctx, h.userID(in.User), req)
		return res, "", err
	}
	res, stopped, err := call(req)
	if h.startOver(err, req) {
		req = h.newSession(ctx, in, root, agent, text, req)
		res, stopped, err = call(req)
	}
	h.react(ctx, in, "eyes", false)
	if err != nil {
		h.Log.Error("agent call failed", "agent", agent, "error", err)
		h.react(ctx, in, "x", true)
		h.postError(ctx, in.Channel, root, fmt.Sprintf(":warning: I couldn't reach `%s`: %s", agent, err), retryValue{Agent: agent, Text: text, User: in.User, TS: in.TS})
		return
	}
	if res.ContextID != "" {
		h.remember(key, agent, res.ContextID)
	}
	if stopped != "" {
		h.reply(ctx, in.Channel, root, stoppedNote(stopped), "")
		return
	}
	h.react(ctx, in, "white_check_mark", true)
	h.present(ctx, in.Channel, root, agent, in.User, res, false)
	// Step 3: offer Connect for any vendor the run needed but did not have.
	h.offerConnect(ctx, in, root, agent, text, started, finish)
}

// route picks the agent: an existing thread keeps its agent, then an
// "alias:" prefix, then the channel rule, then the default.
func (h *Handler) route(channel, text string, known *thread) (string, string) {
	if prefix, rest, ok := strings.Cut(text, ":"); ok && !strings.ContainsAny(prefix, " \t\n") {
		if agent, ok := h.Config.Aliases[strings.ToLower(prefix)]; ok {
			return agent, strings.TrimSpace(rest)
		}
	}
	if known != nil {
		return known.agent, text
	}
	if agent, ok := h.Config.Channels[channel]; ok {
		return agent, text
	}
	return h.Config.DefaultAgent, text
}

func (h *Handler) format(agent string, res *a2a.Result) string {
	if res.State == "TASK_STATE_AUTH_REQUIRED" && res.Elicitation != nil {
		_, name, _ := splitRef(agent)
		return h.elicitationText(res.Elicitation) + "\n_— " + name + "_"
	}
	body := toMrkdwn(strings.TrimSpace(res.Text))
	switch res.State {
	case "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED":
		// A pause the bot cannot show as buttons or a form. The text is the
		// pause's own description (its questions, or the tools it waits on).
		note := "The agent is waiting for your input"
		if res.State == "TASK_STATE_AUTH_REQUIRED" {
			note = "The agent is waiting for a sign-in"
		}
		if h.Config.UIURL != "" {
			note += ". You can answer it in the kagent UI: " + h.Config.UIURL
		}
		body = strings.TrimSpace(body + "\n\n:raised_hand: " + note + ".")
	case "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_CANCELED":
		body = strings.TrimSpace(fmt.Sprintf(":warning: The run ended as %s.\n%s", strings.ToLower(strings.TrimPrefix(res.State, "TASK_STATE_")), body))
	}
	if body == "" {
		body = "_(no answer)_"
	}
	_, name, _ := splitRef(agent)
	return body + "\n_— " + name + "_"
}

// elicitationText shows a kagent 1.1.0 URL elicitation: an MCP server needs
// the person to open a link, usually to sign in. It is built from the typed
// fields alone, so the link appears once and the server is the name kagent
// has it configured under, never one the server chose. The bot has no button
// that tells kagent the person finished; a message in the thread that is not
// a decision declines the request, and kagent gives the model its text as the
// reason.
func (h *Handler) elicitationText(e *a2a.Elicitation) string {
	var b strings.Builder
	fmt.Fprintf(&b, ":key: `%s` asks you to open a link to continue: %s\n\n", escape(e.Server), slackLink(e.URL, ""))
	b.WriteString(":raised_hand: The agent is waiting for that sign-in.")
	if h.Config.UIURL != "" {
		b.WriteString(" When you are done, continue the run in the kagent UI: " + h.Config.UIURL + ".")
	}
	b.WriteString(" A reply in this thread declines the request instead, and the agent gets your reply as the reason.")
	return b.String()
}

func (h *Handler) help() string {
	var b strings.Builder
	b.WriteString("Ask me anything and I'll pass it to the right agent. Type `new` in a thread to start over, `stop` to stop a run, or use `/agents` to pick one.\n")
	b.WriteString("Start with a name to pick one, like `finance: what's the hotel limit in NYC?`\n")
	for _, a := range h.Config.aliasNames() {
		fmt.Fprintf(&b, "• `%s:` → %s\n", a, h.Config.Aliases[a])
	}
	fmt.Fprintf(&b, "Anything else goes to %s. Reply in the thread to keep the conversation going.", h.Config.DefaultAgent)
	if h.Identity != nil {
		b.WriteString("\nThe agents answer as you, with your own access: `/agents connections` shows your sign-in and the accounts you connected, `/agents connect linear` connects one, and `/agents signout` signs you out.")
	}
	return b.String()
}

// userID is who a call for slackUser runs as. In identity mode it is the bare
// Slack user ID, which the a2a client's credentials hook turns into the
// person's email and bearer token, and a run with no Slack user (one a
// webhook or an Event started) is the empty subject, which the hook sends
// as the bot's ServiceAccount, the owner of the bridge's runs. In the other
// modes a run with no Slack user runs as Config.UserID.
func (h *Handler) userID(slackUser string) string {
	switch {
	case slackUser == "" && h.Config.UserIDMode == "identity":
		return ""
	case slackUser == "":
	case h.Config.UserIDMode == "perSlackUser":
		return "slack:" + slackUser
	case h.Config.UserIDMode == "identity":
		return slackUser
	}
	return h.Config.UserID
}

func (h *Handler) reply(ctx context.Context, channel, threadTS, text, as string) {
	if err := h.Slack.Reply(ctx, channel, threadTS, text, as); err != nil {
		h.Log.Error("post reply", "channel", channel, "error", err)
	}
}

// statusText is what Slack shows after the app's name while an agent works.
const statusText = "is working on it..."

// working shows a working status in the thread and returns the function that
// clears it. The rotating lines name the agent, so a long run reads as alive.
func (h *Handler) working(ctx context.Context, channel, thread, agent string, lines ...string) func() {
	if len(lines) == 0 {
		lines = h.Config.loadingFor(agent)
	}
	h.setStatus(ctx, channel, thread, statusText, lines)
	return func() { h.setStatus(context.WithoutCancel(ctx), channel, thread, "", nil) }
}

func (h *Handler) setStatus(ctx context.Context, channel, threadTS, status string, loading []string) {
	if err := h.Slack.SetStatus(ctx, channel, threadTS, status, loading); err != nil {
		h.slackWarn("thread status", channel, err)
	}
}

// slackWarn logs a failed status or title call. The first failure with a
// given Slack error is a Warn, because it usually means a missing scope or an
// app made from an older manifest; repeats are Debug.
func (h *Handler) slackWarn(what, channel string, err error) {
	h.mu.Lock()
	if h.statusErrs == nil {
		h.statusErrs = map[string]bool{}
	}
	key := what + ": " + err.Error()
	seen := h.statusErrs[key]
	h.statusErrs[key] = true
	h.mu.Unlock()
	if seen {
		h.Log.Debug(what, "channel", channel, "error", err)
		return
	}
	h.Log.Warn(what+" failed; Slack will show no working indicator until this is fixed", "channel", channel, "error", err)
}

func (h *Handler) react(ctx context.Context, in Inbound, emoji string, add bool) {
	if err := h.Slack.React(ctx, in.Channel, in.TS, emoji, add); err != nil {
		h.Log.Debug("reaction", "emoji", emoji, "error", err)
	}
}

func (h *Handler) claim(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.handled == nil {
		h.handled = map[string]time.Time{}
	}
	now := h.now()
	for k, t := range h.handled {
		if now.Sub(t) > 10*time.Minute {
			delete(h.handled, k)
		}
	}
	if _, dup := h.handled[id]; dup {
		return false
	}
	h.handled[id] = now
	return true
}

func (h *Handler) thread(key string) *thread {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.threads[key]
	if !ok || h.now().Sub(t.seen) > h.Config.threadTTL {
		return nil
	}
	cp := *t
	return &cp
}

// noTurn is a thread lookup that found no Turn tag for the person, and
// whether the thread had anyone's tag.
type noTurn struct {
	at     time.Time
	tagged bool
}

// recover picks a thread up again from the Turn tag on the bot's last answer
// in it for user (in identity mode; anyone's otherwise), after a restart or
// past threadTTL. Threads without a tag are remembered for a while, so
// chatter in other threads costs one lookup. tagged reports whether the
// thread has any Turn tag, so the bot knows it is part of it.
func (h *Handler) recover(ctx context.Context, channel, threadTS, user string) (known *thread, tagged bool) {
	key := h.sessionKey(channel, threadTS, user)
	h.mu.Lock()
	if h.noTurn == nil {
		h.noTurn = map[string]noTurn{}
	}
	if t, ok := h.noTurn[key]; ok && h.now().Sub(t.at) < 10*time.Minute {
		h.mu.Unlock()
		return nil, t.tagged
	}
	h.mu.Unlock()
	turn, ok, tagged, err := h.Slack.ThreadTurn(ctx, channel, threadTS, h.tagUser(user))
	if err != nil {
		h.slackWarn("thread history", channel, err)
	}
	if err != nil || !ok || turn.Agent == "" {
		h.mu.Lock()
		if len(h.noTurn) > 5000 {
			h.noTurn = map[string]noTurn{}
		}
		h.noTurn[key] = noTurn{at: h.now(), tagged: tagged}
		h.mu.Unlock()
		return nil, tagged
	}
	if _, _, err := splitRef(turn.Agent); err != nil {
		return nil, true
	}
	h.Log.Info("thread picked up from its history", "channel", channel, "thread", threadTS, "agent", turn.Agent, "session_id", turn.ContextID)
	h.remember(key, turn.Agent, turn.ContextID)
	return &thread{agent: turn.Agent, contextID: turn.ContextID, seen: h.now()}, true
}

// sessionKey names the kagent Session a person has in a thread. In identity
// mode each person in a thread has their own (kagent lets only a Session's
// owner continue it); otherwise the thread has one. The busy key, which
// keeps a thread to one run at a time, stays channel/root either way.
func (h *Handler) sessionKey(channel, root, user string) string {
	if h.Config.UserIDMode == "identity" {
		return channel + "/" + root + "/" + user
	}
	return channel + "/" + root
}

// tagUser is the user written into a Turn tag: the person in identity mode,
// nobody otherwise, so tags in the other modes stay as they were.
func (h *Handler) tagUser(user string) string {
	if h.Config.UserIDMode == "identity" {
		return user
	}
	return ""
}

// participating reports whether the bot is part of a thread through someone
// else's Session, so a reply without a mention is answered. Only identity
// mode has more than one Session per thread.
func (h *Handler) participating(channel, root string, tagged bool) bool {
	if h.Config.UserIDMode != "identity" {
		return false
	}
	if tagged {
		return true
	}
	prefix := channel + "/" + root + "/"
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, t := range h.threads {
		if strings.HasPrefix(k, prefix) && h.now().Sub(t.seen) <= h.Config.threadTTL {
			return true
		}
	}
	return false
}

// runAs is who a call on requester's run is made as: the requester, and for
// a run that the thread's agent handed to another Agent (invoke_agent) it
// depends on who owns the child Session. The concierge's kagent-agents
// server passes the person's token through the proxy. With
// identity.tokenOnly (LAB_IDENTITY=locked, kagent in trusted-proxy) kagent
// takes the owner from that token, so the child is the requester's. In demo
// mode kagent is insecure and reads only X-User-Id, which the runtime does
// not send, so the child belongs to the shared user, and the bot reads and
// decides it as that user.
func (h *Handler) runAs(requester string, handoff bool) string {
	if handoff && h.Config.UserIDMode == "identity" && !h.Config.Identity.TokenOnly {
		return h.Config.UserID
	}
	return h.userID(requester)
}

// routeBy is the thread whose agent a message goes to. That is the person's
// own Session when they have one. In identity mode a newcomer to a thread
// that others use has none, so their message goes to the agent the thread
// is with (the newest Session of anyone, in memory or from the thread's
// tags), in a Session of their own: the contextID is left empty.
func (h *Handler) routeBy(ctx context.Context, in Inbound, root string, known *thread) *thread {
	if known != nil || h.Config.UserIDMode != "identity" || in.ThreadTS == "" {
		return known
	}
	prefix := in.Channel + "/" + root + "/"
	var newest *thread
	h.mu.Lock()
	for k, t := range h.threads {
		if strings.HasPrefix(k, prefix) && h.now().Sub(t.seen) <= h.Config.threadTTL && (newest == nil || t.seen.After(newest.seen)) {
			newest = t
		}
	}
	h.mu.Unlock()
	if newest != nil {
		return &thread{agent: newest.agent, seen: newest.seen}
	}
	turn, ok, _, err := h.Slack.ThreadTurn(ctx, in.Channel, root, "")
	if err != nil {
		h.slackWarn("thread history", in.Channel, err)
		return nil
	}
	if !ok || turn.Agent == "" {
		return nil
	}
	if _, _, err := splitRef(turn.Agent); err != nil {
		return nil
	}
	return &thread{agent: turn.Agent}
}

func (h *Handler) remember(key, agent, contextID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.threads == nil {
		h.threads = map[string]*thread{}
	}
	h.threads[key] = &thread{agent: agent, contextID: contextID, seen: h.now()}
}

// threadTitle is "agent: start of the question", cut to fit a history list.
func threadTitle(agent, text string) string {
	const max = 60
	q := []rune(strings.Join(strings.Fields(text), " "))
	if len(q) > max {
		q = append(q[:max-1], '…')
	}
	return agent + ": " + string(q)
}

// messageID makes Slack's retries idempotent in kagent.
func messageID(channel, ts string) string {
	sum := sha256.Sum256([]byte(channel + "/" + ts))
	return "slack-" + hex.EncodeToString(sum[:])[:32]
}

var (
	boldRe    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	headingRe = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)
	linkRe    = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
)

// toMrkdwn converts the common Markdown an LLM writes into Slack mrkdwn.
func toMrkdwn(s string) string {
	s = headingRe.ReplaceAllString(s, "*$1*")
	s = boldRe.ReplaceAllString(s, "*$1*")
	s = linkRe.ReplaceAllString(s, "<$2|$1>")
	return s
}
