// Package health implements liveness and readiness endpoints.
//
//   - /healthz (liveness) only says the process is running. It never checks
//     dependencies: a database outage must not make Kubernetes restart every
//     pod, which would turn a dependency failure into a self-inflicted outage.
//   - /readyz (readiness) runs every registered dependency check. Critical
//     checks decide the HTTP status; non-critical ones are reported only, so a
//     degraded optional dependency is visible without removing the pod from
//     load balancing.
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Check is one dependency probe.
type Check struct {
	Name     string
	Critical bool
	Timeout  time.Duration // default 2s
	Fn       func(ctx context.Context) error
}

// Result is the outcome of one check as reported by /readyz.
type Result struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	Critical  bool   `json:"critical"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

// Report is the /readyz response body.
type Report struct {
	Status string   `json:"status"` // ready | not_ready | draining
	Checks []Result `json:"checks"`
}

// Registry holds checks and readiness state.
type Registry struct {
	checks   []Check
	draining atomic.Bool
	up       *prometheus.GaugeVec
	duration *prometheus.HistogramVec
}

// NewRegistry registers dependency metrics on reg (may be nil in tests).
func NewRegistry(reg prometheus.Registerer, checks ...Check) *Registry {
	r := &Registry{
		checks: checks,
		up: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "sagarsetu_dependency_up",
			Help: "1 if the last readiness check of the dependency passed.",
		}, []string{"dependency", "critical"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sagarsetu_dependency_check_seconds",
			Help:    "Duration of readiness checks per dependency.",
			Buckets: []float64{.001, .005, .01, .05, .1, .25, .5, 1, 2},
		}, []string{"dependency"}),
	}
	if reg != nil {
		reg.MustRegister(r.up, r.duration)
	}
	return r
}

// SetDraining makes /readyz fail so load balancers stop sending traffic
// before the server shuts down.
func (r *Registry) SetDraining() { r.draining.Store(true) }

// Run executes all checks concurrently and returns the report and whether the
// service is ready.
func (r *Registry) Run(ctx context.Context) (Report, bool) {
	results := make([]Result, len(r.checks))
	var wg sync.WaitGroup
	for i, c := range r.checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = r.runOne(ctx, c)
		}()
	}
	wg.Wait()

	ready := true
	for _, res := range results {
		if res.Critical && !res.OK {
			ready = false
		}
	}
	status := "ready"
	switch {
	case r.draining.Load():
		status, ready = "draining", false
	case !ready:
		status = "not_ready"
	}
	return Report{Status: status, Checks: results}, ready
}

func (r *Registry) runOne(ctx context.Context, c Check) Result {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	err := safeCall(cctx, c.Fn)
	elapsed := time.Since(start)

	crit := "false"
	if c.Critical {
		crit = "true"
	}
	res := Result{Name: c.Name, OK: err == nil, Critical: c.Critical, LatencyMs: elapsed.Milliseconds()}
	r.duration.WithLabelValues(c.Name).Observe(elapsed.Seconds())
	if err != nil {
		res.Error = err.Error()
		r.up.WithLabelValues(c.Name, crit).Set(0)
	} else {
		r.up.WithLabelValues(c.Name, crit).Set(1)
	}
	return res
}

// safeCall turns a panicking check into a failed check instead of a crash.
func safeCall(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = panicError{p}
		}
	}()
	return fn(ctx)
}

type panicError struct{ v any }

func (p panicError) Error() string { return fmt.Sprintf("check panicked: %v", p.v) }

// LiveHandler serves /healthz.
func LiveHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
	})
}

// ReadyHandler serves /readyz.
func (r *Registry) ReadyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rep, ok := r.Run(req.Context())
		code := http.StatusOK
		if !ok {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, rep)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
