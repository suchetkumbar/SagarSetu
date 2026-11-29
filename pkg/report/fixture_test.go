package report

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// The shared contract fixture: a report signed by Go. The Android JVM tests
// verify the same file with java.security, proving the two implementations
// agree on SPKI encoding, DER signatures, base64 and the media signing
// string. Only a public key is stored; the private key is thrown away.
//
// Regenerate (only when the wire format changes):
//
//	UPDATE_FIXTURES=1 go test ./pkg/report -run TestContractFixture
const fixturePath = "../../contracts/fixtures/report-v1-signed.json"

type fixture struct {
	DeviceKey      string `json:"device_key"`
	DeviceID       string `json:"device_id"`
	Body           string `json:"body"`
	Signature      string `json:"signature"`
	MediaID        string `json:"media_id"`
	MediaKind      string `json:"media_kind"`
	MediaSize      int64  `json:"media_size"`
	MediaSigning   string `json:"media_signing_string"`
	MediaSignature string `json:"media_signature"`
}

func TestContractFixture(t *testing.T) {
	if os.Getenv("UPDATE_FIXTURES") == "1" {
		writeFixture(t)
	}
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if err := Verify(f.DeviceKey, []byte(f.Body), f.Signature); err != nil {
		t.Fatalf("fixture report signature: %v", err)
	}
	r, err := Parse([]byte(f.Body))
	if err != nil {
		t.Fatal(err)
	}
	// Validate relative to the fixture's own time, so it never expires.
	if err := r.Validate(r.ObservedAt.Add(time.Minute)); err != nil {
		t.Fatalf("fixture report invalid: %v", err)
	}
	if id, _ := DeviceID(f.DeviceKey); id != f.DeviceID {
		t.Fatalf("device id mismatch: %s vs %s", id, f.DeviceID)
	}
	if got := string(MediaSigningString(f.MediaID, r.ID, f.MediaKind, f.MediaSize)); got != f.MediaSigning {
		t.Fatalf("media signing string changed:\n%q\n%q", got, f.MediaSigning)
	}
	if err := Verify(f.DeviceKey, []byte(f.MediaSigning), f.MediaSignature); err != nil {
		t.Fatalf("fixture media signature: %v", err)
	}
}

func writeFixture(t *testing.T) {
	t.Helper()
	s, err := NewSigner()
	if err != nil {
		t.Fatal(err)
	}
	r := &Report{
		V: 1, ID: "019ad2e4-7b10-7c3e-9a41-5f0c2b8d1e6a", DeviceKey: s.PublicKey(),
		Hazard: "abnormal_waves", Severity: 3, Lat: 13.0827, Lon: 80.2707, AccuracyM: 12.5,
		ObservedAt: time.Date(2026, 11, 29, 6, 30, 0, 0, time.UTC),
		Note:       "அலைகள் வழக்கத்தை விட உயரமாக உள்ளன", Lang: "ta",
		Media:      []Media{{ID: "019ad2e4-7b10-7c3e-9a41-5f0c2b8d1e6b", Kind: "photo"}},
		AppVersion: "fixture",
	}
	body, _ := json.Marshal(r)
	sig, _ := s.Sign(body)
	devID, _ := DeviceID(s.PublicKey())
	ms := MediaSigningString(r.Media[0].ID, r.ID, "photo", 204800)
	msig, _ := s.Sign(ms)
	out, _ := json.MarshalIndent(fixture{
		DeviceKey: s.PublicKey(), DeviceID: devID, Body: string(body), Signature: sig,
		MediaID: r.Media[0].ID, MediaKind: "photo", MediaSize: 204800,
		MediaSigning: string(ms), MediaSignature: msig,
	}, "", "  ")
	if err := os.WriteFile(fixturePath, append(out, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
