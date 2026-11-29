// Package alerts fans verified-incident alerts out to devices in the affected
// area, through a push provider behind the Pusher interface (ADR-0007: FCM
// today, swappable for UnifiedPush or others).
package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// Notification is one push to one device.
type Notification struct {
	Token    string
	AlertID  string
	Severity string
	Title    string
	Body     string
	TTL      time.Duration
}

// ErrInvalidToken means the provider says the token is dead (app uninstalled,
// token rotated): stop sending to it.
var ErrInvalidToken = errors.New("push token invalid or unregistered")

// Pusher delivers one notification. Implementations must be safe for concurrent use.
type Pusher interface {
	Send(ctx context.Context, n Notification) error
}

// ---------- FCM HTTP v1 ----------

// FCM sends through the FCM HTTP v1 API with a service-account OAuth2 token.
// It calls the REST API directly instead of the Firebase Admin SDK: far fewer
// dependencies, and only the messaging scope is requested.
type FCM struct {
	projectID string
	http      *http.Client
	endpoint  string
}

// NewFCMFromFile loads service-account JSON (kept outside the repo, mounted as a Secret).
func NewFCMFromFile(ctx context.Context, path string) (*FCM, error) {
	// The path comes from FCM_CREDENTIALS_FILE, set by the operator (a mounted Secret), not from requests.
	raw, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // operator-controlled path
	if err != nil {
		return nil, err
	}
	// WithType rejects anything but a service-account key (the untyped variant
	// would accept other credential kinds from a tampered file).
	creds, err := google.CredentialsFromJSONWithType(ctx, raw, google.ServiceAccount, "https://www.googleapis.com/auth/firebase.messaging")
	if err != nil {
		return nil, err
	}
	if creds.ProjectID == "" {
		return nil, errors.New("service account JSON has no project_id")
	}
	hc := oauth2.NewClient(ctx, creds.TokenSource)
	hc.Timeout = 15 * time.Second
	return &FCM{
		projectID: creds.ProjectID, http: hc,
		endpoint: "https://fcm.googleapis.com/v1/projects/" + creds.ProjectID + "/messages:send",
	}, nil
}

// Send posts one message. Both a notification block (so Android shows it
// even if the app process isn't running) and data (so the app can render
// richer UI) are sent. The tag is the alert ID, so a duplicate delivery
// replaces the notification rather than stacking.
func (f *FCM) Send(ctx context.Context, n Notification) error {
	ttl := n.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	msg := map[string]any{"message": map[string]any{
		"token":        n.Token,
		"notification": map[string]string{"title": n.Title, "body": n.Body},
		"data":         map[string]string{"alert_id": n.AlertID, "severity": n.Severity},
		"android": map[string]any{
			"priority": "HIGH",
			"ttl":      fmt.Sprintf("%ds", int(ttl.Seconds())),
			"notification": map[string]string{
				"channel_id": "alerts",
				"tag":        n.AlertID,
			},
		},
	}}
	b, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusNotFound || bytes.Contains(body, []byte("UNREGISTERED")) ||
		(resp.StatusCode == http.StatusBadRequest && bytes.Contains(body, []byte("registration token"))):
		return ErrInvalidToken
	default:
		return fmt.Errorf("fcm: HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------- development and test pushers ----------

// LogPusher logs instead of sending; used when no FCM credentials are configured.
type LogPusher struct{ Log *slog.Logger }

// Send logs the alert ID only. Tokens are credentials and never logged.
func (p LogPusher) Send(_ context.Context, n Notification) error {
	p.Log.Info("push (log only, no FCM credentials)", slog.String("alert_id", n.AlertID), slog.String("severity", n.Severity))
	return nil
}

// FakePusher records notifications for tests; Fail can inject errors per token.
type FakePusher struct {
	mu   sync.Mutex
	Sent []Notification
	Fail map[string]error
}

// Send records n or returns the injected error.
func (p *FakePusher) Send(_ context.Context, n Notification) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.Fail[n.Token]; err != nil {
		return err
	}
	p.Sent = append(p.Sent, n)
	return nil
}

// Tokens returns the tokens sent to so far.
func (p *FakePusher) Tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.Sent))
	for _, n := range p.Sent {
		out = append(out, n.Token)
	}
	return out
}
