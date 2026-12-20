package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vault"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

// ErrUnauthorized means the vendor's MCP server answered HTTP 401 to a
// person's token: they revoked the app, or the token is otherwise refused.
// Call returns it as an *UnauthorizedError, which names the refused token's
// row version.
var ErrUnauthorized = errors.New("mcpgw: vendor answered 401")

// UnauthorizedError is ErrUnauthorized with the version of the stored
// connection whose token the vendor refused, for vault.Invalidate.
type UnauthorizedError struct{ Version vault.Version }

func (*UnauthorizedError) Error() string        { return ErrUnauthorized.Error() }
func (*UnauthorizedError) Is(target error) bool { return target == ErrUnauthorized }

// TokenSource hands out a person's vendor access token and the version of
// the stored connection it came from (the vault).
type TokenSource interface {
	TokenVersion(ctx context.Context, subject, vendor string) (secret.Secret, vault.Version, error)
}

// Upstreams keeps one SDK client session per (person, vendor) toward the
// vendor's MCP server. Every HTTP request on a session carries a bearer read
// from the vault at that moment, so a refreshed token is used at once. A
// session idle for Idle is closed.
type Upstreams struct {
	Tokens  TokenSource
	Vendors vendors.Registry
	// HTTP's Transport carries the requests (default http.DefaultTransport).
	HTTP *http.Client
	// Idle is how long an unused session is kept (default 10 minutes).
	Idle time.Duration
	Now  func() time.Time
	// OnOpen runs after a session is opened, before its first call: the
	// gateway refreshes the vendor's catalog there.
	OnOpen func(ctx context.Context, vendor string, cs *mcp.ClientSession)
	Log    *slog.Logger

	mu       sync.Mutex
	sessions map[sessionKey]*upstream
}

type sessionKey struct{ subject, vendor string }

// upstream is one person's session with one vendor.
type upstream struct {
	ready chan struct{} // closed once open finished
	cs    *mcp.ClientSession
	err   error

	last         atomic.Int64                  // unix nanoseconds of the last use
	unauthorized atomic.Bool                   // the vendor answered 401
	refused      atomic.Pointer[vault.Version] // the version of the token it refused
	tokErr       atomic.Pointer[error]
}

func (u *Upstreams) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Upstreams) log() *slog.Logger {
	if u.Log != nil {
		return u.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (u *Upstreams) idle() time.Duration {
	if u.Idle > 0 {
		return u.Idle
	}
	return 10 * time.Minute
}

// authed puts the person's current vendor token on every request and notes
// a 401 answer. A token that cannot be had fails the request with the
// vault's error, which the session keeps for Call to report.
type authed struct {
	base            http.RoundTripper
	tokens          TokenSource
	subject, vendor string
	up              *upstream
}

func (a *authed) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, ver, err := a.tokens.TokenVersion(r.Context(), a.subject, a.vendor)
	if err != nil {
		a.up.tokErr.Store(&err)
		return nil, err
	}
	r2 := r.Clone(r.Context())
	r2.Header.Set("Authorization", "Bearer "+tok.Reveal()) // the outgoing header
	resp, err := a.base.RoundTrip(r2)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		a.up.refused.Store(&ver)
		a.up.unauthorized.Store(true)
	}
	return resp, err
}

// session returns the person's open session with the vendor, opening one
// when there is none. Concurrent callers wait for the same open.
func (u *Upstreams) session(ctx context.Context, subject, vendor string) (*upstream, error) {
	k := sessionKey{subject, vendor}
	u.mu.Lock()
	if u.sessions == nil {
		u.sessions = map[sessionKey]*upstream{}
	}
	u.reapLocked()
	up, ok := u.sessions[k]
	if !ok {
		up = &upstream{ready: make(chan struct{})}
		up.last.Store(u.now().UnixNano())
		u.sessions[k] = up
		u.mu.Unlock()
		u.open(ctx, k, up)
	} else {
		u.mu.Unlock()
	}
	select {
	case <-up.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if up.err != nil {
		u.drop(k, up)
		return up, up.err
	}
	up.last.Store(u.now().UnixNano())
	return up, nil
}

func (u *Upstreams) open(ctx context.Context, k sessionKey, up *upstream) {
	defer close(up.ready)
	v, ok := u.Vendors.Get(k.vendor)
	if !ok {
		up.err = fmt.Errorf("mcpgw: unknown vendor %q", k.vendor)
		return
	}
	base := http.DefaultTransport
	if u.HTTP != nil && u.HTTP.Transport != nil {
		base = u.HTTP.Transport
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agent-lab-access-broker", Version: "0.3.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             v.MCPURL(),
		HTTPClient:           &http.Client{Transport: &authed{base: base, tokens: u.Tokens, subject: k.subject, vendor: k.vendor, up: up}, Timeout: 2 * time.Minute},
		DisableStandaloneSSE: true, // no server-initiated messages are needed
		MaxRetries:           -1,
	}
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		up.err = u.classify(up, fmt.Errorf("mcpgw: connect to %s: %w", k.vendor, err))
		return
	}
	up.cs = cs
	u.log().Debug("upstream session opened", "vendor", k.vendor, "subject", k.subject)
	if u.OnOpen != nil {
		u.OnOpen(ctx, k.vendor, cs)
	}
}

// classify turns a failure on a session into ErrUnauthorized or the vault's
// error when the transport saw one.
func (u *Upstreams) classify(up *upstream, err error) error {
	if up.unauthorized.Load() {
		ue := &UnauthorizedError{}
		if p := up.refused.Load(); p != nil {
			ue.Version = *p
		}
		return ue
	}
	if p := up.tokErr.Load(); p != nil {
		return *p
	}
	return err
}

// drop forgets a session (if it is still the one stored) and closes it.
func (u *Upstreams) drop(k sessionKey, up *upstream) {
	u.mu.Lock()
	if u.sessions[k] == up {
		delete(u.sessions, k)
	}
	u.mu.Unlock()
	if up.cs != nil {
		_ = up.cs.Close()
	}
}

// Drop closes the person's session with a vendor, if any (after a 401 or a
// disconnect).
func (u *Upstreams) Drop(subject, vendor string) {
	k := sessionKey{subject, vendor}
	u.mu.Lock()
	up, ok := u.sessions[k]
	u.mu.Unlock()
	if ok {
		select {
		case <-up.ready:
			u.drop(k, up)
		default: // still opening; its caller handles the outcome
		}
	}
}

// reapLocked closes sessions idle for longer than Idle. Called with u.mu held.
func (u *Upstreams) reapLocked() {
	cutoff := u.now().Add(-u.idle()).UnixNano()
	for k, up := range u.sessions {
		select {
		case <-up.ready:
		default:
			continue
		}
		if up.last.Load() < cutoff {
			delete(u.sessions, k)
			if up.cs != nil {
				go func(cs *mcp.ClientSession) { _ = cs.Close() }(up.cs)
			}
		}
	}
}

// Len is the number of sessions held (for tests).
func (u *Upstreams) Len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.sessions)
}

// Close closes every session.
func (u *Upstreams) Close() {
	u.mu.Lock()
	all := u.sessions
	u.sessions = nil
	u.mu.Unlock()
	for _, up := range all {
		<-up.ready
		if up.cs != nil {
			_ = up.cs.Close()
		}
	}
}

// Call forwards tools/call to the vendor as the person and returns the
// vendor's result unchanged. It returns ErrUnauthorized when the vendor
// answered 401 (the session is dropped), the vault's error when the token
// could not be had, and the vendor's JSON-RPC error as is. A session that
// broke for another reason (the vendor restarted, the session expired) is
// replaced once.
func (u *Upstreams) Call(ctx context.Context, subject, vendor, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	k := sessionKey{subject, vendor}
	for attempt := 0; ; attempt++ {
		up, err := u.session(ctx, subject, vendor)
		if err != nil {
			return nil, err
		}
		res, err := up.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err == nil {
			return res, nil
		}
		var rpc *jsonrpc.Error
		if errors.As(err, &rpc) {
			return nil, rpc // the vendor's own answer (unknown tool, bad params)
		}
		cerr := u.classify(up, err)
		u.drop(k, up)
		if cerr != err || attempt > 0 || ctx.Err() != nil {
			return nil, cerr
		}
		u.log().Info("upstream session broke; opening a new one", "vendor", vendor, "subject", subject, "error", err)
	}
}

// ListTools lists every tool of a vendor through the person's session, for
// `access-broker catalog refresh`.
func (u *Upstreams) ListTools(ctx context.Context, subject, vendor string) ([]Tool, error) {
	up, err := u.session(ctx, subject, vendor)
	if err != nil {
		return nil, err
	}
	tools, err := ListAll(ctx, up.cs)
	if err != nil {
		cerr := u.classify(up, err)
		u.drop(sessionKey{subject, vendor}, up)
		return nil, cerr
	}
	return tools, nil
}
