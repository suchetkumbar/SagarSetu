// Package client is a Go implementation of what the Android app does on the
// wire: build a report, sign it, submit it, and upload media with tus. The
// smoke test, the integration tests and the Phase 6 surge-replay tool use it,
// so it must follow the same contract as the app.
package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"sagarsetu/pkg/intake"
	"sagarsetu/pkg/report"
)

// Client submits reports as one device.
type Client struct {
	APIURL string // e.g. http://api:8080
	TusURL string // e.g. http://tusd:1080/files/
	HTTP   *http.Client
	Signer *report.Signer
}

// New creates a client with a fresh device key.
func New(apiURL, tusURL string) (*Client, error) {
	s, err := report.NewSigner()
	if err != nil {
		return nil, err
	}
	return &Client{APIURL: strings.TrimRight(apiURL, "/"), TusURL: tusURL, HTTP: &http.Client{Timeout: 15 * time.Second}, Signer: s}, nil
}

// NewReport fills in a valid report with a fresh UUIDv7.
func (c *Client) NewReport(hazard string, severity int, lat, lon float64, media ...report.Media) *report.Report {
	return &report.Report{
		V: report.Version, ID: uuid.Must(uuid.NewV7()).String(), DeviceKey: c.Signer.PublicKey(),
		Hazard: hazard, Severity: severity, Lat: lat, Lon: lon, AccuracyM: 10,
		ObservedAt: time.Now().UTC().Add(-time.Minute).Truncate(time.Second), Media: media,
		AppVersion: "go-client",
	}
}

// Signed is a report frozen into exact bytes plus signature. Retries must
// resend these same bytes, as the app does from its outbox.
type Signed struct {
	ID        string
	Body      []byte
	Signature string
}

// Sign serialises and signs a report.
func (c *Client) Sign(r *report.Report) (*Signed, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	sig, err := c.Signer.Sign(body)
	if err != nil {
		return nil, err
	}
	return &Signed{ID: r.ID, Body: body, Signature: sig}, nil
}

// Response is the API's answer to a submission.
type Response struct {
	Status    int
	Duplicate bool
	Body      string
}

// Submit posts a signed report once.
func (c *Client) Submit(ctx context.Context, s *Signed) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL+"/v1/reports", bytes.NewReader(s.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(report.SignatureHdr, s.Signature)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	out := &Response{Status: resp.StatusCode, Body: string(raw)}
	if resp.StatusCode == http.StatusAccepted {
		var ab intake.AcceptedBody
		if err := json.Unmarshal(raw, &ab); err == nil {
			out.Duplicate = ab.Duplicate
		}
	}
	return out, nil
}

// RegisterPush tells the API "send alerts for roughly this area to this
// push token", signed by this device.
func (c *Client) RegisterPush(ctx context.Context, token string, lat, lon float64, locale string) (int, error) {
	body, err := json.Marshal(report.PushRegistration{
		V: 1, DeviceKey: c.Signer.PublicKey(), PushToken: token, Lat: lat, Lon: lon,
		Locale: locale, AppVersion: "go-client", SentAt: time.Now().UTC(),
	})
	if err != nil {
		return 0, err
	}
	sig, err := c.Signer.Sign(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL+"/v1/devices/push", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set(report.SignatureHdr, sig)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// ErrUploadRejected is returned when tusd (via the API hook) refuses an upload.
var ErrUploadRejected = errors.New("upload rejected")

// Upload sends media with tus 1.0: a creation POST with signed metadata, then
// one PATCH. The app resumes interrupted PATCHes; this client keeps it simple.
func (c *Client) Upload(ctx context.Context, reportID, mediaID, kind string, data []byte) (string, error) {
	size := int64(len(data))
	sig, err := c.Signer.Sign(report.MediaSigningString(mediaID, reportID, kind, size))
	if err != nil {
		return "", err
	}
	md := map[string]string{
		intake.MetaReportID: reportID, intake.MetaMediaID: mediaID, intake.MetaKind: kind,
		intake.MetaDeviceKey: c.Signer.PublicKey(), intake.MetaSignature: sig,
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.TusURL, nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", fmt.Sprint(size))
	req.Header.Set("Upload-Metadata", EncodeMetadata(md))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("tus create: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("%w: status %d: %s", ErrUploadRejected, resp.StatusCode, body)
	}
	loc := resp.Header.Get("Location")
	if strings.HasPrefix(loc, "/") {
		u := req.URL
		loc = u.Scheme + "://" + u.Host + loc
	}

	req, _ = http.NewRequestWithContext(ctx, http.MethodPatch, loc, bytes.NewReader(data))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	resp, err = c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("tus patch: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return "", fmt.Errorf("tus patch: status %d", resp.StatusCode)
	}
	return loc, nil
}

// EncodeMetadata renders tus Upload-Metadata ("key base64,key base64").
func EncodeMetadata(md map[string]string) string {
	keys := make([]string, 0, len(md))
	for k := range md {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" "+base64.StdEncoding.EncodeToString([]byte(md[k])))
	}
	return strings.Join(parts, ",")
}
