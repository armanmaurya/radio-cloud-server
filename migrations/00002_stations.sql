-- +goose Up

-- Raised by one for every sync that changes the user's stations.
ALTER TABLE users ADD COLUMN library_version bigint NOT NULL DEFAULT 0;

-- The last batch of changes applied from this device, to recognise repeats.
ALTER TABLE sessions ADD COLUMN last_batch bigint NOT NULL DEFAULT 0;

-- Each user has their own copy of a station. A removed one stays as a marker
-- with blank details, so that other devices learn to remove it too.
CREATE TABLE stations (
    user_id        uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    station_id     uuid        NOT NULL,

    name           text        NOT NULL,
    url            text        NOT NULL,
    url_resolved   text        NOT NULL,
    codec          text        NOT NULL,
    bitrate        integer     NOT NULL,
    homepage       text        NOT NULL,
    favicon        text        NOT NULL,
    tags           text[]      NOT NULL,
    language_codes text[]      NOT NULL,
    country_code   text        NOT NULL,
    subdivision    text        NOT NULL,
    geo_lat        double precision,
    geo_long       double precision,
    is_custom      boolean     NOT NULL,

    position       text        COLLATE "C" NOT NULL, -- compared byte by byte
    added_at       timestamptz NOT NULL,
    version        bigint      NOT NULL, -- users.library_version when last changed
    removed_at     timestamptz,

    PRIMARY KEY (user_id, station_id)
);

CREATE INDEX stations_user_id_version_idx ON stations (user_id, version);

-- +goose Down

DROP TABLE stations;
ALTER TABLE sessions DROP COLUMN last_batch;
ALTER TABLE users DROP COLUMN library_version;
