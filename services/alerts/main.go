// Command alerts fans verified-incident alerts out to devices in the affected
// area via push (pkg/alerts).
//
// Push provider: FCM HTTP v1 if FCM_CREDENTIALS_FILE points to a service
// account JSON (mounted from a Secret), otherwise a log-only pusher, so the
// stack runs without credentials.
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/alerts"
	"sagarsetu/pkg/consume"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/sealed"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/streams"
)

func main() {
	service.Main("alerts", func(ctx context.Context, rt *service.Runtime) error {
		nc, err := deps.OpenNATS("alerts")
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

		var pusher alerts.Pusher = alerts.LogPusher{Log: rt.Log}
		if path := os.Getenv("FCM_CREDENTIALS_FILE"); path != "" {
			if _, statErr := os.Stat(path); statErr == nil { //nolint:gosec // operator-set env var, not request input
				fcm, err := alerts.NewFCMFromFile(ctx, path)
				if err != nil {
					return err
				}
				pusher = fcm
				rt.Log.Info("push provider: FCM HTTP v1")
			} else {
				rt.Log.Warn("FCM_CREDENTIALS_FILE not found, using log-only pusher", slog.String("path", path))
			}
		} else {
			rt.Log.Warn("no FCM credentials configured, using log-only pusher")
		}

		fanout := alerts.NewFanout(pool, box, pusher, rt.Log, rt.Metrics)
		metrics := consume.NewMetrics(rt.Metrics)
		rt.Go("fanout", func(ctx context.Context) {
			consume.Run(ctx, js, consume.Options{
				Stream: streams.Alerts, Consumer: alerts.Consumer(),
				Handler: fanout.Handler(), Log: rt.Log, Metrics: metrics, NC: nc,
			})
		})
		rt.Go("unsent-sweep", func(ctx context.Context) {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				if n, err := fanout.SweepUnsent(ctx, 30*time.Second); err != nil {
					rt.Log.Warn("unsent-alert sweep failed", slog.Any("err", err))
				} else if n > 0 {
					rt.Log.Warn("fanned out alerts whose event was lost", slog.Int("alerts", n))
				}
			}
		})
		return nil
	})
}
