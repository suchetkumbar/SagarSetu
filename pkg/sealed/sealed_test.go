package sealed

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func box(t *testing.T) *Box {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	b, err := New(k)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundTripAndBinding(t *testing.T) {
	b := box(t)
	s, err := b.Seal([]byte("fcm-token"), []byte("device-a"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(s, []byte("fcm-token")) {
		t.Fatal("plaintext visible in sealed value")
	}
	got, err := b.Open(s, []byte("device-a"))
	if err != nil || string(got) != "fcm-token" {
		t.Fatalf("round trip: %q %v", got, err)
	}
	if _, err := b.Open(s, []byte("device-b")); err == nil {
		t.Fatal("a token sealed for one device must not open for another")
	}
	s[len(s)-1] ^= 1
	if _, err := b.Open(s, []byte("device-a")); err == nil {
		t.Fatal("tampering must be detected")
	}
	if _, err := box(t).Open(s, []byte("device-a")); err == nil {
		t.Fatal("wrong key must fail")
	}
}

func TestNoncesAreFresh(t *testing.T) {
	b := box(t)
	a, _ := b.Seal([]byte("x"), nil)
	c, _ := b.Seal([]byte("x"), nil)
	if bytes.Equal(a, c) {
		t.Fatal("identical ciphertexts: nonce reuse")
	}
}

func TestKeyLength(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("16-byte key must be rejected (we want AES-256)")
	}
}
