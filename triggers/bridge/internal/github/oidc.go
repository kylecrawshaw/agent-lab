package github

import (
	"context"
	"fmt"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

// TokenVerifier checks a GitHub Actions OIDC token and returns its claims and
// expiry. The handler depends on this interface so tests can use a local
// issuer.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (*config.ActionClaims, time.Time, error)
}

// OIDCVerifier verifies tokens against the issuer's published signing keys.
// Keys are fetched on first use and refreshed when a token names an unknown
// key id, so the bridge starts even while GitHub is unreachable.
type OIDCVerifier struct {
	v *oidc.IDTokenVerifier
}

// NewOIDCVerifier builds a verifier for issuer and audience. ctx bounds the
// background key fetches, so pass one that lives as long as the process.
//
// It reads keys from {issuer}/.well-known/jwks, which is where both github.com
// (https://token.actions.githubusercontent.com) and GitHub Enterprise Server
// (https://HOST/_services/token) publish them, instead of running discovery at
// startup.
func NewOIDCVerifier(ctx context.Context, issuer, audience string) *OIDCVerifier {
	keys := oidc.NewRemoteKeySet(ctx, issuer+"/.well-known/jwks")
	return &OIDCVerifier{v: oidc.NewVerifier(issuer, keys, &oidc.Config{
		ClientID:             audience,
		SupportedSigningAlgs: []string{oidc.RS256},
	})}
}

// Verify checks the signature, issuer, audience and expiry.
func (o *OIDCVerifier) Verify(ctx context.Context, raw string) (*config.ActionClaims, time.Time, error) {
	tok, err := o.v.Verify(ctx, raw)
	if err != nil {
		return nil, time.Time{}, err
	}
	var c config.ActionClaims
	if err := tok.Claims(&c); err != nil {
		return nil, time.Time{}, fmt.Errorf("decode claims: %w", err)
	}
	return &c, tok.Expiry, nil
}
