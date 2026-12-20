package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// stateSigner makes the state values that travel in links and through the
// IdP: "<id>.<mac>", where id is the states row's random key and mac is an
// HMAC over the kind and id. A state made for a sign-in link does not verify
// as a connect state, and a guessed id without the key does not verify at
// all, so the database is only asked about states the broker made.
type stateSigner struct{ key []byte }

func (s stateSigner) mac(kind, id string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(kind))
	m.Write([]byte{0})
	m.Write([]byte(id))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// sign returns the state value for a states row.
func (s stateSigner) sign(kind, id string) string { return id + "." + s.mac(kind, id) }

// verify returns the row id inside a state value of the given kind.
func (s stateSigner) verify(kind, value string) (string, bool) {
	id, mac, ok := strings.Cut(value, ".")
	if !ok || id == "" || len(value) > 256 {
		return "", false
	}
	if !hmac.Equal([]byte(mac), []byte(s.mac(kind, id))) {
		return "", false
	}
	return id, true
}

// randomID is 128 random bits, base64url.
func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("httpapi: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
