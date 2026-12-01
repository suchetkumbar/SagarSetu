// Package db holds schema migrations and the write paths for reports and
// media. Every write is idempotent (keyed by IDs the phone generated), because
// JetStream delivers at least once.
package db

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"sagarsetu/pkg/report"
	"sagarsetu/pkg/streams"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrate applies all pending migrations. A Postgres advisory lock (goose
// session locker) makes concurrent runs safe, e.g. two migrate Jobs during a
// rollout.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]*goose.MigrationResult, error) {
	sub, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return nil, err
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, sub, goose.WithSessionLocker(locker))
	if err != nil {
		return nil, err
	}
	return p.Up(ctx)
}

// ErrReportMissing means a media row arrived before its report was ingested.
var ErrReportMissing = errors.New("report not yet ingested")

// InsertReport upserts the device and inserts the report in one transaction.
// It returns inserted=false when the report already exists (a retry).
func InsertReport(ctx context.Context, pool *pgxpool.Pool, r *report.Report, env *streams.ReportEnvelope) (inserted bool, err error) {
	deviceID, err := report.DeviceID(r.DeviceKey)
	if err != nil {
		return false, err
	}
	pub, err := base64.StdEncoding.DecodeString(r.DeviceKey)
	if err != nil {
		return false, err
	}
	sig, err := base64.StdEncoding.DecodeString(env.Signature)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(env.Body)

	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, public_key, app_version, last_seen_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (id) DO UPDATE
			   SET last_seen_at = GREATEST(devices.last_seen_at, EXCLUDED.last_seen_at),
			       app_version  = COALESCE(EXCLUDED.app_version, devices.app_version)`,
			deviceID, pub, nullIfEmpty(r.AppVersion), env.ReceivedAt); err != nil {
			return fmt.Errorf("upsert device: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO reports (id, device_id, hazard_type, severity, location_precise, location_coarse,
			                     accuracy_m, observed_at, received_at, note, lang, expected_media, app_version,
			                     body_sha256, signature)
			VALUES ($1, $2, $3, $4,
			        ST_SetSRID(ST_MakePoint($5, $6), 4326)::geography,
			        ST_SnapToGrid(ST_SetSRID(ST_MakePoint($5, $6), 4326), 0.01)::geography,
			        $7, $8, $9, $10, $11, $12, $13, $14, $15)
			ON CONFLICT (id) DO NOTHING`,
			r.ID, deviceID, r.Hazard, r.Severity, r.Lon, r.Lat, r.AccuracyM,
			r.ObservedAt, env.ReceivedAt, nullIfEmpty(r.Note), nullIfEmpty(r.Lang), len(r.Media),
			nullIfEmpty(r.AppVersion), sum[:], sig)
		if err != nil {
			return fmt.Errorf("insert report: %w", err)
		}
		inserted = tag.RowsAffected() == 1
		return nil
	})
	return inserted, err
}

// InsertMedia records an uploaded media object. It is idempotent by media ID
// and returns ErrReportMissing if the report row doesn't exist yet. Media
// usually finishes after the report is acknowledged, but ingest is
// asynchronous, so the race is real.
func InsertMedia(ctx context.Context, pool *pgxpool.Pool, m *streams.MediaUploaded) (inserted bool, err error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO media (id, report_id, kind, upload_bucket, upload_key, bytes, uploaded_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING`,
		m.MediaID, m.ReportID, m.Kind, m.Bucket, m.Key, m.Size, m.FinishedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" { // foreign_key_violation
			return false, ErrReportMissing
		}
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// UpsertPushRegistration stores a device's sealed push token and coarse point.
// Only a registration newer than the stored one wins (replays and
// out-of-order redeliveries can't roll back), and revoked devices are never
// updated.
func UpsertPushRegistration(ctx context.Context, pool *pgxpool.Pool, deviceID string, publicKey, sealedToken []byte,
	lat, lon float64, locale, appVersion string, sentAt time.Time) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO devices (id, public_key, push_token_enc, coarse_point, locale, app_version, push_updated_at, last_seen_at)
		VALUES ($1, $2, $3, ST_SnapToGrid(ST_SetSRID(ST_MakePoint($4, $5), 4326), 0.01)::geography, $6, $7, $8, $8)
		ON CONFLICT (id) DO UPDATE SET
		    push_token_enc  = EXCLUDED.push_token_enc,
		    coarse_point    = EXCLUDED.coarse_point,
		    locale          = COALESCE(EXCLUDED.locale, devices.locale),
		    app_version     = COALESCE(EXCLUDED.app_version, devices.app_version),
		    push_updated_at = EXCLUDED.push_updated_at,
		    last_seen_at    = GREATEST(devices.last_seen_at, EXCLUDED.last_seen_at)
		WHERE NOT devices.revoked
		  AND (devices.push_updated_at IS NULL OR EXCLUDED.push_updated_at > devices.push_updated_at)`,
		deviceID, publicKey, sealedToken, lon, lat, nullIfEmpty(locale), nullIfEmpty(appVersion), sentAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Since is a small helper for tests and tools: count reports received after t.
func Since(ctx context.Context, pool *pgxpool.Pool, t time.Time) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM reports WHERE received_at >= $1`, t).Scan(&n)
	return n, err
}

// TilesReaderRole is the database role whose members (Martin) may read the
// public map layer and nothing else. CloudNativePG creates it as a NOLOGIN
// role, with the login role "martin" as a member (deploy/base/postgres.yaml).
const TilesReaderRole = "tiles_reader"

// EnsureGrants gives TilesReaderRole read access to incidents_map only: the
// aggregated incident layer, never reports.location_precise or device
// locations. It is idempotent and runs after every migration, so a role
// created after the schema (or a new view) still gets its grant. Without the
// role (e.g. a bare test database) it does nothing and reports false.
func EnsureGrants(ctx context.Context, pool *pgxpool.Pool) (granted bool, err error) {
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, TilesReaderRole).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	// Identifiers are constants, not input.
	for _, stmt := range []string{
		`GRANT USAGE ON SCHEMA public TO ` + TilesReaderRole,
		`GRANT SELECT ON incidents_map TO ` + TilesReaderRole,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return false, fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return true, nil
}
