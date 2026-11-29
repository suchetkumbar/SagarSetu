// Package sealed encrypts small secrets (FCM push tokens) with AES-256-GCM
// before they reach the database. A database dump or backup alone can't be
// used to spam devices; only services holding PUSH_TOKEN_KEY can decrypt.
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
)

// Box seals and opens values with one key.
type Box struct{ aead cipher.AEAD }

// New builds a Box from a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("sealed: key must be 32 bytes, got %d", len(key))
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

// FromEnv reads a hex key from PUSH_TOKEN_KEY.
func FromEnv() (*Box, error) {
	k, err := hex.DecodeString(os.Getenv("PUSH_TOKEN_KEY"))
	if err != nil || len(k) == 0 {
		return nil, errors.New("sealed: PUSH_TOKEN_KEY must be 64 hex characters")
	}
	return New(k)
}

// Seal returns nonce || ciphertext. aad binds the value to its context (the
// device ID), so a sealed token can't be copied onto another device's row.
func (b *Box) Seal(plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, aad), nil
}

// Open reverses Seal.
func (b *Box) Open(sealed, aad []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("sealed: too short")
	}
	return b.aead.Open(nil, sealed[:n], sealed[n:], aad)
}
