package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
)

// Action IDs of the /agents connections controls. Connect and Sign in there
// are URL buttons (ActionConnect, ActionSignIn): Slack opens the link.
const (
	ActionDisconnect = "identity_disconnect"
	ActionSignOut    = "identity_signout"
)

// connValue is what the Disconnect and Sign out buttons carry: whose list it
// is, and for Disconnect which vendor.
type connValue struct {
	User   string `json:"u"`
	Vendor string `json:"v,omitempty"`
}

// notIdentity is the answer to the subcommands outside identity mode.
const notIdentity = "Sign-in isn't turned on in this lab, so there is nothing to connect: the agents answer everyone with the same access."

// Connections is the reply to /agents connections: whether user is signed
// in and as whom, one row per vendor with Connect or Disconnect, and Sign
// out. A person who is not signed in gets only Sign in.
func (h *Handler) Connections(ctx context.Context, user string) []slack.Block {
	v, ok := h.vendors()
	if !ok {
		return textBlocks(notIdentity)
	}
	conns, err := v.Connections(ctx, user)
	if err != nil {
		h.Log.Error("read connections", "user", user, "error", err)
		return textBlocks(":warning: I couldn't reach the sign-in service just now. Try again in a moment.")
	}
	if !conns.SignedIn {
		return h.signInOffer(ctx, user, "*You're not signed in.* Sign in to "+signInName+" to talk to the agents as yourself and to connect your own accounts.")
	}
	blocks := textBlocks(fmt.Sprintf("*Signed in to %s* as %s.", signInName, escape(conns.Email)))
	for _, c := range conns.Vendors {
		blocks = append(blocks, h.vendorRow(ctx, user, c))
	}
	names := make([]string, 0, len(conns.Vendors))
	for _, c := range conns.Vendors {
		names = append(names, displayName(c))
	}
	what := "every account you connected"
	if len(names) > 0 {
		what += " (" + strings.Join(names, ", ") + ")"
	}
	out := slack.NewButtonBlockElement(ActionSignOut, mustJSON(connValue{User: user}), slack.NewTextBlockObject(slack.PlainTextType, "Sign out", false, false))
	out.Style = slack.StyleDanger
	out.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "Sign out?", false, false),
		slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("This ends your %s sign-in and disconnects %s. You'll sign in again the next time you ask.", signInName, what), false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Sign out", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false)).WithStyle(slack.StyleDanger)
	return append(blocks,
		slack.NewActionBlock("identity_account", out),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, "Only you can see this. The agents use these accounts as you, for what you ask them.", false, false)))
}

// vendorRow is one vendor in the list: connected (since when, which
// scopes) with Disconnect, or not connected with a Connect link.
func (h *Handler) vendorRow(ctx context.Context, user string, c identity.Connection) slack.Block {
	name := displayName(c)
	if c.Connected {
		line := fmt.Sprintf("*%s* · connected", escape(name))
		if !c.ConnectedAt.IsZero() {
			line += fmt.Sprintf(" since <!date^%d^{date_short_pretty}|%s>", c.ConnectedAt.Unix(), c.ConnectedAt.UTC().Format("2006-01-02"))
		}
		if len(c.Scopes) > 0 {
			line += " · " + escape(strings.Join(c.Scopes, ", "))
		}
		btn := slack.NewButtonBlockElement(ActionDisconnect, mustJSON(connValue{User: user, Vendor: c.Vendor}),
			slack.NewTextBlockObject(slack.PlainTextType, "Disconnect", false, false))
		return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, line, false, false), nil, slack.NewAccessory(btn))
	}
	line := fmt.Sprintf("*%s* · not connected", escape(name))
	v, _ := h.vendors()
	url, err := v.ConnectLink(ctx, user, c.Vendor, "")
	if err != nil {
		h.Log.Error("request connect link", "user", user, "vendor", c.Vendor, "error", err)
		return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, line+" (I couldn't get a link just now; try again in a moment)", false, false), nil, nil)
	}
	btn := slack.NewButtonBlockElement(ActionConnect, "connect", slack.NewTextBlockObject(slack.PlainTextType, "Connect "+name, false, false))
	btn.URL = url
	btn.Style = slack.StylePrimary
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, line, false, false), nil, slack.NewAccessory(btn))
}

// ConnectCommand is the reply to /agents connect <vendor>: a Connect link,
// so a person can connect an account before they ask anything.
func (h *Handler) ConnectCommand(ctx context.Context, user, vendor string) []slack.Block {
	v, ok := h.vendors()
	if !ok {
		return textBlocks(notIdentity)
	}
	vendor = strings.ToLower(strings.TrimSpace(vendor))
	url, err := v.ConnectLink(ctx, user, vendor, "")
	if _, out := identity.IsNotSignedIn(err); out {
		return h.signInOffer(ctx, user, "*Sign in to "+signInName+" first.* Then you can connect your own accounts.")
	}
	if errors.Is(err, identity.ErrUnknownVendor) {
		return textBlocks(fmt.Sprintf("I can't connect `%s`. `/agents connections` lists the accounts you can connect.", escape(clip(vendor, 40))))
	}
	if err != nil {
		h.Log.Error("request connect link", "user", user, "vendor", vendor, "error", err)
		return textBlocks(":warning: I couldn't start the connection just now. Try again in a moment.")
	}
	name := vendorName(vendor)
	btn := slack.NewButtonBlockElement(ActionConnect, "connect", slack.NewTextBlockObject(slack.PlainTextType, "Connect "+name, false, false))
	btn.URL = url
	btn.Style = slack.StylePrimary
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("Connect your *%s* account so the agents can use it as you.", name), false, false), nil, nil),
		slack.NewActionBlock("identity_connect", btn),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, "The link is only for you. It works once and expires in 10 minutes.", false, false)),
	}
}

// SignOutCommand is the reply to /agents signout: it signs user out, which
// also disconnects every vendor, and shows what is left (Sign in).
func (h *Handler) SignOutCommand(ctx context.Context, user string) []slack.Block {
	if _, ok := h.vendors(); !ok {
		return textBlocks(notIdentity)
	}
	if err := h.signOut(ctx, user); err != nil {
		h.Log.Error("sign out", "user", user, "error", err)
		return textBlocks(":warning: I couldn't sign you out just now. Try again in a moment.")
	}
	return append(textBlocks(signedOutNote), h.Connections(ctx, user)...)
}

const signedOutNote = ":wave: You're signed out, and every account you connected is disconnected."

// signOut ends user's sign-in at the broker (which also deletes every vendor
// token of theirs), then forgets what the bot keeps for them: messages
// waiting on a sign-in, Run again records and their thread Sessions.
func (h *Handler) signOut(ctx context.Context, user string) error {
	v, ok := h.vendors()
	if !ok {
		return errors.New("identity mode is off")
	}
	if err := v.SignOut(ctx, user); err != nil {
		return err
	}
	held, err := h.held().forgetUser(user)
	if err != nil {
		h.Log.Error("forget held messages", "user", user, "error", err)
	}
	sessions := h.forgetSessions(user)
	h.Log.Info("signed out", "user", user, "held", held, "sessions", sessions)
	return nil
}

// forgetSessions drops user's thread Sessions (identity mode keys them by
// channel/root/user), so their next message starts a new one.
func (h *Handler) forgetSessions(user string) int {
	if h.Config.UserIDMode != "identity" || user == "" {
		return 0
	}
	suffix := "/" + user
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for k := range h.threads {
		if strings.HasSuffix(k, suffix) {
			delete(h.threads, k)
			n++
		}
	}
	for k := range h.noTurn {
		if strings.HasSuffix(k, suffix) {
			delete(h.noTurn, k)
		}
	}
	return n
}

// connectionsAction handles Disconnect and Sign out in the list, then shows
// the list again in place of the clicked one.
func (h *Handler) connectionsAction(ctx context.Context, a Action) {
	var cv connValue
	if json.Unmarshal([]byte(a.Value), &cv) != nil || cv.User == "" {
		return
	}
	if a.User != cv.User {
		h.ephemeral(ctx, a.Channel, a.User, a.ThreadTS, fmt.Sprintf("Only <@%s> can change their sign-in and connections.", cv.User))
		return
	}
	v, ok := h.vendors()
	if !ok {
		return
	}
	// Slack can redeliver a click: act on it once.
	if a.TriggerID != "" && !h.claim("connections/"+a.TriggerID) {
		return
	}
	var note string
	switch a.ActionID {
	case ActionDisconnect:
		if cv.Vendor == "" {
			return
		}
		name := vendorName(cv.Vendor)
		if err := v.Disconnect(ctx, cv.User, cv.Vendor); err != nil {
			h.Log.Error("disconnect vendor", "user", cv.User, "vendor", cv.Vendor, "error", err)
			note = fmt.Sprintf(":warning: I couldn't disconnect %s just now. Try again in a moment.", name)
		} else {
			h.Log.Info("vendor disconnected", "user", cv.User, "vendor", cv.Vendor)
			note = fmt.Sprintf(":white_check_mark: %s is disconnected.", name)
		}
	case ActionSignOut:
		if err := h.signOut(ctx, cv.User); err != nil {
			h.Log.Error("sign out", "user", cv.User, "error", err)
			note = ":warning: I couldn't sign you out just now. Try again in a moment."
		} else {
			note = signedOutNote
		}
	default:
		return
	}
	blocks := append(textBlocks(note), h.Connections(ctx, cv.User)...)
	if r, ok := h.Slack.(EphemeralReplacer); ok && a.ResponseURL != "" {
		err := r.ReplaceEphemeral(ctx, a.ResponseURL, plain(note), blocks)
		if err == nil {
			return
		}
		h.Log.Debug("replace connections list", "error", err)
	}
	if err := h.Slack.EphemeralBlocks(ctx, a.Channel, a.User, a.ThreadTS, plain(note), blocks); err != nil {
		h.Log.Error("post connections list", "channel", a.Channel, "error", err)
	}
}

// signInOffer is lead and a Sign in button for user. Nothing waits on this
// sign-in: the person uses /agents connections or asks again afterwards.
func (h *Handler) signInOffer(ctx context.Context, user, lead string) []slack.Block {
	email, err := h.Slack.UserEmail(ctx, user)
	if err != nil || strings.TrimSpace(email) == "" {
		h.Log.Error("read Slack email for sign-in", "user", user, "error", err)
		return textBlocks(lead + "\n:warning: I can't sign you in: I couldn't read an email address on your Slack profile.")
	}
	url, err := h.Identity.SignInLink(ctx, user, strings.TrimSpace(email), "")
	if err != nil {
		h.Log.Error("request sign-in link", "user", user, "error", err)
		return textBlocks(lead + "\n:warning: I couldn't start a sign-in just now. Try again in a moment.")
	}
	btn := slack.NewButtonBlockElement(ActionSignIn, "signin", slack.NewTextBlockObject(slack.PlainTextType, "Sign in to "+signInName, false, false))
	btn.URL = url
	btn.Style = slack.StylePrimary
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, lead, false, false), nil, nil),
		slack.NewActionBlock("identity_signin", btn),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, "The link is only for you. It works once and expires in 10 minutes.", false, false)),
	}
}

// displayName is a connection's name as people see it.
func displayName(c identity.Connection) string {
	if c.Name != "" && c.Name != c.Vendor {
		return c.Name
	}
	return vendorName(c.Vendor)
}

func textBlocks(text string) []slack.Block {
	return []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)}
}

// plain is a note without its emoji, for a notification's fallback text.
func plain(note string) string {
	if strings.HasPrefix(note, ":") {
		if _, rest, ok := strings.Cut(note[1:], ": "); ok {
			return rest
		}
	}
	return note
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
