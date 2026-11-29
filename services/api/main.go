// Command api receives signed report metadata from the Android app.
//
// Phase 0: health, metrics and dependency wiring only.
// Readiness depends on NATS JetStream alone, not on PostgreSQL. The API's job
// is to durably enqueue a report and acknowledge it; a slow or failed
// database must never stop phones from getting acknowledgements
// (see ADR-0003 and the priority-lane design).
package main

import (
	"context"
	"net/http"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

func main() {
	service.Main("api", func(_ context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("api")
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { _ = nc.Drain() })
		rt.AddCheck(deps.NATSCheck(nc))

		rt.Mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("sagarsetu api\n"))
		})
		return nil
	})
}
