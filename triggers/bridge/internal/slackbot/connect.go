package slackbot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
)

// Vendors is the part of the access broker that manages a person's own
// vendor accounts (step 3: Linear). The handler uses it when its Identity
// also implements it, which the broker client in cmd/slack-bot does.
type Vendors interface {
	// ClaimMissing returns the vendors the person's tool calls needed but did
	// not have since the given time; the broker marks them claimed, so each
	// one is offered once.
	ClaimMissing(ctx context.Context, slackUser string, since time.Time) ([]string, error)
	// ConnectLink returns a single-use link that connects vendor for the
	// person. ref comes back in the vendor_connected event; empty means
	// nothing waits on the connection.
	ConnectLink(ctx context.Context, slackUser, vendor, ref string) (string, error)
	// Connections reads the person's sign-in and vendor connections.
	Connections(ctx context.Context, slackUser string) (identity.Connections, error)
	// Disconnect removes one vendor connection (revoked at the vendor when
	// it can be).
	Disconnect(ctx context.Context, slackUser, vendor string) error
	// SignOut ends the person's sign-in and deletes every vendor token of theirs.
	SignOut(ctx context.Context, slackUser string) error
}

// EventVendorConnected is sent by the broker after a person connected a
// vendor account. Like signed_in it is a hint, confirmed through Connections.
const EventVendorConnected = "vendor_connected"

const (
	// ActionConnect is the action ID of a Connect URL button. Slack opens
	// the link itself; the click is acknowledged and otherwise ignored.
	ActionConnect = "identity_connect"
	// ActionRerun is the Run again button, offered once a vendor is
	// connected. Its value is the ref of a heldRerun record.
	ActionRerun = "identity_rerun"
)

// rerunTTL is how long a Run again stays offered after the answer that
// needed it: long enough to connect the account and come back.
const rerunTTL = time.Hour

// missingSkew widens the window asked for in ClaimMissing, so a clock on the
// broker a few seconds behind the bot's loses no missing vendor. A claim
// marks what it returns, so nothing is offered twice for it.
const missingSkew = 5 * time.Second

// EphemeralReplacer is a Slack client that can replace an only-you message
// through the response_url of a click on it; chat.update cannot reach those.
// Without it the handler posts a new only-you message instead.
type EphemeralReplacer interface {
	ReplaceEphemeral(ctx context.Context, responseURL, text string, blocks []slack.Block) error
}

// vendors returns the broker's vendor API, in identity mode with a broker
// that has one.
func (h *Handler) vendors() (Vendors, bool) {
	if h.Identity == nil {
		return nil, false
	}
	v, ok := h.Identity.(Vendors)
	return v, ok
}

// offerConnect runs after a turn has been posted. It asks the broker which
// vendors the person's tool calls needed but did not have since the turn
// started, and offers each one with an only-you Connect button. The button
// appears because the broker recorded the miss, never because of what the
// model wrote. The turn is kept as a Run again record under the link's ref,
// so the question can be asked again once the account is connected.
func (h *Handler) offerConnect(ctx context.Context, in Inbound, root, agent, text string, started time.Time, finish func() bool) {
	rec := heldRecord{In: in, Text: text, Kind: heldRerun, Agent: agent}
	rec.In.Files = nil // Run again sends the text, as Retry does
	h.offerMissing(ctx, in.Channel, root, in.User, started, &rec, finish)
}

// offerResumedConnect runs after a resumed run (an approval decided, a
// question answered) has been posted: the vendors the requester's calls
// missed since it resumed get the same Connect offer, without Run again,
// because there is no question of theirs to send again. Once connected, they
// ask again.
func (h *Handler) offerResumedConnect(ctx context.Context, channel, thread, requester string, started time.Time, finish func() bool) {
	h.offerMissing(ctx, channel, thread, requester, started, nil, finish)
}

// personRun is one run of a person in flight. overlapped is set when
// another run of the same person was in flight at any time during it.
type personRun struct{ overlapped bool }

// startPersonRun registers a run of user, a turn or a resumed run, and
// returns finish, which ends it and reports whether another run of the same
// person overlapped it. finish may be called more than once; later calls
// return the first answer.
func (h *Handler) startPersonRun(user string) (finish func() bool) {
	if user == "" {
		return func() bool { return false }
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.personRuns == nil {
		h.personRuns = map[string]map[*personRun]bool{}
	}
	runs := h.personRuns[user]
	if runs == nil {
		runs = map[*personRun]bool{}
		h.personRuns[user] = runs
	}
	r := &personRun{}
	for o := range runs {
		o.overlapped, r.overlapped = true, true
	}
	runs[r] = true
	done, overlapped := false, false
	return func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !done {
			done, overlapped = true, r.overlapped
			delete(runs, r)
			if len(runs) == 0 {
				delete(h.personRuns, user)
			}
		}
		return overlapped
	}
}

// offerMissing claims the vendors user's calls missed since started and
// posts a Connect button for each. With rerun, each offer keeps a copy of it
// (for that vendor) as its Run again record; without, the link has no ref.
// finish ends the run after the claim.
func (h *Handler) offerMissing(ctx context.Context, channel, root, user string, started time.Time, rerun *heldRecord, finish func() bool) {
	v, ok := h.vendors()
	if !ok || user == "" {
		return
	}
	missing, err := v.ClaimMissing(ctx, user, started.Add(-missingSkew))
	// The run counts as in flight until its claim is made. ClaimMissing goes
	// by person and time, not by run: when another run of the same person
	// overlapped this one, a vendor claimed here may have been missed by that
	// run, so it is still offered, but without Run again, which could send
	// the wrong question again.
	if finish() && rerun != nil {
		h.Log.Info("another run of the person overlapped; Connect offered without Run again", "user", user)
		rerun = nil
	}
	if err != nil {
		h.Log.Warn("ask the access broker what the turn was missing", "user", user, "error", err)
		return
	}
	seen := map[string]bool{}
	for _, vendor := range missing {
		if vendor == "" || seen[vendor] {
			continue
		}
		seen[vendor] = true
		ref := ""
		if rerun != nil {
			rec := *rerun
			rec.Vendor = vendor
			ref = newRef()
			if err := h.held().put(ref, rec); err != nil {
				h.Log.Error("keep turn for Run again", "user", user, "vendor", vendor, "error", err)
				ref = "" // still offer Connect; the person asks again afterwards
			}
		}
		url, err := v.ConnectLink(ctx, user, vendor, ref)
		if err != nil {
			h.Log.Error("request connect link", "user", user, "vendor", vendor, "error", err)
			h.dropHeld(ref)
			continue
		}
		msg, blocks := connectBlocks(vendorName(vendor), url, ref != "")
		if err := h.Slack.EphemeralBlocks(ctx, channel, user, root, msg, blocks); err != nil {
			h.Log.Error("post connect button", "channel", channel, "user", user, "error", err)
			h.dropHeld(ref)
			continue
		}
		h.Log.Info("vendor connect offered", "user", user, "vendor", vendor, "channel", channel, "thread", root, "run_again", ref != "")
	}
}

// connectBlocks is the only-you offer to connect a vendor account after an
// answer that went without it.
func connectBlocks(name, url string, rerun bool) (string, []slack.Block) {
	text := fmt.Sprintf("This answer didn't use %s because your %s account isn't connected.", name, name)
	lead := text
	if rerun {
		lead += " Connect it and I'll offer to run your question again."
	}
	btn := slack.NewButtonBlockElement(ActionConnect, "connect", slack.NewTextBlockObject(slack.PlainTextType, "Connect "+name, false, false))
	btn.URL = url
	btn.Style = slack.StylePrimary
	return text, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, lead, false, false), nil, nil),
		slack.NewActionBlock("identity_connect", btn),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType,
			"The link is only for you. It works once and expires in 10 minutes. You can also use `/agents connections`.", false, false)),
	}
}

// vendorConnected handles the vendor_connected event: once the broker
// confirms the connection, the person who was offered Connect gets Run again.
func (h *Handler) vendorConnected(ctx context.Context, ev IdentityEvent) {
	v, ok := h.vendors()
	if !ok || ev.Vendor == "" {
		return
	}
	// The event is a hint, not proof.
	conns, err := v.Connections(ctx, ev.SlackUser)
	if err != nil {
		h.Log.Info("vendor_connected event not confirmed by the broker", "user", ev.SlackUser, "vendor", ev.Vendor, "error", err)
		return
	}
	conn, ok := connectionOf(conns, ev.Vendor)
	if !ok || !conn.Connected {
		h.Log.Info("vendor_connected event not confirmed by the broker", "user", ev.SlackUser, "vendor", ev.Vendor)
		return
	}
	// Delivery is at-least-once: one Run again per type, person and ref.
	if !h.claim("identity/" + ev.Type + "/" + ev.SlackUser + "/" + ev.Ref) {
		return
	}
	h.Log.Info("vendor connected", "user", ev.SlackUser, "vendor", ev.Vendor)
	if ev.Ref == "" {
		return // connected from /agents connect: nothing waits on it
	}
	rec, ok, err := h.held().peek(ev.Ref)
	if err != nil {
		h.Log.Error("read Run again record", "user", ev.SlackUser, "error", err)
		return
	}
	if !ok {
		return // already run, or forgotten by a sign-out
	}
	if rec.Kind != heldRerun || rec.In.User != ev.SlackUser || rec.Vendor != ev.Vendor {
		h.Log.Warn("vendor_connected event does not match its Run again record", "user", ev.SlackUser, "vendor", ev.Vendor)
		return
	}
	name := conn.Name
	if name == "" || name == conn.Vendor {
		name = vendorName(ev.Vendor)
	}
	root := rootOf(rec.In)
	if h.now().Sub(rec.Posted) > rerunTTL {
		h.dropHeld(ev.Ref)
		h.ephemeral(ctx, rec.In.Channel, ev.SlackUser, root, fmt.Sprintf(":white_check_mark: %s is connected. Ask your question again whenever you're ready.", name))
		return
	}
	msg, blocks := rerunBlocks(name, ev.Ref)
	if err := h.Slack.EphemeralBlocks(ctx, rec.In.Channel, ev.SlackUser, root, msg, blocks); err != nil {
		h.Log.Error("post Run again button", "channel", rec.In.Channel, "user", ev.SlackUser, "error", err)
	}
}

// rerunBlocks is the only-you Run again offer once a vendor is connected.
func rerunBlocks(name, ref string) (string, []slack.Block) {
	text := fmt.Sprintf(":white_check_mark: %s is connected.", name)
	btn := slack.NewButtonBlockElement(ActionRerun, ref, slack.NewTextBlockObject(slack.PlainTextType, "Run again", false, false))
	btn.Style = slack.StylePrimary
	return strings.TrimPrefix(text, ":white_check_mark: "), []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text+" Run your question again to get an answer that uses it.", false, false), nil, nil),
		slack.NewActionBlock("identity_rerun", btn),
	}
}

// rerun handles a Run again click: it takes the record, checks that the
// clicker is the person who asked, and sends the question again in the same
// thread and Session, with a message ID of its own (kagent 1.1.0 returns the
// earlier task for a repeated one, which would show the old answer again).
func (h *Handler) rerun(ctx context.Context, a Action) {
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	ref := a.Value
	if ref == "" {
		return
	}
	rec, ok, err := h.held().peek(ref)
	if err != nil {
		h.Log.Error("read Run again record", "user", a.User, "error", err)
		return
	}
	if !ok || rec.Kind != heldRerun {
		return // run already (a second click), or forgotten by a sign-out
	}
	root := rootOf(rec.In)
	if a.User != rec.In.User {
		h.ephemeral(ctx, a.Channel, a.User, thread, fmt.Sprintf("Only <@%s> can run this again.", rec.In.User))
		return
	}
	if !h.claim("rerun/" + ref) {
		return
	}
	if _, _, err := h.held().take(ref); err != nil {
		h.Log.Error("forget Run again record", "user", a.User, "error", err)
	}
	if h.now().Sub(rec.Posted) > rerunTTL {
		h.replaceClicked(ctx, a, "This Run again has expired.")
		h.ephemeral(ctx, rec.In.Channel, a.User, root, fmt.Sprintf(
			"Your question \u201c%s\u201d was asked more than %d minutes ago, so I won't run it again from here. Please ask again.",
			escape(clip(strings.TrimSpace(rec.Text), 80)), int(rerunTTL/time.Minute)))
		return
	}
	h.replaceClicked(ctx, a, ":repeat: Running your question again...")
	h.Log.Info("run again", "user", a.User, "vendor", rec.Vendor, "agent", rec.Agent, "channel", rec.In.Channel, "thread", root)
	// The ref makes this run's message ID differ from the first run's and
	// from any Retry of it; runAgain adds its /retry-N suffix after it.
	h.runAgain(ctx, rec.In.Channel, root, retryValue{Agent: rec.Agent, Text: rec.Text, User: rec.In.User, TS: rec.In.TS + "/rerun-" + shortRef(ref)})
}

// replaceClicked replaces the only-you message whose button was clicked
// with text, so the button cannot be used again. Without a response URL it
// does nothing: an only-you message cannot be updated otherwise.
func (h *Handler) replaceClicked(ctx context.Context, a Action, text string) {
	r, ok := h.Slack.(EphemeralReplacer)
	if !ok || a.ResponseURL == "" {
		return
	}
	blocks := []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)}
	if err := r.ReplaceEphemeral(ctx, a.ResponseURL, text, blocks); err != nil {
		h.Log.Debug("replace clicked message", "error", err)
	}
}

// connectionOf finds vendor in conns.
func connectionOf(conns identity.Connections, vendor string) (identity.Connection, bool) {
	for _, c := range conns.Vendors {
		if c.Vendor == vendor {
			return c, true
		}
	}
	return identity.Connection{}, false
}

// vendorNames are the vendors' names as people see them.
var vendorNames = map[string]string{"linear": "Linear", "github": "GitHub", "stripe": "Stripe"}

// vendorName is vendor as people see it: "linear" is "Linear".
func vendorName(vendor string) string {
	if n, ok := vendorNames[vendor]; ok {
		return n
	}
	if vendor == "" {
		return vendor
	}
	return strings.ToUpper(vendor[:1]) + vendor[1:]
}

func shortRef(ref string) string {
	if len(ref) > 8 {
		return ref[:8]
	}
	return ref
}
