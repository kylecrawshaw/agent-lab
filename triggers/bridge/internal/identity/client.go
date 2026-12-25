// Package identity is the Slack bot's client for the access broker
// (platform/access-broker), which signs people in to the company identity
// provider and hands out their short-lived access tokens.
//
// The bot never stores a token, an email or a subject: it asks the broker per
// request, keyed by the Slack workspace and user. Every call carries the
// shared bot token (BROKER_BOT_TOKEN) as a bearer.
package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the broker's bot-facing /v1 API.
type Client struct {
	// BaseURL is the broker, for example
	// http://access-broker.access-broker.svc.cluster.local:8080.
	BaseURL string
	// HTTP is used for every call. Nil uses a client with a 10-second timeout.
	HTTP *http.Client
	// BotToken is BROKER_BOT_TOKEN, sent as Authorization: Bearer.
	BotToken string
}

// Token is a person's current access token and who it says they are.
type Token struct {
	Access    string
	Subject   string
	Email     string
	Groups    []string
	ExpiresAt time.Time
}

// String leaves the access token out, so a Token printed by mistake
// discloses nothing.
func (t Token) String() string {
	return fmt.Sprintf("identity.Token{Email:%q Subject:%q Groups:%q ExpiresAt:%s Access:[redacted]}",
		t.Email, t.Subject, t.Groups, t.ExpiresAt.Format(time.RFC3339))
}

// GoString is String, for %#v.
func (t Token) GoString() string { return t.String() }

// LogValue leaves the access token out of slog output.
func (t Token) LogValue() slog.Value {
	return slog.GroupValue(slog.String("email", t.Email), slog.String("subject", t.Subject),
		slog.Any("groups", t.Groups), slog.Time("expires_at", t.ExpiresAt))
}

// Reasons in ErrNotSignedIn, as the broker sends them.
const (
	ReasonNone      = "none"       // never signed in
	ReasonExpired   = "expired"    // the sign-in ended (refresh failed)
	ReasonSignedOut = "signed_out" // the person signed out
)

// ErrNotSignedIn means the broker has no usable sign-in for the person.
// Reason is one of ReasonNone, ReasonExpired or ReasonSignedOut.
type ErrNotSignedIn struct{ Reason string }

func (e ErrNotSignedIn) Error() string {
	if e.Reason == "" {
		return "not signed in"
	}
	return "not signed in (" + e.Reason + ")"
}

// IsNotSignedIn reports whether err is, or wraps, ErrNotSignedIn, and returns it.
func IsNotSignedIn(err error) (ErrNotSignedIn, bool) {
	var e ErrNotSignedIn
	if errors.As(err, &e) {
		return e, true
	}
	return ErrNotSignedIn{}, false
}

// LinkRequest asks for a sign-in link for one Slack person.
type LinkRequest struct {
	Team  string
	User  string
	Email string // the person's Slack profile email; the broker checks the IdP's matches
	// Ref is the bot's own opaque reference (at most 128 characters), sent
	// back in the signed_in event.
	Ref string
}

// Link is a single-use sign-in link.
type Link struct {
	URL       string
	ExpiresAt time.Time
}

// person is the request body of /v1/token and /v1/signout.
type person struct {
	SlackTeam string `json:"slackTeam"`
	SlackUser string `json:"slackUser"`
}

// Token returns the person's access token, cached or refreshed by the broker.
// It returns ErrNotSignedIn when the person must sign in (again), and any
// other error when the broker could not answer (the bot then shows an error,
// not a sign-in prompt).
func (c *Client) Token(ctx context.Context, team, user string) (Token, error) {
	var out struct {
		AccessToken string    `json:"accessToken"`
		ExpiresAt   time.Time `json:"expiresAt"`
		Subject     string    `json:"subject"`
		Email       string    `json:"email"`
		Groups      []string  `json:"groups"`
	}
	if err := c.do(ctx, "/v1/token", person{SlackTeam: team, SlackUser: user}, http.StatusOK, &out); err != nil {
		return Token{}, err
	}
	if out.AccessToken == "" {
		return Token{}, errors.New("access broker: token response without an access token")
	}
	return Token{Access: out.AccessToken, Subject: out.Subject, Email: out.Email, Groups: out.Groups, ExpiresAt: out.ExpiresAt}, nil
}

// SignInLink asks the broker for a single-use sign-in link (10 minutes).
func (c *Client) SignInLink(ctx context.Context, r LinkRequest) (Link, error) {
	if strings.TrimSpace(r.Email) == "" {
		return Link{}, errors.New("access broker: a sign-in link needs the person's Slack email")
	}
	in := struct {
		SlackTeam  string `json:"slackTeam"`
		SlackUser  string `json:"slackUser"`
		SlackEmail string `json:"slackEmail"`
		Ref        string `json:"ref,omitempty"`
	}{r.Team, r.User, r.Email, r.Ref}
	var out struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := c.do(ctx, "/v1/signin-links", in, http.StatusCreated, &out); err != nil {
		return Link{}, err
	}
	if out.URL == "" {
		return Link{}, errors.New("access broker: sign-in link response without a url")
	}
	return Link{URL: out.URL, ExpiresAt: out.ExpiresAt}, nil
}

// SignOut ends the person's company sign-in (and, from step 3, forgets their
// vendor connections).
func (c *Client) SignOut(ctx context.Context, team, user string) error {
	return c.do(ctx, "/v1/signout", person{SlackTeam: team, SlackUser: user}, http.StatusNoContent, nil)
}

// ErrUnknownVendor means the broker has no vendor by that name.
var ErrUnknownVendor = errors.New("access broker: unknown vendor")

// ConnectLink asks the broker for a single-use link that connects vendor
// (for example "linear") for a signed-in person. ref is the bot's opaque
// reference (at most 128 characters), sent back in the vendor_connected
// event; empty means nothing waits on the connection. It returns
// ErrNotSignedIn when the person has no sign-in, and ErrUnknownVendor.
func (c *Client) ConnectLink(ctx context.Context, team, user, vendor, ref string) (Link, error) {
	in := struct {
		SlackTeam string `json:"slackTeam"`
		SlackUser string `json:"slackUser"`
		Vendor    string `json:"vendor"`
		Ref       string `json:"ref,omitempty"`
	}{team, user, vendor, ref}
	var out struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := c.do(ctx, "/v1/connect-links", in, http.StatusCreated, &out); err != nil {
		return Link{}, err
	}
	if out.URL == "" {
		return Link{}, errors.New("access broker: connect link response without a url")
	}
	return Link{URL: out.URL, ExpiresAt: out.ExpiresAt}, nil
}

// ClaimMissing returns the vendors that the person's tool calls needed but
// did not have since the given time, and has the broker mark them claimed,
// so each one is offered once.
func (c *Client) ClaimMissing(ctx context.Context, team, user string, since time.Time) ([]string, error) {
	in := struct {
		Since string `json:"since"`
	}{since.UTC().Format(time.RFC3339)}
	var out struct {
		Vendors []string `json:"vendors"`
	}
	if err := c.do(ctx, userPath(team, user, "missing", "claim"), in, http.StatusOK, &out); err != nil {
		return nil, err
	}
	return out.Vendors, nil
}

// Connections is what the broker knows of a person: whether they are signed
// in, as whom, and each vendor they can connect. It never holds a token.
type Connections struct {
	SignedIn bool
	Email    string
	Vendors  []Connection
}

// Connection is one vendor in Connections.
type Connection struct {
	Vendor      string // the broker's name for it, as in /mcp/{vendor}
	Name        string // as people see it, for example "Linear"
	Connected   bool
	ConnectedAt time.Time // zero when not connected
	Scopes      []string
}

// Connections reads the person's sign-in and vendor connections. A person
// the broker has never seen comes back as not signed in.
func (c *Client) Connections(ctx context.Context, team, user string) (Connections, error) {
	var out struct {
		SignedIn bool   `json:"signedIn"`
		Email    string `json:"email"`
		Vendors  []struct {
			Vendor      string   `json:"vendor"`
			Name        string   `json:"name"`
			Connected   bool     `json:"connected"`
			ConnectedAt string   `json:"connectedAt"`
			Scopes      []string `json:"scopes"`
		} `json:"vendors"`
	}
	err := c.call(ctx, http.MethodGet, userPath(team, user, "connections"), nil, http.StatusOK, &out)
	if _, ok := IsNotSignedIn(err); ok {
		return Connections{}, nil
	}
	if err != nil {
		return Connections{}, err
	}
	res := Connections{SignedIn: out.SignedIn, Email: out.Email}
	for _, v := range out.Vendors {
		conn := Connection{Vendor: v.Vendor, Name: v.Name, Connected: v.Connected, Scopes: v.Scopes}
		if v.ConnectedAt != "" {
			// A date the bot cannot read only loses the "since" in /agents connections.
			conn.ConnectedAt, _ = time.Parse(time.RFC3339, v.ConnectedAt)
		}
		if conn.Name == "" {
			conn.Name = conn.Vendor
		}
		res.Vendors = append(res.Vendors, conn)
	}
	return res, nil
}

// Disconnect removes one vendor connection: the broker revokes the token at
// the vendor when it can, then deletes it.
func (c *Client) Disconnect(ctx context.Context, team, user, vendor string) error {
	return c.call(ctx, http.MethodDelete, userPath(team, user, "connections", vendor), nil, http.StatusNoContent, nil)
}

// userPath is /v1/users/{team}/{user}/..., each segment escaped.
func userPath(team, user string, rest ...string) string {
	p := "/v1/users/" + url.PathEscape(team) + "/" + url.PathEscape(user)
	for _, r := range rest {
		p += "/" + url.PathEscape(r)
	}
	return p
}

// do posts body as JSON and decodes a want-status answer into out.
func (c *Client) do(ctx context.Context, path string, body any, want int, out any) error {
	return c.call(ctx, http.MethodPost, path, body, want, out)
}

// call sends body (none when nil) as JSON with method and decodes a
// want-status answer into out.
func (c *Client) call(ctx context.Context, method, path string, body any, want int, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.BotToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.BotToken)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("access broker %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("access broker %s: %w", path, err)
	}
	if resp.StatusCode == want || (want == http.StatusNoContent && resp.StatusCode == http.StatusOK) {
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("access broker %s: decode response: %w", path, err)
		}
		return nil
	}
	// Only the error code and reason are read back; a body is never quoted,
	// so nothing the broker sends can land in a log line.
	var e struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(data, &e)
	if resp.StatusCode == http.StatusNotFound && e.Error == "not_signed_in" {
		return ErrNotSignedIn{Reason: e.Reason}
	}
	if resp.StatusCode == http.StatusNotFound && e.Error == "unknown_vendor" {
		return ErrUnknownVendor
	}
	if e.Error != "" {
		return fmt.Errorf("access broker %s: HTTP %d: %s", path, resp.StatusCode, e.Error)
	}
	return fmt.Errorf("access broker %s: HTTP %d", path, resp.StatusCode)
}
