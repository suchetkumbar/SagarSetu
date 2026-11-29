// Command moderation-web is the officials' console: login (Keycloak OIDC),
// incident queue ranked by hotspot score, incident map (Martin vector tiles,
// proxied), verify / reject, and issuing alerts.
//
// Server-rendered HTML with a little vanilla JavaScript (ADR-0017). All
// assets, including MapLibre, are embedded in the binary: no CDN at runtime,
// and a strict Content-Security-Policy.
//
// Dependencies and readiness:
//   - PostgreSQL: critical (no queue without it).
//   - NATS: non-critical. If an alert's fast-path publish fails, the alerts
//     service's sweep still delivers it from the database.
//   - Keycloak: non-critical. Existing sessions keep working; new logins
//     wait.
package main

import (
	"context"
	"embed"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/nats-io/nats.go/jetstream"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/service"
	"sagarsetu/pkg/webauth"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

func main() {
	service.Main("moderation-web", func(ctx context.Context, rt *service.Runtime) error {
		pool, err := deps.OpenPostgres(ctx)
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { pool.Close() })
		rt.AddCheck(deps.PostgresCheck(pool))

		nc, err := deps.OpenNATS("moderation-web")
		if err != nil {
			return err
		}
		rt.OnShutdown(func(context.Context) { _ = nc.Drain() })
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		natsCheck := deps.NATSCheck(nc)
		natsCheck.Critical = false
		rt.AddCheck(natsCheck)

		key, err := hex.DecodeString(os.Getenv("SESSION_KEY"))
		if err != nil || len(key) < 32 {
			return errors.New("SESSION_KEY must be at least 64 hex characters")
		}
		cfg := webauth.Config{
			IssuerURL:    os.Getenv("OIDC_ISSUER_URL"),
			DiscoveryURL: os.Getenv("OIDC_DISCOVERY_URL"),
			ClientID:     os.Getenv("OIDC_CLIENT_ID"),
			ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
			PublicURL:    envOr("PUBLIC_URL", "http://localhost:8088"),
			SessionKey:   key,
			RequiredRole: "moderator",
		}
		if d := cfg.DiscoveryURL; d != "" {
			rt.AddCheck(deps.HTTPCheck("oidc-provider", d+"/.well-known/openid-configuration", false))
		}
		auth := &lazyAuth{cfg: cfg, sessionsOnly: webauth.NewForTest(key)}

		ui, err := newUI(pool, js, auth, envOr("MARTIN_URL", "http://martin:3000"), rt.Log)
		if err != nil {
			return err
		}
		ui.routes(rt.Mux)
		return nil
	})
}

// lazyAuth discovers the OIDC provider on first use, so the console starts
// (and stays ready) even when Keycloak is down. Session validation needs only
// the key, so logged-in moderators are unaffected by a Keycloak outage.
type lazyAuth struct {
	cfg          webauth.Config
	mu           sync.Mutex
	auth         *webauth.Auth
	sessionsOnly *webauth.Auth
}

func (l *lazyAuth) get(ctx context.Context) (*webauth.Auth, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.auth != nil {
		return l.auth, nil
	}
	a, err := webauth.New(ctx, l.cfg)
	if err != nil {
		return nil, err
	}
	l.auth = a
	return a, nil
}

func (l *lazyAuth) login(w http.ResponseWriter, r *http.Request) {
	a, err := l.get(r.Context())
	if err != nil {
		http.Error(w, "the login service is unavailable right now; try again shortly", http.StatusServiceUnavailable)
		return
	}
	a.Login(w, r)
}

func (l *lazyAuth) callback(w http.ResponseWriter, r *http.Request) {
	a, err := l.get(r.Context())
	if err != nil {
		http.Error(w, "the login service is unavailable right now", http.StatusServiceUnavailable)
		return
	}
	a.Callback(w, r)
}

// require only needs the session key, never Keycloak.
func (l *lazyAuth) require(h http.Handler) http.Handler { return l.sessionsOnly.Require(h) }

func envOr(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func mustSub(f embed.FS, dir string) fs.FS {
	s, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return s
}
