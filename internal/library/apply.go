package library

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// change is one entry of Request.Changes. Which parts are set depends on Op.
type change struct {
	Op string `json:"op"`
	ID string `json:"id"`

	Station  *Station  `json:"station"` // for add
	Position string    `json:"position"`
	AddedAt  time.Time `json:"added_at"`

	Fields map[string]fromTo `json:"fields"` // for edit

	From string `json:"from"` // for move
	To   string `json:"to"`

	Track     *Track    `json:"track"`      // for star, and what is new for edit_track
	StarredAt time.Time `json:"starred_at"` // for star
}

type fromTo struct {
	From json.RawMessage `json:"from"`
	To   json.RawMessage `json:"to"`
}

// parseChange decodes a change and puts its ID in standard form. When it fails
// the ID and op are still returned as far as they could be read.
func parseChange(raw json.RawMessage) (change, bool) {
	var c change
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, false
	}
	var id pgtype.UUID
	if err := id.Scan(c.ID); err != nil {
		return c, false
	}
	c.ID = id.String()
	return c, true
}

// row is a stored station, or the marker of a removed one.
type row struct {
	station  Station
	position string
	addedAt  time.Time
	version  int64
	removed  bool
	changed  bool // needs writing
	ownGone  bool // removed by this same batch
}

// applier works out what a batch of changes does to the stations in rows and the
// songs in tracks. It only changes memory, so a repeated batch can be run again
// to find what it refused and then thrown away.
//
// The first change to arrive wins. One that no longer fits what the account has
// is left out without a word, as the answer always has the account's side. What
// the user adds always counts: devices never send an add for an old copy.
type applier struct {
	rows   map[string]*row
	live   int // stations in the library
	total  int // the same plus removed markers
	repeat bool
	since  int64

	tracks      map[string]*trackRow
	liveTracks  int // like live and total
	totalTracks int

	removedStations []string       // whose songs go too
	otherTracks     map[string]int // songs that are not in the batch, by station

	sentStations, sentTracks []string // the IDs of all in the batch
	refused                  []Refusal
}

func (a *applier) apply(index int, c change) {
	reason := ""
	switch c.Op {
	case "add":
		reason = a.add(c)
	case "edit":
		reason = a.edit(c)
	case "move":
		reason = a.move(c)
	case "remove":
		a.remove(c)
	case "star":
		reason = a.star(c)
	case "edit_track":
		reason = a.editTrack(c)
	case "unstar":
		a.unstar(c)
	default:
		reason = ReasonInvalid
	}
	if reason != "" {
		a.refused = append(a.refused, Refusal{index, c.ID, c.Op, reason})
	}
}

func (a *applier) add(c change) (refusal string) {
	if c.Station == nil || !c.Station.valid() || !validPosition(c.Position) || !validDate(c.AddedAt) {
		return ReasonInvalid
	}
	c.Station.Tags, c.Station.LanguageCodes = orEmpty(c.Station.Tags), orEmpty(c.Station.LanguageCodes)

	r := a.rows[c.ID]
	if r != nil && !r.removed {
		return ""
	}

	if a.repeat {
		// The first run stored this station unless the library was full. A newer
		// marker means that it was removed after that.
		if r == nil || !r.ownGone && r.version <= a.since {
			return ReasonLibraryFull
		}
		if !r.ownGone {
			return ""
		}
	} else if a.live >= maxStations {
		return ReasonLibraryFull
	}
	if r == nil {
		r = &row{}
		a.total++
	}
	a.live++
	a.rows[c.ID] = &row{station: *c.Station, position: c.Position, addedAt: c.AddedAt, version: r.version, changed: true}
	return ""
}

func (a *applier) edit(c change) (refusal string) {
	type edit struct {
		name     string
		from, to any
	}
	var edits []edit
	result := Station{Name: "x", Stream: Stream{URL: "x"}} // to check the new values
	for _, name := range slices.Sorted(maps.Keys(c.Fields)) {
		f, ok := fields[name]
		if !ok {
			return ReasonInvalid
		}
		from, err := f.decode(c.Fields[name].From)
		if err != nil {
			return ReasonInvalid
		}
		to, err := f.decode(c.Fields[name].To)
		if err != nil {
			return ReasonInvalid
		}
		f.set(&result, to)
		edits = append(edits, edit{name, from, to})
	}
	if len(edits) == 0 || !result.valid() {
		return ReasonInvalid
	}

	r := a.rows[c.ID]
	if r == nil || r.removed {
		return ""
	}
	updated := r.station
	for _, e := range edits {
		if f := fields[e.name]; f.equal(f.get(&r.station), e.from) {
			f.set(&updated, e.to)
		}
	}
	if !updated.valid() { // small edits can add up to too much
		return ReasonInvalid
	}
	if !reflect.DeepEqual(updated, r.station) {
		r.station, r.changed = updated, true
	}
	return ""
}

func (a *applier) move(c change) (refusal string) {
	if !validPosition(c.From) || !validPosition(c.To) {
		return ReasonInvalid
	}
	r := a.rows[c.ID]
	if r == nil || r.removed {
		return ""
	}
	if r.position == c.From && c.From != c.To {
		r.position, r.changed = c.To, true
	}
	return ""
}

func (a *applier) remove(c change) {
	r := a.rows[c.ID]
	if r == nil || r.removed {
		return
	}
	a.live--
	// Blank the details: only the ID is needed from here on.
	*r = row{addedAt: r.addedAt, version: r.version, removed: true, changed: true, ownGone: true}
	a.removeSongs(c.ID)
}

// removedElsewhere reports whether another device removed the station and this
// one does not know. A device that is just signing in has missed nothing: what
// it has is its own.
func (a *applier) removedElsewhere(station string) bool {
	r := a.rows[station]
	return r != nil && r.removed && !r.ownGone && a.since > 0 && r.version > a.since
}
