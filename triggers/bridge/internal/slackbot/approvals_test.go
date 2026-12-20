package slackbot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

func lastApprovals(t *testing.T, fk *fakeKagent) []map[string]any {
	t.Helper()
	msg := fk.calls[len(fk.calls)-1].Message
	payload, _ := msg.Metadata[a2a.HITLExtensionURI].(map[string]any)
	raw, _ := payload["approvals"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.(map[string]any))
	}
	return out
}

func TestEachCallDecidedOnItsOwnWithAReason(t *testing.T) {
	h, fs, fk, act := pausedRun(t)
	// Two calls: one choice each, a reason box and a Submit button.
	var radios int
	for _, b := range fs.replies[0].blocks {
		if in, ok := b.(*slack.InputBlock); ok {
			if _, ok := in.Element.(*slack.RadioButtonsBlockElement); ok {
				radios++
			}
		}
	}
	if radios != 2 {
		t.Fatalf("want one choice per call, got %d", radios)
	}
	act.ActionID = ActionDecideEach
	act.Values = map[string][]string{"d0": {"reject"}}
	calls := len(fk.calls)
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls || len(fs.ephemerals) != 1 {
		t.Fatalf("an incomplete choice must not be sent")
	}
	act.Values = map[string][]string{"d0": {"reject"}, "d1": {"approve"}, "reason": {"Over the $500 limit"}}
	h.HandleAction(context.Background(), act)
	got := lastApprovals(t, fk)
	if len(got) != 2 || got[0]["approved"] != false || got[0]["rejection_reason"] != "Over the $500 limit" || got[1]["approved"] != true {
		t.Fatalf("approvals = %#v", got)
	}
	if _, ok := got[1]["rejection_reason"]; ok {
		t.Errorf("an approved call carries no reason")
	}
	note := fs.updates[0].text
	if !strings.Contains(note, "1 rejected, 2 approved") || !strings.Contains(note, "Over the $500 limit") {
		t.Errorf("note = %q", note)
	}
}

func TestRejectAllUsesTheTypedReason(t *testing.T) {
	h, _, fk, act := pausedRun(t)
	act.ActionID = ActionReject
	act.Values = map[string][]string{"reason": {"  not in prod  "}}
	h.HandleAction(context.Background(), act)
	for _, a := range lastApprovals(t, fk) {
		if a["approved"] != false || a["rejection_reason"] != "not in prod" {
			t.Errorf("approval = %#v", a)
		}
	}
}

func TestLongArgumentsCanBeShownInFull(t *testing.T) {
	h, fs, fk := setup(t)
	fk.state = "TASK_STATE_INPUT_REQUIRED"
	fk.approval = map[string]any{"type": "tool_approval_request", "tools": []any{
		map[string]any{"id": "tool-1", "name": "bulk_update", "args": map[string]any{"rows": strings.Repeat("x", 2000)}},
	}}
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "finance: fix them", TS: "9.1"})
	var show *slack.ButtonBlockElement
	for _, e := range actionsOf(t, fs.replies[0].blocks) {
		if b := e.(*slack.ButtonBlockElement); b.ActionID == ActionShowArgs {
			show = b
		}
	}
	if show == nil {
		t.Fatalf("clipped arguments need a Show button")
	}
	h.HandleAction(context.Background(), Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UANY", ActionID: ActionShowArgs, Value: show.Value, TriggerID: "trig"})
	if len(fs.views) != 1 {
		t.Fatalf("no modal opened")
	}
	var all string
	for _, b := range fs.views[0].Blocks.BlockSet {
		all += b.(*slack.SectionBlock).Text.Text
	}
	if strings.Count(all, "x") < 2000 {
		t.Errorf("modal does not hold the full arguments")
	}
}

func TestApproverGroupsAndAgentPolicy(t *testing.T) {
	h, fs, fk, act := pausedRun(t) // finance-ops
	f := false
	h.Config.AgentApprovals = map[string]ApprovalPolicy{
		"kagent/finance-ops": {ApproverGroups: []string{"SFIN"}, RequesterCanApprove: &f},
	}
	fs.groups = map[string][]string{"SFIN": {"UCFO"}}
	calls := len(fk.calls)
	h.HandleAction(context.Background(), act) // the requester, no longer allowed
	if len(fk.calls) != calls || !strings.Contains(fs.ephemerals[0].text, "<!subteam^SFIN>") {
		t.Fatalf("requester should be refused and pointed at the group: %+v", fs.ephemerals)
	}
	act.User = "UCFO"
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls+1 {
		t.Errorf("a group member should decide")
	}
	if _, err := ParseConfig([]byte("defaultAgent: kagent/x\nagentApprovals: {kagent/y: {requesterCanApprove: false}}\n")); err == nil {
		t.Errorf("a policy nobody can satisfy should be refused")
	}
	if _, err := ParseConfig([]byte("defaultAgent: kagent/x\napproverGroups: [finance]\n")); err == nil {
		t.Errorf("a group must be an ID")
	}
}

func TestPendingApprovalSurvivesARestart(t *testing.T) {
	h, fs, fk := setup(t)
	store, err := OpenWaitStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.Waits = store
	h.Config.approvalExpire = time.Hour
	fk.state = "TASK_STATE_INPUT_REQUIRED"
	fk.approval = approvalPayload()
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "finance: refund", TS: "9.1"})
	recs, _ := store.all()
	if len(recs) != 1 {
		t.Fatalf("pending approval not stored: %v", recs)
	}

	// A new bot process, an hour later: the timeout fires on restore.
	h2, fs2, _ := setup(t)
	h2.Send, h2.Respond, h2.Task = h.Send, h.Respond, h.Task
	h2.Waits = store
	h2.Config.approvalExpire = time.Hour
	h2.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	h2.RestoreWaits(context.Background())
	waitFor(t, "the timeout", func() bool { _, n := fs2.counts(); return n == 1 })
	if !strings.Contains(fs2.updates[0].text, "nobody decided") {
		t.Errorf("update = %q", fs2.updates[0].text)
	}
	if recs, _ := store.all(); len(recs) != 0 {
		t.Errorf("decided approval still stored: %v", recs)
	}
	_ = fs
}
