package slackbot

import (
	"context"
	"fmt"
	"strings"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/slack-go/slack"
)

// startOver reports whether a message that continued a Session should be
// sent again as a new one: in identity mode, when kagent says the caller may
// not use that Session. That happens to every thread started before kagent
// moved to trusted-proxy (PR 2d), because the owner changed from the bare
// email to the proxy's principal for it, and to a Session that was deleted.
func (h *Handler) startOver(err error, req a2a.Request) bool {
	return err != nil && req.ContextID != "" && h.Config.UserIDMode == "identity" && a2a.IsNotOwner(err)
}

// earlierConversationNote replaces an approval or question card whose run
// the requester may no longer touch: it was started before a switch of
// identity mode (or, for a webhook's run, before runs had owners), so kagent
// files it under another owner. Nothing can be sent on it; the person has to
// ask again.
const earlierConversationNote = ":information_source: This request belongs to an earlier conversation, so it can't be decided or answered here any more. Ask again."

// orphaned reports whether err is kagent saying, in identity mode, that the
// caller may not use the Session a card's run belongs to (see startOver).
func (h *Handler) orphaned(err error) bool {
	return err != nil && h.Config.UserIDMode == "identity" && a2a.IsNotOwner(err)
}

// closeOrphan replaces the card at ts with earlierConversationNote, instead
// of showing kagent's error.
func (h *Handler) closeOrphan(ctx context.Context, channel, ts, agent, taskID string, err error) {
	h.Log.Info("card belongs to an earlier conversation", "agent", agent, "task_id", taskID, "channel", channel, "error", err)
	if err := h.Slack.UpdateMessage(ctx, channel, ts, earlierConversationNote, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, earlierConversationNote, false, false), nil, nil),
	}); err != nil {
		h.Log.Error("update card", "channel", channel, "error", err)
	}
}

// newSession forgets the person's Session in this thread, tells them in one
// line, and returns req as the opening message of a new Session: no
// contextId, the thread so far in front of their text, and a new messageId,
// because kagent 1.1.0 refuses a known messageId whose content changed.
func (h *Handler) newSession(ctx context.Context, in Inbound, root, agent, text string, req a2a.Request) a2a.Request {
	old := req.ContextID
	h.remember(h.sessionKey(in.Channel, root, in.User), agent, "")
	_, name, _ := splitRef(agent)
	h.ephemeral(ctx, in.Channel, in.User, root, fmt.Sprintf(
		":information_source: I couldn't continue your earlier conversation with `%s`, so I started a new one and gave it this thread so far.", name))
	req.ContextID = ""
	req.MessageID = messageID(in.Channel, in.TS+"/new-session")
	req.Text = h.restartPreface(ctx, in, root) + text
	h.Log.Info("session not usable by this caller, starting a new one", "agent", agent, "channel", in.Channel, "thread", root,
		"old_session_id", old, "message_id", req.MessageID)
	return req
}

// restartPreface is the thread so far, the person's own messages included,
// for a new Session that replaces one they had here. Empty for a message
// that is not in a thread.
func (h *Handler) restartPreface(ctx context.Context, in Inbound, root string) string {
	if in.ThreadTS == "" {
		return ""
	}
	// A retried message carries a suffix on its timestamp; its text is sent
	// after the preface, so leave the original out of it.
	skip, _, _ := strings.Cut(in.TS, "/")
	lines, _, ok := h.threadLines(ctx, in.Channel, root, in.User, skip)
	if !ok || len(lines) == 0 {
		return ""
	}
	return capPreface(lines) + "\n\n"
}
