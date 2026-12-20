package a2a

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// Step is one tool call the agent made, read from the run's data parts.
type Step struct {
	ID   string
	Name string
	// Agent is set for an invoke_agent call: the agent it handed work to.
	Agent string
	Done  bool
	Error bool
}

// Progress is what a streaming run looks like so far. It is handed to the
// caller after every event, so a Slack message can follow the run.
type Progress struct {
	TaskID    string
	ContextID string
	State     string
	// Text is the answer so far (thoughts left out).
	Text  string
	Steps []Step
}

// Observer is called with the run's progress after each streamed event.
type Observer func(Progress)

// maxEventSize bounds one server-sent event, so a runaway artifact can't
// exhaust the bot's memory.
const maxEventSize = 4 << 20

// partTypeKeys are the metadata keys kagent and ADK use to mark a data part
// as a tool call or a tool result.
var partTypeKeys = []string{"kagent.dev/a2a/part-type", "kagent_type", "adk_type"}

const thoughtKey = "kagent.dev/a2a/thought"

// IsNotAccepted reports an error kagent returns when the Session is still
// busy with another message: nothing was sent, and the same message can be
// retried shortly (KAGENT_SEND_NOT_ACCEPTED).
func IsNotAccepted(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "KAGENT_SEND_NOT_ACCEPTED") || strings.Contains(err.Error(), "input was not accepted"))
}

// Stream sends one message with SendStreamingMessage and follows the run
// until it settles: a terminal state, input-required or auth-required. If
// the stream breaks first it subscribes to the task again, then falls back
// to reading it. It retries a busy Session (IsNotAccepted) for up to
// notAcceptedWait before giving up.
func (c *Client) Stream(ctx context.Context, r Request, observe Observer) (*Result, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(r.Text))
	if r.MessageID != "" {
		msg.ID = r.MessageID
	}
	msg.Metadata = r.Metadata
	msg.ContextID = r.ContextID
	msg.Parts = append(msg.Parts, r.Parts...)
	return c.streamMessage(ctx, r.Namespace, r.Agent, msg, r.HITL, observe)
}

// RespondStream is Respond, followed live.
func (c *Client) RespondStream(ctx context.Context, r Response, observe Observer) (*Result, error) {
	msg, err := responseMessage(r)
	if err != nil {
		return nil, err
	}
	return c.streamMessage(ctx, r.Namespace, r.Agent, msg, true, observe)
}

// notAcceptedWait is how long a busy Session is retried.
var notAcceptedWait = 2 * time.Minute

func (c *Client) streamMessage(ctx context.Context, namespace, agent string, msg *a2a.Message, hitl bool, observe Observer) (*Result, error) {
	run := &runState{artifacts: map[string]*a2a.Artifact{}, steps: map[string]*Step{}}
	deadline := time.Now().Add(notAcceptedWait)
	backoff := 500 * time.Millisecond
	for {
		err := c.stream(ctx, namespace, agent, "SendStreamingMessage", msg.ID,
			&a2a.SendMessageRequest{Message: msg}, hitl, run, observe)
		if IsNotAccepted(err) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < 5*time.Second {
				backoff *= 2
			}
			continue
		}
		if err != nil && run.taskID == "" {
			return nil, err // nothing started: a real failure
		}
		break
	}
	return c.settle(ctx, namespace, agent, hitl, run, observe)
}

// settle follows a run whose stream ended before it settled: it subscribes
// to the task again a few times, then reads it.
func (c *Client) settle(ctx context.Context, namespace, agent string, hitl bool, run *runState, observe Observer) (*Result, error) {
	for attempt := 0; !run.settled() && attempt < 5 && run.taskID != ""; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		_ = c.stream(ctx, namespace, agent, "SubscribeToTask", run.taskID+"/sub",
			&a2a.SubscribeToTaskRequest{ID: a2a.TaskID(run.taskID)}, hitl, run, observe)
	}
	if !run.settled() && run.taskID != "" {
		raw, err := c.call(ctx, namespace, agent, "GetTask", run.taskID, &a2a.GetTaskRequest{ID: a2a.TaskID(run.taskID)}, hitl)
		if err != nil {
			return nil, err
		}
		var task a2a.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			return nil, fmt.Errorf("a2a %s: decode task: %w", agent, err)
		}
		run.apply(&task)
	}
	return run.result(), nil
}

// Follow watches a task someone else started until it settles: it
// subscribes to it, then reads it. It is how the Slack bot picks up a run a
// webhook or an Event started, to show its approvals and questions.
func (c *Client) Follow(ctx context.Context, namespace, agent, taskID string) (*Result, error) {
	run := &runState{taskID: taskID, artifacts: map[string]*a2a.Artifact{}, steps: map[string]*Step{}}
	return c.settle(ctx, namespace, agent, true, run, nil)
}

// Cancel asks kagent to stop a task.
func (c *Client) Cancel(ctx context.Context, namespace, agent, taskID string) (*Result, error) {
	if taskID == "" {
		return nil, fmt.Errorf("a2a %s: a task id is required", agent)
	}
	raw, err := c.call(ctx, namespace, agent, "CancelTask", taskID+"/cancel", &a2a.CancelTaskRequest{ID: a2a.TaskID(taskID)}, true)
	if err != nil {
		return nil, err
	}
	var task a2a.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, fmt.Errorf("a2a %s: decode task: %w", agent, err)
	}
	return summarise(&task), nil
}

// stream makes one streaming JSON-RPC call and applies every event to run.
func (c *Client) stream(ctx context.Context, namespace, agent, method, id string, params any, hitl bool, run *runState, observe Observer) error {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	// Every connection, reconnects included, asks for credentials again,
	// and they say which gateway it goes to.
	cred, err := c.credentials(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(cred, namespace, agent), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("A2A-Version", protocolVersion)
	if hitl {
		req.Header.Set("A2A-Extensions", HITLExtensionURI)
	}
	c.authorize(req, cred)
	hc := c.StreamHTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("a2a %s: HTTP %d: %s", agent, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		// An error before the stream started comes back as plain JSON-RPC.
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEventSize))
		if err != nil {
			return err
		}
		return run.event(agent, raw, observe)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxEventSize)
	var data []byte
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
		case line == "" && len(data) > 0:
			if err := run.event(agent, data, observe); err != nil {
				return err
			}
			data = data[:0]
			if run.settled() {
				return nil
			}
		}
	}
	if len(data) > 0 {
		if err := run.event(agent, data, observe); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// runState folds stream events into the task they describe.
type runState struct {
	taskID, contextID, state string
	status                   *a2a.Message
	order                    []string
	artifacts                map[string]*a2a.Artifact
	stepOrder                []string
	steps                    map[string]*Step
}

func (r *runState) settled() bool {
	switch a2a.TaskState(r.state) {
	case a2a.TaskStateInputRequired, a2a.TaskStateAuthRequired:
		return true
	}
	return r.state != "" && a2a.TaskState(r.state).Terminal()
}

// event decodes one JSON-RPC response from the stream and applies it.
func (r *runState) event(agent string, raw []byte, observe Observer) error {
	var out rpcResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("a2a %s: decode event: %w", agent, err)
	}
	if out.Error != nil {
		return out.Error.err(agent)
	}
	var ev a2a.StreamResponse
	if err := json.Unmarshal(out.Result, &ev); err != nil {
		return fmt.Errorf("a2a %s: decode event: %w", agent, err)
	}
	switch v := ev.Event.(type) {
	case *a2a.Task:
		r.apply(v)
	case *a2a.TaskStatusUpdateEvent:
		r.taskID, r.contextID = string(v.TaskID), v.ContextID
		r.state = string(v.Status.State)
		if v.Status.Message != nil {
			r.status = v.Status.Message
			r.scanParts(v.Status.Message.Parts)
		}
	case *a2a.TaskArtifactUpdateEvent:
		r.taskID, r.contextID = string(v.TaskID), v.ContextID
		r.artifact(v.Artifact, v.Append)
	case *a2a.Message:
		if r.contextID == "" {
			r.contextID = v.ContextID
		}
		if r.taskID == "" {
			r.taskID = string(v.TaskID)
		}
		r.artifact(&a2a.Artifact{ID: a2a.ArtifactID("message-" + v.ID), Parts: v.Parts}, false)
		if r.state == "" {
			r.state = string(a2a.TaskStateCompleted)
		}
	}
	if observe != nil {
		observe(r.progress())
	}
	return nil
}

func (r *runState) apply(t *a2a.Task) {
	r.taskID, r.contextID, r.state = string(t.ID), t.ContextID, string(t.Status.State)
	if t.Status.Message != nil {
		r.status = t.Status.Message
		r.scanParts(t.Status.Message.Parts)
	}
	for _, art := range t.Artifacts {
		r.artifact(art, false)
	}
}

func (r *runState) artifact(art *a2a.Artifact, appendTo bool) {
	if art == nil {
		return
	}
	id := string(art.ID)
	if id == "" {
		id = fmt.Sprintf("artifact-%d", len(r.order))
	}
	cur, ok := r.artifacts[id]
	switch {
	case !ok:
		cp := *art
		cp.Parts = append(a2a.ContentParts(nil), art.Parts...)
		r.artifacts[id] = &cp
		r.order = append(r.order, id)
	case appendTo:
		cur.Parts = append(cur.Parts, art.Parts...)
	default:
		cur.Parts = append(a2a.ContentParts(nil), art.Parts...)
	}
	r.scanParts(art.Parts)
}

// scanParts records tool calls and their results as steps.
func (r *runState) scanParts(parts a2a.ContentParts) {
	for _, p := range parts {
		d, ok := p.Content.(a2a.Data)
		if !ok {
			continue
		}
		m, ok := d.Value.(map[string]any)
		if !ok {
			continue
		}
		kind := ""
		for _, k := range partTypeKeys {
			if v, ok := p.Metadata[k].(string); ok {
				kind = v
				break
			}
		}
		name, _ := m["name"].(string)
		id, _ := m["id"].(string)
		if name == "" || id == "" {
			continue
		}
		_, isCall := m["args"]
		_, isResult := m["response"]
		if kind == "function_call" || (kind == "" && isCall) {
			if _, seen := r.steps[id]; !seen {
				s := &Step{ID: id, Name: name}
				if name == invokeAgentTool {
					if args, ok := m["args"].(map[string]any); ok {
						if ag, ok := args["agent"].(map[string]any); ok {
							s.Agent, _ = ag["name"].(string)
						}
					}
				}
				r.steps[id] = s
				r.stepOrder = append(r.stepOrder, id)
			}
			continue
		}
		if kind == "function_response" || (kind == "" && isResult) {
			s, seen := r.steps[id]
			if !seen {
				s = &Step{ID: id, Name: name}
				r.steps[id] = s
				r.stepOrder = append(r.stepOrder, id)
			}
			s.Done = true
			if resp, ok := m["response"].(map[string]any); ok {
				if _, failed := resp["error"]; failed {
					s.Error = true
				}
			}
		}
	}
}

func (r *runState) progress() Progress {
	p := Progress{TaskID: r.taskID, ContextID: r.contextID, State: r.state}
	var b strings.Builder
	for _, id := range r.order {
		for _, part := range r.artifacts[id].Parts {
			if t, ok := part.Content.(a2a.Text); ok && !isThought(part) {
				b.WriteString(string(t))
			}
		}
	}
	p.Text = strings.TrimSpace(b.String())
	for _, id := range r.stepOrder {
		p.Steps = append(p.Steps, *r.steps[id])
	}
	return p
}

func isThought(p *a2a.Part) bool {
	v, _ := p.Metadata[thoughtKey].(bool)
	return v
}

// result summarises the run as a task, the way Send would.
func (r *runState) result() *Result {
	t := &a2a.Task{ID: a2a.TaskID(r.taskID), ContextID: r.contextID, Status: a2a.TaskStatus{State: a2a.TaskState(r.state), Message: r.status}}
	for _, id := range r.order {
		t.Artifacts = append(t.Artifacts, r.artifacts[id])
	}
	res := summarise(t)
	if txt := r.progress().Text; txt != "" {
		res.Text = txt
	}
	return res
}
