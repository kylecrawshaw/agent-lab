// Package tokens hands out short access tokens for Slack people.
//
// An access token is cached in memory only, keyed by IdP subject, and handed
// out while it has more than MinTTL left. Otherwise the person's refresh
// token is opened, used once per subject at a time (singleflight), and the
// new refresh token is sealed and saved. A refused refresh clears only the
// refresh token; nothing else of the person is deleted, so their row (and,
// from step 3, their vendor connections) stays.
//
// A refresh and a sign-out of the same subject never overlap (a lock per
// subject), and the refresh saves its rotated token only if the row still
// holds the one it read (compare-and-swap), so a refresh that started
// before a sign-out or a new sign-in cannot undo it.
package tokens

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/idp"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secretbox"
	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/store"
)

// Reason says why a person has no token.
type Reason string

// Reasons, as the bot API returns them.
const (
	ReasonNone      Reason = "none"       // never signed in
	ReasonExpired   Reason = "expired"    // the IdP refused the refresh token, or it ran out
	ReasonSignedOut Reason = "signed_out" // the person signed out
)

// ErrNotSignedIn means the person has to sign in (again).
type ErrNotSignedIn struct{ Reason Reason }

func (e ErrNotSignedIn) Error() string { return "tokens: not signed in (" + string(e.Reason) + ")" }

// ErrUnavailable means the IdP could not be reached or gave an unusable
// answer. The person's sign-in is kept; the caller should retry later.
var ErrUnavailable = errors.New("tokens: identity provider unavailable")

// IdP is the part of idp.Provider the service uses.
type IdP interface {
	Refresh(ctx context.Context, refresh secret.Secret) (idp.Tokens, error)
	VerifyAccess(ctx context.Context, raw secret.Secret) (idp.Claims, error)
	Logout(ctx context.Context, refresh secret.Secret) error
}

// Access is a usable access token and who it is for.
type Access struct {
	Token     secret.Secret
	ExpiresAt time.Time
	Subject   string
	Email     string
	Groups    []string
}

// Service issues access tokens. Store, IdP and Box are required.
type Service struct {
	Store store.Store
	IdP   IdP
	Box   *secretbox.Box
	Log   *slog.Logger
	Now   func() time.Time
	// MinTTL is how much life a cached token must have left (default 5m).
	// Callers such as kagent keep a token for a whole run, and a run can
	// take minutes.
	MinTTL time.Duration

	mu     sync.Mutex
	cache  map[string]Access
	flight singleflight.Group
	locks  map[string]*subjectLock // guarded by mu
}

type subjectLock struct {
	mu sync.Mutex
	n  int // holders and waiters; guarded by Service.mu
}

// lock serialises refreshes and sign-outs of one subject. It returns the
// unlock function.
func (s *Service) lock(subject string) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*subjectLock{}
	}
	l := s.locks[subject]
	if l == nil {
		l = &subjectLock{}
		s.locks[subject] = l
	}
	l.n++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.n--; l.n == 0 {
			delete(s.locks, subject)
		}
		s.mu.Unlock()
	}
}

// RefreshAAD is the additional data for users.refresh_token_enc.
func RefreshAAD(subject string) string { return secretbox.AAD("users", "refresh_token_enc", subject) }

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (s *Service) minTTL() time.Duration {
	if s.MinTTL > 0 {
		return s.MinTTL
	}
	return 5 * time.Minute
}

func (s *Service) cached(subject string) (Access, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.cache[subject]
	if !ok || a.ExpiresAt.Sub(s.now()) <= s.minTTL() {
		return Access{}, false
	}
	return a, true
}

func (s *Service) put(a Access) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = map[string]Access{}
	}
	s.cache[a.Subject] = a
}

func (s *Service) drop(subject string) {
	s.mu.Lock()
	delete(s.cache, subject)
	s.mu.Unlock()
}

// Token returns an access token for a Slack person.
func (s *Service) Token(ctx context.Context, team, slackUser string) (Access, error) {
	u, err := s.Store.UserBySlack(ctx, team, slackUser)
	if errors.Is(err, store.ErrNotFound) {
		return Access{}, ErrNotSignedIn{ReasonNone}
	}
	if err != nil {
		return Access{}, err
	}
	if a, ok := s.cached(u.Subject); ok {
		return a, nil
	}
	// One refresh per subject at a time. The refresh outlives a caller who
	// gives up, so the rotated refresh token is always saved.
	v, err, _ := s.flight.Do(u.Subject, func() (any, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return s.refresh(rctx, u.Subject)
	})
	if err != nil {
		return Access{}, err
	}
	return v.(Access), nil
}

func (s *Service) refresh(ctx context.Context, subject string) (Access, error) {
	defer s.lock(subject)()
	a, err := s.refreshLocked(ctx, subject)
	var changed errSignInChanged
	if errors.As(err, &changed) {
		// A new sign-in replaced the token this refresh read. Its own
		// access token may be cached already; otherwise refresh once more
		// with the new refresh token.
		a, err = s.refreshLocked(ctx, subject)
		if errors.As(err, &changed) {
			return Access{}, fmt.Errorf("%w: the sign-in changed during the refresh", ErrUnavailable)
		}
	}
	return a, err
}

// errSignInChanged means a compare-and-swap lost to a new sign-in.
type errSignInChanged struct{}

func (errSignInChanged) Error() string { return "tokens: sign-in changed during refresh" }

func (s *Service) refreshLocked(ctx context.Context, subject string) (Access, error) {
	if a, ok := s.cached(subject); ok {
		return a, nil // another flight, or a sign-in, just finished
	}
	u, err := s.Store.UserBySubject(ctx, subject)
	if err != nil {
		return Access{}, err
	}
	if u.RefreshEnc == nil {
		return Access{}, ErrNotSignedIn{storedReason(u)}
	}
	if !u.RefreshExpiresAt.IsZero() && !s.now().Before(u.RefreshExpiresAt) {
		return Access{}, s.expire(ctx, u, "refresh token past its expiry")
	}
	rt, err := s.Box.Open(u.RefreshEnc, RefreshAAD(u.Subject))
	if err != nil {
		// Most likely VAULT_KEY changed (or the row was tampered with).
		// Keep the row: with the right key back, every sign-in works again.
		s.log().Error("stored refresh token does not decrypt; VAULT_KEY may have changed", "subject", u.Subject)
		return Access{}, fmt.Errorf("%w: stored refresh token does not decrypt", ErrUnavailable)
	}
	t, err := s.IdP.Refresh(ctx, rt)
	if errors.Is(err, idp.ErrGrantInvalid) {
		return Access{}, s.expire(ctx, u, "identity provider refused the refresh token")
	}
	if err != nil {
		s.log().Warn("token refresh failed", "subject", u.Subject, "error", err)
		return Access{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	a, err := s.accept(ctx, u, t)
	if err != nil {
		return Access{}, err
	}
	next := t.Refresh
	if next.IsZero() {
		next = rt // the IdP kept the old one
	}
	ok, err := s.Store.SetRefresh(ctx, u.Subject, u.RefreshEnc, s.Box.Seal(next, RefreshAAD(u.Subject)), t.RefreshExpiry)
	if err != nil {
		return Access{}, err
	}
	if !ok {
		return Access{}, s.lost(ctx, u.Subject)
	}
	s.put(a)
	s.log().Debug("token refreshed", "subject", u.Subject, "expiresAt", a.ExpiresAt)
	return a, nil
}

// storedReason says why a row without a refresh token has none.
func storedReason(u store.User) Reason {
	if u.RefreshExpiresAt.IsZero() {
		return ReasonSignedOut
	}
	return ReasonExpired
}

// lost handles a compare-and-swap that changed no row: someone else (a
// sign-out, or a new sign-in) changed it since it was read. The stored row
// decides what the caller hears.
func (s *Service) lost(ctx context.Context, subject string) error {
	u, err := s.Store.UserBySubject(ctx, subject)
	if errors.Is(err, store.ErrNotFound) {
		s.drop(subject)
		return ErrNotSignedIn{ReasonNone}
	}
	if err != nil {
		return err
	}
	if u.RefreshEnc != nil {
		return errSignInChanged{} // a new sign-in; its cached token, if any, stays
	}
	s.drop(subject)
	return ErrNotSignedIn{storedReason(u)}
}

// accept verifies a new access token and builds the Access for it.
func (s *Service) accept(ctx context.Context, u store.User, t idp.Tokens) (Access, error) {
	c, err := s.IdP.VerifyAccess(ctx, t.Access)
	if err != nil {
		s.log().Warn("new access token does not verify", "subject", u.Subject, "error", err)
		return Access{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if c.Subject != u.Subject {
		return Access{}, fmt.Errorf("%w: token subject differs from the stored person", ErrUnavailable)
	}
	exp := c.Expiry
	if exp.IsZero() {
		exp = t.Expiry
	}
	email := c.Email
	if email == "" {
		email = u.Email
	}
	return Access{Token: t.Access, ExpiresAt: exp, Subject: u.Subject, Email: email, Groups: c.Groups}, nil
}

// expire clears the refresh token only (if it is still the one read),
// records why, and reports expired.
func (s *Service) expire(ctx context.Context, u store.User, why string) error {
	s.drop(u.Subject)
	ok, err := s.Store.ClearRefresh(ctx, u.Subject, u.RefreshEnc, store.ClearExpired)
	if err != nil {
		return err
	}
	if !ok {
		return s.lost(ctx, u.Subject)
	}
	_ = s.Store.Audit(ctx, store.AuditEntry{Subject: u.Subject, SlackUser: u.SlackUser, Action: store.ActionRefreshFailed, Detail: why})
	s.log().Info("sign-in expired", "subject", u.Subject, "slackUser", u.SlackUser, "reason", why)
	return ErrNotSignedIn{ReasonExpired}
}

// Seed caches the access token from a fresh sign-in, so the first request
// after it does not refresh. A token that does not verify is not cached.
func (s *Service) Seed(ctx context.Context, u store.User, t idp.Tokens) {
	a, err := s.accept(ctx, u, t)
	if err != nil {
		return
	}
	s.put(a)
}

// SignOut ends a person's sign-in: IdP logout (best effort), then the
// refresh token is cleared. Signing out someone who is not signed in is not
// an error. It waits for a refresh of the same subject that is running, so
// that refresh cannot cache its token after the sign-out.
func (s *Service) SignOut(ctx context.Context, team, slackUser string) error {
	u, err := s.Store.UserBySlack(ctx, team, slackUser)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer s.lock(u.Subject)()
	// Read again under the lock: a refresh may just have rotated the token.
	if u, err = s.Store.UserBySubject(ctx, u.Subject); errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	s.drop(u.Subject)
	if u.RefreshEnc != nil {
		if rt, err := s.Box.Open(u.RefreshEnc, RefreshAAD(u.Subject)); err == nil {
			if err := s.IdP.Logout(ctx, rt); err != nil {
				s.log().Warn("identity provider logout failed", "subject", u.Subject, "error", err)
			}
		}
	}
	if _, err := s.Store.ClearRefresh(ctx, u.Subject, nil, store.ClearSignedOut); err != nil {
		return err
	}
	_ = s.Store.Audit(ctx, store.AuditEntry{Subject: u.Subject, SlackUser: u.SlackUser, Action: store.ActionSignOut})
	s.log().Info("signed out", "subject", u.Subject, "slackUser", u.SlackUser)
	return nil
}
