package github

import (
	"errors"
	"strings"
	"testing"
)

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"action":"opened"}`)
	secret := []byte("It's a Secret to Everybody")
	good := Sign(body, secret)

	tests := []struct {
		name    string
		body    []byte
		header  string
		secrets [][]byte
		want    error
	}{
		{"valid", body, good, [][]byte{secret}, nil},
		{"valid with previous secret during rotation", body, good, [][]byte{[]byte("new"), secret}, nil},
		{"no secret configured", body, good, nil, ErrNoSecret},
		{"empty secrets only", body, good, [][]byte{{}, nil}, ErrNoSecret},
		{"missing header", body, "", [][]byte{secret}, ErrMissingSignature},
		{"legacy sha1 header value", body, "sha1=" + strings.Repeat("a", 40), [][]byte{secret}, ErrMalformedSignature},
		{"no prefix", body, strings.TrimPrefix(good, "sha256="), [][]byte{secret}, ErrMalformedSignature},
		{"short", body, "sha256=abcd", [][]byte{secret}, ErrMalformedSignature},
		{"not hex", body, "sha256=" + strings.Repeat("z", 64), [][]byte{secret}, ErrMalformedSignature},
		{"wrong secret", body, good, [][]byte{[]byte("other")}, ErrBadSignature},
		{"tampered body", []byte(`{"action":"closed"}`), good, [][]byte{secret}, ErrBadSignature},
		{"uppercase hex is still the same bytes", body, "sha256=" + strings.ToUpper(strings.TrimPrefix(good, "sha256=")), [][]byte{secret}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := VerifySignature(tt.body, tt.header, tt.secrets...)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

// The example from GitHub's "Validating webhook deliveries" page.
func TestSignMatchesGitHubDocsExample(t *testing.T) {
	got := Sign([]byte("Hello, World!"), []byte("It's a Secret to Everybody"))
	want := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got != want {
		t.Fatalf("Sign = %s, want %s", got, want)
	}
}
