package slackbot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
)

// Identity is the access broker, as the handler uses it in identity mode
// (normally an identity.Client bound to the Slack workspace).
type Identity interface {
	// Token returns the person's current token, or identity.ErrNotSignedIn.
	Token(ctx context.Context, slackUser string) (identity.Token, error)
	// SignInLink returns a single-use sign-in link for the person. ref comes
	// back in the signed_in event; empty means nothing waits on the sign-in.
	SignInLink(ctx context.Context, slackUser, email, ref string) (string, error)
}

// IdentityEvent is what the access broker posts to POST /identity/events.
// Events are hints: the bot acts on one only after the broker confirms it
// through the authenticated API, so a forged event costs one lookup.
type IdentityEvent struct {
	Type      string `json:"type"`
	SlackTeam string `json:"slackTeam"`
	SlackUser string `json:"slackUser"`
	Ref       string `json:"ref,omitempty"`
	// Vendor is set on vendor_connected (step 3).
	Vendor string `json:"vendor,omitempty"`
}

// EventSignedIn is sent by the broker after a person finished signing in.
const EventSignedIn = "signed_in"

// ActionSignIn is the action ID of the Sign in URL button. Slack opens the
// link itself; the click is acknowledged and otherwise ignored.
const ActionSignIn = "identity_signin"

// signInName is the company the sign-in is for, as people see it.
const signInName = "Acme"

// held returns the store for messages waiting on a sign-in, in memory unless
// the binary opened one on disk.
func (h *Handler) held() *HeldStore {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Held == nil {
		h.Held, _ = OpenHeldStore("")
	}
	return h.Held
}

// gate lets a message through when its sender is signed in. Otherwise it
// keeps the message (rec) and sends the person an only-you Sign in button,
// and the message is answered once they have signed in. When the broker
// cannot answer, the person gets the usual error with Retry (rv), not a
// sign-in prompt. Outside identity mode everything passes.
func (h *Handler) gate(ctx context.Context, in Inbound, root string, rec heldRecord, rv retryValue) bool {
	if h.Identity == nil || in.User == "" {
		return true
	}
	_, err := h.Identity.Token(ctx, in.User)
	if err == nil {
		return true
	}
	ns, ok := identity.IsNotSignedIn(err)
	if !ok {
		h.Log.Error("access broker unavailable", "user", in.User, "error", err)
		h.postError(ctx, in.Channel, root, ":warning: I couldn't check your sign-in just now. Try again in a moment.", rv)
		return false
	}
	rec.In = in
	h.signIn(ctx, in.Channel, root, in.User, ns.Reason, &rec)
	return false
}

// signIn posts the Sign in button to user, holding rec (when set) until the
// sign-in finishes.
func (h *Handler) signIn(ctx context.Context, channel, thread, user, reason string, rec *heldRecord) {
	email, err := h.Slack.UserEmail(ctx, user)
	if err != nil || strings.TrimSpace(email) == "" {
		h.Log.Error("read Slack email for sign-in", "user", user, "error", err)
		h.ephemeral(ctx, channel, user, thread, ":warning: I can't sign you in: I couldn't read an email address on your Slack profile. "+
			"An admin may need to reinstall the app (it needs the users:read.email scope), or your profile has no email.")
		return
	}
	ref := ""
	if rec != nil {
		ref = newRef()
		if err := h.held().put(ref, *rec); err != nil {
			if errors.Is(err, errTooManyHeld) {
				h.ephemeral(ctx, channel, user, thread, fmt.Sprintf("You already have %d messages waiting for you to sign in. Sign in with one of the buttons I sent, then ask again.", maxHeld))
				return
			}
			h.Log.Error("hold message for sign-in", "user", user, "error", err)
			ref = "" // still offer the link; the person asks again afterwards
		}
	}
	url, err := h.Identity.SignInLink(ctx, user, strings.TrimSpace(email), ref)
	if err != nil {
		h.Log.Error("request sign-in link", "user", user, "error", err)
		h.dropHeld(ref)
		h.ephemeral(ctx, channel, user, thread, ":warning: I couldn't start a sign-in for you just now. Try again in a moment.")
		return
	}
	text, blocks := signInBlocks(reason, url, ref != "")
	if err := h.Slack.EphemeralBlocks(ctx, channel, user, thread, text, blocks); err != nil {
		h.Log.Error("post sign-in button", "channel", channel, "user", user, "error", err)
		h.dropHeld(ref)
		return
	}
	h.Log.Info("sign-in requested", "user", user, "reason", reason, "held", ref != "")
}

func (h *Handler) dropHeld(ref string) {
	if ref == "" {
		return
	}
	if _, _, err := h.held().take(ref); err != nil {
		h.Log.Error("forget held message", "error", err)
	}
}

// signInBlocks is the only-you sign-in message: what it is for and a URL button.
func signInBlocks(reason, url string, held bool) (string, []slack.Block) {
	lead, label := "*Sign in to "+signInName+"* to talk to the agents as yourself.", "Sign in to "+signInName
	if reason == identity.ReasonExpired {
		lead, label = "*Your sign-in ended. Sign in again* to keep talking to the agents.", "Sign in again"
	}
	text := lead
	if held {
		text += " I'll answer your message as soon as you're done."
	} else {
		text += " Then click again."
	}
	btn := slack.NewButtonBlockElement(ActionSignIn, "signin", slack.NewTextBlockObject(slack.PlainTextType, label, false, false))
	btn.URL = url
	btn.Style = slack.StylePrimary
	return strings.ReplaceAll(text, "*", ""), []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
		slack.NewActionBlock("identity_signin", btn),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, "The link is only for you. It works once and expires in 10 minutes.", false, false)),
	}
}

// IdentityEvent handles an event from the access broker. On signed_in it
// asks the broker whether the person really is signed in, then answers
// every message they sent while they were not, in order, each once. On
// vendor_connected it offers Run again (see vendorConnected).
func (h *Handler) IdentityEvent(ctx context.Context, ev IdentityEvent) {
	if h.now == nil {
		h.now = time.Now
	}
	if h.Identity == nil || ev.SlackUser == "" {
		return
	}
	if team := h.Config.Identity.Team; team != "" && ev.SlackTeam != "" && ev.SlackTeam != team {
		h.Log.Warn("identity event for another Slack workspace", "team", ev.SlackTeam)
		return
	}
	if ev.Type == EventVendorConnected {
		h.vendorConnected(ctx, ev)
		return
	}
	if ev.Type != EventSignedIn {
		return
	}
	// The event is a hint, not proof.
	tok, err := h.Identity.Token(ctx, ev.SlackUser)
	if err != nil {
		h.Log.Info("signed_in event not confirmed by the broker", "user", ev.SlackUser, "error", err)
		return
	}
	// Delivery is at-least-once: one replay per type, person and ref.
	if !h.claim("identity/" + ev.Type + "/" + ev.SlackUser + "/" + ev.Ref) {
		return
	}
	fresh, expired, err := h.held().takeUser(ev.SlackUser)
	if err != nil {
		h.Log.Error("read held messages", "user", ev.SlackUser, "error", err)
		return
	}
	h.Log.Info("signed in", "user", ev.SlackUser, "held", len(fresh), "expired", len(expired))
	if first := append(append([]heldRecord(nil), fresh...), expired...); len(first) > 0 {
		in := first[0].In
		msg := fmt.Sprintf(":white_check_mark: You're signed in as %s.", escape(tok.Email))
		switch {
		case len(fresh) == 1:
			msg += " Answering your message now."
		case len(fresh) > 1:
			msg += " Answering your messages now."
		}
		h.ephemeral(ctx, in.Channel, ev.SlackUser, rootOf(in), msg)
	}
	for _, r := range expired {
		h.ephemeral(ctx, r.In.Channel, ev.SlackUser, rootOf(r.In), fmt.Sprintf(
			"Your message \u201c%s\u201d waited more than %d minutes for the sign-in, so I dropped it. Please ask again.",
			escape(clip(strings.TrimSpace(r.Text), 80)), int(heldTTL/time.Minute)))
	}
	for _, r := range fresh {
		h.replayHeld(ctx, r)
	}
}

// replayHeld runs a message that waited for its sender's sign-in, as if it
// had just arrived.
func (h *Handler) replayHeld(ctx context.Context, r heldRecord) {
	root := rootOf(r.In)
	h.Log.Info("held message replayed", "user", r.In.User, "channel", r.In.Channel, "thread", root, "kind", r.Kind)
	if r.Kind == heldRetry {
		h.runRetry(ctx, r.In, root, r.Agent, r.Text)
		return
	}
	known := h.thread(h.sessionKey(r.In.Channel, root, r.In.User))
	if known == nil && r.In.ThreadTS != "" {
		known, _ = h.recover(ctx, r.In.Channel, r.In.ThreadTS, r.In.User)
	}
	h.process(ctx, r.In, r.Text, known)
}

// requesterReady reports whether a decision or an answer on requester's run
// can be sent now. In identity mode it goes to kagent with the requester's
// own token (kagent ties a Session to its owner), so their sign-in must still
// be valid. Whoever clicked is told when it is not. A handed-off run that is
// sent as the shared user (see runAs) needs no sign-in.
func (h *Handler) requesterReady(ctx context.Context, channel, thread, clicker, requester string, handoff bool) bool {
	if h.Identity == nil || requester == "" || h.runAs(requester, handoff) == h.Config.UserID {
		return true
	}
	_, err := h.Identity.Token(ctx, requester)
	if err == nil {
		return true
	}
	ns, ok := identity.IsNotSignedIn(err)
	switch {
	case ok && clicker == requester:
		h.signIn(ctx, channel, thread, clicker, ns.Reason, nil)
	case ok:
		h.ephemeral(ctx, channel, clicker, thread, fmt.Sprintf("<@%s> needs to sign in again before this can be decided.", requester))
	default:
		h.Log.Error("access broker unavailable", "user", requester, "error", err)
		h.ephemeral(ctx, channel, clicker, thread, ":warning: I couldn't check the sign-in just now. Try again in a moment.")
	}
	return false
}

func (h *Handler) ephemeral(ctx context.Context, channel, user, thread, text string) {
	if err := h.Slack.Ephemeral(ctx, channel, user, thread, text); err != nil {
		h.Log.Error("post ephemeral", "channel", channel, "error", err)
	}
}

// rootOf is the thread a message belongs to: its thread, or itself.
func rootOf(in Inbound) string {
	if in.ThreadTS != "" {
		return in.ThreadTS
	}
	return in.TS
}

// newRef is the opaque reference sent with a sign-in link.
func newRef() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
