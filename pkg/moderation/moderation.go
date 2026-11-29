// Package moderation holds the officials' operations on incidents: review
// queue, detail, verify, reject and issue alert. Every decision is
// transactional and written to the moderation_actions audit log, and verify
// and reject move the reputation of the devices that reported.
package moderation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/streams"
)

// Moderator is the authenticated official (from the OIDC ID token).
type Moderator struct {
	Subject string // stable OIDC "sub"
	Name    string // display name, for the audit log
}

// Reputation steps. Rejection costs more than verification earns, so
// spamming false reports drains a device's weight quickly.
const (
	ReputationOnVerify = 0.05
	ReputationOnReject = -0.10
)

// Errors returned to the UI.
var (
	ErrNotFound      = errors.New("incident not found")
	ErrBadTransition = errors.New("incident is not in a state that allows this action")
	ErrInvalidAlert  = errors.New("invalid alert")
)

// IncidentSummary is a row of the review queue.
type IncidentSummary struct {
	ID          string
	Hazard      string
	Status      string
	Reports     int
	Devices     int
	MaxSeverity int
	Score       float64
	Lat, Lon    float64
	RadiusM     float64
	FirstAt     time.Time
	LastAt      time.Time
}

// Queue lists incidents for review, highest hotspot score first.
func Queue(ctx context.Context, pool *pgxpool.Pool, statuses []string, limit int) ([]IncidentSummary, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := pool.Query(ctx, `
		SELECT id::text, hazard_type, status, report_count, device_count, max_severity, hotspot_score,
		       ST_Y(centroid::geometry), ST_X(centroid::geometry), radius_m, first_report_at, last_report_at
		  FROM incidents WHERE status = ANY($1)
		 ORDER BY hotspot_score DESC, last_report_at DESC LIMIT $2`, statuses, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IncidentSummary
	for rows.Next() {
		var s IncidentSummary
		if err := rows.Scan(&s.ID, &s.Hazard, &s.Status, &s.Reports, &s.Devices, &s.MaxSeverity, &s.Score,
			&s.Lat, &s.Lon, &s.RadiusM, &s.FirstAt, &s.LastAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// MemberReport is one report shown on the incident page. Precise location is
// shown to authenticated moderators only: verifying a hazard is the purpose
// it was collected for.
type MemberReport struct {
	ID         string
	Severity   int
	ObservedAt time.Time
	Note       string
	Lang       string
	Lat, Lon   float64
	Media      int
	Reputation float64
}

// Action is an audit-log entry.
type Action struct {
	Moderator string
	Action    string
	Reason    string
	At        time.Time
}

// Detail is the incident page.
type Detail struct {
	IncidentSummary
	Members []MemberReport // named Members: Reports (the count) comes from IncidentSummary
	Actions []Action
	Alerts  []AlertSummary
}

// AlertSummary shows issued alerts and their delivery.
type AlertSummary struct {
	ID       string
	Severity string
	IssuedAt time.Time
	RadiusM  float64
	Targeted *int
	Sent     int
}

// Get loads one incident with its members, audit trail and alerts.
func Get(ctx context.Context, pool *pgxpool.Pool, id string) (*Detail, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrNotFound
	}
	var d Detail
	err := pool.QueryRow(ctx, `
		SELECT id::text, hazard_type, status, report_count, device_count, max_severity, hotspot_score,
		       ST_Y(centroid::geometry), ST_X(centroid::geometry), radius_m, first_report_at, last_report_at
		  FROM incidents WHERE id = $1`, id).Scan(&d.ID, &d.Hazard, &d.Status, &d.Reports, &d.Devices, &d.MaxSeverity,
		&d.Score, &d.Lat, &d.Lon, &d.RadiusM, &d.FirstAt, &d.LastAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	rows, err := pool.Query(ctx, `
		SELECT r.id::text, r.severity, r.observed_at, COALESCE(r.note, ''), COALESCE(r.lang, ''),
		       ST_Y(COALESCE(r.location_precise, r.location_coarse)::geometry),
		       ST_X(COALESCE(r.location_precise, r.location_coarse)::geometry),
		       (SELECT count(*) FROM media m WHERE m.report_id = r.id), d.reputation
		  FROM reports r JOIN devices d ON d.id = r.device_id
		 WHERE r.incident_id = $1 ORDER BY r.observed_at`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m MemberReport
		if err := rows.Scan(&m.ID, &m.Severity, &m.ObservedAt, &m.Note, &m.Lang, &m.Lat, &m.Lon, &m.Media, &m.Reputation); err != nil {
			rows.Close()
			return nil, err
		}
		d.Members = append(d.Members, m)
	}
	rows.Close()

	rows, err = pool.Query(ctx, `
		SELECT COALESCE(moderator, moderator_sub), action, COALESCE(reason, ''), at
		  FROM moderation_actions WHERE incident_id = $1 ORDER BY at`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a Action
		if err := rows.Scan(&a.Moderator, &a.Action, &a.Reason, &a.At); err != nil {
			rows.Close()
			return nil, err
		}
		d.Actions = append(d.Actions, a)
	}
	rows.Close()

	rows, err = pool.Query(ctx, `
		SELECT a.id::text, a.severity, a.issued_at, a.radius_m, a.targeted,
		       (SELECT count(*) FROM alert_deliveries ad WHERE ad.alert_id = a.id AND ad.state = 'sent')
		  FROM alerts a WHERE a.incident_id = $1 ORDER BY a.issued_at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a AlertSummary
		if err := rows.Scan(&a.ID, &a.Severity, &a.IssuedAt, &a.RadiusM, &a.Targeted, &a.Sent); err != nil {
			return nil, err
		}
		d.Alerts = append(d.Alerts, a)
	}
	return &d, rows.Err()
}

// Verify confirms an open incident and rewards the devices that reported it.
func Verify(ctx context.Context, pool *pgxpool.Pool, id string, mod Moderator, reason string) error {
	return decide(ctx, pool, id, mod, "verify", reason, []string{"open"}, "verified", ReputationOnVerify)
}

// Reject dismisses an incident (false report, spam) and lowers the reporters' reputation.
func Reject(ctx context.Context, pool *pgxpool.Pool, id string, mod Moderator, reason string) error {
	return decide(ctx, pool, id, mod, "reject", reason, []string{"open", "verified"}, "rejected", ReputationOnReject)
}

func decide(ctx context.Context, pool *pgxpool.Pool, id string, mod Moderator, action, reason string,
	from []string, to string, repDelta float64) error {
	if _, err := uuid.Parse(id); err != nil {
		return ErrNotFound
	}
	if mod.Subject == "" {
		return errors.New("moderator identity required")
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM incidents WHERE id = $1 FOR UPDATE`, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !contains(from, status) {
			return fmt.Errorf("%w (status %s)", ErrBadTransition, status)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE incidents SET status = $2, reviewed_by = $3, reviewed_at = now(), updated_at = now() WHERE id = $1`,
			id, to, mod.Subject); err != nil {
			return err
		}
		// Each device's reputation moves once per decision, however many
		// reports it filed into this incident.
		if _, err := tx.Exec(ctx, `
			UPDATE devices SET reputation = LEAST(1, GREATEST(0, reputation + $2))
			 WHERE id IN (SELECT DISTINCT device_id FROM reports WHERE incident_id = $1)`, id, repDelta); err != nil {
			return err
		}
		if to == "rejected" {
			if _, err := tx.Exec(ctx, `UPDATE reports SET status = 'rejected' WHERE incident_id = $1`, id); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE reports SET status = 'verified' WHERE incident_id = $1`, id); err != nil {
			return err
		}
		return audit(ctx, tx, id, mod, action, reason)
	})
}

// AlertInput is the moderator's alert form.
type AlertInput struct {
	Severity string            // advisory | warning | danger
	Message  map[string]string // at least "en"; optionally "hi", "ta"
	RadiusM  float64           // 0 means the incident radius plus 5 km
	TTL      time.Duration     // 0 means 6 h
}

// MaxAlertMessage bounds a push body (fits FCM and a lock screen).
const MaxAlertMessage = 240

// IssueAlert records an alert for a verified incident and publishes it for
// fan-out. If the publish fails after the commit, the alerts service's sweep
// finds the unsent row and sends it anyway (the database is the outbox).
func IssueAlert(ctx context.Context, pool *pgxpool.Pool, js jetstream.JetStream, id string, mod Moderator, in AlertInput) (string, error) {
	if in.Severity != "advisory" && in.Severity != "warning" && in.Severity != "danger" {
		return "", fmt.Errorf("%w: severity must be advisory, warning or danger", ErrInvalidAlert)
	}
	msg := map[string]string{}
	for lang, text := range in.Message {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if lang != "en" && lang != "hi" && lang != "ta" {
			return "", fmt.Errorf("%w: unsupported language %q", ErrInvalidAlert, lang)
		}
		if utf8.RuneCountInString(text) > MaxAlertMessage {
			return "", fmt.Errorf("%w: message longer than %d characters", ErrInvalidAlert, MaxAlertMessage)
		}
		msg[lang] = text
	}
	if msg["en"] == "" {
		return "", fmt.Errorf("%w: an English message is required", ErrInvalidAlert)
	}
	if in.RadiusM < 0 || in.RadiusM > 100_000 {
		return "", fmt.Errorf("%w: radius must be 0..100 km", ErrInvalidAlert)
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = 6 * time.Hour
	}
	if ttl > 72*time.Hour {
		return "", fmt.Errorf("%w: an alert can last at most 72 h", ErrInvalidAlert)
	}
	body, _ := json.Marshal(msg)
	alertID := uuid.Must(uuid.NewV7()).String()

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var status string
		var incRadius float64
		err := tx.QueryRow(ctx, `SELECT status, radius_m FROM incidents WHERE id = $1 FOR UPDATE`, id).Scan(&status, &incRadius)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "verified" {
			return fmt.Errorf("%w: only verified incidents can raise alerts (status %s)", ErrBadTransition, status)
		}
		radius := in.RadiusM
		if radius == 0 {
			radius = incRadius + 5000
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO alerts (id, incident_id, issued_by, severity, message, center, radius_m, expires_at)
			SELECT $1, $2, $3, $4, $5, centroid, $6, now() + $7::interval FROM incidents WHERE id = $2`,
			alertID, id, mod.Subject, in.Severity, body, radius, ttl); err != nil {
			return err
		}
		return audit(ctx, tx, id, mod, "alert", in.Severity+": "+msg["en"])
	})
	if err != nil {
		return "", err
	}

	ev, _ := json.Marshal(streams.AlertIssued{V: 1, AlertID: alertID})
	m := nats.NewMsg(streams.SubjectAlertVerified)
	m.Data = ev
	m.Header.Set(jetstream.MsgIDHeader, "alert:"+alertID)
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := js.PublishMsg(pctx, m, jetstream.WithExpectStream(streams.Alerts)); err != nil {
		// Committed; the sweep will deliver it. Tell the caller it's slower.
		return alertID, fmt.Errorf("alert saved, fast-path publish failed (will be sent by sweep): %w", err)
	}
	return alertID, nil
}

func audit(ctx context.Context, tx pgx.Tx, id string, mod Moderator, action, reason string) error {
	if utf8.RuneCountInString(reason) > 1000 {
		reason = string([]rune(reason)[:1000])
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO moderation_actions (incident_id, moderator_sub, moderator, action, reason)
		VALUES ($1, $2, NULLIF($3, ''), $4, NULLIF($5, ''))`, id, mod.Subject, mod.Name, action, reason)
	return err
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
