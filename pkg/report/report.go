// Package report defines the signed hazard-report wire format (v1) and its
// validation. It is shared by the API (accept), ingest-worker (re-verify
// before persisting), the smoke test and load tools (produce).
//
// # Signature scheme (ADR-0012)
//
// The phone holds an EC P-256 key in Android Keystore. It signs the exact
// bytes of the HTTP request body with ECDSA-SHA256 and sends the ASN.1 DER
// signature, base64 (std) encoded, in the X-Signature header.
//
// The body carries the device's public key (SPKI DER, base64), so
// verification is stateless: the API needs no database to check a report,
// keeping report acceptance independent of PostgreSQL. The device ID is
// derived from the key (see DeviceID), so it cannot be spoofed: a different
// key gives a different device.
//
// Signing raw bytes avoids JSON canonicalisation: the server never
// re-serialises before verifying.
package report

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Wire-format limits.
const (
	Version       = 1
	MaxBodyBytes  = 16 << 10 // 16 KiB: metadata only; media goes through tus
	MaxNoteRunes  = 500
	MaxMediaItems = 4
	MaxFutureSkew = 10 * time.Minute    // phone clocks drift
	MaxReportAge  = 30 * 24 * time.Hour // phones may stay offline for weeks
	SignatureHdr  = "X-Signature"
	MaxAccuracyM  = 10_000
)

// Hazard types accepted in v1.
var Hazards = map[string]bool{
	"abnormal_waves":   true,
	"coastal_flooding": true,
	"erosion":          true,
	"unusual_sea":      true,
	"other":            true,
}

// MediaKinds accepted in v1.
var MediaKinds = map[string]bool{"photo": true, "video": true, "audio": true}

// Media declares an attachment that will arrive separately via tus.
type Media struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Report is the v1 request body of POST /v1/reports.
type Report struct {
	V          int       `json:"v"`
	ID         string    `json:"id"` // UUIDv7 generated on the phone; the idempotency key
	DeviceKey  string    `json:"device_key"`
	Hazard     string    `json:"hazard"`
	Severity   int       `json:"severity"` // 1 (minor) .. 4 (life-threatening)
	Lat        float64   `json:"lat"`
	Lon        float64   `json:"lon"`
	AccuracyM  float64   `json:"accuracy_m"`
	ObservedAt time.Time `json:"observed_at"`
	Note       string    `json:"note,omitempty"`
	Lang       string    `json:"lang,omitempty"`
	Media      []Media   `json:"media,omitempty"`
	AppVersion string    `json:"app_version,omitempty"`
}

// ValidationError lists every problem found, so a client can fix them all at once.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid report: " + strings.Join(e.Problems, "; ")
}

// ErrBadSignature means the signature does not match the body and key.
var ErrBadSignature = errors.New("signature verification failed")

// Parse decodes a body strictly: unknown fields are rejected, so a typo in a
// client is caught immediately instead of silently dropping data.
func Parse(body []byte) (*Report, error) {
	if len(body) > MaxBodyBytes {
		return nil, &ValidationError{Problems: []string{fmt.Sprintf("body exceeds %d bytes", MaxBodyBytes)}}
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var r Report
	if err := dec.Decode(&r); err != nil {
		return nil, &ValidationError{Problems: []string{"malformed JSON: " + err.Error()}}
	}
	if dec.More() {
		return nil, &ValidationError{Problems: []string{"trailing data after JSON object"}}
	}
	return &r, nil
}

// Validate checks every field against the v1 rules, relative to now (the
// server's receive time).
func (r *Report) Validate(now time.Time) error {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }

	if r.V != Version {
		add("v must be %d", Version)
	}
	if !ValidID(r.ID) {
		add("id must be a UUIDv7 or UUIDv4")
	}
	if _, err := ParsePublicKey(r.DeviceKey); err != nil {
		add("device_key: %v", err)
	}
	if !Hazards[r.Hazard] {
		add("hazard %q is not a known type", r.Hazard)
	}
	if r.Severity < 1 || r.Severity > 4 {
		add("severity must be 1..4")
	}
	if math.IsNaN(r.Lat) || r.Lat < -90 || r.Lat > 90 {
		add("lat out of range")
	}
	if math.IsNaN(r.Lon) || r.Lon < -180 || r.Lon > 180 {
		add("lon out of range")
	}
	if r.Lat == 0 && r.Lon == 0 {
		add("location 0,0 is a GPS failure, not a report")
	}
	if math.IsNaN(r.AccuracyM) || r.AccuracyM < 0 || r.AccuracyM > MaxAccuracyM {
		add("accuracy_m must be 0..%d", MaxAccuracyM)
	}
	switch {
	case r.ObservedAt.IsZero():
		add("observed_at is required")
	case r.ObservedAt.After(now.Add(MaxFutureSkew)):
		add("observed_at is in the future")
	case r.ObservedAt.Before(now.Add(-MaxReportAge)):
		add("observed_at is older than %s", MaxReportAge)
	}
	if !utf8.ValidString(r.Note) || utf8.RuneCountInString(r.Note) > MaxNoteRunes {
		add("note must be valid UTF-8, at most %d characters", MaxNoteRunes)
	}
	if len(r.Lang) > 16 {
		add("lang too long")
	}
	if len(r.AppVersion) > 32 {
		add("app_version too long")
	}
	if len(r.Media) > MaxMediaItems {
		add("at most %d media items", MaxMediaItems)
	}
	seen := map[string]bool{}
	for i, m := range r.Media {
		if !ValidID(m.ID) || m.ID == r.ID || seen[m.ID] {
			add("media[%d].id must be a unique UUID", i)
		}
		seen[m.ID] = true
		if !MediaKinds[m.Kind] {
			add("media[%d].kind %q is not photo, video or audio", i, m.Kind)
		}
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

// ValidID accepts canonical UUIDv7 (preferred: time-ordered, good for the
// primary-key index) or v4 strings.
func ValidID(s string) bool {
	u, err := uuid.Parse(s)
	if err != nil || len(s) != 36 || strings.ToLower(s) != s {
		return false
	}
	return u.Version() == 7 || u.Version() == 4
}

// ParsePublicKey decodes a base64 SPKI DER EC P-256 public key.
func ParsePublicKey(b64 string) (*ecdsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errors.New("not base64")
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("not an SPKI public key")
	}
	ec, ok := pub.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("must be an EC P-256 key")
	}
	return ec, nil
}

// DeviceID is the first 128 bits of SHA-256(SPKI DER), hex encoded. It is
// stable for a key, carries no PII, and is derived rather than claimed.
func DeviceID(deviceKeyB64 string) (string, error) {
	der, err := base64.StdEncoding.DecodeString(deviceKeyB64)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:16]), nil
}

// Verify checks a base64 DER ECDSA signature over SHA-256(data).
func Verify(deviceKeyB64 string, data []byte, sigB64 string) error {
	pub, err := ParsePublicKey(deviceKeyB64)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadSignature, err)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) == 0 || len(sig) > 80 {
		return fmt.Errorf("%w: malformed signature", ErrBadSignature)
	}
	digest := sha256.Sum256(data)
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return ErrBadSignature
	}
	return nil
}

// ---------- signing (used by tools and tests; the phone uses Android Keystore) ----------

// Signer holds a P-256 private key.
type Signer struct {
	key       *ecdsa.PrivateKey
	publicB64 string
}

// NewSigner generates a fresh device key.
func NewSigner() (*Signer, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		return nil, err
	}
	return &Signer{key: k, publicB64: base64.StdEncoding.EncodeToString(der)}, nil
}

// PublicKey returns the base64 SPKI DER public key for the device_key field.
func (s *Signer) PublicKey() string { return s.publicB64 }

// Sign returns the base64 DER ECDSA signature over SHA-256(data).
func (s *Signer) Sign(data []byte) (string, error) {
	digest := sha256.Sum256(data)
	sig, err := ecdsa.SignASN1(rand.Reader, s.key, digest[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// MediaSigningString is what the phone signs to authorise one tus upload.
// It binds the upload to a report, a kind and an exact length, so an
// intercepted authorisation can't be reused for a different or larger file.
func MediaSigningString(mediaID, reportID, kind string, size int64) []byte {
	return []byte(fmt.Sprintf("sagarsetu-media-v1\n%s\n%s\n%s\n%d", mediaID, reportID, kind, size))
}
