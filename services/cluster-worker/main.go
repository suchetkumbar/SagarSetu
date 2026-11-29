// Command cluster-worker groups nearby, near-simultaneous reports into
// incidents and keeps their hotspot scores current (pkg/cluster). It also
// runs the location-retention sweep: precise coordinates are discarded after
// RETENTION (default 30 days) unless the incident is still active.
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/cluster"
	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/streams"
)

func main() {
	service.Main("cluster-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("cluster-worker")
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { _ = nc.Drain() })
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		rt.AddCheck(deps.NATSCheck(nc))

		pool, err := deps.OpenPostgres(ctx)
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { pool.Close() })
		rt.AddCheck(deps.PostgresCheck(pool))

		metrics := consume.NewMetrics(rt.Metrics)
		rt.Go("cluster", func(ctx context.Context) {
			consume.Run(ctx, js, consume.Options{
				Stream: streams.Incidents, Consumer: cluster.Consumer(),
				Handler: cluster.Handler(pool, js, cluster.Defaults), Log: rt.Log, Metrics: metrics, NC: nc,
			})
		})

		retention := 30 * 24 * time.Hour
		if d, err := time.ParseDuration(os.Getenv("RETENTION")); err == nil && d > 0 {
			retention = d
		}
		rt.Go("retention-sweep", func(ctx context.Context) {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				if n, err := cluster.PurgePreciseLocations(ctx, pool, retention); err != nil {
					rt.Log.Warn("retention sweep failed", slog.Any("err", err))
				} else if n > 0 {
					rt.Log.Info("precise locations purged", slog.Int64("reports", n))
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		})
		return nil
	})
}
