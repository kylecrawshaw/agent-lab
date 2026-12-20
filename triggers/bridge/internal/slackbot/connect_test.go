package slackbot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
)

// vendorBroker is fakeBroker with the step 3 vendor API: what each person's
// tool calls missed, their connections, and the calls the handler made.
type vendorBroker struct {
	*fakeBroker
	vmu       sync.Mutex
	missing   map[string][]string // Slack user -> vendors still to be claimed
	connected map[string]time.Time
	claims    []string // "user|since"
	links     []string // "user|vendor|ref"
	// Step 3d.
	disconnects []string // "user|vendor"
	signOuts    []string
}

func (b *vendorBroker) ClaimMissing(_ context.Context, user string, since time.Time) ([]string, error) {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	b.claims = append(b.claims, user+"|"+since.UTC().Format(time.RFC3339))
	out := b.missing[user]
	delete(b.missing, user)
	return out, nil
}

func (b *vendorBroker) ConnectLink(_ context.Context, user, vendor, ref string) (string, error) {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	if vendor != "linear" {
		return "", identity.ErrUnknownVendor
	}
	b.links = append(b.links, user+"|"+vendor+"|"+ref)
	return "http://localhost:8093/connect/linear/start?state=" + ref, nil
}

func (b *vendorBroker) Connections(_ context.Context, user string) (identity.Connections, error) {
	b.mu.Lock()
	email, signedIn := b.signedIn[user]
	b.mu.Unlock()
	b.vmu.Lock()
	defer b.vmu.Unlock()
	if !signedIn {
		return identity.Connections{}, nil
	}
	at, ok := b.connected[user+"/linear"]
	return identity.Connections{SignedIn: true, Email: email, Vendors: []identity.Connection{
		{Vendor: "linear", Name: "Linear", Connected: ok, ConnectedAt: at, Scopes: []string{"read"}},
	}}, nil
}

func (b *vendorBroker) connect(user string, at time.Time) {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	if b.connected == nil {
		b.connected = map[string]time.Time{}
	}
	b.connected[user+"/linear"] = at
}

func (b *vendorBroker) miss(user string, vendors ...string) {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	if b.missing == nil {
		b.missing = map[string][]string{}
	}
	b.missing[user] = vendors
}

func (b *vendorBroker) linkRef(i int) string {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	return strings.SplitN(b.links[i], "|", 3)[2]
}

// replacingSlack is fakeSlack that can replace an only-you message through
// a click's response URL, as the real client does.
type replacingSlack struct {
	*fakeSlack
	replaced []posted // as holds the response URL
}

func (r *replacingSlack) ReplaceEphemeral(_ context.Context, responseURL, text string, blocks []slack.Block) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replaced = append(r.replaced, posted{text: text, as: responseURL, blocks: blocks})
	return nil
}

// connectSetup is identitySetup with the vendor API on the broker.
func connectSetup(t *testing.T) (*Handler, *replacingSlack, *fakeKagent, *vendorBroker) {
	t.Helper()
	h, fs, fk, fb, _ := identitySetup(t)
	vb := &vendorBroker{fakeBroker: fb}
	rs := &replacingSlack{fakeSlack: fs}
	h.Identity = vb
	h.Slack = rs
	return h, rs, fk, vb
}

// buttonOf returns the button with actionID in a message's blocks.
func buttonOf(t *testing.T, p posted, actionID string) *slack.ButtonBlockElement {
	t.Helper()
	for _, el := range actionsOf(t, p.blocks) {
		if b, ok := el.(*slack.ButtonBlockElement); ok && b.ActionID == actionID {
			return b
		}
	}
	t.Fatalf("no %s button in %+v", actionID, p)
	return nil
}

// askLinear: Bob asks the project coordinator about their Linear issues, and
// the broker records that the run needed Linear, which Bob has not connected.
func askLinear(t *testing.T) (*Handler, *replacingSlack, *fakeKagent, *vendorBroker) {
	t.Helper()
	h, fs, fk, vb := connectSetup(t)
	vb.miss("UBOB", "linear")
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> which of my Mobile issues are late?", TS: "7.1", Mention: true})
	if len(fk.calls) != 1 {
		t.Fatalf("kagent calls = %d, want 1", len(fk.calls))
	}
	return h, fs, fk, vb
}

func TestMissingVendorOffersConnectToTheRequesterOnly(t *testing.T) {
	h, fs, _, vb := askLinear(t)
	if len(fs.replies) != 1 {
		t.Fatalf("replies = %+v, want the answer", fs.replies)
	}
	if len(fs.signIns) != 1 {
		t.Fatalf("only-you messages = %+v, want one Connect offer", fs.signIns)
	}
	offer := fs.signIns[0]
	if offer.as != "UBOB" || offer.channel != "CGEN" || offer.thread != "7.1" {
		t.Errorf("offer went to %q in %s/%s, want Bob in their thread", offer.as, offer.channel, offer.thread)
	}
	if !strings.Contains(offer.text, "didn't use Linear because your Linear account isn't connected") {
		t.Errorf("text = %q", offer.text)
	}
	ref := vb.linkRef(0)
	btn := buttonOf(t, offer, ActionConnect)
	if btn.URL != "http://localhost:8093/connect/linear/start?state="+ref || btn.Text.Text != "Connect Linear" {
		t.Errorf("button = %q %q", btn.Text.Text, btn.URL)
	}
	if vb.links[0] != "UBOB|linear|"+ref || ref == "" {
		t.Errorf("connect link request = %q", vb.links[0])
	}
	rec, ok, _ := h.held().peek(ref)
	if !ok || rec.Kind != heldRerun || rec.Vendor != "linear" || rec.Text != "which of my Mobile issues are late?" || rec.In.User != "UBOB" {
		t.Errorf("Run again record = %+v, %v", rec, ok)
	}
	// The claim asks from the start of the turn, a little earlier for clock skew.
	if len(vb.claims) != 1 || !strings.HasPrefix(vb.claims[0], "UBOB|") {
		t.Fatalf("claims = %q", vb.claims)
	}
	since, _ := time.Parse(time.RFC3339, strings.TrimPrefix(vb.claims[0], "UBOB|"))
	if d := time.Since(since); d < missingSkew-time.Second || d > time.Minute {
		t.Errorf("since = %s, %s ago", since, d)
	}
}

func TestNoMissingVendorPostsNothing(t *testing.T) {
	h, fs, fk, vb := connectSetup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UALICE", Text: "<@UBOT> how many PTO days?", TS: "8.1", Mention: true})
	if len(fk.calls) != 1 || len(fs.replies) != 1 {
		t.Fatalf("calls = %d, replies = %d", len(fk.calls), len(fs.replies))
	}
	if len(fs.signIns) != 0 || len(vb.links) != 0 {
		t.Errorf("nothing was missing, but: %+v %q", fs.signIns, vb.links)
	}
	if len(vb.claims) != 1 {
		t.Errorf("claims = %q, want one per turn", vb.claims)
	}
}

func TestNoConnectOfferOutsideIdentityMode(t *testing.T) {
	h, fs, _ := setup(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> my issues?", TS: "8.2", Mention: true})
	if len(fs.replies) != 1 || len(fs.signIns) != 0 {
		t.Errorf("replies = %+v, only-you = %+v", fs.replies, fs.signIns)
	}
}

func TestVendorConnectedOffersRunAgainOnceConfirmed(t *testing.T) {
	h, fs, _, vb := askLinear(t)
	ctx := context.Background()
	ref := vb.linkRef(0)
	ev := IdentityEvent{Type: EventVendorConnected, SlackTeam: "T1", SlackUser: "UBOB", Vendor: "linear", Ref: ref}
	// Not connected yet: the broker does not confirm the event.
	h.IdentityEvent(ctx, ev)
	if len(fs.signIns) != 1 {
		t.Fatalf("an unconfirmed event posted %+v", fs.signIns[1:])
	}
	vb.connect("UBOB", time.Now())
	h.IdentityEvent(ctx, ev)
	h.IdentityEvent(ctx, ev) // delivered again
	if len(fs.signIns) != 2 {
		t.Fatalf("only-you messages = %d, want the Run again offer once", len(fs.signIns))
	}
	offer := fs.signIns[1]
	if offer.as != "UBOB" || offer.channel != "CGEN" || offer.thread != "7.1" || !strings.Contains(offer.text, "Linear is connected.") {
		t.Errorf("offer = %+v", offer)
	}
	if btn := buttonOf(t, offer, ActionRerun); btn.Value != ref || btn.Text.Text != "Run again" {
		t.Errorf("button = %q value %q", btn.Text.Text, btn.Value)
	}
	// A signed_in event does not replay a Run again record as a held message.
	h.IdentityEvent(ctx, IdentityEvent{Type: EventSignedIn, SlackTeam: "T1", SlackUser: "UBOB", Ref: "x"})
	if _, ok, _ := h.held().peek(ref); !ok {
		t.Error("the Run again record was taken by a sign-in replay")
	}
}

func TestRunAgainResendsInTheSameSessionWithANewMessageID(t *testing.T) {
	h, fs, fk, vb := askLinear(t)
	ctx := context.Background()
	ref := vb.linkRef(0)
	vb.connect("UBOB", time.Now())
	h.IdentityEvent(ctx, IdentityEvent{Type: EventVendorConnected, SlackTeam: "T1", SlackUser: "UBOB", Vendor: "linear", Ref: ref})

	click := Action{Channel: "CGEN", MessageTS: "7.9", ThreadTS: "7.1", User: "UBOB", ActionID: ActionRerun, Value: ref,
		ResponseURL: "https://hooks.slack.com/actions/T1/1/x"}
	h.HandleAction(ctx, click)
	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want the question sent again", len(fk.calls))
	}
	if got := fk.calls[1].Message.Parts[0].Content; got != a2atypes.Text("which of my Mobile issues are late?") {
		t.Errorf("re-sent text = %q", got)
	}
	if contextOf(fk, 1) != "ctx-1" {
		t.Errorf("context = %q, want the first run's Session", contextOf(fk, 1))
	}
	first, again := fk.calls[0].Message.ID, fk.calls[1].Message.ID
	if again == first || again == "" {
		t.Errorf("message id = %q, first run's = %q: kagent 1.1.0 would return the earlier task", again, first)
	}
	if len(fs.replies) != 2 || fs.replies[1].thread != "7.1" {
		t.Errorf("replies = %+v, want the new answer in Bob's thread", fs.replies)
	}
	if len(fs.replaced) != 1 || fs.replaced[0].as != click.ResponseURL || !strings.Contains(fs.replaced[0].text, "Running your question again") {
		t.Errorf("clicked message = %+v, want it replaced so the button is gone", fs.replaced)
	}
	// A second click does nothing.
	h.HandleAction(ctx, click)
	if len(fk.calls) != 2 {
		t.Errorf("kagent calls = %d after a second click", len(fk.calls))
	}
	// A Retry of that message elsewhere uses yet another id.
	if messageID("CGEN", "7.1/retry-1") == again {
		t.Error("Run again's message id collides with Retry's")
	}
}

func TestRunAgainRefusesSomeoneElse(t *testing.T) {
	h, fs, fk, vb := askLinear(t)
	ctx := context.Background()
	ref := vb.linkRef(0)
	h.HandleAction(ctx, Action{Channel: "CGEN", MessageTS: "7.9", ThreadTS: "7.1", User: "UALICE", ActionID: ActionRerun, Value: ref})
	if len(fk.calls) != 1 {
		t.Fatalf("someone else's click ran the question")
	}
	refused := false
	for _, e := range fs.ephemerals {
		refused = refused || (e.as == "UALICE" && strings.Contains(e.text, "Only <@UBOB> can run this again"))
	}
	if !refused {
		t.Errorf("no refusal for Alice: %+v", fs.ephemerals)
	}
	// Bob can still use it.
	h.HandleAction(ctx, Action{Channel: "CGEN", MessageTS: "7.9", ThreadTS: "7.1", User: "UBOB", ActionID: ActionRerun, Value: ref})
	if len(fk.calls) != 2 {
		t.Errorf("kagent calls = %d, want Bob's Run again to work", len(fk.calls))
	}
}

func TestExpiredRunAgainAsksToAskAgain(t *testing.T) {
	h, fs, fk, vb := askLinear(t)
	ctx := context.Background()
	ref := vb.linkRef(0)
	later := time.Now().Add(rerunTTL + time.Minute)
	h.now = func() time.Time { return later }
	h.HandleAction(ctx, Action{Channel: "CGEN", MessageTS: "7.9", ThreadTS: "7.1", User: "UBOB", ActionID: ActionRerun, Value: ref})
	if len(fk.calls) != 1 {
		t.Fatalf("an expired Run again ran the question")
	}
	told := false
	for _, e := range fs.ephemerals {
		told = told || (e.as == "UBOB" && e.thread == "7.1" && strings.Contains(e.text, "Please ask again"))
	}
	if !told {
		t.Errorf("Bob was not told to ask again: %+v", fs.ephemerals)
	}
	if _, ok, _ := h.held().peek(ref); ok {
		t.Error("the expired record was kept")
	}
}

func TestRunAgainRecordsDoNotCountTowardHeldMessages(t *testing.T) {
	s, _ := OpenHeldStore(t.TempDir())
	for i := 0; i < maxHeld; i++ {
		if err := s.put(newRef(), heldRecord{In: Inbound{User: "UBOB"}, Kind: heldRerun}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.put("m", heldFor("UBOB", "hello")); err != nil {
		t.Errorf("a held message was refused because of Run again records: %v", err)
	}
	fresh, _, _ := s.takeUser("UBOB")
	if len(fresh) != 1 || fresh[0].Text != "hello" {
		t.Errorf("takeUser = %+v, want only the held message", fresh)
	}
	if n, _ := s.forgetUser("UBOB"); n != maxHeld {
		t.Errorf("forgetUser removed %d, want the %d Run again records", n, maxHeld)
	}
}

// A run that needed Linear only after an approval resumed it: once the
// resumed answer is posted, the requester gets the Connect offer, without Run
// again, since there is no question of theirs to send again.
func TestResumedApprovalOffersConnectOnly(t *testing.T) {
	h, fs, fk, vb := connectSetup(t)
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = approvalPayload()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UBOB", Text: "finance: refund order 7", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.signIns) != 0 || len(vb.claims) != 1 {
		t.Fatalf("replies %+v, only-you %+v, claims %q", fs.replies, fs.signIns, vb.claims)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	vb.miss("UBOB", "linear") // the approved call needed Linear
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UBOB", ActionID: ActionApprove, Value: approve.Value})
	if got := fs.replies[len(fs.replies)-1].text; !strings.HasPrefix(got, "resumed") {
		t.Fatalf("resumed answer not posted: %q", got)
	}
	if len(vb.claims) != 2 || len(fs.signIns) != 1 {
		t.Fatalf("claims %q, only-you %+v; want one claim after the resume and one offer", vb.claims, fs.signIns)
	}
	offer := fs.signIns[0]
	if offer.as != "UBOB" || offer.channel != "D9" || offer.thread != "9.1" {
		t.Errorf("offer went to %q in %s/%s", offer.as, offer.channel, offer.thread)
	}
	if strings.Contains(offer.text+fmt.Sprint(offer.blocks), "run your question again") || buttonOf(t, offer, ActionConnect).Text.Text != "Connect Linear" {
		t.Errorf("want a Connect-only offer, got %+v", offer)
	}
	if len(vb.links) != 1 || vb.links[0] != "UBOB|linear|" {
		t.Errorf("connect link requests = %q, want no ref", vb.links)
	}
	// A question answered after a resume gets the same.
	h2, fs2, fk2, vb2 := connectSetup(t)
	fk2.state = a2atypes.TaskStateInputRequired
	fk2.approval = askPayload()
	h2.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UBOB", Text: "it: set up a database", TS: "9.1"})
	blocks := fs2.replies[0].blocks
	submit := blocks[len(blocks)-1].(*slack.ActionBlock).Elements.ElementSet[0].(*slack.ButtonBlockElement)
	fk2.state = ""
	vb2.miss("UBOB", "linear")
	h2.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UBOB", ActionID: ActionAnswer, Value: submit.Value,
		Values: map[string][]string{"q0": {"1"}, "q1": {"0"}, "q2": {"x"}}})
	if len(fs2.signIns) != 1 || len(vb2.links) != 1 || vb2.links[0] != "UBOB|linear|" {
		t.Errorf("question: only-you %+v, links %q", fs2.signIns, vb2.links)
	}
}

// ClaimMissing goes by person and time, so while another run of Bob's is in
// flight a missed vendor may be that run's: the Connect offer still comes,
// but without Run again, which could send the wrong question again.
func TestOverlappingRunsOfOnePersonGetConnectWithoutRunAgain(t *testing.T) {
	h, fs, fk, vb := connectSetup(t)
	ctx := context.Background()
	other := h.startPersonRun("UBOB") // Bob's question in another thread, still running
	vb.miss("UBOB", "linear")
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> which of my Mobile issues are late?", TS: "7.1", Mention: true})
	if len(fk.calls) != 1 || len(fs.signIns) != 1 {
		t.Fatalf("calls = %d, only-you = %+v; want one Connect offer", len(fk.calls), fs.signIns)
	}
	offer := fs.signIns[0]
	if buttonOf(t, offer, ActionConnect).Text.Text != "Connect Linear" || strings.Contains(offer.text+fmt.Sprint(offer.blocks), "run your question again") {
		t.Errorf("want a Connect-only offer, got %+v", offer)
	}
	if len(vb.links) != 1 || vb.links[0] != "UBOB|linear|" {
		t.Errorf("connect link requests = %q, want no ref", vb.links)
	}
	if !other() {
		t.Error("the other run was not told it overlapped")
	}
	// With nothing else running, the next turn gets Run again as usual.
	vb.miss("UBOB", "linear")
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "UBOB", Text: "<@UBOT> and my Web issues?", TS: "7.5", Mention: true})
	if len(vb.links) != 2 || vb.linkRef(1) == "" {
		t.Errorf("connect link requests = %q, want a ref on the second", vb.links)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.personRuns) != 0 {
		t.Errorf("runs still in flight: %v", h.personRuns)
	}
}
