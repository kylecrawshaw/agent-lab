package slackbot

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// Sizes of an answer in Slack.
const (
	// splitAt is the longest single message the bot posts; a longer answer
	// is split at paragraph boundaries.
	splitAt = 3500
	// uploadAt is the longest answer posted as messages; past it the full
	// answer is attached as a Markdown file, with its start shown inline.
	uploadAt = 12000
	// maxInFile and maxInFiles bound the files a user sends to an agent.
	maxInFile  = 10 << 20
	maxInFiles = 5
)

// InFile is a file shared with a message to the bot.
type InFile struct {
	Name      string
	MediaType string
	URL       string // url_private_download
	Size      int
}

// inTypes are the file types the kagent UI lets people attach; the bot
// passes on the same ones.
var inTypes = map[string]string{
	"md": "text/markdown", "markdown": "text/markdown", "csv": "text/csv", "json": "application/json",
	"xml": "application/xml", "yaml": "application/yaml", "yml": "application/yaml", "txt": "text/plain",
	"html": "text/html", "htm": "text/html", "png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg",
	"gif": "image/gif", "webp": "image/webp", "pdf": "application/pdf",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

// mediaTypeOf picks a file's type: the one Slack reports when it is
// accepted, else the extension's. Empty means the type is not accepted.
func mediaTypeOf(f InFile) string {
	reported := strings.ToLower(strings.TrimSpace(strings.SplitN(f.MediaType, ";", 2)[0]))
	for _, t := range inTypes {
		if t == reported {
			return t
		}
	}
	return inTypes[strings.TrimPrefix(strings.ToLower(path.Ext(f.Name)), ".")]
}

// fileParts downloads the files shared with a message and returns them as
// A2A parts, and a note for the person about any file that was left out.
func (h *Handler) fileParts(ctx context.Context, files []InFile) ([]*a2atypes.Part, string) {
	var parts []*a2atypes.Part
	var skipped []string
	for i, f := range files {
		mt := mediaTypeOf(f)
		switch {
		case i >= maxInFiles:
			skipped = append(skipped, f.Name+" (too many files)")
			continue
		case mt == "":
			skipped = append(skipped, f.Name+" (type not supported)")
			continue
		case f.Size > maxInFile:
			skipped = append(skipped, f.Name+" (over 10 MB)")
			continue
		}
		data, err := h.Slack.Download(ctx, f.URL, maxInFile)
		if err != nil {
			h.Log.Error("download file", "name", f.Name, "error", err)
			skipped = append(skipped, f.Name+" (couldn't download)")
			continue
		}
		parts = append(parts, a2a.FilePart(f.Name, mt, data))
	}
	if len(skipped) == 0 {
		return parts, ""
	}
	return parts, "I left out " + strings.Join(skipped, ", ") + "."
}

// postAnswer posts an agent's answer: split when long, attached as a file
// when very long, with any files the agent returned uploaded or linked.
// The last message carries turn, when set.
func (h *Handler) postAnswer(ctx context.Context, channel, thread, agent string, res *a2a.Result, turn *Turn) {
	_, name, _ := splitRef(agent)
	text := h.format(agent, res)
	var links []string
	for _, f := range res.Files {
		if f.URL != "" {
			label := f.Name
			if label == "" {
				label = f.URL
			}
			links = append(links, fmt.Sprintf("• <%s|%s>", f.URL, escape(label)))
		}
	}
	if len(links) > 0 {
		text += "\n" + strings.Join(links, "\n")
	}
	var full string
	if len([]rune(text)) > uploadAt {
		full = res.Text
		text = clip(text, splitAt-80) + "\n_(The full answer is attached as a file.)_"
	}
	chunks := splitMessage(text, splitAt)
	for i, c := range chunks {
		var err error
		if i == len(chunks)-1 && turn != nil {
			err = h.Slack.ReplyTurn(ctx, channel, thread, c, name, *turn)
		} else {
			err = h.Slack.Reply(ctx, channel, thread, c, name)
		}
		if err != nil {
			h.Log.Error("post reply", "channel", channel, "error", err)
		}
	}
	if full != "" {
		if err := h.Slack.UploadFile(ctx, channel, thread, name+"-answer.md", []byte(full)); err != nil {
			h.Log.Error("upload answer", "channel", channel, "error", err)
		}
	}
	for i, f := range res.Files {
		if len(f.Bytes) == 0 {
			continue
		}
		fn := f.Name
		if fn == "" {
			fn = fmt.Sprintf("%s-file-%d", name, i+1)
		}
		if err := h.Slack.UploadFile(ctx, channel, thread, fn, f.Bytes); err != nil {
			h.Log.Error("upload file", "channel", channel, "name", fn, "error", err)
		}
	}
}

// splitMessage cuts text into messages of at most n characters, at blank
// lines where it can, and closes and reopens a code block cut in two.
func splitMessage(text string, n int) []string {
	if len([]rune(text)) <= n {
		return []string{text}
	}
	var out []string
	var cur strings.Builder
	inCode := false
	flush := func() {
		s := strings.TrimRight(cur.String(), "\n")
		if inCode {
			s += "\n```"
		}
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
		cur.Reset()
		if inCode {
			cur.WriteString("```\n")
		}
	}
	for _, para := range strings.SplitAfter(text, "\n") {
		for len([]rune(para)) > n-8 { // a single line longer than a message
			r := []rune(para)
			if cur.Len() > 0 {
				flush()
			}
			cur.WriteString(string(r[:n-8]))
			flush()
			para = string(r[n-8:])
		}
		if len([]rune(cur.String()))+len([]rune(para)) > n-8 {
			flush()
		}
		cur.WriteString(para)
		if strings.Count(para, "```")%2 == 1 {
			inCode = !inCode
		}
	}
	if strings.TrimSpace(cur.String()) != "" && cur.String() != "```\n" {
		inCode = false
		out = append(out, strings.TrimRight(cur.String(), "\n"))
	}
	return out
}

// resetWords start a fresh kagent Session in the thread.
var resetWords = map[string]bool{"new": true, "reset": true, "start over": true, "new session": true}

func isReset(text string) bool {
	return resetWords[strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!"))]
}

// reset makes the thread's next message from user start a new kagent Session
// with the same agent, and tags the thread so a restart keeps it that way. In
// identity mode only user's own Session is reset.
func (h *Handler) reset(ctx context.Context, channel, thread, user string, known *thread) {
	if h.now == nil {
		h.now = time.Now
	}
	agent := h.Config.DefaultAgent
	if known != nil {
		agent = known.agent
	}
	if ch, ok := h.Config.Channels[channel]; ok && known == nil {
		agent = ch
	}
	h.remember(h.sessionKey(channel, thread, user), agent, "")
	_, name, _ := splitRef(agent)
	msg := fmt.Sprintf(":sparkles: Starting fresh with `%s`. Your next message here starts a new conversation.", name)
	if err := h.Slack.ReplyTurn(ctx, channel, thread, msg, "", Turn{Agent: agent, User: h.tagUser(user)}); err != nil {
		h.Log.Error("post reply", "channel", channel, "error", err)
	}
}

// ActionPickAgent is the action ID of the /agents menu.
const ActionPickAgent = "agent_pick"

// AgentMenu is the /agents reply: a menu of every agent the bot routes to.
func (h *Handler) AgentMenu() []slack.Block {
	seen := map[string]bool{}
	var opts []*slack.OptionBlockObject
	add := func(agent, label string) {
		if seen[agent] || len(opts) == maxSelectChoices {
			return
		}
		seen[agent] = true
		opts = append(opts, slack.NewOptionBlockObject(agent, slack.NewTextBlockObject(slack.PlainTextType, clip(label, maxOptionText), false, false), nil))
	}
	_, def, _ := splitRef(h.Config.DefaultAgent)
	add(h.Config.DefaultAgent, def+" (default)")
	for _, alias := range h.Config.aliasNames() {
		agent := h.Config.Aliases[alias]
		_, name, _ := splitRef(agent)
		add(agent, name+" ("+alias+":)")
	}
	menu := slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, slack.NewTextBlockObject(slack.PlainTextType, "Choose an agent", false, false), ActionPickAgent, opts...)
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, "Who do you want to talk to? I'll start a thread with that agent.", false, false), nil, slack.NewAccessory(menu)),
	}
}

// StartWith starts a thread with a chosen agent: a message to reply under,
// tagged so the thread stays with that agent.
func (h *Handler) StartWith(ctx context.Context, channel, user, agent string) {
	if h.now == nil {
		h.now = time.Now
	}
	if _, _, err := splitRef(agent); err != nil {
		return
	}
	known := false
	for _, a := range h.Config.Aliases {
		known = known || a == agent
	}
	if !known && agent != h.Config.DefaultAgent {
		return // only agents the bot routes to
	}
	_, name, _ := splitRef(agent)
	text := fmt.Sprintf("<@%s> is talking to `%s`. Reply in this thread to ask it anything.", user, name)
	ts, err := h.Slack.PostTurn(ctx, channel, text, Turn{Agent: agent, User: h.tagUser(user)})
	if err != nil {
		h.Log.Error("start thread", "channel", channel, "error", err)
		return
	}
	h.remember(h.sessionKey(channel, ts, user), agent, "")
}

// Follower watches a task someone else started (normally (*a2a.Client).Follow).
type Follower func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error)

// WatchUnowned follows a run a webhook or an Event started, and posts its
// approval or question to the fallback channel when it pauses (see
// PresentUnowned). It returns at once; the watch runs in the background.
func (h *Handler) WatchUnowned(ctx context.Context, agent, taskID string) error {
	if h.now == nil {
		h.now = time.Now
	}
	ns, name, err := splitRef(agent)
	if err != nil {
		return err
	}
	if h.Follow == nil || taskID == "" {
		return fmt.Errorf("nothing to watch")
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		res, err := h.Follow(ctx, h.userID(""), ns, name, taskID)
		if err != nil {
			h.Log.Error("watch unowned run", "agent", agent, "task", taskID, "error", err)
			return
		}
		if res.State == "TASK_STATE_INPUT_REQUIRED" || len(res.Paused) > 0 {
			h.PresentUnowned(ctx, agent, res)
		}
	}()
	return nil
}
