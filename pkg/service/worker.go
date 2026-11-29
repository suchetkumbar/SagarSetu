package service

import (
	"context"
	"log/slog"
	"time"
)

// Go runs a long-lived worker loop (e.g. a JetStream consumer) under the
// service lifecycle. The loop receives the service context, which is
// cancelled on SIGTERM. Shutdown then waits for the loop to return (it
// finishes its in-flight message) before closing connections.
func (r *Runtime) Go(name string, loop func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop(ctx)
	}()
	// Registered now, so it runs before cleanups registered earlier (reverse
	// order): the loop stops before the NATS/DB connections it uses are closed.
	r.OnShutdown(func(sctx context.Context) {
		cancel()
		select {
		case <-done:
		case <-sctx.Done():
			r.Log.Warn("worker did not stop in time", slog.String("worker", name))
		case <-time.After(20 * time.Second):
			r.Log.Warn("worker did not stop in time", slog.String("worker", name))
		}
	})
}
