// Command ingest-worker consumes accepted reports from JetStream (the safety
// lane), re-verifies their signatures and persists them to PostGIS exactly
// once, then emits incident candidates for cluster-worker.
package main

import (
	"context"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/ingest"
	"sagarsetu/pkg/sealed"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/streams"
)

func main() {
	service.Main("ingest-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("ingest-worker")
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

		box, err := sealed.FromEnv()
		if err != nil {
			return err
		}

		metrics := consume.NewMetrics(rt.Metrics)
		rt.Go("ingest", func(ctx context.Context) {
			consume.Run(ctx, js, consume.Options{
				Stream: streams.Reports, Consumer: ingest.ReportConsumer(),
				Handler: ingest.Reports(pool, js), Log: rt.Log, Metrics: metrics, NC: nc,
			})
		})
		rt.Go("push-registrations", func(ctx context.Context) {
			consume.Run(ctx, js, consume.Options{
				Stream: streams.Devices, Consumer: ingest.PushConsumer(),
				Handler: ingest.PushRegistrations(pool, box), Log: rt.Log, Metrics: metrics, NC: nc,
			})
		})
		return nil
	})
}
