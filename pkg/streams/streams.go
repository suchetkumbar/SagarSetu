// Package streams declares the JetStream streams (one per priority lane) and
// the message envelopes that flow through them.
//
// Each lane is its own stream with its own storage cap, so a media backlog
// can never consume the storage the safety lane needs (architecture §4).
// Every service ensures the streams it touches with the same definitions;
// CreateOrUpdateStream is idempotent, so start-up order doesn't matter.
package streams

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Stream names and subjects.
const (
	Reports   = "REPORTS"
	Media     = "MEDIA"
	Incidents = "INCIDENTS"
	Alerts    = "ALERTS"
	Dead      = "DEAD"
	Devices   = "DEVICES"

	SubjectReportAccepted    = "reports.accepted.v1"
	SubjectMediaUploaded     = "media.uploaded.v1"
	SubjectIncidentCandidate = "incidents.candidate.v1"
	SubjectIncidentUpdated   = "incidents.updated.v1"
	SubjectAlertVerified     = "alerts.verified.v1"
	SubjectPushRegistered    = "devices.push.v1"
	SubjectDeadPrefix        = "dead." // dead.<stream>.<consumer>
)

// DedupWindow is JetStream's duplicate-detection window for Nats-Msg-Id.
// It absorbs fast phone retries cheaply; later retries are made harmless by
// the database primary key (ON CONFLICT DO NOTHING).
const DedupWindow = 10 * time.Minute

// Config returns the definition of every stream. Sizes suit a single 12 GB
// VM; Phase 6 load tests revisit them.
func Config() []jetstream.StreamConfig {
	base := func(name string, subjects []string, maxBytes int64, maxAge time.Duration) jetstream.StreamConfig {
		return jetstream.StreamConfig{
			Name:       name,
			Subjects:   subjects,
			Storage:    jetstream.FileStorage,
			Retention:  jetstream.LimitsPolicy,
			Discard:    jetstream.DiscardNew, // refuse new data rather than silently dropping acknowledged data
			MaxBytes:   maxBytes,
			MaxAge:     maxAge,
			Duplicates: DedupWindow,
			Replicas:   1,
		}
	}
	return []jetstream.StreamConfig{
		base(Reports, []string{"reports.>"}, 256<<20, 7*24*time.Hour),
		base(Media, []string{"media.>"}, 64<<20, 7*24*time.Hour),
		base(Incidents, []string{"incidents.>"}, 64<<20, 24*time.Hour),
		base(Alerts, []string{"alerts.>"}, 32<<20, 7*24*time.Hour),
		base(Dead, []string{SubjectDeadPrefix + ">"}, 64<<20, 30*24*time.Hour),
		base(Devices, []string{"devices.>"}, 32<<20, 7*24*time.Hour),
	}
}

// Ensure creates or updates every stream.
func Ensure(ctx context.Context, js jetstream.JetStream) error {
	for _, cfg := range Config() {
		if _, err := js.CreateOrUpdateStream(ctx, cfg); err != nil {
			return fmt.Errorf("ensure stream %s: %w", cfg.Name, err)
		}
	}
	return nil
}

// Ensurer runs Ensure until it succeeds once, then remembers success. Call it
// from a readiness check: the service is not ready until its streams exist,
// and a NATS outage at start-up becomes "not ready", not a crash loop.
type Ensurer struct {
	JS   jetstream.JetStream
	mu   sync.Mutex
	done bool
}

// Check is a readiness-check function.
func (e *Ensurer) Check(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done {
		return nil
	}
	if err := Ensure(ctx, e.JS); err != nil {
		return err
	}
	e.done = true
	return nil
}

// ReportEnvelope is what api publishes to REPORTS. The exact signed body
// bytes travel unchanged, so ingest-worker can re-verify the signature.
type ReportEnvelope struct {
	V          int             `json:"v"`
	ReceivedAt time.Time       `json:"received_at"`
	Body       json.RawMessage `json:"body"`
	Signature  string          `json:"signature"`
}

// MediaUploaded is what api publishes to MEDIA when tusd finishes an upload.
type MediaUploaded struct {
	V          int       `json:"v"`
	MediaID    string    `json:"media_id"`
	ReportID   string    `json:"report_id"`
	DeviceID   string    `json:"device_id"`
	Kind       string    `json:"kind"`
	Size       int64     `json:"size"`
	Bucket     string    `json:"bucket"`
	Key        string    `json:"key"`
	UploadID   string    `json:"upload_id"`
	FinishedAt time.Time `json:"finished_at"`
}

// PushEnvelope carries a signed push registration from api to ingest-worker.
type PushEnvelope struct {
	V          int             `json:"v"`
	ReceivedAt time.Time       `json:"received_at"`
	Body       json.RawMessage `json:"body"`
	Signature  string          `json:"signature"`
}

// AlertIssued is published by moderation-web when a moderator issues an
// alert; the alerts service fans it out.
type AlertIssued struct {
	V       int    `json:"v"`
	AlertID string `json:"alert_id"`
}

// IncidentCandidate is what ingest-worker publishes for cluster-worker (Phase 2).
type IncidentCandidate struct {
	V        int    `json:"v"`
	ReportID string `json:"report_id"`
}
