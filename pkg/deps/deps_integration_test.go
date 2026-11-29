//go:build integration

// Integration tests run each readiness check against real containers with the
// same images and versions as the local stack. Run with:
//
//	task test:integration   (go test -tags integration ./...)
package deps_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"sagarsetu/pkg/deps"
	"sagarsetu/pkg/garage"
)

// Pinned to match deploy/local. Renovate keeps these in step.
const (
	postgisImage = "ghcr.io/cloudnative-pg/postgis:18.6-3.7.0-standard-trixie"
	natsImage    = "nats:2.15.3-alpine"
	garageImage  = "dxflrs/garage:v2.6.0"
)

func start(t *testing.T, req testcontainers.ContainerRequest) testcontainers.Container {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start %s: %v", req.Image, err)
	}
	return c
}

func endpoint(t *testing.T, c testcontainers.Container, port, scheme string) string {
	t.Helper()
	ep, err := c.PortEndpoint(context.Background(), port, scheme)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestPostgresCheckRequiresPostGIS(t *testing.T) {
	c := start(t, testcontainers.ContainerRequest{
		Image:        postgisImage,
		ExposedPorts: []string{"5432/tcp"},
		// CNPG images ship no Docker entrypoint (the operator runs initdb), so
		// initialise a throwaway cluster by hand. Trust auth is test-only.
		Cmd: []string{"bash", "-c", `set -e
initdb -D /tmp/pg -U postgres --auth=trust >/dev/null
echo "host all all all trust" >> /tmp/pg/pg_hba.conf
pg_ctl -D /tmp/pg -o "-c listen_addresses=localhost" -w start >/dev/null
createdb -U postgres sagarsetu
pg_ctl -D /tmp/pg -m fast -w stop >/dev/null
exec postgres -D /tmp/pg -c listen_addresses='*'`},
		WaitingFor: wait.ForLog("database system is ready to accept connections").WithStartupTimeout(2 * time.Minute),
	})
	ep := endpoint(t, c, "5432/tcp", "")
	url := fmt.Sprintf("postgres://postgres@%s/sagarsetu?sslmode=disable", ep)
	ctx := context.Background()
	pool, err := deps.OpenPostgresURL(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	check := deps.PostgresCheck(pool)

	if err := check.Fn(ctx); err == nil {
		t.Fatal("check must fail before the postgis extension exists")
	}
	if _, err := pool.Exec(ctx, "CREATE EXTENSION postgis"); err != nil {
		t.Fatal(err)
	}
	if err := check.Fn(ctx); err != nil {
		t.Fatalf("check should pass with postgis installed: %v", err)
	}
}

func TestNATSCheckRequiresJetStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  []string
		ok   bool
	}{
		{"jetstream enabled", []string{"-js", "-m", "8222"}, true},
		{"core nats only", []string{"-m", "8222"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := start(t, testcontainers.ContainerRequest{
				Image: natsImage, Cmd: tc.cmd, ExposedPorts: []string{"4222/tcp"},
				WaitingFor: wait.ForLog("Server is ready"),
			})
			nc, err := deps.OpenNATSURL("nats://"+endpoint(t, c, "4222/tcp", ""), "test")
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for !nc.IsConnected() && ctx.Err() == nil {
				time.Sleep(50 * time.Millisecond)
			}
			err = deps.NATSCheck(nc).Fn(ctx)
			if tc.ok && err != nil {
				t.Fatalf("expected pass: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected failure without JetStream")
			}
		})
	}
}

// Secrets are generated per run: nothing credential-shaped lives in the repo,
// so secret scanners stay clean without allowlists.
const garageToml = `
metadata_dir = "/tmp/meta"
data_dir = "/tmp/data"
db_engine = "sqlite"
replication_factor = 1
rpc_bind_addr = "0.0.0.0:3901"
rpc_public_addr = "127.0.0.1:3901"

[s3_api]
s3_region = "garage"
api_bind_addr = "0.0.0.0:3900"

[admin]
api_bind_addr = "0.0.0.0:3903"
`

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// TestGarageBootstrapThenS3Check covers the bootstrap tool and the S3
// readiness check together: a fresh Garage node has no layout, so S3 must
// fail until the bootstrap has run, and pass afterwards.
func TestGarageBootstrapThenS3Check(t *testing.T) {
	adminToken := randHex(t, 24)
	c := start(t, testcontainers.ContainerRequest{
		Image:        garageImage,
		ExposedPorts: []string{"3900/tcp", "3903/tcp"},
		Env:          map[string]string{"GARAGE_RPC_SECRET": randHex(t, 32), "GARAGE_ADMIN_TOKEN": adminToken},
		Files: []testcontainers.ContainerFile{{
			Reader: strings.NewReader(garageToml), ContainerFilePath: "/etc/garage.toml", FileMode: 0o644,
		}},
		WaitingFor: wait.ForListeningPort("3903/tcp"),
	})
	admin := "http://" + endpoint(t, c, "3903/tcp", "")
	s3ep := "http://" + endpoint(t, c, "3900/tcp", "")

	cfg := deps.S3Config{
		Endpoint: s3ep, Region: "garage", Bucket: "media-incoming",
		AccessKeyID:     "GK" + randHex(t, 12),
		SecretAccessKey: randHex(t, 32),
	}
	client := deps.OpenS3(cfg)
	check := deps.S3Check(client, cfg.Bucket)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := check.Fn(ctx); err == nil {
		t.Fatal("S3 check must fail before bootstrap")
	}

	plan := garage.Plan{
		Zone: "dc1", CapacityBytes: 1e9, Buckets: []string{"media-incoming", "media"},
		KeyName: "test", AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey,
	}
	gc := &garage.Client{BaseURL: admin, Token: adminToken}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for i := 0; i < 2; i++ { // second run proves idempotency against the real API
		if err := garage.Bootstrap(ctx, gc, plan, log); err != nil {
			t.Fatalf("bootstrap run %d: %v", i+1, err)
		}
	}

	// The layout takes a moment to propagate even on a single node.
	var err error
	for ctx.Err() == nil {
		if err = check.Fn(ctx); err == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("S3 check never passed after bootstrap: %v", err)
}
