-- +goose Up
-- Phase 2: incidents (spatio-temporal clusters of reports), device
-- reputation, and a coarse location kept after the precise one is purged.
-- PostGIS-native instead of H3 (ADR-0016).

-- Reputation per device: 0..1, starting neutral. Moderator verification and
-- rejection move it (Phase 2B). It weights hotspot scores, so a spammer's
-- reports count for less.
ALTER TABLE devices ADD COLUMN reputation real NOT NULL DEFAULT 0.5 CHECK (reputation BETWEEN 0 AND 1);

CREATE TABLE incidents (
    id              uuid PRIMARY KEY,
    hazard_type     text NOT NULL,
    status          text NOT NULL DEFAULT 'open'
                        CHECK (status IN ('open', 'verified', 'rejected', 'closed')),
    centroid        geography(Point, 4326) NOT NULL,
    radius_m        real NOT NULL DEFAULT 0,     -- farthest member from the centroid
    first_report_at timestamptz NOT NULL,
    last_report_at  timestamptz NOT NULL,
    report_count    int NOT NULL DEFAULT 0,
    device_count    int NOT NULL DEFAULT 0,      -- distinct devices: one phone can't fake a crowd
    max_severity    smallint NOT NULL DEFAULT 1,
    hotspot_score   real NOT NULL DEFAULT 0,
    reviewed_by     text,                        -- moderator OIDC subject (2B)
    reviewed_at     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- Only active incidents take new reports; partial index keeps the lookup small.
CREATE INDEX incidents_active_gix ON incidents USING gist (centroid) WHERE status IN ('open', 'verified');
CREATE INDEX incidents_queue_idx ON incidents (status, hotspot_score DESC);

ALTER TABLE reports ADD COLUMN incident_id uuid REFERENCES incidents (id);
CREATE INDEX reports_incident_idx ON reports (incident_id);

-- Snapped to a 0.01 degree grid (about 1.1 km): kept permanently for history
-- and research after location_precise is purged by the retention sweep.
ALTER TABLE reports ADD COLUMN location_coarse geography(Point, 4326);
UPDATE reports SET location_coarse = ST_SnapToGrid(location_precise::geometry, 0.01)::geography
 WHERE location_precise IS NOT NULL;

-- +goose Down
ALTER TABLE reports DROP COLUMN location_coarse;
ALTER TABLE reports DROP COLUMN incident_id;
DROP TABLE incidents;
ALTER TABLE devices DROP COLUMN reputation;
