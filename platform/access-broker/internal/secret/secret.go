// Package secret holds token material in a type that never prints it.
//
// Every token the broker handles (access, refresh, ID token, client secret)
// is a Secret from the moment it is read until the moment it is used. The
// formatting, JSON, text and slog methods all return "[redacted]", so a token
// that ends up in a log line, an error or a JSON response by mistake shows as
// that word. Reveal is the one way out, and it is called in exactly three
// kinds of place: the HTTP response to the bot, an outgoing Authorization
// header or form field, and encryption before storage.
package secret

import (
	"fmt"
	"log/slog"
)

const redacted = "[redacted]"

// Secret is a string that redacts itself everywhere except Reveal.
type Secret struct{ v string }

// New wraps a value.
func New(v string) Secret { return Secret{v: v} }

// Reveal returns the value. Call it only to send or encrypt the secret.
func (s Secret) Reveal() string { return s.v }

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s.v == "" }

// Equal compares two secrets without revealing either to the caller.
func (s Secret) Equal(o Secret) bool { return s.v == o.v }

func (Secret) String() string               { return redacted }
func (Secret) GoString() string             { return redacted }
func (Secret) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(redacted)) }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
