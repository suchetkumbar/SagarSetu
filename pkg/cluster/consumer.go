package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

// Consumer is the durable consumer config for cluster-worker.
func Consumer() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       "cluster",
		FilterSubject: streams.SubjectIncidentCandidate,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxAckPending: 64,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
}

// IncidentUpdated is published after every assignment, so the moderation
// console can refresh live (Phase 2B).
type IncidentUpdated struct {
	V          int    `json:"v"`
	IncidentID string `json:"incident_id"`
	ReportID   string `json:"report_id"`
	Created    bool   `json:"created"`
}

// Handler clusters incident candidates.
func Handler(pool *pgxpool.Pool, js jetstream.JetStream, p Params) consume.Handler {
	return func(ctx context.Context, msg jetstream.Msg) error {
		var c streams.IncidentCandidate
		if err := json.Unmarshal(msg.Data(), &c); err != nil {
			return consume.Permanent(fmt.Errorf("bad incident candidate: %w", err))
		}
		if !report.ValidID(c.ReportID) {
			return consume.Permanent(fmt.Errorf("bad incident candidate: report id %q", c.ReportID))
		}
		res, err := Assign(ctx, pool, c.ReportID, p)
		if errors.Is(err, ErrReportMissing) {
			return consume.Retry(err, 5*time.Second)
		}
		if err != nil {
			return err
		}
		if res.Already {
			return nil
		}
		out := nats.NewMsg(streams.SubjectIncidentUpdated)
		out.Data, _ = json.Marshal(IncidentUpdated{V: 1, IncidentID: res.IncidentID, ReportID: c.ReportID, Created: res.Created})
		out.Header.Set(jetstream.MsgIDHeader, "incident-update:"+c.ReportID)
		if _, err := js.PublishMsg(ctx, out, jetstream.WithExpectStream(streams.Incidents)); err != nil {
			// The assignment is committed; a lost UI refresh event is not
			// worth a redelivery loop. The console also polls.
			return nil
		}
		return nil
	}
}
