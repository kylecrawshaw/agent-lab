package slackbot

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// streamKagent adds streaming and cancel to fakeKagent: each run calls one
// tool (lookup_policy), and can be held open until released or canceled.
type streamKagent struct {
	*fakeKagent
	hold     chan struct{} // when set, runs wait on it before they finish
	canceled chan struct{}
	once     sync.Once
	fail     int // the next n sends fail with a busy error
}

func (s *streamKagent) SendStreamingMessage(ctx context.Context, req *a2atypes.SendMessageRequest) iter.Seq2[a2atypes.Event, error] {
	return func(yield func(a2atypes.Event, error) bool) {
		s.mu.Lock()
		if s.fail > 0 {
			s.fail--
			s.mu.Unlock()
			yield(nil, errors.New("agent exploded"))
			return
		}
		s.mu.Unlock()
		ctxID := req.Message.ContextID
		if ctxID == "" {
			ctxID = "ctx-s"
		}
		if !yield(&a2atypes.TaskStatusUpdateEvent{TaskID: "t", ContextID: ctxID, Status: a2atypes.TaskStatus{State: a2atypes.TaskStateWorking}}, nil) {
			return
		}
		call := a2atypes.NewDataPart(map[string]any{"id": "c1", "name": "lookup_policy", "args": map[string]any{"q": "pto"}})
		call.Metadata = map[string]any{"kagent.dev/a2a/part-type": "function_call"}
		if !yield(&a2atypes.TaskArtifactUpdateEvent{TaskID: "t", ContextID: ctxID, Artifact: &a2atypes.Artifact{ID: "a1", Parts: a2atypes.ContentParts{call}}}, nil) {
			return
		}
		if s.hold != nil {
			select {
			case <-s.hold:
			case <-s.canceled:
				yield(&a2atypes.TaskStatusUpdateEvent{TaskID: "t", ContextID: ctxID, Status: a2atypes.TaskStatus{State: a2atypes.TaskStateCanceled}}, nil)
				return
			case <-ctx.Done():
				return
			}
		}
		done := a2atypes.NewDataPart(map[string]any{"id": "c1", "name": "lookup_policy", "response": map[string]any{"ok": true}})
		done.Metadata = map[string]any{"kagent.dev/a2a/part-type": "function_response"}
		if !yield(&a2atypes.TaskArtifactUpdateEvent{TaskID: "t", ContextID: ctxID, Append: true, Artifact: &a2atypes.Artifact{ID: "a1", Parts: a2atypes.ContentParts{done}}}, nil) {
			return
		}
		res, err := s.fakeKagent.SendMessage(ctx, req)
		if err != nil {
			yield(nil, err)
			return
		}
		task := res.(*a2atypes.Task)
		if task.ContextID == "ctx-1" && req.Message.ContextID == "" {
			task.ContextID = ctxID
		}
		yield(task, nil)
	}
}

func (s *streamKagent) CancelTask(_ context.Context, req *a2atypes.CancelTaskRequest) (*a2atypes.Task, error) {
	s.once.Do(func() { close(s.canceled) })
	return &a2atypes.Task{ID: req.ID, ContextID: "ctx-s", Status: a2atypes.TaskStatus{State: a2atypes.TaskStateCanceled}}, nil
}

func setupStream(t *testing.T) (*Handler, *fakeSlack, *streamKagent) {
	t.Helper()
	h, fs, fk := setup(t)
	sk := &streamKagent{fakeKagent: fk, canceled: make(chan struct{})}
	fk.stream = sk
	url := fk.url
	h.Stream = func(ctx context.Context, userID string, req a2a.Request, obs a2a.Observer) (*a2a.Result, error) {
		return (&a2a.Client{GatewayURL: url, UserID: userID}).Stream(ctx, req, obs)
	}
	h.RespondStream = func(ctx context.Context, userID string, req a2a.Response, obs a2a.Observer) (*a2a.Result, error) {
		return (&a2a.Client{GatewayURL: url, UserID: userID}).RespondStream(ctx, req, obs)
	}
	h.Cancel = func(ctx context.Context, userID, ns, agent, taskID string) (*a2a.Result, error) {
		return (&a2a.Client{GatewayURL: url, UserID: userID}).Cancel(ctx, ns, agent, taskID)
	}
	oldLive, oldStop := liveInterval, stopAfter
	liveInterval, stopAfter = 10*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { liveInterval, stopAfter = oldLive, oldStop })
	return h, fs, sk
}

func TestStreamingRunShowsToolSteps(t *testing.T) {
	h, fs, _ := setupStream(t)
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> pto carry over?", TS: "1.1", Mention: true})
	got := strings.Join(fs.streams, "\n")
	if !strings.Contains(got, "start CGEN/1.1 for U1 [Calling lookup_policy:") || !strings.Contains(got, "[Calling lookup_policy:complete]") {
		t.Fatalf("streams = %s", got)
	}
	if !strings.HasPrefix(fs.streams[len(fs.streams)-1], "stop s.1") {
		t.Errorf("stream not stopped: %v", fs.streams)
	}
	last := fs.replies[len(fs.replies)-1]
	if !strings.Contains(last.text, "*Answer* to: pto carry over?") || fs.turns["CGEN/1.1"].ContextID != "ctx-s" {
		t.Errorf("answer = %q, turns = %+v", last.text, fs.turns)
	}
}

func TestStopCancelsTheRun(t *testing.T) {
	h, fs, sk := setupStream(t)
	sk.hold = make(chan struct{})
	done := make(chan struct{})
	go func() {
		h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "long job", TS: "2.1"})
		close(done)
	}()
	waitFor(t, "the Stop button", func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		for _, r := range fs.replies {
			if len(r.blocks) == 2 && strings.Contains(r.text, "Still working") {
				return true
			}
		}
		return false
	})
	// A stranger can't stop it; the requester can, by typing "stop".
	h.Stop(context.Background(), "D1", "2.1", "USTRANGER")
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "stop", TS: "2.2", ThreadTS: "2.1"})
	<-done
	last := fs.replies[len(fs.replies)-1]
	if !strings.Contains(last.text, "Stopped by <@U1>") {
		t.Errorf("last reply = %q", last.text)
	}
	if len(fs.deleted) != 1 || len(fs.ephemerals) != 1 {
		t.Errorf("stop button not removed (%v) or stranger not refused (%v)", fs.deleted, fs.ephemerals)
	}
}

func TestMessagesWaitForTheRunningTurn(t *testing.T) {
	h, fs, sk := setupStream(t)
	sk.hold = make(chan struct{})
	done := make(chan struct{})
	go func() {
		h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "first", TS: "3.1"})
		close(done)
	}()
	waitFor(t, "the first run", func() bool { return h.busy("D1/3.1") })
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "second", TS: "3.2", ThreadTS: "3.1"})
	if !contains(fs.reactions, "+hourglass_flowing_sand") {
		t.Fatalf("queued message not marked: %v", fs.reactions)
	}
	close(sk.hold)
	<-done
	var answers []string
	for _, r := range fs.replies {
		if strings.Contains(r.text, "*Answer* to:") {
			answers = append(answers, r.text)
		}
	}
	if len(answers) != 2 || !strings.Contains(answers[1], "second") {
		t.Errorf("answers = %q", answers)
	}
}

func TestFailedRunOffersRetry(t *testing.T) {
	h, fs, sk := setupStream(t)
	sk.fail = 1
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "flaky", TS: "4.1"})
	errMsg := fs.replies[len(fs.replies)-1]
	if len(errMsg.blocks) != 2 || !strings.Contains(errMsg.text, "couldn't reach") {
		t.Fatalf("error = %+v", errMsg)
	}
	btn := errMsg.blocks[1].(*slack.ActionBlock).Elements.ElementSet[0].(*slack.ButtonBlockElement)
	h.HandleAction(context.Background(), Action{Channel: "D1", MessageTS: "9.2", ThreadTS: "4.1", User: "U1", ActionID: ActionRetry, Value: btn.Value})
	if last := fs.replies[len(fs.replies)-1]; !strings.Contains(last.text, "*Answer* to: flaky") {
		t.Errorf("retry answer = %q", last.text)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
