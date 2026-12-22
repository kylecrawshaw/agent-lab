// Package github is the bridge's public GitHub input. It accepts two kinds of
// caller, each authenticated before anything else is read or routed:
//
//   - GitHub App (or repository) webhooks, signed with an HMAC-SHA256 of the
//     body under the App's webhook secret (X-Hub-Signature-256).
//   - GitHub Actions jobs, which send their short-lived OIDC token as a bearer
//     token. The token is checked against GitHub's signing keys, the expected
//     audience and the rule's allow list of repositories, refs and workflows.
//
// Agents never see an unauthenticated request, and none of them holds the
// webhook secret.
package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// Signature errors. They are deliberately coarse in HTTP responses; the log
// line carries which one it was.
var (
	ErrNoSecret           = errors.New("no webhook secret configured")
	ErrMissingSignature   = errors.New("missing X-Hub-Signature-256 header")
	ErrMalformedSignature = errors.New("malformed X-Hub-Signature-256 header")
	ErrBadSignature       = errors.New("signature does not match")
)

// VerifySignature checks GitHub's X-Hub-Signature-256 header ("sha256=<hex>")
// against body under each secret in turn, so a secret can be rotated by
// configuring the new and the old one together. Comparison is constant-time.
// The legacy SHA-1 X-Hub-Signature header is never accepted.
func VerifySignature(body []byte, header string, secrets ...[]byte) error {
	var keys [][]byte
	for _, s := range secrets {
		if len(s) > 0 {
			keys = append(keys, s)
		}
	}
	if len(keys) == 0 {
		return ErrNoSecret
	}
	if header == "" {
		return ErrMissingSignature
	}
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(hexSig) != sha256.Size*2 {
		return ErrMalformedSignature
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return ErrMalformedSignature
	}
	match := false
	for _, k := range keys {
		mac := hmac.New(sha256.New, k)
		mac.Write(body)
		// Check every key so timing does not reveal which one matched.
		if hmac.Equal(got, mac.Sum(nil)) {
			match = true
		}
	}
	if !match {
		return ErrBadSignature
	}
	return nil
}

// Sign returns the X-Hub-Signature-256 value for body. Tests and local
// replays (see triggers/README.md) use it.
func Sign(body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
