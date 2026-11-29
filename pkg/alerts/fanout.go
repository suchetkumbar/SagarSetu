package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/sealed"
	"sagarsetu/pkg/streams"
)

// TargetMarginM widens the alert area by the worst-case error of a device's
// snapped coarse point (a 0.01° grid gives about 790 m diagonally). For
// life-safety alerts, a device just outside the area receiving the alert is
// the better failure than one inside missing it.
const TargetMarginM = 800

// Fanout delivers alerts.
type Fanout struct {
	Pool        *pgxpool.Pool
	Box         *sealed.Box
	Pusher      Pusher
	Log         *slog.Logger
	Concurrency int

	deliveries *prometheus.CounterVec
	latency    prometheus.Histogram
}

// NewFanout registers metrics (reg may be nil in tests).
func NewFanout(pool *pgxpool.Pool, box *sealed.Box, p Pusher, log *slog.Logger, reg prometheus.Registerer) *Fanout {
	f := &Fanout{
		Pool: pool, Box: box, Pusher: p, Log: log, Concurrency: 8,
		deliveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sagarsetu_alert_deliveries_total",
			Help: "Alert pushes by result (sent, failed, invalid_token, expired).",
		}, []string{"result"}),
		// SLO: verified alerts reach the push provider within 2 minutes.
		latency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "sagarsetu_alert_delivery_seconds",
			Help:    "Time from alert issue to acceptance by the push provider.",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 90, 120, 180, 300},
		}),
	}
	if reg != nil {
		reg.MustRegister(f.deliveries, f.latency)
	}
	return f
}

// Consumer is the durable consumer for issued alerts.
func Consumer() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       "alerts-fanout",
		FilterSubject: streams.SubjectAlertVerified,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       2 * time.Minute, // a large fan-out takes a while
		MaxAckPending: 16,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
}

// Handler fans out one AlertIssued event.
func (f *Fanout) Handler() consume.Handler {
	return func(ctx context.Context, msg jetstream.Msg) error {
		var ev streams.AlertIssued
		if err := json.Unmarshal(msg.Data(), &ev); err != nil || ev.AlertID == "" {
			return consume.Permanent(fmt.Errorf("bad alert event: %w", errors.Join(err, errors.New("missing alert id"))))
		}
		_, err := f.Run(ctx, ev.AlertID)
		return err
	}
}

// Result summarises one fan-out run.
type Result struct {
	Targeted, Sent, Failed, Invalid int
}

// Run targets and delivers one alert. Safe to rerun: devices are targeted
// once (primary key), and only still-queued deliveries are sent.
func (f *Fanout) Run(ctx context.Context, alertID string) (Result, error) {
	var res Result
	var issuedAt, expiresAt time.Time
	var severity string
	var message map[string]string
	err := f.Pool.QueryRow(ctx, `SELECT issued_at, expires_at, severity, message FROM alerts WHERE id = $1`, alertID).
		Scan(&issuedAt, &expiresAt, &severity, &message)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, consume.Permanent(fmt.Errorf("alert %s not found", alertID))
	}
	if err != nil {
		return res, err
	}

	// 1. Target: devices with a push token whose coarse point is in the area.
	if _, err := f.Pool.Exec(ctx, `
		INSERT INTO alert_deliveries (alert_id, device_id)
		SELECT a.id, d.id FROM alerts a JOIN devices d
		    ON d.push_token_enc IS NOT NULL AND NOT d.revoked
		   AND ST_DWithin(d.coarse_point, a.center, a.radius_m + $2)
		 WHERE a.id = $1
		ON CONFLICT DO NOTHING`, alertID, TargetMarginM); err != nil {
		return res, fmt.Errorf("target devices: %w", err)
	}
	if err := f.Pool.QueryRow(ctx, `
		UPDATE alerts SET targeted = (SELECT count(*) FROM alert_deliveries WHERE alert_id = $1),
		                  fanned_out_at = COALESCE(fanned_out_at, now())
		 WHERE id = $1 RETURNING targeted`, alertID).Scan(&res.Targeted); err != nil {
		return res, err
	}

	// 2. Deliver what's still queued.
	rows, err := f.Pool.Query(ctx, `
		SELECT d.id, d.push_token_enc, COALESCE(d.locale, 'en')
		  FROM alert_deliveries ad JOIN devices d ON d.id = ad.device_id
		 WHERE ad.alert_id = $1 AND ad.state = 'queued'`, alertID)
	if err != nil {
		return res, err
	}
	type target struct {
		deviceID, locale string
		sealedToken      []byte
	}
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.deviceID, &t.sealedToken, &t.locale); err != nil {
			rows.Close()
			return res, err
		}
		targets = append(targets, t)
	}
	rows.Close()

	expired := time.Now().After(expiresAt)
	var mu sync.Mutex
	sem := make(chan struct{}, max(1, f.Concurrency))
	var wg sync.WaitGroup
	for _, t := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			state, errText := f.deliver(ctx, alertID, severity, message, expiresAt, expired, t.deviceID, t.locale, t.sealedToken)
			f.deliveries.WithLabelValues(state).Inc()
			if state == "sent" {
				f.latency.Observe(time.Since(issuedAt).Seconds())
			}
			if _, err := f.Pool.Exec(ctx, `
				UPDATE alert_deliveries SET state = $3, error = $4, sent_at = CASE WHEN $3 = 'sent' THEN now() END
				 WHERE alert_id = $1 AND device_id = $2`, alertID, t.deviceID, dbState(state), nullable(errText)); err != nil {
				f.Log.Warn("delivery state update failed", slog.String("alert_id", alertID), slog.Any("err", err))
			}
			if state == "invalid_token" {
				_, _ = f.Pool.Exec(ctx, `UPDATE devices SET push_token_enc = NULL WHERE id = $1`, t.deviceID)
			}
			mu.Lock()
			switch state {
			case "sent":
				res.Sent++
			case "invalid_token":
				res.Invalid++
			default:
				res.Failed++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	f.Log.Info("alert fanned out", slog.String("alert_id", alertID), slog.Int("targeted", res.Targeted),
		slog.Int("sent", res.Sent), slog.Int("failed", res.Failed), slog.Int("invalid_tokens", res.Invalid))
	return res, nil
}

func (f *Fanout) deliver(ctx context.Context, alertID, severity string, message map[string]string, expiresAt time.Time,
	expired bool, deviceID, locale string, sealedToken []byte) (state, errText string) {
	if expired {
		return "expired", "alert expired before delivery"
	}
	token, err := f.Box.Open(sealedToken, []byte(deviceID))
	if err != nil {
		return "failed", "cannot unseal token"
	}
	title, body := Localize(severity, message, locale)
	n := Notification{Token: string(token), AlertID: alertID, Severity: severity, Title: title, Body: body, TTL: time.Until(expiresAt)}

	// A few quick retries for transient provider errors; anything still
	// failing stays visible as 'failed' with its error.
	for attempt := 1; ; attempt++ {
		err = f.Pusher.Send(ctx, n)
		switch {
		case err == nil:
			return "sent", ""
		case errors.Is(err, ErrInvalidToken):
			return "invalid_token", err.Error()
		case attempt >= 3:
			return "failed", truncate(err.Error(), 300)
		}
		select {
		case <-ctx.Done():
			return "failed", ctx.Err().Error()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

func dbState(s string) string {
	if s == "expired" {
		return "failed"
	}
	return s
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Localize picks the device's language, falling back to English.
func Localize(severity string, message map[string]string, locale string) (title, body string) {
	titles := map[string]map[string]string{
		"en": {"advisory": "Coastal advisory", "warning": "Coastal warning", "danger": "DANGER: coastal hazard"},
		"hi": {"advisory": "तटीय सलाह", "warning": "तटीय चेतावनी", "danger": "ख़तरा: तटीय आपदा"},
		"ta": {"advisory": "கடலோர அறிவுரை", "warning": "கடலோர எச்சரிக்கை", "danger": "ஆபத்து: கடலோர அபாயம்"},
	}
	lang := locale
	if len(lang) > 2 {
		lang = lang[:2]
	}
	if _, ok := titles[lang]; !ok {
		lang = "en"
	}
	body = message[lang]
	if body == "" {
		body = message["en"]
	}
	return titles[lang][severity], body
}

// SweepUnsent fans out alerts whose event was lost (published after the DB
// commit, so a crash in between leaves an unsent alert). It is the
// database-as-outbox safety net behind the NATS fast path.
func (f *Fanout) SweepUnsent(ctx context.Context, olderThan time.Duration) (int, error) {
	rows, err := f.Pool.Query(ctx, `
		SELECT id FROM alerts WHERE fanned_out_at IS NULL AND issued_at < now() - $1::interval AND expires_at > now()`, olderThan)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := f.Run(ctx, id); err != nil {
			f.Log.Warn("sweep fan-out failed", slog.String("alert_id", id), slog.Any("err", err))
		}
	}
	return len(ids), nil
}
