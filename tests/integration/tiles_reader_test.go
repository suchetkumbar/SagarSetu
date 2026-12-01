//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"sagarsetu/pkg/db"
	"sagarsetu/pkg/deps"
)

// Martin's database role must read the public incident layer and nothing
// else, so a misconfigured tile source or proxy still cannot expose reports'
// precise locations or where reporters' phones are.
func TestTileReaderSeesOnlyTheIncidentLayer(t *testing.T) {
	ctx := context.Background()
	pool := startPostGIS(t) // migrated; connected as the superuser

	// Without the role (a bare database) the grant is a no-op, not an error.
	granted, err := db.EnsureGrants(ctx, pool)
	if err != nil || granted {
		t.Fatalf("EnsureGrants without role = %v, %v; want false, nil", granted, err)
	}

	// The roles CloudNativePG creates in the cluster (deploy/base/postgres.yaml).
	for _, stmt := range []string{
		`CREATE ROLE tiles_reader NOLOGIN`,
		`CREATE ROLE martin LOGIN IN ROLE tiles_reader`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // idempotent: tools/migrate runs it on every deploy
		if granted, err := db.EnsureGrants(ctx, pool); err != nil || !granted {
			t.Fatalf("EnsureGrants = %v, %v; want true, nil", granted, err)
		}
	}

	cfg := pool.Config().ConnConfig
	martin, err := deps.OpenPostgresURL(ctx, fmt.Sprintf("postgres://martin@%s:%d/%s?sslmode=disable", cfg.Host, cfg.Port, cfg.Database))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(martin.Close)

	if _, err := martin.Exec(ctx, `SELECT * FROM incidents_map LIMIT 1`); err != nil {
		t.Fatalf("tile reader cannot read incidents_map: %v", err)
	}

	// Every base table is off limits, sensitive or not.
	rows, err := pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	for _, must := range []string{"reports", "devices", "media", "alert_deliveries"} {
		if !strings.Contains(" "+strings.Join(tables, " ")+" ", " "+must+" ") {
			t.Fatalf("expected table %s in schema, got %v", must, tables)
		}
	}
	for _, table := range tables {
		if table == "spatial_ref_sys" { // PostGIS reference data, readable by everyone by design
			continue
		}
		_, err := martin.Exec(ctx, `SELECT 1 FROM "`+table+`" LIMIT 1`) //nolint:gosec // table names from pg_tables
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" { // insufficient_privilege
			t.Errorf("tile reader can read table %s (err = %v)", table, err)
		}
	}
	t.Logf("tile reader: incidents_map readable; %d base tables denied", len(tables))
}
