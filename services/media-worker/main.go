// Command media-worker processes uploaded media: type checks, EXIF stripping, thumbnails, transcoding.
//
// Phase 0: health, metrics and dependency wiring only.
package main

import (
	"context"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

func main() {
	service.Main("media-worker", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("media-worker")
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

		s3cfg, err := deps.S3ConfigFromEnv()
		if err != nil {
			return err
		}
		rt.AddCheck(deps.S3Check(deps.OpenS3(s3cfg), s3cfg.Bucket))
		return nil
	})
}
