// Package intake implements the API's write paths:
//
//	POST /v1/reports           signed report metadata  -> JetStream REPORTS
//	POST /internal/tusd/hooks  tusd pre-create / finish -> authorise upload, MEDIA event
//
// The contract that matters: a 202 means the report is durably stored in
// JetStream (PubAck received, fsynced). Nothing here touches PostgreSQL.
package intake

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

// Publisher is the subset of jetstream.JetStream used here (fakeable in tests).
type Publisher interface {
	PublishMsg(ctx context.Context, msg *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error)
}

// Server holds the intake handlers' dependencies.
type Server struct {
	JS             Publisher
	Log            *slog.Logger
	Now            func() time.Time
	PublishTimeout time.Duration

	results *prometheus.CounterVec
	publish prometheus.Histogram
	hooks   *prometheus.CounterVec
}

// New builds a Server and registers its metrics.
func New(js Publisher, log *slog.Logger, reg prometheus.Registerer) *Server {
	s := &Server{
		JS: js, Log: log, Now: time.Now, PublishTimeout: 5 * time.Second,
		results: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sagarsetu_reports_total",
			Help: "Report submissions by result. 'accepted'+'duplicate' are acknowledged to the phone.",
		}, []string{"result"}),
		publish: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "sagarsetu_report_publish_seconds",
			Help:    "Time to durably publish a report to JetStream (PubAck).",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}),
		hooks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sagarsetu_tusd_hooks_total",
			Help: "tusd hook calls by type and result.",
		}, []string{"type", "result"}),
	}
	if reg != nil {
		reg.MustRegister(s.results, s.publish, s.hooks)
	}
	return s
}

// errorBody is the JSON error format for all 4xx/5xx responses.
type errorBody struct {
	Error    string   `json:"error"`
	Problems []string `json:"problems,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// AcceptedBody is the 202 response.
type AcceptedBody struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Duplicate bool   `json:"duplicate"`
}

// Reports handles POST /v1/reports.
func (s *Server) Reports() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, report.MaxBodyBytes))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				s.results.WithLabelValues("too_large").Inc()
				writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{Error: "body too large"})
				return
			}
			writeJSON(w, http.StatusBadRequest, errorBody{Error: "could not read body"})
			return
		}

		sig := r.Header.Get(report.SignatureHdr)
		if sig == "" {
			s.results.WithLabelValues("unauthorized").Inc()
			writeJSON(w, http.StatusUnauthorized, errorBody{Error: "missing " + report.SignatureHdr})
			return
		}

		rep, err := report.Parse(body)
		if err != nil {
			s.invalid(w, err)
			return
		}
		// Verify before validating, so unauthenticated senders learn nothing
		// about our validation rules.
		if err := report.Verify(rep.DeviceKey, body, sig); err != nil {
			s.results.WithLabelValues("unauthorized").Inc()
			writeJSON(w, http.StatusUnauthorized, errorBody{Error: "signature verification failed"})
			return
		}
		now := s.Now().UTC()
		if err := rep.Validate(now); err != nil {
			s.invalid(w, err)
			return
		}

		env, _ := json.Marshal(streams.ReportEnvelope{V: 1, ReceivedAt: now, Body: body, Signature: sig})
		msg := nats.NewMsg(streams.SubjectReportAccepted)
		msg.Data = env
		msg.Header.Set(jetstream.MsgIDHeader, rep.ID)

		ctx, cancel := context.WithTimeout(r.Context(), s.PublishTimeout)
		defer cancel()
		start := time.Now()
		ack, err := s.JS.PublishMsg(ctx, msg, jetstream.WithExpectStream(streams.Reports))
		s.publish.Observe(time.Since(start).Seconds())
		if err != nil {
			// Not acknowledged: the phone keeps the report in its outbox and
			// retries. Delayed, never lost.
			s.results.WithLabelValues("unavailable").Inc()
			s.Log.Warn("report publish failed", slog.String("report_id", rep.ID), slog.Any("err", err))
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: "temporarily unable to accept reports; retry"})
			return
		}
		result := "accepted"
		if ack.Duplicate {
			result = "duplicate"
		}
		s.results.WithLabelValues(result).Inc()
		writeJSON(w, http.StatusAccepted, AcceptedBody{ID: rep.ID, Status: "accepted", Duplicate: ack.Duplicate})
	})
}

// PushRegistrations handles POST /v1/devices/push: a signed FCM token plus
// coarse location, queued to the DEVICES stream (still no database here).
func (s *Server) PushRegistrations() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, report.MaxBodyBytes))
		if err != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{Error: "body too large"})
			return
		}
		sig := r.Header.Get(report.SignatureHdr)
		reg, err := report.ParsePushRegistration(body)
		if err != nil {
			s.invalid(w, err)
			return
		}
		if sig == "" || report.Verify(reg.DeviceKey, body, sig) != nil {
			writeJSON(w, http.StatusUnauthorized, errorBody{Error: "signature verification failed"})
			return
		}
		now := s.Now().UTC()
		if err := reg.Validate(now); err != nil {
			s.invalid(w, err)
			return
		}
		deviceID, _ := report.DeviceID(reg.DeviceKey)
		env, _ := json.Marshal(streams.PushEnvelope{V: 1, ReceivedAt: now, Body: body, Signature: sig})
		msg := nats.NewMsg(streams.SubjectPushRegistered)
		msg.Data = env
		msg.Header.Set(jetstream.MsgIDHeader, "push:"+deviceID+":"+reg.SentAt.UTC().Format(time.RFC3339Nano))
		ctx, cancel := context.WithTimeout(r.Context(), s.PublishTimeout)
		defer cancel()
		if _, err := s.JS.PublishMsg(ctx, msg, jetstream.WithExpectStream(streams.Devices)); err != nil {
			w.Header().Set("Retry-After", "30")
			writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: "temporarily unavailable; retry"})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	})
}

func (s *Server) invalid(w http.ResponseWriter, err error) {
	s.results.WithLabelValues("invalid").Inc()
	var ve *report.ValidationError
	if errors.As(err, &ve) {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: "invalid report", Problems: ve.Problems})
		return
	}
	writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error()})
}
