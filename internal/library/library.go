// Package library keeps each user's stations and saved songs in sync between
// their devices. The rules are described in docs/design.md, steps 2 and 7.
package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	maxChanges  = 500
	maxStations = 2_000
	maxRows     = 10_000 // stations plus removed markers, of which the oldest make room

	// An answer stays in memory until the device has read it, which may take
	// minutes. Few take more than largeAnswer bytes: 2,000 ordinary stations or
	// about 3,000 songs fit. Of those over it only maxLarge may exist at a time,
	// or a few accounts with huge libraries could use up the memory.
	largeAnswer = 2 << 20
	maxLarge    = 3

	// About what a station or song, and the ID of a removed one, take in memory
	// besides their text.
	itemSize    = 500
	removedSize = 100
)

// Reasons for refusing a change.
const (
	ReasonInvalid     = "invalid"
	ReasonLibraryFull = "library_full"
)

var (
	ErrInvalidRequest = errors.New("invalid sync request")
	// ErrSignedOut means the account or session was deleted in the meantime.
	ErrSignedOut = errors.New("signed out")
	// ErrBusy means there are too many large answers. Nothing was changed, and
	// the device should send the same request again later.
	ErrBusy = errors.New("too many large answers")
)

// Request is what a device sends.
type Request struct {
	Since   int64             `json:"since"` // the last version it has seen
	Batch   int64             `json:"batch"` // counts up from 1 in each session
	Changes []json.RawMessage `json:"changes"`
}

// Result is what changed in the account after Request.Since, and what became
// of the device's own changes.
type Result struct {
	Version  int64     `json:"version"`
	Full     bool      `json:"full"` // Stations and Tracks are the whole library
	Stations []Entry   `json:"stations"`
	Removed  []string  `json:"removed"`
	Refused  []Refusal `json:"refused"`

	Tracks        []TrackEntry `json:"tracks"`
	RemovedTracks []string     `json:"removed_tracks"`

	size   int           // in memory, roughly
	places chan struct{} // for large answers
	placed bool
}

// grow counts another item in the answer, with this much text, and takes a place
// once the answer is large.
func (r *Result) grow(text int, removed bool) error {
	r.size += text + itemSize
	if removed {
		r.size += removedSize - itemSize
	}
	if r.placed || r.size <= largeAnswer {
		return nil
	}
	select {
	case r.places <- struct{}{}:
		r.placed = true
		return nil
	default:
		return ErrBusy
	}
}

// Done must be called when the result is no longer needed.
func (r *Result) Done() {
	if r.placed {
		r.placed = false
		<-r.places
	}
}

// Entry is a station in the user's library.
type Entry struct {
	ID       string    `json:"id"`
	Station  Station   `json:"station"`
	Position string    `json:"position"`
	AddedAt  time.Time `json:"added_at"`
}

// Refusal is a change that cannot be applied as it is.
type Refusal struct {
	Index  int    `json:"index"` // its place in Request.Changes
	ID     string `json:"id"`
	Op     string `json:"op"`
	Reason string `json:"reason"`
}

// Service syncs libraries. It is safe for concurrent use.
type Service struct {
	db    *pgxpool.Pool
	large chan struct{} // holds one for each large answer
}

func NewService(db *pgxpool.Pool) *Service {
	return &Service{db: db, large: make(chan struct{}, maxLarge)}
}

// Sync applies a device's changes and returns what it has missed. The caller
// must call Done on the result.
func (s *Service) Sync(ctx context.Context, userID, sessionID string, req Request) (Result, error) {
	if req.Since < 0 || len(req.Changes) > maxChanges || (len(req.Changes) > 0 && req.Batch < 1) {
		return Result{}, ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("sync: %w", err)
	}
	defer tx.Rollback(ctx)

	// Locking the user makes syncs for one account take turns.
	var version, lastBatch int64
	err = tx.QueryRow(ctx, `SELECT sync_version FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&version)
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT last_batch FROM sessions WHERE id = $1 AND user_id = $2`,
			sessionID, userID).Scan(&lastBatch)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, ErrSignedOut
	}
	if err != nil {
		return Result{}, fmt.Errorf("lock library: %w", err)
	}

	// A version from the future means the database was restored from a backup.
	if req.Since > version {
		req.Since = 0
	}

	result := Result{Refused: []Refusal{}, places: s.large}
	ok := false
	defer func() {
		if !ok {
			result.Done()
		}
	}()
	var sentStations, sentTracks []string
	if len(req.Changes) > 0 {
		a, err := applyChanges(ctx, tx, userID, req, req.Batch <= lastBatch)
		if err != nil {
			return Result{}, err
		}
		if !a.repeat {
			if version, err = save(ctx, tx, userID, sessionID, req.Batch, version, a); err != nil {
				return Result{}, err
			}
		}
		result.Refused = append(result.Refused, a.refused...)
		sentStations, sentTracks = a.sentStations, a.sentTracks
	}

	result.Version, result.Full = version, req.Since == 0
	if err := readStations(ctx, tx, userID, req.Since, sentStations, &result); err != nil {
		return Result{}, err
	}
	if err := readTracks(ctx, tx, userID, req.Since, sentTracks, &result); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Result{}, fmt.Errorf("sync: %w", err)
	}
	ok = true
	return result, nil
}

func applyChanges(ctx context.Context, tx pgx.Tx, userID string, req Request, repeat bool) (*applier, error) {
	a := &applier{
		repeat: repeat,
		since:  req.Since,
		tracks: map[string]*trackRow{},
	}
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE removed_at IS NULL), count(*)
		FROM stations WHERE user_id = $1`, userID).Scan(&a.live, &a.total)
	if err != nil {
		return nil, fmt.Errorf("count stations: %w", err)
	}

	type parsed struct {
		change
		ok bool
	}
	changes := make([]parsed, len(req.Changes))
	var ids, removes []string
	for i, raw := range req.Changes {
		c, ok := parseChange(raw)
		changes[i] = parsed{c, ok}
		if ok && isTrackOp(c.Op) {
			a.sentTracks = append(a.sentTracks, c.ID)
			if id, ok := c.Track.station(); ok && c.Op == "star" {
				ids = append(ids, id) // it may have been removed
			}
		} else if ok {
			ids = append(ids, c.ID)
			a.sentStations = append(a.sentStations, c.ID)
			if c.Op == "remove" {
				removes = append(removes, c.ID)
			}
		}
	}
	if a.rows, err = loadRows(ctx, tx, userID, ids); err != nil {
		return nil, err
	}
	if len(a.sentTracks) > 0 {
		if err := a.loadTracks(ctx, tx, userID, removes); err != nil {
			return nil, err
		}
	}
	for i, c := range changes {
		if c.ok {
			a.apply(i, c.change)
		} else {
			a.refused = append(a.refused, Refusal{i, c.ID, c.Op, ReasonInvalid})
		}
	}
	if !repeat { // nothing of a repeat is kept
		if err := a.dropDuplicates(ctx, tx, userID); err != nil {
			return nil, err
		}
	}
	return a, nil
}

const columns = `station_id::text, name, url, url_resolved, codec, bitrate, homepage, favicon, tags,
	language_codes, country_code, subdivision, geo_lat, geo_long, is_custom, position, added_at,
	version, removed_at IS NOT NULL`

func scanRow(rows pgx.Rows) (id string, r *row, err error) {
	r = &row{}
	s := &r.station
	err = rows.Scan(&id, &s.Name, &s.Stream.URL, &s.Stream.URLResolved, &s.Stream.Codec, &s.Stream.Bitrate,
		&s.Homepage, &s.Favicon, &s.Tags, &s.LanguageCodes, &s.Region.CountryCode, &s.Region.Subdivision,
		&s.GeoLat, &s.GeoLong, &s.IsCustom, &r.position, &r.addedAt, &r.version, &r.removed)
	return id, r, err
}

func loadRows(ctx context.Context, tx pgx.Tx, userID string, ids []string) (map[string]*row, error) {
	rows, err := tx.Query(ctx, `SELECT `+columns+` FROM stations
		WHERE user_id = $1 AND station_id = ANY($2::text[]::uuid[])`, userID, ids)
	if err != nil {
		return nil, fmt.Errorf("load stations: %w", err)
	}
	defer rows.Close()
	found := map[string]*row{}
	for rows.Next() {
		id, r, err := scanRow(rows)
		if err != nil {
			return nil, fmt.Errorf("load stations: %w", err)
		}
		found[id] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load stations: %w", err)
	}
	return found, nil
}

// save writes the changed rows under a new version, which it returns, and
// remembers the batch. The version stays the same if nothing changed.
func save(ctx context.Context, tx pgx.Tx, userID, sessionID string, batchNumber, version int64, a *applier) (int64, error) {
	batch := &pgx.Batch{}
	batch.Queue(`UPDATE sessions SET last_batch = $1 WHERE id = $2`, batchNumber, sessionID)

	next := version + 1
	for _, id := range slices.Sorted(maps.Keys(a.rows)) {
		r := a.rows[id]
		if !r.changed {
			continue
		}
		version = next
		s := &r.station
		batch.Queue(`INSERT INTO stations (user_id, station_id, name, url, url_resolved, codec, bitrate,
				homepage, favicon, tags, language_codes, country_code, subdivision, geo_lat, geo_long,
				is_custom, position, added_at, version, removed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19,
				CASE WHEN $20::boolean THEN now() END)
			ON CONFLICT (user_id, station_id) DO UPDATE SET
				name = excluded.name, url = excluded.url, url_resolved = excluded.url_resolved,
				codec = excluded.codec, bitrate = excluded.bitrate, homepage = excluded.homepage,
				favicon = excluded.favicon, tags = excluded.tags, language_codes = excluded.language_codes,
				country_code = excluded.country_code, subdivision = excluded.subdivision,
				geo_lat = excluded.geo_lat, geo_long = excluded.geo_long, is_custom = excluded.is_custom,
				position = excluded.position, added_at = excluded.added_at, version = excluded.version,
				removed_at = excluded.removed_at`,
			userID, id, s.Name, s.Stream.URL, s.Stream.URLResolved, s.Stream.Codec, s.Stream.Bitrate,
			s.Homepage, s.Favicon, orEmpty(s.Tags), orEmpty(s.LanguageCodes), s.Region.CountryCode,
			s.Region.Subdivision, s.GeoLat, s.GeoLong, s.IsCustom, r.position, r.addedAt, next, r.removed)
	}
	if n := a.total - maxRows; n > 0 {
		batch.Queue(`DELETE FROM stations WHERE user_id = $1 AND station_id IN (
			SELECT station_id FROM stations WHERE user_id = $1 AND removed_at IS NOT NULL
			ORDER BY version, station_id LIMIT $2)`, userID, n)
	}
	if a.queueTracks(batch, userID, next) {
		version = next
	}
	if version == next {
		batch.Queue(`UPDATE users SET sync_version = $1 WHERE id = $2`, next, userID)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, fmt.Errorf("save changes: %w", err)
	}
	return version, nil
}

// accepted returns those of the sent IDs without a refused change. If the account
// has none of one, it is removed as far as the device is concerned. A refused one
// is not: the device keeps what the account could not take.
func (r *Result) accepted(sent []string) map[string]bool {
	ids := map[string]bool{}
	for _, id := range sent {
		ids[id] = true
	}
	for _, refusal := range r.Refused {
		delete(ids, refusal.ID)
	}
	return ids
}

// readStations fills in the stations changed after a version, and always those
// the device sent changes for. A change may have been left out, and the device
// has to learn what the account has instead.
//
// A device that is signing in gets what the account has, but not what was once
// removed: that would delete the user's own stations from it.
func readStations(ctx context.Context, tx pgx.Tx, userID string, since int64, sent []string, into *Result) error {
	unknown := into.accepted(sent)
	rows, err := tx.Query(ctx, `SELECT `+columns+` FROM stations
		WHERE user_id = $1 AND (version > $2 AND (removed_at IS NULL OR $2 > 0) OR station_id = ANY($3::text[]::uuid[]))
		ORDER BY position, station_id`, userID, since, sent)
	if err != nil {
		return fmt.Errorf("read changes: %w", err)
	}
	defer rows.Close()

	into.Stations, into.Removed = []Entry{}, []string{}
	for rows.Next() {
		id, r, err := scanRow(rows)
		if err != nil {
			return fmt.Errorf("read changes: %w", err)
		}
		if r.removed && r.version <= since && !unknown[id] {
			continue // refused: the device keeps it
		}
		delete(unknown, id)
		if err := into.grow(len(id)+r.station.size(), r.removed); err != nil {
			return err
		}
		if r.removed {
			into.Removed = append(into.Removed, id)
		} else {
			into.Stations = append(into.Stations, Entry{id, r.station, r.position, r.addedAt})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read changes: %w", err)
	}
	into.Removed = slices.AppendSeq(into.Removed, maps.Keys(unknown))
	slices.Sort(into.Removed)
	return nil
}

// orEmpty keeps a missing list from being stored as NULL.
func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}
