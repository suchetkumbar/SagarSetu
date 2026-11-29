-- +goose Up
-- Phase 1 core tables. The data model is in the architecture doc §5; H3
-- cells and incidents arrive in Phase 2 migrations.

CREATE EXTENSION IF NOT EXISTS postgis;

-- Pseudonymous people. Phase 1 creates none; verified-reporter linking (Phase 2) does.
CREATE TABLE reporters (
    id           uuid PRIMARY KEY,
    pseudonym    text,
    verified_org text,
    reputation   real NOT NULL DEFAULT 0.5 CHECK (reputation BETWEEN 0 AND 1),
    created_at   timestamptz NOT NULL DEFAULT now()
);

-- A device is identified by its key: id = first 128 bits of SHA-256(SPKI),
-- hex. Upserted by ingest-worker on every report.
CREATE TABLE devices (
    id            text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{32}$'),
    public_key    bytea NOT NULL UNIQUE,
    reporter_id   uuid REFERENCES reporters (id),
    app_version   text,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    revoked       boolean NOT NULL DEFAULT false
);

CREATE TABLE reports (
    -- UUIDv7 generated on the phone. This primary key is the authoritative
    -- idempotency guarantee: any number of retries yields one row.
    id               uuid PRIMARY KEY,
    device_id        text NOT NULL REFERENCES devices (id),
    hazard_type      text NOT NULL CHECK (hazard_type IN
                         ('abnormal_waves', 'coastal_flooding', 'erosion', 'unusual_sea', 'other')),
    severity         smallint NOT NULL CHECK (severity BETWEEN 1 AND 4),
    -- Precise location is nulled by a retention job (Phase 2); a coarse H3
    -- cell column is kept permanently.
    location_precise geography(Point, 4326),
    accuracy_m       real,
    observed_at      timestamptz NOT NULL,
    received_at      timestamptz NOT NULL,
    ingested_at      timestamptz NOT NULL DEFAULT now(),
    status           text NOT NULL DEFAULT 'pending'
                         CHECK (status IN ('pending', 'clustered', 'verified', 'rejected', 'spam')),
    note             text,
    lang             text,
    expected_media   smallint NOT NULL DEFAULT 0,
    app_version      text,
    -- Proof of origin without keeping a second copy of the precise location:
    -- the signature plus the hash of the exact signed bytes.
    body_sha256      bytea NOT NULL,
    signature        bytea NOT NULL
);

CREATE INDEX reports_location_gix ON reports USING gist (location_precise);
CREATE INDEX reports_received_at_idx ON reports (received_at);
CREATE INDEX reports_device_idx ON reports (device_id);

CREATE TABLE media (
    id            uuid PRIMARY KEY,
    report_id     uuid NOT NULL REFERENCES reports (id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('photo', 'video', 'audio')),
    upload_bucket text NOT NULL,
    upload_key    text NOT NULL,
    bytes         bigint NOT NULL CHECK (bytes >= 0),
    state         text NOT NULL DEFAULT 'uploaded'
                      CHECK (state IN ('uploaded', 'processing', 'ready', 'rejected')),
    reject_reason text,
    uploaded_at   timestamptz NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX media_report_idx ON media (report_id);

-- +goose Down
DROP TABLE media;
DROP TABLE reports;
DROP TABLE devices;
DROP TABLE reporters;
