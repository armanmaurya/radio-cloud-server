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

// station returns the ID of the song's station in standard form.
func (t *Track) station() (id string, ok bool) {
	var u pgtype.UUID
	if t == nil || u.Scan(t.StationID) != nil {
		return "", false
	}
	return u.String(), true
}

func (t *Track) hasTitle() bool { return strings.TrimSpace(t.Title) != "" }

// songTitle is a title as the app compares it, within its station. The app
// cannot hold two songs of a station with the same title.
type songTitle struct{ station, title string }

func (t *Track) key() songTitle {
	return songTitle{t.StationID, strings.ToLower(strings.TrimSpace(t.Title))}
}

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
	changed   bool      // needs writing
	title     songTitle // before this batch, if it was saved
}

func (r *trackRow) set(t Track) {
	if t != r.track {
		r.track, r.changed = t, true
	}
}

// isTrackOp reports whether a change is about a song instead of a station.
func isTrackOp(op string) bool { return op == "star" || op == "edit_track" || op == "unstar" }

func (a *applier) star(c change) (refusal string) {
	station, ok := c.Track.station()
	if !ok || !c.Track.storable() || !c.Track.hasTitle() || !validDate(c.StarredAt) {
		return ReasonInvalid
	}
	c.Track.StationID = station

	r := a.tracks[c.ID]
	if r != nil && !r.removed { // saved on another device too
		if t := r.track.filled(c.Track); t.storable() {
			r.set(t)
		}
		return ""
	}
	if a.repeat {
		// The first run stored this song, or a marker, unless the library was full.
		if r == nil || r.version <= a.since {
			return ReasonLibraryFull
		}
		return ""
	}
	gone := a.removedElsewhere(station) // the song would be left without its station
	if !gone && a.liveTracks >= maxTracks {
		return ReasonLibraryFull
	}
	if r == nil {
		a.totalTracks++
	}
	if gone { // a new marker even if there is one, for a repeat to find
		a.tracks[c.ID] = &trackRow{starredAt: c.StarredAt, removed: true, changed: true}
		return ""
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
	if r := a.tracks[c.ID]; r != nil && !r.removed {
		a.removeTrack(r)
	}
}

func (a *applier) removeTrack(r *trackRow) {
	a.liveTracks--
	// Blank the details: only the ID is needed from here on.
	*r = trackRow{starredAt: r.starredAt, version: r.version, removed: true, changed: true}
}

// removeSongs removes all songs of a station that is being removed. Those that
// are not in the batch can be thousands, so queueTracks does them in one go.
func (a *applier) removeSongs(station string) {
	for _, r := range a.tracks {
		if !r.removed && r.track.StationID == station {
			a.removeTrack(r)
		}
	}
	a.liveTracks -= a.otherTracks[station]
	delete(a.otherTracks, station)
	a.removedStations = append(a.removedStations, station)
}

const trackColumns = `track_id::text, coalesce(station_id::text, ''), title, raw_title, artist, cover_url,
	starred_at, version, removed_at IS NOT NULL`

func scanTrack(rows pgx.Rows) (id string, r *trackRow, err error) {
	r = &trackRow{}
	t := &r.track
	err = rows.Scan(&id, &t.StationID, &t.Title, &t.RawTitle, &t.Artist, &t.CoverURL, &r.starredAt, &r.version, &r.removed)
	return id, r, err
}

// loadTracks reads the songs in the batch, and how many the user has: in total,
// and from each station the batch removes.
func (a *applier) loadTracks(ctx context.Context, tx pgx.Tx, userID string, removes []string) error {
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE removed_at IS NULL), count(*)
		FROM starred_tracks WHERE user_id = $1`, userID).Scan(&a.liveTracks, &a.totalTracks)
	if err != nil {
		return fmt.Errorf("count songs: %w", err)
	}
	if len(removes) > 0 {
		err := tx.QueryRow(ctx, `SELECT coalesce(json_object_agg(station_id, n), '{}') FROM (
			SELECT station_id, count(*) AS n FROM starred_tracks
			WHERE user_id = $1 AND station_id = ANY($2::text[]::uuid[]) AND track_id <> ALL($3::text[]::uuid[])
			GROUP BY station_id) AS counts`, userID, removes, a.sentTracks).Scan(&a.otherTracks)
		if err != nil {
			return fmt.Errorf("count songs of removed stations: %w", err)
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+trackColumns+` FROM starred_tracks
		WHERE user_id = $1 AND track_id = ANY($2::text[]::uuid[])`, userID, a.sentTracks)
	if err != nil {
		return fmt.Errorf("load songs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		id, r, err := scanTrack(rows)
		if err != nil {
			return fmt.Errorf("load songs: %w", err)
		}
		if !r.removed {
			r.title = r.track.key()
		}
		a.tracks[id] = r
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("load songs: %w", err)
	}
	return nil
}

// dropDuplicates removes songs that the batch gave the same title as another one
// of their station. The one that had it first stays. It looks at the result of
// the whole batch, in which songs may have swapped titles.
func (a *applier) dropDuplicates(ctx context.Context, tx pgx.Tx, userID string) error {
	owners := map[songTitle]string{} // for each new title, the song that has it
	var stations []string
	for _, id := range a.sentTracks {
		if r := a.tracks[id]; r != nil && !r.removed && r.track.key() != r.title {
			owners[r.track.key()] = ""
			stations = append(stations, r.track.StationID)
		}
	}
	if len(stations) == 0 {
		return nil
	}
	for _, id := range a.sentTracks {
		if r := a.tracks[id]; r != nil && !r.removed && r.track.key() == r.title {
			if _, ok := owners[r.title]; ok {
				owners[r.title] = id
			}
		}
	}
	// Songs that are not in the batch can be thousands, so none are kept.
	rows, err := tx.Query(ctx, `SELECT track_id::text, station_id::text, title FROM starred_tracks
		WHERE user_id = $1 AND station_id = ANY($2::text[]::uuid[]) AND station_id <> ALL($3::text[]::uuid[])
			AND track_id <> ALL($4::text[]::uuid[])`, userID, stations, orEmpty(a.removedStations), a.sentTracks)
	if err != nil {
		return fmt.Errorf("find duplicate songs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var t Track
		if err := rows.Scan(&id, &t.StationID, &t.Title); err != nil {
			return fmt.Errorf("find duplicate songs: %w", err)
		}
		if _, ok := owners[t.key()]; ok {
			owners[t.key()] = id
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("find duplicate songs: %w", err)
	}
	for _, id := range a.sentTracks {
		r := a.tracks[id]
		if r == nil || r.removed || r.track.key() == r.title {
			continue
		}
		if owner := owners[r.track.key()]; owner == "" {
			owners[r.track.key()] = id
		} else if owner != id {
			a.removeTrack(r)
		}
	}
	return nil
}

// queueTracks adds the writes for changed songs to batch, and reports whether
// there are any.
func (a *applier) queueTracks(batch *pgx.Batch, userID string, version int64) (queued bool) {
	if len(a.removedStations) > 0 {
		// Before the songs in the batch, which may have been saved again after that.
		batch.Queue(`UPDATE starred_tracks SET station_id = NULL, title = '', raw_title = '', artist = '',
				cover_url = '', version = $2, removed_at = now()
			WHERE user_id = $1 AND station_id = ANY($3::text[]::uuid[])`, userID, version, a.removedStations)
	}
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

// readTracks does the same as readStations for songs.
func readTracks(ctx context.Context, tx pgx.Tx, userID string, since int64, sent []string, into *Result) error {
	into.Tracks, into.RemovedTracks = []TrackEntry{}, []string{}
	if since >= into.Version && len(sent) == 0 {
		return nil // nothing can be newer
	}
	unknown := into.accepted(sent)
	rows, err := tx.Query(ctx, `SELECT `+trackColumns+` FROM starred_tracks
		WHERE user_id = $1 AND (version > $2 AND (removed_at IS NULL OR $2 > 0) OR track_id = ANY($3::text[]::uuid[]))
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
		if r.removed && r.version <= since && !unknown[id] {
			continue // refused: the device keeps it
		}
		delete(unknown, id)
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
	into.RemovedTracks = slices.AppendSeq(into.RemovedTracks, maps.Keys(unknown))
	slices.Sort(into.RemovedTracks)
	return nil
}
