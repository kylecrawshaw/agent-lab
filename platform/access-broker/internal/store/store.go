// Package store keeps the broker's state: people bound to Slack with their
// encrypted refresh token, single-use link states, and an audit log.
//
// Store is an interface so the SQLite implementation (sqlite.go) can be
// replaced by PostgreSQL later; later PRs add vendor tables beside it. No
// method takes or returns plaintext token material: refresh tokens arrive
// and leave already sealed by secretbox.
package store

import (
	"context"
	"errors"
	"time"
)

// Errors. Callers match them with errors.Is.
var (
	ErrNotFound = errors.New("store: not found")
	// ErrStateUsed and ErrStateExpired are returned by ConsumeState for a
	// state that exists but can no longer be used.
	ErrStateUsed    = errors.New("store: state already used")
	ErrStateExpired = errors.New("store: state expired")
	// ErrSlackUserBound: this Slack person is already bound to another
	// IdP subject. ErrSubjectBound: this IdP subject is already bound to
	// another Slack person.
	ErrSlackUserBound = errors.New("store: slack user bound to another account")
	ErrSubjectBound   = errors.New("store: account bound to another slack user")
)

// User is one person: an IdP subject bound to one Slack user.
type User struct {
	Subject   string
	Issuer    string
	Email     string
	SlackTeam string
	SlackUser string
	// RefreshEnc is the sealed refresh token, nil when signed out or expired.
	RefreshEnc []byte
	// RefreshExpiresAt is when the refresh token stops working. After a
	// sign-out it is zero; after a failed refresh it is the time of the
	// failure, which is how Token tells "expired" from "signed_out".
	RefreshExpiresAt time.Time
	SignedInAt       time.Time
	UpdatedAt        time.Time
}

// ClearReason says why a refresh token is being removed.
type ClearReason int

const (
	// ClearSignedOut: the person signed out.
	ClearSignedOut ClearReason = iota
	// ClearExpired: the IdP refused the refresh token, or it ran out.
	ClearExpired
)

// Kinds of link state.
const (
	KindSignIn  = "signin"
	KindConnect = "connect"
)

// State is one single-use link: a sign-in link from step 1, a connect link
// from step 3.
type State struct {
	ID           string
	Kind         string
	SlackTeam    string
	SlackUser    string
	SlackEmail   string // signin only
	Subject      string // connect only
	Vendor       string // connect only
	Ref          string // the bot's opaque reference, returned in events
	PKCEVerifier string
	Nonce        string
	ExpiresAt    time.Time
	UsedAt       time.Time // zero while unused
}

// AuditEntry is one line of the audit log. Detail never holds a token.
type AuditEntry struct {
	At        time.Time
	Subject   string
	SlackUser string
	Action    string
	Vendor    string
	Detail    string
}

// Audit actions written by step 1.
const (
	ActionSignIn        = "signin"
	ActionSignInRefused = "signin_refused"
	ActionRefreshFailed = "refresh_failed"
	ActionSignOut       = "signout"
)

// Store is the broker's persistent state.
type Store interface {
	// UpsertUser binds u.Subject to (u.SlackTeam, u.SlackUser) and saves
	// its email and sealed refresh token. It refuses with ErrSlackUserBound
	// or ErrSubjectBound when either side is already bound elsewhere; a
	// Slack person bound to a subject with no refresh token is rebound.
	UpsertUser(ctx context.Context, u User) error
	UserBySlack(ctx context.Context, team, user string) (User, error)
	UserBySubject(ctx context.Context, subject string) (User, error)
	// SetRefresh replaces the sealed refresh token after a refresh, only
	// if the stored one is still old (compare-and-swap: sealed blobs carry
	// a random nonce, so the blob is a version). It reports false, with no
	// error, when the row changed meanwhile (a sign-out, an expiry or a new
	// sign-in won) or is gone.
	SetRefresh(ctx context.Context, subject string, old, enc []byte, expiresAt time.Time) (bool, error)
	// ClearRefresh removes the refresh token and nothing else of the user.
	// With old nil it clears whatever is stored (a sign-out) and reports
	// ErrNotFound for an unknown subject; with old set it clears only if
	// the stored token is still old and reports false when it is not.
	ClearRefresh(ctx context.Context, subject string, old []byte, why ClearReason) (bool, error)

	PutState(ctx context.Context, s State) error
	GetState(ctx context.Context, id string) (State, error)
	// ConsumeState marks an unused, unexpired state as used and returns it,
	// in one statement, so two callbacks cannot both consume it.
	ConsumeState(ctx context.Context, id string) (State, error)
	// PurgeStates deletes states that expired before the given time.
	PurgeStates(ctx context.Context, before time.Time) (int64, error)

	Audit(ctx context.Context, e AuditEntry) error
	Close() error
}
