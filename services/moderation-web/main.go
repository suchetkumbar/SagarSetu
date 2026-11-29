// Command moderation-web is the officials' console: incident queue, map,
// verify/reject and alert issuing. Server-rendered HTML + htmx (ADR-0002).
//
// Phase 0: placeholder page, health, metrics and dependency wiring.
// Keycloak is a non-critical check: if the identity provider is down,
// moderators cannot log in, but the pod stays in rotation so already-logged-in
// sessions keep working and the outage is visible on /readyz.
package main

import (
	"context"
	"net/http"
	"os"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
)

const page = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>SagarSetu moderation</title></head>
<body><h1>SagarSetu moderation console</h1><p>Phase 0 placeholder. See <a href="/readyz">/readyz</a>.</p></body></html>
`

func main() {
	service.Main("moderation-web", func(ctx context.Context, rt *service.Runtime) error {
		pool, err := deps.OpenPostgres(ctx)
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { pool.Close() })
		rt.AddCheck(deps.PostgresCheck(pool))

		if issuer := os.Getenv("OIDC_ISSUER_URL"); issuer != "" {
			rt.AddCheck(deps.HTTPCheck("oidc-issuer", issuer+"/.well-known/openid-configuration", false))
		}

		rt.Mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		})
		return nil
	})
}
