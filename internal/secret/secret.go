// Package secret: AES-256-GCM sealing for credentials stored at rest.
//
// Sealed values are stored as "gcm1:<base64(nonce||ciphertext)>"; a value
// without the prefix predates at-rest encryption and can never be opened.
// The key is supplied once at startup (TAKUHAI_SECRET_KEY) — a DB file
// copied off the PVC is useless without it.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

const prefix = "gcm1:"

// KeySize is the required key length in bytes.
const KeySize = 32

var (
	// ErrKeySize is returned when the key is not KeySize bytes.
	ErrKeySize = errors.New("secret: key must be 32 bytes")
	// ErrNotSealed is returned for values missing or malformed under the
	// seal prefix (legacy plaintext, or hand-edited rows).
	ErrNotSealed = errors.New("secret: value is not sealed")
	// ErrDecrypt is returned when authentication fails — usually the key
	// changed since the value was sealed.
	ErrDecrypt = errors.New("secret: decryption failed (wrong key?)")
)

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, ErrKeySize
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plaintext under key and returns the storage blob. An
// empty plaintext stays empty (means "no credential").
func Seal(key []byte, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return prefix + base64.StdEncoding.EncodeToString(
		gcm.Seal(nonce, nonce, []byte(plaintext), nil)), nil
}

// Open decrypts a sealed blob back to plaintext.
func Open(key []byte, blob string) (string, error) {
	if !IsSealed(blob) {
		return "", ErrNotSealed
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(blob, prefix))
	if err != nil {
		return "", ErrNotSealed
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", ErrNotSealed
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// IsSealed reports whether a stored value carries the seal prefix.
func IsSealed(s string) bool { return strings.HasPrefix(s, prefix) }
