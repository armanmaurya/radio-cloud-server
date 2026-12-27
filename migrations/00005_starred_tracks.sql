-- +goose Up

-- It now counts changes to saved songs too.
ALTER TABLE users RENAME COLUMN library_version TO sync_version;

-- Each user has their own copy of a saved song, which belongs to the station it
-- was playing on. A removed one stays as a marker with blank details, so that
-- other devices learn to remove it too.
CREATE TABLE starred_tracks (
    version    bigint      NOT NULL, -- users.sync_version when last changed
    starred_at timestamptz NOT NULL,
    removed_at timestamptz,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    track_id   uuid        NOT NULL,
    station_id uuid,                 -- empty once removed
    title      text        NOT NULL,
    raw_title  text        NOT NULL, -- as the stream sent it
    artist     text        NOT NULL,
    cover_url  text        NOT NULL,

    PRIMARY KEY (user_id, track_id),
    CHECK ((removed_at IS NULL) = (station_id IS NOT NULL)),
    CHECK (octet_length(title) + octet_length(raw_title)
         + octet_length(artist) + octet_length(cover_url) <= 1024)
);

-- +goose Down

DROP TABLE starred_tracks;
ALTER TABLE users RENAME COLUMN sync_version TO library_version;
