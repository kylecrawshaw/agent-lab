// Package store keeps the broker's state: people bound to Slack with their
// encrypted refresh token, single-use link states, and an audit log.
//
// Store is an interface so the SQLite implementation (sqlite.go) can be
// replaced by PostgreSQL later. VendorStore (step 3) keeps each person's
// vendor connections and the OAuth clients the broker registered. No method
// takes or returns plaintext token material: tokens and client secrets
// arrive and leave already sealed by secretbox.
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

// Audit actions written by step 3.
const (
	ActionConnect    = "connect"
	ActionDisconnect = "disconnect"
	ActionVendor401  = "vendor_401"
	ActionMCPCall    = "mcp_call"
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

// VendorTokens is one person's connection to one vendor. The token fields
// are sealed; Scopes is what the vendor granted.
type VendorTokens struct {
	Subject     string
	Vendor      string
	AccessEnc   []byte
	RefreshEnc  []byte // nil when the vendor issued none
	Scopes      []string
	ExpiresAt   time.Time // of the access token; zero when the vendor does not say
	ConnectedAt time.Time
	UpdatedAt   time.Time
}

// Connection is what may be shown about a vendor connection: never a token.
type Connection struct {
	Subject     string
	Email       string // filled by AllConnections only
	SlackUser   string // filled by AllConnections only
	Vendor      string
	Scopes      []string
	ConnectedAt time.Time
	UpdatedAt   time.Time
}

// OAuthClient is the broker's own client at a vendor's authorization
// server, made by dynamic registration (RFC 7591). SecretEnc is sealed and
// nil for a public client; RegistrationJSON is the registration answer with
// every secret removed.
type OAuthClient struct {
	Vendor           string
	ClientID         string
	SecretEnc        []byte
	RegistrationJSON string
	CreatedAt        time.Time
}

// VendorStore keeps vendor connections and OAuth clients (step 3).
//
// Deletion rules: a person's vendor_tokens row goes only on Disconnect, Sign
// out, or that vendor refusing the row's tokens (HTTP 401 or invalid_grant).
// A failed company sign-in refresh never deletes it.
type VendorStore interface {
	// PutVendorTokens inserts or replaces one connection.
	PutVendorTokens(ctx context.Context, t VendorTokens) error
	GetVendorTokens(ctx context.Context, subject, vendor string) (VendorTokens, error)
	// UpdateVendorTokens replaces the tokens of an existing connection only
	// while its access_token_enc still equals oldAccessEnc; it never
	// inserts, and reports whether the row changed.
	UpdateVendorTokens(ctx context.Context, t VendorTokens, oldAccessEnc []byte) (bool, error)
	// DeleteVendorTokens removes one connection; deleting a connection
	// that does not exist is not an error. It reports whether a row went.
	DeleteVendorTokens(ctx context.Context, subject, vendor string) (bool, error)
	// DeleteVendorTokensIf removes one connection only while its
	// access_token_enc still equals accessEnc, and reports whether it did.
	DeleteVendorTokensIf(ctx context.Context, subject, vendor string, accessEnc []byte) (bool, error)
	// DeleteAllVendorTokens removes every connection of a person.
	DeleteAllVendorTokens(ctx context.Context, subject string) (int64, error)
	// ListConnections returns a person's connections, by vendor name.
	ListConnections(ctx context.Context, subject string) ([]Connection, error)
	// AllConnections returns every connection with the person's email and
	// Slack user, for the inspect subcommand.
	AllConnections(ctx context.Context) ([]Connection, error)

	GetOAuthClient(ctx context.Context, vendor string) (OAuthClient, error)
	// PutOAuthClient inserts or replaces the client for a vendor.
	PutOAuthClient(ctx context.Context, c OAuthClient) error
	// DeleteOAuthClient removes a vendor's client if it is still clientID,
	// and reports whether a row went.
	DeleteOAuthClient(ctx context.Context, vendor, clientID string) (bool, error)
}

// Catalog is a vendor's tool list as the MCP gateway publishes it: the JSON
// array of tools from the vendor's tools/list, and when it was fetched.
type Catalog struct {
	Vendor    string
	ToolsJSON []byte
	FetchedAt time.Time
}

// GatewayStore is what the MCP gateway (step 3) records: vendors a person's
// tool calls needed but did not have, and the vendors' tool catalogs.
type GatewayStore interface {
	// RecordMissing notes that a person's tool call needed a vendor they
	// have not connected.
	RecordMissing(ctx context.Context, subject, vendor string) error
	// ClaimMissing returns the vendors recorded as missing for a person
	// since a time and not yet claimed, and marks them claimed, in one
	// statement, so two claims never return the same row.
	ClaimMissing(ctx context.Context, subject string, since time.Time) ([]string, error)
	// PurgeMissing deletes claimed rows seen before the given time, and
	// unclaimed rows seen a week before it.
	PurgeMissing(ctx context.Context, before time.Time) (int64, error)

	GetCatalog(ctx context.Context, vendor string) (Catalog, error)
	PutCatalog(ctx context.Context, c Catalog) error
}
