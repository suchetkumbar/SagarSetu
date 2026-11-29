package report

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// PushRegistration is the body of POST /v1/devices/push: "send alerts for
// roughly this area to this FCM token". Signed like a report (raw body,
// X-Signature), so only the key holder can change a device's token or area.
type PushRegistration struct {
	V          int       `json:"v"`
	DeviceKey  string    `json:"device_key"`
	PushToken  string    `json:"push_token"`
	Lat        float64   `json:"lat"` // coarse; the server snaps to 0.01° (~1 km) regardless
	Lon        float64   `json:"lon"`
	Locale     string    `json:"locale,omitempty"`
	AppVersion string    `json:"app_version,omitempty"`
	SentAt     time.Time `json:"sent_at"` // newer registrations win; a replayed old one can't roll back
}

// MaxPushTokenLen bounds the token; FCM tokens are about 160-200 chars.
const MaxPushTokenLen = 4096

// ParsePushRegistration decodes strictly.
func ParsePushRegistration(body []byte) (*PushRegistration, error) {
	if len(body) > MaxBodyBytes {
		return nil, &ValidationError{Problems: []string{"body too large"}}
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var p PushRegistration
	if err := dec.Decode(&p); err != nil {
		return nil, &ValidationError{Problems: []string{"malformed JSON: " + err.Error()}}
	}
	return &p, nil
}

// Validate checks a registration relative to the server's receive time.
func (p *PushRegistration) Validate(now time.Time) error {
	var probs []string
	add := func(f string, a ...any) { probs = append(probs, fmt.Sprintf(f, a...)) }
	if p.V != 1 {
		add("v must be 1")
	}
	if _, err := ParsePublicKey(p.DeviceKey); err != nil {
		add("device_key: %v", err)
	}
	if n := len(p.PushToken); n == 0 || n > MaxPushTokenLen || strings.ContainsAny(p.PushToken, " \t\r\n") {
		add("push_token must be 1..%d characters without whitespace", MaxPushTokenLen)
	}
	if math.IsNaN(p.Lat) || p.Lat < -90 || p.Lat > 90 || math.IsNaN(p.Lon) || p.Lon < -180 || p.Lon > 180 {
		add("lat/lon out of range")
	}
	if p.Lat == 0 && p.Lon == 0 {
		add("location 0,0 is a GPS failure")
	}
	if len(p.Locale) > 16 || len(p.AppVersion) > 32 {
		add("locale or app_version too long")
	}
	switch {
	case p.SentAt.IsZero():
		add("sent_at is required")
	case p.SentAt.After(now.Add(MaxFutureSkew)):
		add("sent_at is in the future")
	case p.SentAt.Before(now.Add(-7 * 24 * time.Hour)):
		add("sent_at is older than 7 days")
	}
	if len(probs) > 0 {
		return &ValidationError{Problems: probs}
	}
	return nil
}
