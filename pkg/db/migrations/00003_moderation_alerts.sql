-- +goose Up
-- Phase 2B: push registration, moderation audit, alerts and their delivery.

-- Push registration. The token is AES-GCM sealed by the application
-- (pkg/sealed): the database and its backups never hold it in plaintext.
-- coarse_point is snapped to about 1 km and is the only location kept per device.
ALTER TABLE devices
    ADD COLUMN push_token_enc  bytea,
    ADD COLUMN coarse_point    geography(Point, 4326),
    ADD COLUMN locale          text,
    ADD COLUMN push_updated_at timestamptz;
CREATE INDEX devices_push_gix ON devices USING gist (coarse_point)
    WHERE push_token_enc IS NOT NULL AND NOT revoked;

-- Every moderator decision, for accountability.
CREATE TABLE moderation_actions (
    id            bigserial PRIMARY KEY,
    incident_id   uuid NOT NULL REFERENCES incidents (id),
    moderator_sub text NOT NULL,
    moderator     text,
    action        text NOT NULL CHECK (action IN ('verify', 'reject', 'alert', 'close')),
    reason        text,
    at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX moderation_actions_incident_idx ON moderation_actions (incident_id);

CREATE TABLE alerts (
    id           uuid PRIMARY KEY,
    incident_id  uuid NOT NULL REFERENCES incidents (id),
    issued_by    text NOT NULL,
    severity     text NOT NULL CHECK (severity IN ('advisory', 'warning', 'danger')),
    message      jsonb NOT NULL, -- {"en": "...", "hi": "...", "ta": "..."}
    center       geography(Point, 4326) NOT NULL,
    radius_m     real NOT NULL CHECK (radius_m > 0 AND radius_m <= 100000),
    issued_at    timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    targeted     int,            -- devices selected by the fan-out
    fanned_out_at timestamptz
);

-- One row per (alert, device): makes the fan-out idempotent and auditable.
CREATE TABLE alert_deliveries (
    alert_id  uuid NOT NULL REFERENCES alerts (id) ON DELETE CASCADE,
    device_id text NOT NULL REFERENCES devices (id),
    state     text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'sent', 'failed', 'invalid_token')),
    error     text,
    sent_at   timestamptz,
    PRIMARY KEY (alert_id, device_id)
);

-- Martin tile source for the moderator map: active incidents as geometry.
CREATE VIEW incidents_map AS
SELECT id, hazard_type, status, report_count, device_count, max_severity,
       round(hotspot_score::numeric, 2)::float8 AS hotspot_score,
       centroid::geometry(Point, 4326) AS geom
  FROM incidents
 WHERE status IN ('open', 'verified');

-- +goose Down
DROP VIEW incidents_map;
DROP TABLE alert_deliveries;
DROP TABLE alerts;
DROP TABLE moderation_actions;
DROP INDEX devices_push_gix;
ALTER TABLE devices
    DROP COLUMN push_token_enc,
    DROP COLUMN coarse_point,
    DROP COLUMN locale,
    DROP COLUMN push_updated_at;
