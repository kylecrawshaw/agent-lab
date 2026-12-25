// Package vendors describes the outside services a person can connect
// (step 3: Linear only): where their MCP server is, how the broker gets a
// token for a person through OAuth, and how it gives one back.
package vendors

import (
	"context"
	"errors"
	"sort"

	"golang.org/x/oauth2"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
)

// ErrRevokeUnsupported is returned by Revoke when the vendor has no
// revocation endpoint. The broker then only deletes its copy.
var ErrRevokeUnsupported = errors.New("vendors: revocation not supported")

// Vendor is one service people connect.
type Vendor interface {
	// Name is the key in URLs, the store and the bot API ("linear").
	Name() string
	// DisplayName is what people read ("Linear").
	DisplayName() string
	// MCPURL is the vendor's MCP endpoint the gateway calls.
	MCPURL() string
	// Scopes are what the broker asks for.
	Scopes() []string
	// OAuth returns the client configuration: endpoints, client ID and
	// secret, redirect URL and scopes. It may discover or register.
	OAuth(ctx context.Context) (*oauth2.Config, error)
	// Revoke asks the vendor to forget a token (RFC 7009).
	Revoke(ctx context.Context, tok secret.Secret) error
}

// ResourceIndicator is implemented by vendors whose authorization server
// takes an RFC 8707 resource parameter, as MCP authorization asks for.
type ResourceIndicator interface {
	Resource() string
}

// ClientForgetter is implemented by vendors whose OAuth client the broker
// registered itself. When the vendor answers invalid_client, the vault calls
// ForgetClient with the client ID it used, so the next OAuth call registers
// again. It reports whether the client was a registered one (false for a
// hand-made client, which only a configuration change can fix).
type ClientForgetter interface {
	ForgetClient(ctx context.Context, clientID string) (bool, error)
}

// AuthOptions are the extra parameters for a vendor's authorization and
// token requests.
func AuthOptions(v Vendor) []oauth2.AuthCodeOption {
	if r, ok := v.(ResourceIndicator); ok && r.Resource() != "" {
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("resource", r.Resource())}
	}
	return nil
}

// Registry is every vendor the broker knows, by Name.
type Registry map[string]Vendor

// NewRegistry indexes vendors by name.
func NewRegistry(vs ...Vendor) Registry {
	r := Registry{}
	for _, v := range vs {
		r[v.Name()] = v
	}
	return r
}

// Get returns a vendor by name.
func (r Registry) Get(name string) (Vendor, bool) {
	v, ok := r[name]
	return v, ok
}

// Names returns the vendor names, sorted.
func (r Registry) Names() []string {
	out := make([]string, 0, len(r))
	for n := range r {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
