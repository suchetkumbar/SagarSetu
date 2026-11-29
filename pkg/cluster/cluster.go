// Package cluster groups reports into incidents (spatio-temporal clusters)
// and scores them, using PostGIS only (ADR-0016).
//
// Algorithm: incremental "leader" clustering. Each new report joins the
// nearest active incident (open or verified) with the same hazard whose
// centroid is within Radius and whose time span overlaps the report's
// observation time ± Window. Otherwise it starts a new incident. After each
// join, the incident's aggregates are recomputed from its members, so
// re-processing a report is harmless.
//
// Concurrency: workers may scale out (KEDA, Phase 6). A transaction takes
// advisory locks on every 0.1° grid cell the search radius touches, in
// sorted order (no deadlocks). Two simultaneous nearby reports therefore
// serialise, and cannot each create their own incident.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Params tune clustering. Defaults suit coastal hazards: a storm surge or
// abnormal wave event is a few km across and lasts hours.
type Params struct {
	RadiusM float64       // join an incident whose centroid is within this distance
	Window  time.Duration // ...and whose time span overlaps observed_at ± Window
}

// Defaults: 3 km, 6 h.
var Defaults = Params{RadiusM: 3000, Window: 6 * time.Hour}

// ErrReportMissing means the report row isn't visible (yet).
var ErrReportMissing = errors.New("report not found")

// Result describes what Assign did.
type Result struct {
	IncidentID string
	Created    bool // a new incident was started
	Already    bool // the report was already assigned (redelivery)
}

const cellDeg = 0.1 // advisory-lock grid: about 11 km

// Assign clusters one report. It is idempotent.
func Assign(ctx context.Context, pool *pgxpool.Pool, reportID string, p Params) (Result, error) {
	var res Result
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var (
			hazard   string
			observed time.Time
			lat, lon float64
			current  *string
		)
		err := tx.QueryRow(ctx, `
			SELECT hazard_type, observed_at,
			       ST_Y(COALESCE(location_precise, location_coarse)::geometry),
			       ST_X(COALESCE(location_precise, location_coarse)::geometry),
			       incident_id::text
			  FROM reports WHERE id = $1 FOR UPDATE`, reportID).Scan(&hazard, &observed, &lat, &lon, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReportMissing
		}
		if err != nil {
			return err
		}
		if current != nil {
			res = Result{IncidentID: *current, Already: true}
			return nil
		}

		for _, key := range lockKeys(hazard, lat, lon, p.RadiusM) {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
				return err
			}
		}

		var incidentID string
		err = tx.QueryRow(ctx, `
			SELECT id::text FROM incidents
			 WHERE hazard_type = $1
			   AND status IN ('open', 'verified')
			   AND ST_DWithin(centroid, ST_SetSRID(ST_MakePoint($2, $3), 4326)::geography, $4)
			   AND last_report_at  >= $5::timestamptz - $6::interval
			   AND first_report_at <= $5::timestamptz + $6::interval
			 ORDER BY ST_Distance(centroid, ST_SetSRID(ST_MakePoint($2, $3), 4326)::geography)
			 LIMIT 1
			 FOR UPDATE`,
			hazard, lon, lat, p.RadiusM, observed, p.Window).Scan(&incidentID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			incidentID = uuid.Must(uuid.NewV7()).String()
			if _, err := tx.Exec(ctx, `
				INSERT INTO incidents (id, hazard_type, centroid, first_report_at, last_report_at)
				VALUES ($1, $2, ST_SetSRID(ST_MakePoint($3, $4), 4326)::geography, $5, $5)`,
				incidentID, hazard, lon, lat, observed); err != nil {
				return fmt.Errorf("create incident: %w", err)
			}
			res.Created = true
		case err != nil:
			return fmt.Errorf("find incident: %w", err)
		}

		if _, err := tx.Exec(ctx, `UPDATE reports SET incident_id = $1, status = 'clustered' WHERE id = $2`, incidentID, reportID); err != nil {
			return err
		}
		if err := recompute(ctx, tx, incidentID); err != nil {
			return err
		}
		res.IncidentID = incidentID
		return nil
	})
	return res, err
}

// recompute derives every aggregate from the member reports.
//
// Hotspot score: for each distinct device, take its most severe report and
// sum (severity/4) × device reputation × exp(-age / 6 h). It reads as "the
// number of credible, recent, independent witnesses of a severe hazard".
// Twenty phones reporting severity 3 at neutral reputation score 7.5; one
// phone sending twenty reports scores at most 1.
func recompute(ctx context.Context, tx pgx.Tx, incidentID string) error {
	_, err := tx.Exec(ctx, `
		WITH m AS (
		    SELECT r.device_id, r.severity, r.observed_at, d.reputation,
		           COALESCE(r.location_precise, r.location_coarse)::geometry AS g
		      FROM reports r JOIN devices d ON d.id = r.device_id
		     WHERE r.incident_id = $1),
		c AS (SELECT ST_Centroid(ST_Collect(g)) AS cg FROM m),
		dev AS (SELECT device_id, max(severity) AS sev, max(reputation) AS rep, max(observed_at) AS seen
		          FROM m GROUP BY device_id)
		UPDATE incidents SET
		    centroid        = (SELECT cg FROM c)::geography,
		    radius_m        = COALESCE((SELECT max(ST_Distance(m.g::geography, (SELECT cg FROM c)::geography)) FROM m), 0),
		    report_count    = (SELECT count(*) FROM m),
		    device_count    = (SELECT count(*) FROM dev),
		    max_severity    = (SELECT max(severity) FROM m),
		    first_report_at = (SELECT min(observed_at) FROM m),
		    last_report_at  = (SELECT max(observed_at) FROM m),
		    hotspot_score   = COALESCE((SELECT sum((sev / 4.0) * rep *
		                          exp(-GREATEST(0, extract(epoch FROM now() - seen)) / 21600.0)) FROM dev), 0),
		    updated_at      = now()
		WHERE id = $1`, incidentID)
	if err != nil {
		return fmt.Errorf("recompute incident: %w", err)
	}
	return nil
}

// lockKeys returns sorted advisory-lock keys for every grid cell that the
// search circle's bounding box touches (at most 4 for radii below a cell).
func lockKeys(hazard string, lat, lon, radiusM float64) []int64 {
	dLat := radiusM / 111_320.0
	cos := math.Cos(lat * math.Pi / 180)
	if cos < 0.01 {
		cos = 0.01
	}
	dLon := radiusM / (111_320.0 * cos)
	seen := map[int64]bool{}
	var keys []int64
	for _, la := range []float64{lat - dLat, lat + dLat} {
		for _, lo := range []float64{lon - dLon, lon + dLon} {
			k := cellKey(hazard, int(math.Floor(la/cellDeg)), int(math.Floor(lo/cellDeg)))
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

func cellKey(hazard string, cy, cx int) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "cluster:%s:%d:%d", hazard, cy, cx)
	return int64(h.Sum64()) //nolint:gosec // bit pattern reuse is intended for a lock key
}

// PurgePreciseLocations enforces the retention promise: precise
// coordinates are nulled once a report is older than retention, unless its
// incident is still active (moderators may still need them). The coarse
// ~1 km point stays.
func PurgePreciseLocations(ctx context.Context, pool *pgxpool.Pool, retention time.Duration) (int64, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE reports r SET location_precise = NULL
		 WHERE r.location_precise IS NOT NULL
		   AND r.received_at < now() - $1::interval
		   AND NOT EXISTS (SELECT 1 FROM incidents i
		                    WHERE i.id = r.incident_id AND i.status IN ('open', 'verified'))`, retention)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
