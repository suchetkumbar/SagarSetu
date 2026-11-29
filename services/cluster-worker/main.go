// Command cluster-worker groups nearby, near-simultaneous reports into incidents and scores hotspots.
//
// Phase 0: health, metrics and dependency wiring only.
package main

import (
	"context"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

func main() {
	service.Main("cluster-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("cluster-worker")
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
