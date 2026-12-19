// Package a2a sends messages to kagent Agents over the A2A JSON-RPC binding.
//
// kagent 1.0 serves one JSON-RPC endpoint per Agent at
// POST {gateway}/agents/{namespace}/{name}. A message without a contextId
// starts a new Session, and kagent deduplicates on messageId, so callers that
// derive the id from their input (an Event UID, a webhook delivery id) get
// at-most-once Sessions even when they retry.
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// protocolVersion is sent as the A2A-Version header. A request without it is
// treated as A2A 0.3, which kagent 1.0 refuses with JSON-RPC error -32009.
const protocolVersion = "1.0"

// Client talks to the kagent A2A gateway.
type Client struct {
	GatewayURL string
	UserID     string
	HTTP       *http.Client
}

// Request describes one agent invocation.
type Request struct {
	Namespace string
	Agent     string
	MessageID string
	// ContextID continues an existing Session (for example a Slack thread).
	// Empty starts a new Session.
	ContextID string
	Text      string
	// Metadata is attached to the A2A message; kagent stores it with the Session.
	Metadata map[string]any
	// Wait blocks until the task finishes instead of returning once accepted.
	Wait bool
}

// Result is the part of the A2A response a trigger cares about.
type Result struct {
	TaskID    string `json:"taskId,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	State     string `json:"state,omitempty"`
	// Text is the final agent text when the call waited for completion.
	Text string `json:"text,omitempty"`
}

type rpcRequest struct {
	JSONRPC string                  `json:"jsonrpc"`
	ID      string                  `json:"id"`
	Method  string                  `json:"method"`
	Params  *a2a.SendMessageRequest `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	Result *a2a.StreamResponse `json:"result"`
	Error  *rpcError           `json:"error"`
}

// Endpoint returns the JSON-RPC URL for an Agent.
func (c *Client) Endpoint(namespace, agent string) string {
	return c.GatewayURL + "/agents/" + url.PathEscape(namespace) + "/" + url.PathEscape(agent)
}

// Send delivers one message and summarises the response.
func (c *Client) Send(ctx context.Context, r Request) (*Result, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(r.Text))
	if r.MessageID != "" {
		msg.ID = r.MessageID
	}
	msg.Metadata = r.Metadata
	msg.ContextID = r.ContextID
	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Method:  "SendMessage",
		Params: &a2a.SendMessageRequest{
			Message: msg,
			Config:  &a2a.SendMessageConfig{ReturnImmediately: !r.Wait},
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint(r.Namespace, r.Agent), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", protocolVersion)
	if c.UserID != "" {
		req.Header.Set("X-User-Id", c.UserID)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("a2a %s: HTTP %d: %s", r.Agent, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out rpcResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("a2a %s: decode response: %w", r.Agent, err)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("a2a %s: rpc error %d: %s", r.Agent, out.Error.Code, out.Error.Message)
	}
	if out.Result == nil {
		return nil, fmt.Errorf("a2a %s: empty result", r.Agent)
	}
	return summarise(out.Result.Event), nil
}

func summarise(ev a2a.Event) *Result {
	switch v := ev.(type) {
	case *a2a.Task:
		res := &Result{TaskID: string(v.ID), ContextID: v.ContextID, State: string(v.Status.State)}
		var parts []string
		for _, art := range v.Artifacts {
			if t := text(art.Parts); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) == 0 && v.Status.Message != nil {
			parts = []string{text(v.Status.Message.Parts)}
		}
		res.Text = strings.Join(parts, "\n")
		return res
	case *a2a.Message:
		return &Result{ContextID: v.ContextID, TaskID: string(v.TaskID), Text: text(v.Parts)}
	default:
		return &Result{}
	}
}

// text joins the text parts of one artifact or message as they are. The
// Claude and Codex harnesses stream an answer as many small parts that carry
// their own spaces and newlines, so adding a separator would break words.
func text(parts a2a.ContentParts) string {
	var b strings.Builder
	for _, p := range parts {
		if t, ok := p.Content.(a2a.Text); ok {
			b.WriteString(string(t))
		}
	}
	return strings.TrimSpace(b.String())
}
