package slackbot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func (b *vendorBroker) Disconnect(_ context.Context, user, vendor string) error {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	b.disconnects = append(b.disconnects, user+"|"+vendor)
	delete(b.connected, user+"/"+vendor)
	return nil
}

func (b *vendorBroker) SignOut(_ context.Context, user string) error {
	b.vmu.Lock()
	b.signOuts = append(b.signOuts, user)
	for k := range b.connected {
		if strings.HasPrefix(k, user+"/") {
			delete(b.connected, k)
		}
	}
	b.vmu.Unlock()
	b.signOut(user)
	return nil
}

// blockText is every text in blocks (sections, their fields, context), and
// buttons is every button, accessories included, in order.
func blockText(blocks []slack.Block) string {
	var b strings.Builder
	for _, bl := range blocks {
		switch x := bl.(type) {
		case *slack.SectionBlock:
			if x.Text != nil {
				b.WriteString(x.Text.Text + "\n")
			}
		case *slack.ContextBlock:
			for _, el := range x.ContextElements.Elements {
				if t, ok := el.(*slack.TextBlockObject); ok {
					b.WriteString(t.Text + "\n")
				}
			}
		}
	}
	return b.String()
}

func buttons(blocks []slack.Block) []*slack.ButtonBlockElement {
	var out []*slack.ButtonBlockElement
	for _, bl := range blocks {
		switch x := bl.(type) {
		case *slack.SectionBlock:
			if x.Accessory != nil && x.Accessory.ButtonElement != nil {
				out = append(out, x.Accessory.ButtonElement)
			}
		case *slack.ActionBlock:
			for _, el := range x.Elements.ElementSet {
				if btn, ok := el.(*slack.ButtonBlockElement); ok {
					out = append(out, btn)
				}
			}
		}
	}
	return out
}

func buttonIDs(blocks []slack.Block) string {
	var ids []string
	for _, b := range buttons(blocks) {
		ids = append(ids, b.ActionID)
	}
	return strings.Join(ids, ",")
}

func buttonWith(t *testing.T, blocks []slack.Block, actionID string) *slack.ButtonBlockElement {
	t.Helper()
	for _, b := range buttons(blocks) {
		if b.ActionID == actionID {
			return b
		}
	}
	t.Fatalf("no %s button in %s", actionID, blockText(blocks))
	return nil
}

func TestConnectionsNotSignedInShowsOnlySignIn(t *testing.T) {
	h, _, _, vb := connectSetup(t)
	blocks := h.Connections(context.Background(), "UCAROL")
	if got := buttonIDs(blocks); got != ActionSignIn {
		t.Fatalf("buttons = %q, want only Sign in", got)
	}
	if !strings.Contains(blockText(blocks), "You're not signed in") {
		t.Errorf("text = %q", blockText(blocks))
	}
	if btn := buttonWith(t, blocks, ActionSignIn); btn.URL != "http://localhost:8093/signin/start?state=" {
		t.Errorf("sign-in URL = %q, want a link with no held message", btn.URL)
	}
	if vb.fakeBroker.links[0] != "UCAROL|carol@example.com|" {
		t.Errorf("sign-in link request = %q", vb.fakeBroker.links[0])
	}
}

func TestConnectionsSignedInNothingConnectedShowsConnect(t *testing.T) {
	h, _, _, vb := connectSetup(t)
	blocks := h.Connections(context.Background(), "UBOB")
	if got := buttonIDs(blocks); got != ActionConnect+","+ActionSignOut {
		t.Fatalf("buttons = %q, want Connect and Sign out", got)
	}
	text := blockText(blocks)
	if !strings.Contains(text, "Signed in to Acme* as bob@example.com") || !strings.Contains(text, "*Linear* · not connected") {
		t.Errorf("text = %q", text)
	}
	btn := buttonWith(t, blocks, ActionConnect)
	if btn.Text.Text != "Connect Linear" || btn.URL != "http://localhost:8093/connect/linear/start?state=" {
		t.Errorf("connect = %q %q", btn.Text.Text, btn.URL)
	}
	if len(vb.links) != 1 || vb.links[0] != "UBOB|linear|" {
		t.Errorf("connect link requests = %q, want one with no Run again ref", vb.links)
	}
	out := buttonWith(t, blocks, ActionSignOut)
	if out.Confirm == nil || !strings.Contains(out.Confirm.Text.Text, "disconnects every account you connected (Linear)") {
		t.Errorf("Sign out needs a confirm dialog that says it disconnects every vendor: %+v", out.Confirm)
	}
}

func TestConnectionsConnectedShowsDisconnectAndDate(t *testing.T) {
	h, _, _, vb := connectSetup(t)
	at := time.Date(2026, 12, 19, 15, 4, 5, 0, time.UTC)
	vb.connect("UBOB", at)
	blocks := h.Connections(context.Background(), "UBOB")
	if got := buttonIDs(blocks); got != ActionDisconnect+","+ActionSignOut {
		t.Fatalf("buttons = %q, want Disconnect and Sign out", got)
	}
	text := blockText(blocks)
	if !strings.Contains(text, "*Linear* · connected since <!date^1797692645^{date_short_pretty}|2026-12-19> · read") {
		t.Errorf("text = %q", text)
	}
	if btn := buttonWith(t, blocks, ActionDisconnect); btn.Value != `{"u":"UBOB","v":"linear"}` {
		t.Errorf("Disconnect value = %q", btn.Value)
	}
	if len(vb.links) != 0 {
		t.Errorf("a connected vendor asked for a connect link: %q", vb.links)
	}
}

func TestDisconnectCallsTheBrokerOnceAndReRenders(t *testing.T) {
	h, fs, _, vb := connectSetup(t)
	ctx := context.Background()
	vb.connect("UBOB", time.Now())
	blocks := h.Connections(ctx, "UBOB")
	click := Action{Channel: "D1", MessageTS: "9.1", User: "UBOB", ActionID: ActionDisconnect,
		Value: buttonWith(t, blocks, ActionDisconnect).Value, TriggerID: "trig-1", ResponseURL: "https://hooks.slack.com/actions/T1/9/x"}
	h.HandleAction(ctx, click)
	h.HandleAction(ctx, click) // Slack redelivers
	if strings.Join(vb.disconnects, ",") != "UBOB|linear" {
		t.Fatalf("disconnects = %q, want one", vb.disconnects)
	}
	if len(fs.replaced) != 1 || fs.replaced[0].as != click.ResponseURL {
		t.Fatalf("replaced = %+v, want the list replaced once", fs.replaced)
	}
	got := fs.replaced[0].blocks
	if !strings.Contains(blockText(got), "Linear is disconnected.") || buttonIDs(got) != ActionConnect+","+ActionSignOut {
		t.Errorf("re-rendered list = %q, buttons %q", blockText(got), buttonIDs(got))
	}
}

func TestSignOutClearsHeldRecordsAndSessionsAndReRenders(t *testing.T) {
	h, fs, _, vb := askLinear(t) // Bob has a Session in CGEN/7.1 and a Run again record
	ctx := context.Background()
	ref := vb.linkRef(0)
	if h.thread(h.sessionKey("CGEN", "7.1", "UBOB")) == nil {
		t.Fatal("setup: Bob should have a Session")
	}
	// Alice's Session in another thread stays.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days?", TS: "7.5", Mention: true})
	blocks := h.Connections(ctx, "UBOB")
	h.HandleAction(ctx, Action{Channel: "CGEN", MessageTS: "9.2", User: "UBOB", ActionID: ActionSignOut,
		Value: buttonWith(t, blocks, ActionSignOut).Value, TriggerID: "trig-2", ResponseURL: "https://hooks.slack.com/actions/T1/9/y"})
	if strings.Join(vb.signOuts, ",") != "UBOB" {
		t.Fatalf("sign-outs = %q", vb.signOuts)
	}
	if _, ok, _ := h.held().peek(ref); ok {
		t.Error("Bob's Run again record survived the sign-out")
	}
	if h.thread(h.sessionKey("CGEN", "7.1", "UBOB")) != nil {
		t.Error("Bob's thread Session survived the sign-out")
	}
	if h.thread(h.sessionKey("CGEN", "7.5", "UALICE")) == nil {
		t.Error("Alice's Session was dropped by Bob's sign-out")
	}
	if len(fs.replaced) != 1 {
		t.Fatalf("replaced = %+v", fs.replaced)
	}
	got := fs.replaced[0].blocks
	if !strings.Contains(blockText(got), "You're signed out") || buttonIDs(got) != ActionSignIn {
		t.Errorf("re-rendered list = %q, buttons %q; want only Sign in", blockText(got), buttonIDs(got))
	}
}

func TestOnlyTheOwnerCanUseTheListButtons(t *testing.T) {
	h, fs, _, vb := connectSetup(t)
	ctx := context.Background()
	vb.connect("UBOB", time.Now())
	blocks := h.Connections(ctx, "UBOB")
	for _, id := range []string{ActionDisconnect, ActionSignOut} {
		h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "9.3", User: "UALICE", ActionID: id, Value: buttonWith(t, blocks, id).Value, TriggerID: "t-" + id})
	}
	if len(vb.disconnects) != 0 || len(vb.signOuts) != 0 {
		t.Fatalf("Alice changed Bob's account: %q %q", vb.disconnects, vb.signOuts)
	}
	refusals := 0
	for _, e := range fs.ephemerals {
		if e.as == "UALICE" && strings.Contains(e.text, "Only <@UBOB> can change") {
			refusals++
		}
	}
	if refusals != 2 || len(fs.replaced) != 0 {
		t.Errorf("refusals = %d, replaced = %+v", refusals, fs.replaced)
	}
}

func TestListFallsBackToANewMessageWithoutAResponseURL(t *testing.T) {
	h, fs, _, vb := connectSetup(t)
	ctx := context.Background()
	vb.connect("UBOB", time.Now())
	blocks := h.Connections(ctx, "UBOB")
	h.HandleAction(ctx, Action{Channel: "D1", MessageTS: "9.4", User: "UBOB", ActionID: ActionDisconnect, Value: buttonWith(t, blocks, ActionDisconnect).Value})
	if len(fs.signIns) != 1 || fs.signIns[0].as != "UBOB" || !strings.Contains(blockText(fs.signIns[0].blocks), "Linear is disconnected.") {
		t.Errorf("only-you messages = %+v", fs.signIns)
	}
}

func TestConnectCommand(t *testing.T) {
	h, _, _, vb := connectSetup(t)
	ctx := context.Background()
	blocks := h.ConnectCommand(ctx, "UBOB", "Linear")
	if btn := buttonWith(t, blocks, ActionConnect); btn.URL != "http://localhost:8093/connect/linear/start?state=" || btn.Text.Text != "Connect Linear" {
		t.Errorf("connect = %q %q", btn.Text.Text, btn.URL)
	}
	if vb.links[0] != "UBOB|linear|" {
		t.Errorf("connect link request = %q", vb.links[0])
	}
	if text := blockText(h.ConnectCommand(ctx, "UBOB", "jira")); !strings.Contains(text, "I can't connect `jira`") {
		t.Errorf("unknown vendor: %q", text)
	}
	// Carol is not signed in: the broker says so, and Carol gets Sign in.
	h.Identity = &signedInOnlyBroker{vendorBroker: vb}
	if got := buttonIDs(h.ConnectCommand(ctx, "UCAROL", "linear")); got != ActionSignIn {
		t.Errorf("buttons = %q, want Sign in for someone not signed in", got)
	}
}

func TestSignOutCommand(t *testing.T) {
	h, _, _, vb := connectSetup(t)
	blocks := h.SignOutCommand(context.Background(), "UBOB")
	if strings.Join(vb.signOuts, ",") != "UBOB" {
		t.Fatalf("sign-outs = %q", vb.signOuts)
	}
	if !strings.Contains(blockText(blocks), "You're signed out") || buttonIDs(blocks) != ActionSignIn {
		t.Errorf("reply = %q, buttons %q", blockText(blocks), buttonIDs(blocks))
	}
}

func TestSubcommandsOutsideIdentityMode(t *testing.T) {
	h, _, _ := setup(t)
	ctx := context.Background()
	for _, blocks := range [][]slack.Block{h.Connections(ctx, "U1"), h.ConnectCommand(ctx, "U1", "linear"), h.SignOutCommand(ctx, "U1")} {
		if !strings.Contains(blockText(blocks), "Sign-in isn't turned on") || len(buttons(blocks)) != 0 {
			t.Errorf("reply = %q", blockText(blocks))
		}
	}
	if strings.Contains(h.help(), "/agents connections") {
		t.Error("help mentions /agents connections outside identity mode")
	}
	hi, _, _, _ := connectSetup(t)
	if !strings.Contains(hi.help(), "/agents connections") {
		t.Error("help should mention /agents connections in identity mode")
	}
}

// signedInOnlyBroker refuses a connect link for someone who is not signed
// in, as the broker does (404 not_signed_in).
type signedInOnlyBroker struct{ *vendorBroker }

func (b *signedInOnlyBroker) ConnectLink(ctx context.Context, user, vendor, ref string) (string, error) {
	if _, err := b.Token(ctx, user); err != nil {
		return "", err
	}
	return b.vendorBroker.ConnectLink(ctx, user, vendor, ref)
}
