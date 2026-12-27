package library

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	maxTracks    = 15_000
	maxTrackRows = 50_000 // saved songs plus removed markers, of which the oldest make room
	maxTrackSize = 1 << 10
)

// Track holds the details of a saved song. It belongs to the station it was
// playing on, whether or not that is in the library.
type Track struct {
	StationID string `json:"station_id"`
	Title     string `json:"title"`
	RawTitle  string `json:"raw_title"` // as the stream sent it
	Artist    string `json:"artist"`
	CoverURL  string `json:"cover_url"`
}

// TrackEntry is a song the user saved.
type TrackEntry struct {
	ID        string    `json:"id"`
	Track     Track     `json:"track"`
	StarredAt time.Time `json:"starred_at"`
}

func (t *Track) size() int { return len(t.Title) + len(t.RawTitle) + len(t.Artist) + len(t.CoverURL) }

// storable reports whether the texts can be stored, though some may be missing.
func (t *Track) storable() bool {
	return t.size() <= maxTrackSize &&
		!strings.ContainsRune(t.Title+t.RawTitle+t.Artist+t.CoverURL, 0) // Postgres cannot store it
}

func (t *Track) hasTitle() bool { return strings.TrimSpace(t.Title) != "" }

// filled returns t with the artist and cover it lacks taken from other. Apps
// look those up by themselves, so taking every new answer would let two devices
// keep overwriting each other.
func (t Track) filled(other *Track) Track {
	t.Artist = cmp.Or(t.Artist, other.Artist)
	t.CoverURL = cmp.Or(t.CoverURL, other.CoverURL)
	return t
}

// trackRow is a stored song, or the marker of a removed one.
type trackRow struct {
	track     Track
	starredAt time.Time
	version   int64
	removed   bool
	changed   bool // needs writing
}

func (r *trackRow) set(t Track) {
	if t != r.track {
		r.track, r.changed = t, true
	}
}

// isTrackOp reports whether a change is about a song instead of a station.
func isTrackOp(op string) bool { return op == "star" || op == "edit_track" || op == "unstar" }

// Songs have no conflicts: one is either saved or not, and the last device to
// say so is right.

func (a *applier) star(c change) (refusal string) {
	var station pgtype.UUID
	if c.Track == nil || !c.Track.storable() || !c.Track.hasTitle() || station.Scan(c.Track.StationID) != nil ||
		!validDate(c.StarredAt) {
		return ReasonInvalid
	}
	c.Track.StationID = station.String()

	r := a.tracks[c.ID]
	if r != nil && !r.removed { // saved on another device too
		if t := r.track.filled(c.Track); t.storable() {
			r.set(t)
		}
		return ""
	}
	if a.repeat {
		// The first run stored this song unless the library was full. A newer
		// marker means that it was removed after that.
		if r == nil || r.version <= a.since {
			return ReasonLibraryFull
		}
		return ""
	}
	if a.liveTracks >= maxTracks {
		return ReasonLibraryFull
	}
	if r == nil {
		a.totalTracks++
	}
	a.liveTracks++
	a.tracks[c.ID] = &trackRow{track: *c.Track, starredAt: c.StarredAt, changed: true}
	return ""
}

// editTrack corrects the title, and fills in an artist or cover that is
// missing. Empty details are left as they are.
func (a *applier) editTrack(c change) (refusal string) {
	t := c.Track
	if t == nil || !t.storable() || (t.Title != "" && !t.hasTitle()) || t.Title+t.Artist+t.CoverURL == "" {
		return ReasonInvalid
	}
	r := a.tracks[c.ID]
	if r == nil || r.removed {
		return ""
	}
	updated := r.track.filled(t)
	updated.Title = cmp.Or(t.Title, updated.Title)
	if !updated.storable() { // small parts can add up to too much
		return ReasonInvalid
	}
	r.set(updated)
	return ""
}

func (a *applier) unstar(c change) {
	r := a.tracks[c.ID]
	if r == nil || r.removed {
		return
	}
	a.liveTracks--
	// Blank the details: only the ID is needed from here on.
	*r = trackRow{starredAt: r.starredAt, version: r.version, removed: true, changed: true}
}

const trackColumns = `track_id::text, coalesce(station_id::text, ''), title, raw_title, artist, cover_url,
	starred_at, version, removed_at IS NOT NULL`

func scanTrack(rows pgx.Rows) (id string, r *trackRow, err error) {
	r = &trackRow{}
	t := &r.track
	err = rows.Scan(&id, &t.StationID, &t.Title, &t.RawTitle, &t.Artist, &t.CoverURL, &r.starredAt, &r.version, &r.removed)
	return id, r, err
}

// loadTracks reads the songs with these IDs, and how many the user has.
func (a *applier) loadTracks(ctx context.Context, tx pgx.Tx, userID string, ids []string) error {
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE removed_at IS NULL), count(*)
		FROM starred_tracks WHERE user_id = $1`, userID).Scan(&a.liveTracks, &a.totalTracks)
	if err != nil {
		return fmt.Errorf("count songs: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT `+trackColumns+` FROM starred_tracks
		WHERE user_id = $1 AND track_id = ANY($2::text[]::uuid[])`, userID, ids)
	if err != nil {
		return fmt.Errorf("load songs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		id, r, err := scanTrack(rows)
		if err != nil {
			return fmt.Errorf("load songs: %w", err)
		}
		a.tracks[id] = r
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("load songs: %w", err)
	}
	return nil
}

// queueTracks adds the writes for changed songs to batch, and reports whether
// there are any.
func (a *applier) queueTracks(batch *pgx.Batch, userID string, version int64) (queued bool) {
	for _, id := range slices.Sorted(maps.Keys(a.tracks)) {
		r := a.tracks[id]
		if !r.changed {
			continue
		}
		queued = true
		t := &r.track
		batch.Queue(`INSERT INTO starred_tracks (user_id, track_id, station_id, title, raw_title, artist,
				cover_url, starred_at, version, removed_at)
			VALUES ($1, $2, nullif($3, '')::uuid, $4, $5, $6, $7, $8, $9, CASE WHEN $10::boolean THEN now() END)
			ON CONFLICT (user_id, track_id) DO UPDATE SET
				station_id = excluded.station_id, title = excluded.title, raw_title = excluded.raw_title,
				artist = excluded.artist, cover_url = excluded.cover_url, starred_at = excluded.starred_at,
				version = excluded.version, removed_at = excluded.removed_at`,
			userID, id, t.StationID, t.Title, t.RawTitle, t.Artist, t.CoverURL, r.starredAt, version, r.removed)
	}
	if n := a.totalTracks - maxTrackRows; n > 0 {
		batch.Queue(`DELETE FROM starred_tracks WHERE user_id = $1 AND track_id IN (
			SELECT track_id FROM starred_tracks WHERE user_id = $1 AND removed_at IS NOT NULL
			ORDER BY version, track_id LIMIT $2)`, userID, n)
	}
	return queued
}

// readTracks fills in the songs changed after a version, and always those the
// device sent changes for. An edit may have had no effect, and the device has
// to learn what the account kept.
func readTracks(ctx context.Context, tx pgx.Tx, userID string, since int64, sent []string, into *Result) error {
	into.Tracks, into.RemovedTracks = []TrackEntry{}, []string{}
	if since >= into.Version && len(sent) == 0 {
		return nil // nothing can be newer
	}
	rows, err := tx.Query(ctx, `SELECT `+trackColumns+` FROM starred_tracks
		WHERE user_id = $1 AND (version > $2 OR track_id = ANY($3::text[]::uuid[]))
		ORDER BY starred_at DESC, track_id`, userID, since, sent)
	if err != nil {
		return fmt.Errorf("read songs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		id, r, err := scanTrack(rows)
		if err != nil {
			return fmt.Errorf("read songs: %w", err)
		}
		if err := into.grow(len(id)+r.track.size(), r.removed); err != nil {
			return err
		}
		if r.removed {
			into.RemovedTracks = append(into.RemovedTracks, id)
		} else {
			into.Tracks = append(into.Tracks, TrackEntry{id, r.track, r.starredAt})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read songs: %w", err)
	}
	return nil
}
