// Package secretbox encrypts tokens before they are stored.
//
// A sealed value is nonce || AES-256-GCM ciphertext. The additional data is
// "table/column/primary-key" (see AAD), so a ciphertext copied into another
// row, column or table does not decrypt.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/kylecrawshaw/agent-lab/platform/access-broker/internal/secret"
)

// KeySize is the length of the key New takes (AES-256).
const KeySize = 32

// ErrOpen is returned for any blob that does not decrypt: wrong key, wrong
// additional data, or a modified ciphertext. The cause is not reported.
var ErrOpen = errors.New("secretbox: cannot decrypt")

// Box seals and opens values with one key.
type Box struct{ aead cipher.AEAD }

// New returns a Box for a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("secretbox: key is %d bytes, want %d", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// AAD builds the additional data for a stored column.
func AAD(table, column, primaryKey string) string {
	return table + "/" + column + "/" + primaryKey
}

// Seal encrypts plain under a fresh random nonce, bound to aad.
func (b *Box) Seal(plain secret.Secret, aad string) []byte {
	nonce := make([]byte, b.aead.NonceSize(), b.aead.NonceSize()+len(plain.Reveal())+b.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		// crypto/rand does not fail on supported platforms.
		panic("secretbox: " + err.Error())
	}
	return b.aead.Seal(nonce, nonce, []byte(plain.Reveal()), []byte(aad))
}

// Open decrypts a blob made by Seal with the same aad.
func (b *Box) Open(blob []byte, aad string) (secret.Secret, error) {
	n := b.aead.NonceSize()
	if len(blob) < n+b.aead.Overhead() {
		return secret.Secret{}, ErrOpen
	}
	plain, err := b.aead.Open(nil, blob[:n], blob[n:], []byte(aad))
	if err != nil {
		return secret.Secret{}, ErrOpen
	}
	return secret.New(string(plain)), nil
}
