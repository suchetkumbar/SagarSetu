// Package consume runs a JetStream pull consumer with SagarSetu's delivery
// semantics:
//
//   - handler returns nil: the message is acked with confirmation (DoubleAck),
//     so "processed" is never ambiguous after a crash;
//   - Retry(err, delay): NAK with that delay (e.g. a dependency not yet present);
//   - Permanent(err): copy to the DEAD stream for inspection, then Term, so a
//     poison message can't block the lane or loop forever;
//   - any other error: NAK with exponential backoff by delivery count.
//
// Processing is at least once. Handlers must be idempotent; the DB layer
// uses primary keys with ON CONFLICT.
package consume

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"

	"sagarsetu/pkg/streams"
)

// Handler processes one message.
type Handler func(ctx context.Context, msg jetstream.Msg) error

type retryError struct {
	err   error
	delay time.Duration
}

func (e *retryError) Error() string { return e.err.Error() }
func (e *retryError) Unwrap() error { return e.err }

// Retry asks for redelivery after delay.
func Retry(err error, delay time.Duration) error { return &retryError{err: err, delay: delay} }

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks a message that can never succeed.
func Permanent(err error) error { return &permanentError{err: err} }

// IsPermanent reports whether err was wrapped with Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// Metrics are shared by all consumers in a process.
type Metrics struct {
	processed *prometheus.CounterVec
	duration  *prometheus.HistogramVec
}

// NewMetrics registers consumer metrics.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		processed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sagarsetu_messages_processed_total",
			Help: "Messages handled by a JetStream consumer, by outcome.",
		}, []string{"consumer", "outcome"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sagarsetu_message_processing_seconds",
			Help:    "Handler duration per message.",
			Buckets: prometheus.DefBuckets,
		}, []string{"consumer"}),
	}
	reg.MustRegister(m.processed, m.duration)
	return m
}

// Options configure Run.
type Options struct {
	Stream   string
	Consumer jetstream.ConsumerConfig
	Batch    int // messages per fetch (default 32)
	Handler  Handler
	Log      *slog.Logger
	Metrics  *Metrics
	NC       *nats.Conn // used to publish dead letters
}

// Run consumes until ctx is cancelled. It keeps retrying if the stream or
// NATS is unavailable, so it can start before its dependencies.
func Run(ctx context.Context, js jetstream.JetStream, o Options) {
	if o.Batch <= 0 {
		o.Batch = 32
	}
	name := o.Consumer.Durable
	log := o.Log.With(slog.String("consumer", name))

	var cons jetstream.Consumer
	for ctx.Err() == nil {
		var err error
		if err = streams.Ensure(ctx, js); err == nil {
			cons, err = js.CreateOrUpdateConsumer(ctx, o.Stream, o.Consumer)
		}
		if err == nil {
			break
		}
		log.Warn("consumer not ready, retrying", slog.Any("err", err))
		sleep(ctx, 2*time.Second)
	}
	if ctx.Err() != nil {
		return
	}
	log.Info("consuming", slog.String("stream", o.Stream))

	for ctx.Err() == nil {
		batch, err := cons.Fetch(o.Batch, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			log.Warn("fetch failed", slog.Any("err", err))
			sleep(ctx, time.Second)
			continue
		}
		for msg := range batch.Messages() {
			handle(ctx, o, log, msg)
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) && ctx.Err() == nil {
			log.Warn("batch error", slog.Any("err", err))
		}
	}
}

func handle(ctx context.Context, o Options, log *slog.Logger, msg jetstream.Msg) {
	name := o.Consumer.Durable
	// Finish in-flight work even during shutdown; the HTTP drain gives us time.
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	start := time.Now()
	err := o.Handler(hctx, msg)
	o.Metrics.duration.WithLabelValues(name).Observe(time.Since(start).Seconds())

	meta, _ := msg.Metadata()
	var delivered uint64 = 1
	if meta != nil {
		delivered = meta.NumDelivered
	}

	var re *retryError
	switch {
	case err == nil:
		if aerr := msg.DoubleAck(hctx); aerr != nil {
			// Not fatal: the message will be redelivered and the idempotent handler re-run.
			log.Warn("ack not confirmed", slog.Any("err", aerr))
		}
		o.Metrics.processed.WithLabelValues(name, "ok").Inc()
	case IsPermanent(err):
		log.Error("permanent failure, dead-lettering", slog.Any("err", err), slog.Uint64("delivered", delivered))
		deadLetter(hctx, o, msg, err)
		_ = msg.Term()
		o.Metrics.processed.WithLabelValues(name, "dead").Inc()
	case errors.As(err, &re):
		_ = msg.NakWithDelay(re.delay)
		o.Metrics.processed.WithLabelValues(name, "retry").Inc()
	default:
		delay := backoff(delivered)
		log.Warn("handler failed, will retry", slog.Any("err", err), slog.Uint64("delivered", delivered), slog.Duration("in", delay))
		_ = msg.NakWithDelay(delay)
		o.Metrics.processed.WithLabelValues(name, "error").Inc()
	}
}

func deadLetter(ctx context.Context, o Options, msg jetstream.Msg, cause error) {
	if o.NC == nil {
		return
	}
	dl := nats.NewMsg(fmt.Sprintf("%s%s.%s", streams.SubjectDeadPrefix, o.Stream, o.Consumer.Durable))
	dl.Data = msg.Data()
	dl.Header.Set("X-Original-Subject", msg.Subject())
	dl.Header.Set("X-Error", truncate(cause.Error(), 512))
	js, err := jetstream.New(o.NC)
	if err != nil {
		return
	}
	if _, err := js.PublishMsg(ctx, dl); err != nil {
		o.Log.Error("dead-letter publish failed", slog.Any("err", err))
	}
}

// backoff is 1s, 2s, 4s ... capped at 1 minute.
func backoff(delivered uint64) time.Duration {
	if delivered > 7 {
		return time.Minute
	}
	return time.Duration(1<<(delivered-1)) * time.Second
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
