// Package logging builds the structured JSON logger every service uses.
//
// Privacy rule: reporter PII and precise locations must never reach logs. The
// handler redacts any attribute whose key is on the deny list, at any nesting
// depth, so a careless `slog.Any("lat", ...)` cannot leak a reporter's position.
package logging

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

// Redacted is the placeholder written instead of a sensitive value.
const Redacted = "[REDACTED]"

// sensitiveKeys are matched case-insensitively against attribute keys.
var sensitiveKeys = map[string]struct{}{
	"lat": {}, "lon": {}, "lng": {}, "latitude": {}, "longitude": {},
	"location": {}, "position": {}, "coords": {}, "coordinates": {},
	"phone": {}, "phone_number": {}, "email": {}, "name": {}, "full_name": {},
	"ip": {}, "client_ip": {}, "remote_addr": {}, "x_forwarded_for": {},
	"password": {}, "secret": {}, "token": {}, "authorization": {},
	"cookie": {}, "access_token": {}, "refresh_token": {}, "id_token": {},
	"push_token": {}, "fcm_token": {}, "signature": {},
}

// IsSensitive reports whether an attribute key must be redacted.
func IsSensitive(key string) bool {
	_, ok := sensitiveKeys[strings.ToLower(key)]
	return ok
}

// New returns a JSON logger tagged with the service name. LOG_LEVEL may be
// debug, info, warn or error (default info).
func New(service string) *slog.Logger {
	return NewWithWriter(os.Stdout, service, os.Getenv("LOG_LEVEL"))
}

// NewWithWriter is New with an explicit writer and level, for tests.
func NewWithWriter(w io.Writer, service, level string) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: parseLevel(level),
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if IsSensitive(a.Key) {
				return slog.String(a.Key, Redacted)
			}
			return a
		},
	})
	return slog.New(h).With(slog.String("service", service))
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
