// Command api receives signed report metadata from the Android app and
// authorises media uploads for tusd.
//
// Readiness depends on NATS JetStream alone, never on PostgreSQL. The API's
// job is to durably enqueue a report and acknowledge it; a slow or failed
// database must not stop phones from getting acknowledgements (ADR-0003).
//
// Listeners:
//
//	:8080  public:   POST /v1/reports, /healthz, /readyz, /metrics
//	:8081  internal: POST /internal/tusd/hooks (cluster only, never routed by the gateway)
package main

import (
	"context"
	"net/http"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/health"
	"sagarsetu/pkg/intake"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/streams"
)

func main() {
	service.Main("api", func(_ context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("api")
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { _ = nc.Drain() })
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		rt.AddCheck(deps.NATSCheck(nc))
		ensurer := &streams.Ensurer{JS: js}
		rt.AddCheck(health.Check{Name: "streams", Critical: true, Fn: ensurer.Check})

		srv := intake.New(js, rt.Log, rt.Metrics)
		rt.Mux.Handle("POST /v1/reports", srv.Reports())
		rt.Mux.Handle("POST /v1/devices/push", srv.PushRegistrations())
		rt.HandleInternal("POST /internal/tusd/hooks", srv.TusdHooks())

		rt.Mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("sagarsetu api\n"))
		})
		return nil
	})
}
