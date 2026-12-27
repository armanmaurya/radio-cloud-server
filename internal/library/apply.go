package library

import (
	"cmp"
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

	// For add, the new station. For remove, the station as the device knew it.
	Station  *Station  `json:"station"`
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

// Conflicts can also be about these, besides the names in fields.
const (
	fieldPosition = "position"
	fieldRemoved  = "removed" // true for the side that removed the station
)

type fieldKey struct{ id, field string }

// applier works out what a batch of changes does to the stations in rows and the
// songs in tracks. It only changes memory, so a repeated batch can be run again
// to find its conflicts and then thrown away.
//
// It never settles a conflict: whenever the account no longer matches what the
// device's change was based on, the change is left out and reported instead.
type applier struct {
	rows   map[string]*row
	live   int // stations in the library
	total  int // the same plus removed markers
	repeat bool
	since  int64

	tracks      map[string]*trackRow
	sentTracks  []string // the IDs of all songs in the batch
	liveTracks  int      // like live and total
	totalTracks int

	conflicts map[fieldKey]Conflict
	refused   []Refusal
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
		reason = a.remove(c)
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
	if r != nil && !r.removed { // both have it: report everything that differs
		a.forget(c.ID)
		for name, f := range fields {
			account, device := f.get(&r.station), f.get(c.Station)
			a.settle(c.ID, name, f.equal(account, device), account, device)
		}
		a.settle(c.ID, fieldPosition, r.position == c.Position, r.position, c.Position)
		return ""
	}
	if r != nil && !r.ownGone && r.version > a.since {
		a.settle(c.ID, fieldRemoved, false, true, false) // the device did not know
		return ""
	}

	if a.repeat {
		// The first run stored this station unless the library was full.
		if r == nil || !r.ownGone {
			return ReasonLibraryFull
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
	a.forget(c.ID)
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
		a.settle(c.ID, fieldRemoved, false, true, false)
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
	for _, e := range edits {
		f := fields[e.name]
		account := f.get(&r.station)
		a.settle(c.ID, e.name, f.equal(account, e.from) || f.equal(account, e.to), account, e.to)
	}
	if !reflect.DeepEqual(updated, r.station) {
		r.station, r.changed = updated, true
	}
	return ""
}

// settle records a conflict over one field, or clears an earlier one that this
// change has made irrelevant.
func (a *applier) settle(id, name string, agreed bool, account, device any) {
	key := fieldKey{id, name}
	if agreed {
		delete(a.conflicts, key)
	} else {
		a.conflicts[key] = Conflict{ID: id, Field: name, Account: account, Device: device}
	}
}

func (a *applier) move(c change) (refusal string) {
	if !validPosition(c.From) || !validPosition(c.To) {
		return ReasonInvalid
	}
	r := a.rows[c.ID]
	if r == nil || r.removed {
		a.settle(c.ID, fieldRemoved, false, true, false)
		return ""
	}
	a.settle(c.ID, fieldPosition, r.position == c.From || r.position == c.To, r.position, c.To)
	if r.position == c.From && c.From != c.To {
		r.position, r.changed = c.To, true
	}
	return ""
}

func (a *applier) remove(c change) (refusal string) {
	if c.Station == nil {
		return ReasonInvalid
	}
	a.forget(c.ID) // whether to remove it is the only question left
	r := a.rows[c.ID]
	if r == nil || r.removed {
		return ""
	}
	unchanged := r.position == c.Position
	for _, f := range fields {
		unchanged = unchanged && f.equal(f.get(&r.station), f.get(c.Station))
	}
	if !unchanged { // edited elsewhere since the device last saw it
		a.settle(c.ID, fieldRemoved, false, false, true)
		return ""
	}
	a.live--
	// Blank the details: only the ID is needed from here on.
	*r = row{addedAt: r.addedAt, version: r.version, removed: true, changed: true, ownGone: true}
	return ""
}

// forget drops the conflicts of a station that later changes made irrelevant.
func (a *applier) forget(id string) {
	maps.DeleteFunc(a.conflicts, func(k fieldKey, _ Conflict) bool { return k.id == id })
}

func (a *applier) sortedConflicts() []Conflict {
	return slices.SortedFunc(maps.Values(a.conflicts), func(x, y Conflict) int {
		return cmp.Or(cmp.Compare(x.ID, y.ID), cmp.Compare(x.Field, y.Field))
	})
}
