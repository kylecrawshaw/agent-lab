package secretbox

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
)

func newBox(t *testing.T) *Box {
	t.Helper()
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	b, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	b := newBox(t)
	aad := AAD("users", "refresh_token_enc", "sub-1")
	blob := b.Seal(secret.New("refresh-value"), aad)
	if bytes.Contains(blob, []byte("refresh-value")) {
		t.Fatal("plaintext visible in blob")
	}
	got, err := b.Open(blob, aad)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reveal() != "refresh-value" {
		t.Fatalf("got %q", got.Reveal())
	}
}

func TestWrongAAD(t *testing.T) {
	b := newBox(t)
	blob := b.Seal(secret.New("v"), AAD("users", "refresh_token_enc", "alice"))
	if _, err := b.Open(blob, AAD("users", "refresh_token_enc", "bob")); !errors.Is(err, ErrOpen) {
		t.Fatalf("want ErrOpen, got %v", err)
	}
}

func TestFlippedByte(t *testing.T) {
	b := newBox(t)
	aad := AAD("t", "c", "k")
	blob := b.Seal(secret.New("value"), aad)
	for i := range blob {
		c := bytes.Clone(blob)
		c[i] ^= 0x01
		if _, err := b.Open(c, aad); !errors.Is(err, ErrOpen) {
			t.Fatalf("byte %d flipped: want ErrOpen, got %v", i, err)
		}
	}
	if _, err := b.Open(blob[:5], aad); !errors.Is(err, ErrOpen) {
		t.Fatal("short blob must fail")
	}
}

func TestSealsDiffer(t *testing.T) {
	b := newBox(t)
	x := b.Seal(secret.New("same"), "a")
	y := b.Seal(secret.New("same"), "a")
	if bytes.Equal(x, y) {
		t.Fatal("two seals of the same value must differ")
	}
}

func TestOtherKey(t *testing.T) {
	blob := newBox(t).Seal(secret.New("v"), "a")
	if _, err := newBox(t).Open(blob, "a"); !errors.Is(err, ErrOpen) {
		t.Fatal("another key must not open the blob")
	}
}

func TestKeySize(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("16-byte key must be refused")
	}
}
