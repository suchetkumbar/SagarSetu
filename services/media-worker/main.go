// Command media-worker handles uploaded media (the bulk lane, shed first
// under load).
//
// Phase 1: records each finished upload against its report. Phones re-encode
// photos before upload, which drops EXIF. Server-side type checks, EXIF
// verification, thumbnails and transcoding come with the processing step.
package main

import (
	"context"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/ingest"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/streams"
)

func main() {
	service.Main("media-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("media-worker")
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

		s3cfg, err := deps.S3ConfigFromEnv()
		if err != nil {
			return err
		}
		rt.AddCheck(deps.S3Check(deps.OpenS3(s3cfg), s3cfg.Bucket))

		metrics := consume.NewMetrics(rt.Metrics)
		rt.Go("media-record", func(ctx context.Context) {
			consume.Run(ctx, js, consume.Options{
				Stream: streams.Media, Consumer: ingest.MediaConsumer(),
				Handler: ingest.Media(pool), Log: rt.Log, Metrics: metrics, NC: nc,
			})
		})
		return nil
	})
}
