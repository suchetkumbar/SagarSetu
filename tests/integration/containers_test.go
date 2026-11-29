//go:build integration

// Package integration holds cross-component tests against real containers
// (Testcontainers), using the same images as the cluster. Run with
// `task test:integration`.
package integration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"sagarsetu/pkg/db"
	"sagarsetu/pkg/deps"
)

const (
	postgisImage = "ghcr.io/cloudnative-pg/postgis:18.6-3.7.0-standard-trixie"
	natsImage    = "nats:2.15.3-alpine"
	garageImage  = "dxflrs/garage:v2.6.0"
	tusdImage    = "tusproject/tusd:v2.10.4"
)

func start(t *testing.T, req testcontainers.ContainerRequest) testcontainers.Container {
	t.Helper()
	c, err := testcontainers.GenericContainer(context.Background(), testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start %s: %v", req.Image, err)
	}
	return c
}

func endpoint(t *testing.T, c testcontainers.Container, port string) string {
	t.Helper()
	ep, err := c.PortEndpoint(context.Background(), port, "")
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// startPostGIS returns a migrated pool. CNPG images have no entrypoint, so the
// container initialises a throwaway cluster itself (trust auth, test only).
func startPostGIS(t *testing.T) *pgxpool.Pool {
	t.Helper()
	c := start(t, testcontainers.ContainerRequest{
		Image:        postgisImage,
		ExposedPorts: []string{"5432/tcp"},
		Cmd: []string{"bash", "-c", `set -e
initdb -D /tmp/pg -U postgres --auth=trust >/dev/null
echo "host all all all trust" >> /tmp/pg/pg_hba.conf
pg_ctl -D /tmp/pg -o "-c listen_addresses=localhost" -w start >/dev/null
createdb -U postgres sagarsetu
pg_ctl -D /tmp/pg -m fast -w stop >/dev/null
exec postgres -D /tmp/pg -c listen_addresses='*' -c fsync=off`},
		WaitingFor: wait.ForLog("database system is ready to accept connections").WithStartupTimeout(2 * time.Minute),
	})
	ctx := context.Background()
	pool, err := deps.OpenPostgresURL(ctx, fmt.Sprintf("postgres://postgres@%s/sagarsetu?sslmode=disable", endpoint(t, c, "5432/tcp")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

func startNATS(t *testing.T) *nats.Conn {
	t.Helper()
	c := start(t, testcontainers.ContainerRequest{
		Image: natsImage, Cmd: []string{"-js"}, ExposedPorts: []string{"4222/tcp"},
		WaitingFor: wait.ForLog("Server is ready"),
	})
	nc, err := deps.OpenNATSURL("nats://"+endpoint(t, c, "4222/tcp"), "integration")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	deadline := time.Now().Add(10 * time.Second)
	for !nc.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	return nc
}

// eventually polls cond until it returns true or the timeout passes.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if ok {
			return
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s (last error: %v)", what, lastErr)
}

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
