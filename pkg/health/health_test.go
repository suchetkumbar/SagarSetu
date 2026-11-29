package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func ok(context.Context) error   { return nil }
func fail(context.Context) error { return errors.New("down") }

func get(t *testing.T, h http.Handler) (int, Report) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var rep Report
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	return rec.Code, rep
}

func TestReadiness(t *testing.T) {
	cases := []struct {
		name   string
		checks []Check
		code   int
		status string
	}{
		{"no checks", nil, 200, "ready"},
		{"all pass", []Check{{Name: "a", Critical: true, Fn: ok}}, 200, "ready"},
		{"critical fails", []Check{{Name: "a", Critical: true, Fn: fail}}, 503, "not_ready"},
		{"non-critical fails", []Check{
			{Name: "a", Critical: true, Fn: ok},
			{Name: "b", Critical: false, Fn: fail},
		}, 200, "ready"},
		{"panic is a failure", []Check{{Name: "p", Critical: true, Fn: func(context.Context) error { panic("boom") }}}, 503, "not_ready"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(prometheus.NewRegistry(), tc.checks...)
			code, rep := get(t, r.ReadyHandler())
			if code != tc.code || rep.Status != tc.status {
				t.Fatalf("got %d/%s, want %d/%s (%+v)", code, rep.Status, tc.code, tc.status, rep)
			}
		})
	}
}

func TestCheckTimeout(t *testing.T) {
	slow := Check{Name: "slow", Critical: true, Timeout: 20 * time.Millisecond, Fn: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	r := NewRegistry(nil, slow)
	start := time.Now()
	code, rep := get(t, r.ReadyHandler())
	if code != 503 || rep.Checks[0].Error == "" {
		t.Fatalf("slow check should fail: %d %+v", code, rep)
	}
	if time.Since(start) > time.Second {
		t.Fatal("timeout not enforced")
	}
}

func TestDrainingFailsReadinessButNotLiveness(t *testing.T) {
	r := NewRegistry(nil, Check{Name: "a", Critical: true, Fn: ok})
	r.SetDraining()
	code, rep := get(t, r.ReadyHandler())
	if code != 503 || rep.Status != "draining" {
		t.Fatalf("draining should fail readiness: %d %s", code, rep.Status)
	}
	rec := httptest.NewRecorder()
	LiveHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 {
		t.Fatalf("liveness must stay up while draining, got %d", rec.Code)
	}
}
