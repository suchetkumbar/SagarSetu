// Command migrate applies database migrations (pkg/db/migrations) and exits.
// It runs as a Job before the workers start (Tilt locally; an Argo CD Sync
// hook in the cloud). Concurrent runs are safe because of an advisory lock.
// Afterwards it (re)applies the read-only grant for Martin's role.
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"sagarsetu/pkg/db"
	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/logging"
)

func main() {
	log := logging.New("migrate")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	pool, err := deps.OpenPostgres(ctx)
	if err != nil {
		log.Error("open database", slog.Any("err", err))
		os.Exit(1)
	}
	defer pool.Close()

	// The database may still be starting; retry until the deadline.
	for {
		results, err := db.Migrate(ctx, pool)
		if err == nil {
			for _, r := range results {
				log.Info("applied", slog.String("migration", r.Source.Path), slog.Duration("took", r.Duration))
			}
			log.Info("schema up to date", slog.Int("applied", len(results)))
			granted, err := db.EnsureGrants(ctx, pool)
			if err != nil {
				log.Error("grant tile reader access", slog.Any("err", err))
				os.Exit(1)
			}
			log.Info("tile reader grants", slog.Bool("role_present", granted))
			return
		}
		log.Warn("migrate failed, retrying", slog.Any("err", err))
		select {
		case <-ctx.Done():
			log.Error("giving up", slog.Any("err", err))
			os.Exit(1)
		case <-time.After(3 * time.Second):
		}
	}
}
