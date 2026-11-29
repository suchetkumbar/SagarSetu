// Command ingest-worker consumes accepted reports from JetStream and persists them to PostGIS.
//
// Phase 0: health, metrics and dependency wiring only.
package main

import (
	"context"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

func main() {
	service.Main("ingest-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("ingest-worker")
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { _ = nc.Drain() })
		rt.AddCheck(deps.NATSCheck(nc))

		pool, err := deps.OpenPostgres(ctx)
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { pool.Close() })
		rt.AddCheck(deps.PostgresCheck(pool))

		return nil
	})
}
