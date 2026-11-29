package report

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func valid(t *testing.T, s *Signer) *Report {
	t.Helper()
	return &Report{
		V: 1, ID: uuid.Must(uuid.NewV7()).String(), DeviceKey: s.PublicKey(),
		Hazard: "abnormal_waves", Severity: 3, Lat: 13.0827, Lon: 80.2707, AccuracyM: 12,
		ObservedAt: now.Add(-time.Hour), Lang: "ta",
		Media: []Media{{ID: uuid.Must(uuid.NewV7()).String(), Kind: "photo"}},
	}
}

func signer(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidReportPasses(t *testing.T) {
	r := valid(t, signer(t))
	if err := r.Validate(now); err != nil {
		t.Fatal(err)
	}
}

func TestValidationRules(t *testing.T) {
	s := signer(t)
	cases := map[string]func(r *Report){
		"wrong version":      func(r *Report) { r.V = 2 },
		"bad id":             func(r *Report) { r.ID = "not-a-uuid" },
		"uppercase id":       func(r *Report) { r.ID = strings.ToUpper(r.ID) },
		"uuid v1":            func(r *Report) { r.ID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8" },
		"unknown hazard":     func(r *Report) { r.Hazard = "tsunami_sighting" },
		"severity 0":         func(r *Report) { r.Severity = 0 },
		"severity 5":         func(r *Report) { r.Severity = 5 },
		"lat range":          func(r *Report) { r.Lat = 91 },
		"lon range":          func(r *Report) { r.Lon = -181 },
		"null island":        func(r *Report) { r.Lat, r.Lon = 0, 0 },
		"accuracy":           func(r *Report) { r.AccuracyM = -1 },
		"future":             func(r *Report) { r.ObservedAt = now.Add(time.Hour) },
		"too old":            func(r *Report) { r.ObservedAt = now.Add(-40 * 24 * time.Hour) },
		"missing time":       func(r *Report) { r.ObservedAt = time.Time{} },
		"long note":          func(r *Report) { r.Note = strings.Repeat("ಅ", MaxNoteRunes+1) },
		"bad key":            func(r *Report) { r.DeviceKey = "AAAA" },
		"media kind":         func(r *Report) { r.Media[0].Kind = "pdf" },
		"media id = report":  func(r *Report) { r.Media[0].ID = r.ID },
		"duplicate media id": func(r *Report) { r.Media = append(r.Media, r.Media[0]) },
		"too much media": func(r *Report) {
			for len(r.Media) <= MaxMediaItems {
				r.Media = append(r.Media, Media{ID: uuid.Must(uuid.NewRandom()).String(), Kind: "audio"})
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := valid(t, s)
			mutate(r)
			var ve *ValidationError
			if err := r.Validate(now); !errors.As(err, &ve) {
				t.Fatalf("expected validation error, got %v", err)
			}
		})
	}
}

func TestNoteLimitCountsCharactersNotBytes(t *testing.T) {
	r := valid(t, signer(t))
	r.Note = strings.Repeat("ಅ", MaxNoteRunes) // Kannada: 3 bytes per rune
	if err := r.Validate(now); err != nil {
		t.Fatalf("500 Kannada characters must be accepted: %v", err)
	}
}

func TestSmallClockSkewAccepted(t *testing.T) {
	r := valid(t, signer(t))
	r.ObservedAt = now.Add(5 * time.Minute)
	if err := r.Validate(now); err != nil {
		t.Fatalf("5 minutes of phone clock skew must be accepted: %v", err)
	}
}

func TestParseIsStrict(t *testing.T) {
	if _, err := Parse([]byte(`{"v":1,"unexpected":true}`)); err == nil {
		t.Error("unknown field must be rejected")
	}
	if _, err := Parse([]byte(`{"v":1} {"v":1}`)); err == nil {
		t.Error("trailing data must be rejected")
	}
	if _, err := Parse([]byte(strings.Repeat(" ", MaxBodyBytes+1))); err == nil {
		t.Error("oversized body must be rejected")
	}
}

func TestSignAndVerifyRawBytes(t *testing.T) {
	s := signer(t)
	body, _ := json.Marshal(valid(t, s))
	sig, err := s.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(s.PublicKey(), body, sig); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	tampered := []byte(strings.Replace(string(body), `"severity":3`, `"severity":4`, 1))
	if err := Verify(s.PublicKey(), tampered, sig); !errors.Is(err, ErrBadSignature) {
		t.Fatal("tampered body must fail verification")
	}
	other := signer(t)
	if err := Verify(other.PublicKey(), body, sig); !errors.Is(err, ErrBadSignature) {
		t.Fatal("signature must not verify under another device's key")
	}
	if err := Verify(s.PublicKey(), body, "!!!"); !errors.Is(err, ErrBadSignature) {
		t.Fatal("malformed signature must fail")
	}
}

func TestRejectsNonP256Keys(t *testing.T) {
	k, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if _, err := ParsePublicKey(base64.StdEncoding.EncodeToString(der)); err == nil {
		t.Fatal("P-384 key must be rejected in v1")
	}
}

func TestDeviceIDIsStableAndKeyBound(t *testing.T) {
	a, b := signer(t), signer(t)
	id1, _ := DeviceID(a.PublicKey())
	id2, _ := DeviceID(a.PublicKey())
	id3, _ := DeviceID(b.PublicKey())
	if id1 != id2 || len(id1) != 32 {
		t.Fatalf("device id must be stable 32 hex chars: %q %q", id1, id2)
	}
	if id1 == id3 {
		t.Fatal("different keys must give different device ids")
	}
}

func TestMediaSigningStringBindsAllFields(t *testing.T) {
	base := string(MediaSigningString("m", "r", "photo", 10))
	for _, other := range [][]byte{
		MediaSigningString("m2", "r", "photo", 10),
		MediaSigningString("m", "r2", "photo", 10),
		MediaSigningString("m", "r", "video", 10),
		MediaSigningString("m", "r", "photo", 11),
	} {
		if string(other) == base {
			t.Fatal("changing any field must change the signed bytes")
		}
	}
}
