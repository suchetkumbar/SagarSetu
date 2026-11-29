// Package ingest holds the JetStream handlers that persist accepted reports
// (ingest-worker) and uploaded-media records (media-worker) to PostGIS.
package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/db"
	"sagarsetu/pkg/report"
	"sagarsetu/pkg/sealed"
	"sagarsetu/pkg/streams"
)

// ReportConsumer is the durable consumer config for ingest-worker.
func ReportConsumer() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       "ingest",
		FilterSubject: streams.SubjectReportAccepted,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxAckPending: 512,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
}

// MediaConsumer is the durable consumer config for media-worker's record step.
func MediaConsumer() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       "media-record",
		FilterSubject: streams.SubjectMediaUploaded,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxAckPending: 128,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
}

// Reports returns the handler for REPORTS messages.
//
// The signature is verified again before persisting: the database should only
// contain verifiably device-signed reports, even if something other than the
// API ever publishes to the stream. Validation runs against the server
// receive time, so a backlog drained hours later still accepts the report.
func Reports(pool *pgxpool.Pool, js jetstream.JetStream) consume.Handler {
	return func(ctx context.Context, msg jetstream.Msg) error {
		var env streams.ReportEnvelope
		if err := json.Unmarshal(msg.Data(), &env); err != nil {
			return consume.Permanent(fmt.Errorf("bad envelope: %w", err))
		}
		r, err := report.Parse(env.Body)
		if err != nil {
			return consume.Permanent(err)
		}
		if err := report.Verify(r.DeviceKey, env.Body, env.Signature); err != nil {
			return consume.Permanent(err)
		}
		if err := r.Validate(env.ReceivedAt); err != nil {
			return consume.Permanent(err)
		}
		if _, err := db.InsertReport(ctx, pool, r, &env); err != nil {
			return err // transient (DB down, etc.): retried with backoff
		}
		// Always publish, even when the row already existed. If we crashed
		// after the insert but before acking, the redelivery must still
		// produce the candidate. Dedup by msg id keeps it to one.
		out := nats.NewMsg(streams.SubjectIncidentCandidate)
		out.Data, _ = json.Marshal(streams.IncidentCandidate{V: 1, ReportID: r.ID})
		out.Header.Set(jetstream.MsgIDHeader, r.ID)
		if _, err := js.PublishMsg(ctx, out, jetstream.WithExpectStream(streams.Incidents)); err != nil {
			return fmt.Errorf("publish incident candidate: %w", err)
		}
		return nil
	}
}

// PushConsumer is the durable consumer for push registrations.
func PushConsumer() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       "push-registrations",
		FilterSubject: streams.SubjectPushRegistered,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxAckPending: 128,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
}

// PushRegistrations re-verifies a registration, seals the token (bound to the
// device ID) and stores it with a ~1 km point.
func PushRegistrations(pool *pgxpool.Pool, box *sealed.Box) consume.Handler {
	return func(ctx context.Context, msg jetstream.Msg) error {
		var env streams.PushEnvelope
		if err := json.Unmarshal(msg.Data(), &env); err != nil {
			return consume.Permanent(fmt.Errorf("bad push envelope: %w", err))
		}
		reg, err := report.ParsePushRegistration(env.Body)
		if err != nil {
			return consume.Permanent(err)
		}
		if err := report.Verify(reg.DeviceKey, env.Body, env.Signature); err != nil {
			return consume.Permanent(err)
		}
		if err := reg.Validate(env.ReceivedAt); err != nil {
			return consume.Permanent(err)
		}
		deviceID, _ := report.DeviceID(reg.DeviceKey)
		pub, _ := base64.StdEncoding.DecodeString(reg.DeviceKey)
		token, err := box.Seal([]byte(reg.PushToken), []byte(deviceID))
		if err != nil {
			return err
		}
		_, err = db.UpsertPushRegistration(ctx, pool, deviceID, pub, token, reg.Lat, reg.Lon, reg.Locale, reg.AppVersion, reg.SentAt)
		return err
	}
}

// MaxMediaWaits bounds how long a media record waits for its report:
// 120 deliveries x 5s is about 10 minutes, then it is dead-lettered for
// investigation instead of looping forever (e.g. the report was invalid).
const MaxMediaWaits = 120

// Media returns the handler for MEDIA messages.
func Media(pool *pgxpool.Pool) consume.Handler {
	return func(ctx context.Context, msg jetstream.Msg) error {
		var ev streams.MediaUploaded
		if err := json.Unmarshal(msg.Data(), &ev); err != nil {
			return consume.Permanent(fmt.Errorf("bad media event: %w", err))
		}
		if !report.ValidID(ev.MediaID) || !report.ValidID(ev.ReportID) || !report.MediaKinds[ev.Kind] {
			return consume.Permanent(errors.New("media event failed validation"))
		}
		_, err := db.InsertMedia(ctx, pool, &ev)
		if errors.Is(err, db.ErrReportMissing) {
			if meta, merr := msg.Metadata(); merr == nil && meta.NumDelivered >= MaxMediaWaits {
				return consume.Permanent(fmt.Errorf("report %s never arrived", ev.ReportID))
			}
			return consume.Retry(err, 5*time.Second)
		}
		return err
	}
}
