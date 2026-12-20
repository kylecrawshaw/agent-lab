// Package notify tells the Slack bot that something happened to a person:
// they signed in (step 1) or connected a vendor (step 3).
//
// Events are hints. The bot confirms each one through the broker's
// authenticated API before acting on it, so events carry no secrets and a
// lost or forged event costs at most one lookup.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Event types.
const (
	SignedIn        = "signed_in"
	VendorConnected = "vendor_connected"
)

// Event is the body of POST /identity/events on the bot.
type Event struct {
	Type      string `json:"type"`
	SlackTeam string `json:"slackTeam"`
	SlackUser string `json:"slackUser"`
	Vendor    string `json:"vendor,omitempty"`
	Ref       string `json:"ref,omitempty"`
}

// Notifier delivers events.
type Notifier interface {
	Send(ctx context.Context, ev Event) error
}

// Discard drops every event (no SLACK_BOT_EVENTS_URL configured).
type Discard struct{}

// Send does nothing.
func (Discard) Send(context.Context, Event) error { return nil }

// HTTP posts events as JSON, three attempts in all.
type HTTP struct {
	URL   string
	Token string // optional bearer (SLACK_BOT_EVENTS_TOKEN)
	HTTP  *http.Client
	// Backoff is the wait before the second attempt; it doubles after.
	Backoff time.Duration
}

// Attempts is how many times Send tries.
const Attempts = 3

// Send posts the event, retrying on transport errors and 5xx answers.
// A 4xx answer is final.
func (h *HTTP) Send(ctx context.Context, ev Event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	client := h.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	wait := h.Backoff
	if wait <= 0 {
		wait = 250 * time.Millisecond
	}
	var last error
	for attempt := 1; attempt <= Attempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
		retry, err := h.post(ctx, client, body)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			break
		}
	}
	return fmt.Errorf("notify %s: %w", ev.Type, last)
}

func (h *HTTP) post(ctx context.Context, client *http.Client, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode/100 == 2:
		return false, nil
	case resp.StatusCode >= 500:
		return true, fmt.Errorf("HTTP %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
}
