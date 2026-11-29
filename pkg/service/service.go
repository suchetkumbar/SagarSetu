// Package service is the common runtime for every SagarSetu binary: logging,
// tracing, metrics, health endpoints and graceful shutdown.
//
// Shutdown sequence on SIGTERM (matters for zero-loss rollouts):
//  1. readiness flips to "draining" so the endpoint is removed from Services;
//  2. wait SHUTDOWN_DELAY (default 5s) for kube-proxy/gateways to notice;
//  3. stop accepting connections and finish in-flight requests (15s max);
//  4. run service-specific cleanup (drain NATS, close pools), flush traces.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"sagarsetu/pkg/buildinfo"
	"sagarsetu/pkg/health"
	"sagarsetu/pkg/logging"
	"sagarsetu/pkg/telemetry"
)

// Runtime is handed to a service's setup function.
type Runtime struct {
	Name    string
	Log     *slog.Logger
	Metrics *prometheus.Registry
	Mux     *http.ServeMux // public routes (exposed through the gateway)
	// Internal routes (e.g. tusd hooks) are served on INTERNAL_PORT (default
	// 8081). The gateway never routes that port, so the cluster can reach
	// these routes and the internet cannot.
	Internal *http.ServeMux
	checks   []health.Check
	cleanups []func(context.Context)
	internal bool
	ctx      context.Context // service lifetime; cancelled on SIGTERM
}

// HandleInternal registers a route on the internal listener.
func (r *Runtime) HandleInternal(pattern string, h http.Handler) {
	r.internal = true
	r.Internal.Handle(pattern, h)
}

// AddCheck registers a readiness check.
func (r *Runtime) AddCheck(c health.Check) { r.checks = append(r.checks, c) }

// OnShutdown registers cleanup, run in reverse order after HTTP has stopped.
func (r *Runtime) OnShutdown(fn func(context.Context)) { r.cleanups = append(r.cleanups, fn) }

// Main runs a service and exits the process with a meaningful code.
// setup wires dependencies, checks and routes; it must not block.
func Main(name string, setup func(ctx context.Context, rt *Runtime) error) {
	if err := Run(name, setup); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(1)
	}
}

// Run is Main without os.Exit, for tests.
func Run(name string, setup func(ctx context.Context, rt *Runtime) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log := logging.New(name)
	slog.SetDefault(log)
	applyMemoryLimit(log)

	shutdownTracing, err := telemetry.Setup(ctx, name)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}

	metrics := prometheus.NewRegistry()
	metrics.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		buildInfoGauge(name),
	)

	rt := &Runtime{Name: name, Log: log, Metrics: metrics, Mux: http.NewServeMux(), Internal: http.NewServeMux(), ctx: ctx}
	if err := setup(ctx, rt); err != nil {
		return fmt.Errorf("setup: %w", err)
	}

	reg := health.NewRegistry(metrics, rt.checks...)
	rt.Mux.Handle("GET /healthz", health.LiveHandler())
	rt.Mux.Handle("GET /readyz", reg.ReadyHandler())
	rt.Mux.Handle("GET /metrics", promhttp.HandlerFor(metrics, promhttp.HandlerOpts{Registry: metrics}))

	servers := []*http.Server{newServer(":"+envOr("PORT", "8080"), rt.Mux)}
	if rt.internal {
		servers = append(servers, newServer(":"+envOr("INTERNAL_PORT", "8081"), rt.Internal))
	}

	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			log.Info("listening", slog.String("addr", srv.Addr), slog.String("version", buildinfo.Version), slog.String("commit", buildinfo.Commit))
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	delay := parseDuration(os.Getenv("SHUTDOWN_DELAY"), 5*time.Second)
	log.Info("shutdown requested, draining", slog.Duration("delay", delay))
	reg.SetDraining()
	time.Sleep(delay)

	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(sctx); err != nil {
			log.Error("http shutdown", slog.String("addr", srv.Addr), slog.Any("err", err))
		}
	}
	for i := len(rt.cleanups) - 1; i >= 0; i-- {
		rt.cleanups[i](sctx)
	}
	if err := shutdownTracing(sctx); err != nil {
		log.Error("trace flush", slog.Any("err", err))
	}
	log.Info("stopped")
	return nil
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
}

func buildInfoGauge(name string) prometheus.Collector {
	g := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "sagarsetu_build_info",
		Help:        "Build metadata of the running binary; value is always 1.",
		ConstLabels: prometheus.Labels{"service": name, "version": buildinfo.Version, "commit": buildinfo.Commit},
	})
	g.Set(1)
	return g
}

// applyMemoryLimit sets the Go soft memory limit to 90% of the container's
// memory limit (MEMORY_LIMIT_BYTES, injected by the Helm chart via the
// downward API). The GC then works harder before the kernel OOM-kills the pod,
// which matters under surge load on small limits. GOMEMLIMIT, if set, wins.
func applyMemoryLimit(log *slog.Logger) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	if limit := MemoryLimitFrom(os.Getenv("MEMORY_LIMIT_BYTES")); limit > 0 {
		debug.SetMemoryLimit(limit)
		log.Info("memory limit set", slog.Int64("bytes", limit))
	}
}

// MemoryLimitFrom returns 90% of a byte count string, or 0 if it is unusable.
func MemoryLimitFrom(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n / 10 * 9
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseDuration(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return d
	}
	return def
}
