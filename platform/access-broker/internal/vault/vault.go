// Package vault keeps people's vendor tokens (step 3), sealed in the
// vendor_tokens table, and hands out a valid access token on demand.
//
// Deletion rules (reviewer M6): a person's tokens for a vendor go only when
//   - they disconnect that vendor (Disconnect),
//   - they sign out (Forget, which removes every vendor),
//   - the vendor refuses them: invalid_grant on refresh (here) or HTTP 401
//     from the vendor's MCP server (Invalidate, called by the gateway),
//   - the vendor no longer knows the client the broker registered
//     (invalid_client from at least two people within ten minutes): the
//     registration is forgotten so the next connect registers again, and
//     the tokens, issued to that client, go with it. One invalid_client
//     answer alone keeps everything and reports the vendor unavailable.
//
// A vendor that is down or answers 5xx leaves the tokens in place, and a
// failed company sign-in refresh never reaches this package.
package vault

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/vendors"
)

// ErrNotConnected means the person has no usable connection to the vendor:
// they never connected, disconnected, or the vendor refused the tokens.
var ErrNotConnected = errors.New("vault: not connected")

// ErrUnavailable means the vendor could not refresh the token just now. The
// tokens are kept; the caller can try again later.
var ErrUnavailable = errors.New("vault: vendor unavailable")

// Store is the part of the store the vault uses.
type Store interface {
	store.VendorStore
	Audit(ctx context.Context, e store.AuditEntry) error
}

// Vault hands out vendor tokens. Store, Box and Vendors are required.
type Vault struct {
	Store   Store
	Box     *secretbox.Box
	Vendors vendors.Registry
	Log     *slog.Logger
	Now     func() time.Time
	// HTTP is used for the vendors' token endpoints (default 15s timeout).
	HTTP *http.Client
	// MinTTL is how much life an access token must have left to be handed
	// out without a refresh (default 60s).
	MinTTL time.Duration

	flight singleflight.Group

	// badClient counts invalid_client answers: client ID -> subject -> when.
	mu        sync.Mutex
	badClient map[string]map[string]time.Time
}

// invalidClientWindow and invalidClientPeople: a registered client is
// forgotten only once the vendor answered invalid_client for it to this
// many different people within this window.
const (
	invalidClientWindow = 10 * time.Minute
	invalidClientPeople = 2
)

// AccessAAD and RefreshAAD are the additional data for the two sealed
// columns of a vendor_tokens row, whose key is (subject, vendor).
func AccessAAD(subject, vendor string) string {
	return secretbox.AAD("vendor_tokens", "access_token_enc", subject+":"+vendor)
}

// RefreshAAD: see AccessAAD.
func RefreshAAD(subject, vendor string) string {
	return secretbox.AAD("vendor_tokens", "refresh_token_enc", subject+":"+vendor)
}

func (v *Vault) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Vault) log() *slog.Logger {
	if v.Log != nil {
		return v.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (v *Vault) minTTL() time.Duration {
	if v.MinTTL > 0 {
		return v.MinTTL
	}
	return 60 * time.Second
}

func (v *Vault) httpCtx(ctx context.Context) context.Context {
	c := v.HTTP
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	return context.WithValue(ctx, oauth2.HTTPClient, c)
}

func (v *Vault) audit(ctx context.Context, e store.AuditEntry) {
	if err := v.Store.Audit(ctx, e); err != nil {
		v.log().Warn("audit write failed", "action", e.Action, "error", err)
	}
}

// Exchange trades an authorization code from a vendor's callback for tokens.
// The tokens are returned held as secrets; Save stores them.
// subject is the person the connect is for.
func (v *Vault) Exchange(ctx context.Context, vendor vendors.Vendor, subject, code, verifier string) (Tokens, error) {
	cfg, err := vendor.OAuth(ctx)
	if err != nil {
		return Tokens{}, err
	}
	opts := append([]oauth2.AuthCodeOption{oauth2.VerifierOption(verifier)}, vendors.AuthOptions(vendor)...)
	tok, err := cfg.Exchange(v.httpCtx(ctx), code, opts...)
	if err != nil {
		err = oauthError(err)
		if errors.Is(err, errInvalidClient) {
			v.invalidClient(ctx, vendor, cfg.ClientID, subject)
		}
		return Tokens{}, err
	}
	return fromOAuth(tok, vendor.Scopes()), nil
}

// Tokens is one token endpoint answer from a vendor.
type Tokens struct {
	Access  secret.Secret
	Refresh secret.Secret
	Expiry  time.Time
	Scopes  []string
}

func fromOAuth(tok *oauth2.Token, fallback []string) Tokens {
	scopes := fallback
	if s, _ := tok.Extra("scope").(string); strings.TrimSpace(s) != "" {
		scopes = strings.Fields(s)
	}
	return Tokens{Access: secret.New(tok.AccessToken), Refresh: secret.New(tok.RefreshToken), Expiry: tok.Expiry, Scopes: scopes}
}

// Save stores a fresh connection, replacing any earlier one for the vendor.
func (v *Vault) Save(ctx context.Context, subject, vendor string, t Tokens) error {
	row := store.VendorTokens{
		Subject: subject, Vendor: vendor,
		AccessEnc: v.Box.Seal(t.Access, AccessAAD(subject, vendor)),
		Scopes:    t.Scopes, ExpiresAt: t.Expiry, ConnectedAt: v.now(),
	}
	if !t.Refresh.IsZero() {
		row.RefreshEnc = v.Box.Seal(t.Refresh, RefreshAAD(subject, vendor))
	}
	v.flight.Forget(subject + "\x00" + vendor)
	return v.Store.PutVendorTokens(ctx, row)
}

// Version names the stored row a token was read from (its sealed access
// token, whose random nonce makes every write unique). It is opaque to
// callers, who hand it back to Invalidate.
type Version []byte

// issued is an access token and the row version it came from.
type issued struct {
	tok secret.Secret
	ver Version
}

// Token returns a valid access token for a person's vendor connection,
// refreshing it first when it has MinTTL or less left. One refresh per
// (subject, vendor) runs at a time; concurrent callers share its answer.
func (v *Vault) Token(ctx context.Context, subject, vendor string) (secret.Secret, error) {
	tok, _, err := v.TokenVersion(ctx, subject, vendor)
	return tok, err
}

// TokenVersion is Token that also returns the version of the row the token
// came from, for Invalidate.
func (v *Vault) TokenVersion(ctx context.Context, subject, vendor string) (secret.Secret, Version, error) {
	row, err := v.Store.GetVendorTokens(ctx, subject, vendor)
	if errors.Is(err, store.ErrNotFound) {
		return secret.Secret{}, nil, ErrNotConnected
	}
	if err != nil {
		return secret.Secret{}, nil, err
	}
	if v.fresh(row) {
		tok, err := v.open(row)
		return tok, row.AccessEnc, err
	}
	res, err, _ := v.flight.Do(subject+"\x00"+vendor, func() (any, error) {
		// The refresh outlives a caller who gives up, so a rotated refresh
		// token is always saved.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return v.refresh(rctx, subject, vendor)
	})
	if err != nil {
		return secret.Secret{}, nil, err
	}
	is := res.(issued)
	return is.tok, is.ver, nil
}

func (v *Vault) fresh(row store.VendorTokens) bool {
	return row.ExpiresAt.IsZero() || row.ExpiresAt.Sub(v.now()) > v.minTTL()
}

func (v *Vault) open(row store.VendorTokens) (secret.Secret, error) {
	tok, err := v.Box.Open(row.AccessEnc, AccessAAD(row.Subject, row.Vendor))
	if err != nil {
		// VAULT_KEY changed or the row was copied: unusable, but not the
		// vendor's refusal, so the row stays until the person reconnects.
		v.log().Warn("stored vendor token does not decrypt", "subject", row.Subject, "vendor", row.Vendor)
		return secret.Secret{}, ErrNotConnected
	}
	return tok, nil
}

// openIssued opens a fresh row's access token, with its version.
func (v *Vault) openIssued(row store.VendorTokens) (issued, error) {
	tok, err := v.open(row)
	if err != nil {
		return issued{}, err
	}
	return issued{tok, row.AccessEnc}, nil
}

func (v *Vault) refresh(ctx context.Context, subject, vendorName string) (issued, error) {
	row, err := v.Store.GetVendorTokens(ctx, subject, vendorName)
	if errors.Is(err, store.ErrNotFound) {
		return issued{}, ErrNotConnected
	}
	if err != nil {
		return issued{}, err
	}
	if v.fresh(row) {
		return v.openIssued(row) // another refresh just finished
	}
	if row.RefreshEnc == nil {
		// Expired with nothing to refresh it with. The vendor has not
		// refused anything, so the row stays; connecting again replaces it.
		return issued{}, ErrNotConnected
	}
	vendor, ok := v.Vendors.Get(vendorName)
	if !ok {
		return issued{}, fmt.Errorf("vault: unknown vendor %q", vendorName)
	}
	rt, err := v.Box.Open(row.RefreshEnc, RefreshAAD(subject, vendorName))
	if err != nil {
		v.log().Warn("stored vendor refresh token does not decrypt", "subject", subject, "vendor", vendorName)
		return issued{}, ErrNotConnected
	}
	cfg, err := vendor.OAuth(ctx)
	if err != nil {
		return issued{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	tok, err := cfg.TokenSource(v.httpCtx(ctx), &oauth2.Token{RefreshToken: rt.Reveal()}).Token()
	if err != nil {
		err = oauthError(err)
		if errors.Is(err, errInvalidGrant) {
			v.remove(ctx, subject, vendorName, store.ActionDisconnect, "vendor refused the refresh token (invalid_grant)")
			return issued{}, ErrNotConnected
		}
		if errors.Is(err, errInvalidClient) && v.invalidClient(ctx, vendor, cfg.ClientID, subject) {
			v.remove(ctx, subject, vendorName, store.ActionDisconnect, "vendor no longer knows the broker's client (invalid_client)")
			return issued{}, ErrNotConnected
		}
		v.log().Warn("vendor token refresh failed", "subject", subject, "vendor", vendorName, "error", err)
		return issued{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	t := fromOAuth(tok, row.Scopes)
	if t.Refresh.IsZero() {
		t.Refresh = rt // the vendor kept the old one
	}
	read := row.AccessEnc
	row.AccessEnc = v.Box.Seal(t.Access, AccessAAD(subject, vendorName))
	row.RefreshEnc = v.Box.Seal(t.Refresh, RefreshAAD(subject, vendorName))
	row.ExpiresAt, row.Scopes = t.Expiry, t.Scopes
	// Write only over the row version read above: a Disconnect, sign-out
	// or new connection made meanwhile wins over this refresh.
	saved, err := v.Store.UpdateVendorTokens(ctx, row, read)
	if err != nil {
		return issued{}, err
	}
	if !saved {
		v.log().Info("vendor token refresh lost to a change of the connection", "subject", subject, "vendor", vendorName)
		now, err := v.Store.GetVendorTokens(ctx, subject, vendorName)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return issued{}, ErrNotConnected
		case err != nil:
			return issued{}, err
		case v.fresh(now):
			return v.openIssued(now)
		}
		return issued{}, ErrUnavailable
	}
	v.log().Debug("vendor token refreshed", "subject", subject, "vendor", vendorName, "expiresAt", t.Expiry)
	return issued{t.Access, row.AccessEnc}, nil
}

// invalidClient records an invalid_client answer for clientID on subject's
// behalf and forgets the client (see forgetClient) only once at least
// invalidClientPeople different people met it within invalidClientWindow,
// so one odd answer cannot disconnect everyone. It reports whether the
// client was forgotten.
func (v *Vault) invalidClient(ctx context.Context, vendor vendors.Vendor, clientID, subject string) bool {
	now := v.now()
	v.mu.Lock()
	if v.badClient == nil {
		v.badClient = map[string]map[string]time.Time{}
	}
	seen := v.badClient[clientID]
	if seen == nil {
		seen = map[string]time.Time{}
		v.badClient[clientID] = seen
	}
	seen[subject] = now
	for s, at := range seen {
		if now.Sub(at) > invalidClientWindow {
			delete(seen, s)
		}
	}
	n := len(seen)
	if n >= invalidClientPeople {
		delete(v.badClient, clientID)
	}
	v.mu.Unlock()
	if n < invalidClientPeople {
		v.log().Error("vendor answered invalid_client; keeping the OAuth client until it repeats for someone else",
			"vendor", vendor.Name(), "subject", subject)
		return false
	}
	return v.forgetClient(ctx, vendor, clientID)
}

// forgetClient drops a registered client the vendor answered invalid_client
// for, so the next connect registers again. It reports whether it did: a
// hand-made client is kept, and only fixing its configuration helps.
func (v *Vault) forgetClient(ctx context.Context, vendor vendors.Vendor, clientID string) bool {
	f, ok := vendor.(vendors.ClientForgetter)
	if !ok {
		return false
	}
	forgot, err := f.ForgetClient(ctx, clientID)
	if err != nil {
		v.log().Error("forget OAuth client", "vendor", vendor.Name(), "error", err)
	}
	if !forgot {
		v.log().Error("vendor refused the configured OAuth client (invalid_client); check its client ID and secret", "vendor", vendor.Name())
	}
	return forgot
}

// remove deletes one connection and records why.
func (v *Vault) remove(ctx context.Context, subject, vendor, action, why string) {
	if _, err := v.Store.DeleteVendorTokens(ctx, subject, vendor); err != nil {
		v.log().Error("delete vendor tokens", "subject", subject, "vendor", vendor, "error", err)
		return
	}
	v.flight.Forget(subject + "\x00" + vendor)
	v.audit(ctx, store.AuditEntry{Subject: subject, Action: action, Vendor: vendor, Detail: why})
	v.log().Info("vendor tokens removed", "subject", subject, "vendor", vendor, "reason", why)
}

// Invalidate deletes a connection the vendor refused with HTTP 401, but
// only while it is still the row version used, the one TokenVersion handed
// out with the refused token: a late 401 for an older token leaves a
// connection made or refreshed since in place.
func (v *Vault) Invalidate(ctx context.Context, subject, vendor string, used Version) {
	if len(used) == 0 {
		v.log().Warn("vendor 401 without the token's version; connection kept", "subject", subject, "vendor", vendor)
		return
	}
	gone, err := v.Store.DeleteVendorTokensIf(ctx, subject, vendor, used)
	if err != nil {
		v.log().Error("delete vendor tokens", "subject", subject, "vendor", vendor, "error", err)
		return
	}
	if !gone {
		v.log().Info("vendor 401 for a token replaced since; connection kept", "subject", subject, "vendor", vendor)
		return
	}
	v.flight.Forget(subject + "\x00" + vendor)
	v.audit(ctx, store.AuditEntry{Subject: subject, Action: store.ActionVendor401, Vendor: vendor, Detail: "vendor answered 401"})
	v.log().Info("vendor tokens removed", "subject", subject, "vendor", vendor, "reason", "vendor answered 401")
}

// Disconnect revokes a connection at the vendor when it supports that (best
// effort: a failed revoke is logged) and deletes it. Disconnecting what is
// not connected is not an error.
func (v *Vault) Disconnect(ctx context.Context, subject, vendor string) error {
	row, err := v.Store.GetVendorTokens(ctx, subject, vendor)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	v.revoke(ctx, row)
	if _, err := v.Store.DeleteVendorTokens(ctx, subject, vendor); err != nil {
		return err
	}
	v.flight.Forget(subject + "\x00" + vendor)
	v.audit(ctx, store.AuditEntry{Subject: subject, Action: store.ActionDisconnect, Vendor: vendor, Detail: "disconnected by the person"})
	v.log().Info("vendor disconnected", "subject", subject, "vendor", vendor)
	return nil
}

// Forget removes every vendor connection of a person, revoking each where
// the vendor supports it. It is used by sign-out only.
func (v *Vault) Forget(ctx context.Context, subject string) error {
	conns, err := v.Store.ListConnections(ctx, subject)
	if err != nil {
		return err
	}
	for _, c := range conns {
		if row, err := v.Store.GetVendorTokens(ctx, subject, c.Vendor); err == nil {
			v.revoke(ctx, row)
		}
		v.flight.Forget(subject + "\x00" + c.Vendor)
	}
	n, err := v.Store.DeleteAllVendorTokens(ctx, subject)
	if err != nil {
		return err
	}
	if n > 0 {
		v.audit(ctx, store.AuditEntry{Subject: subject, Action: store.ActionDisconnect, Detail: fmt.Sprintf("signed out: %d vendor connections removed", n)})
		v.log().Info("vendor connections removed at sign-out", "subject", subject, "count", n)
	}
	return nil
}

// revoke gives the refresh token back to the vendor (it ends the whole
// grant), or the access token when there is none. Failures are logged only:
// the broker's copy is deleted either way.
func (v *Vault) revoke(ctx context.Context, row store.VendorTokens) {
	vendor, ok := v.Vendors.Get(row.Vendor)
	if !ok {
		return
	}
	enc, aad := row.RefreshEnc, RefreshAAD(row.Subject, row.Vendor)
	if enc == nil {
		enc, aad = row.AccessEnc, AccessAAD(row.Subject, row.Vendor)
	}
	tok, err := v.Box.Open(enc, aad)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	switch err := vendor.Revoke(rctx, tok); {
	case err == nil:
		v.log().Info("vendor token revoked", "subject", row.Subject, "vendor", row.Vendor)
	case errors.Is(err, vendors.ErrRevokeUnsupported):
	default:
		v.log().Warn("vendor revoke failed", "subject", row.Subject, "vendor", row.Vendor, "error", err)
	}
}

// Connections lists a person's connections (no token material).
func (v *Vault) Connections(ctx context.Context, subject string) ([]store.Connection, error) {
	return v.Store.ListConnections(ctx, subject)
}

var (
	errInvalidGrant  = errors.New("vault: invalid_grant")
	errInvalidClient = errors.New("vault: invalid_client")
)

// oauthError names the OAuth error code and HTTP status of a token endpoint
// failure only; the response body is not repeated.
func oauthError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		switch re.ErrorCode {
		case "invalid_grant":
			return errInvalidGrant
		case "invalid_client":
			return errInvalidClient
		}
		code, status := re.ErrorCode, 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		if code == "" {
			code = "error"
		}
		return fmt.Errorf("token endpoint: %s (HTTP %d)", code, status)
	}
	return fmt.Errorf("token endpoint: %w", err)
}
