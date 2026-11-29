// Command alerts fans verified incident alerts out to devices in the affected area via push.
//
// Phase 0: health, metrics and dependency wiring only.
package main

import (
	"context"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

func main() {
	service.Main("alerts", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("alerts")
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
