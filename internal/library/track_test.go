package library

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var song = trackID(1)

func trackID(n int) string { return fmt.Sprintf("00000000-0000-5000-8000-%012d", n) }

func track(title string) Track {
	return Track{StationID: jazz, Title: title, RawTitle: "raw " + title, Artist: "Nina", CoverURL: "https://img.test/" + title}
}

func star(id string, t Track) obj {
	return obj{"op": "star", "id": id, "track": t, "starred_at": added}
}

func editTrack(id string, t obj) obj { return obj{"op": "edit_track", "id": id, "track": t} }

func unstar(id string) obj { return obj{"op": "unstar", "id": id} }

// wantTracks checks the songs in an answer, and the IDs of the removed ones.
func wantTracks(t *testing.T, r Result, tracks []Track, removed ...string) {
	t.Helper()
	var got []Track
	for _, e := range r.Tracks {
		got = append(got, e.Track)
	}
	if !slices.Equal(got, tracks) {
		t.Errorf("tracks = %+v, want %+v", got, tracks)
	}
	if !slices.Equal(r.RemovedTracks, removed) {
		t.Errorf("removed tracks = %v, want %v", r.RemovedTracks, removed)
	}
}

// twoWithSong returns two devices of one user that both have the same song.
func twoWithSong(t *testing.T, saved Track) (phone, tv *device) {
	t.Helper()
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv = f.device(user), f.device(user)
	quiet(t, phone.sync(star(song, saved)))
	tv.sync()
	return phone, tv
}

func TestStar(t *testing.T) {
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv := f.device(user), f.device(user)

	r := quiet(t, phone.sync(star(strings.ToUpper(song), track("a"))))
	wantTracks(t, r, []Track{track("a")})
	r = tv.sync()
	wantTracks(t, r, []Track{track("a")})
	if e := r.Tracks[0]; e.ID != song || !e.StarredAt.Equal(added) || !r.Full {
		t.Errorf("entry = %+v, full %v", e, r.Full)
	}
	r = tv.sync() // nothing new
	wantTracks(t, r, nil)
	if b, _ := json.Marshal(r); !strings.Contains(string(b), `"tracks":[],"removed_tracks":[]`) {
		t.Errorf("empty lists must not be null: %s", b)
	}
}

// Stations and songs share one version, so a device needs only one "since".
func TestSongsAndStationsShareVersion(t *testing.T) {
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv := f.device(user), f.device(user)

	r := quiet(t, phone.sync(add(jazz, station("jazz")), star(song, track("a"))))
	if r.Version != 1 || len(r.Stations) != 1 || len(r.Tracks) != 1 {
		t.Errorf("both at once = %+v", r)
	}
	tv.sync()
	quiet(t, phone.sync(star(trackID(2), track("b"))))
	if r = tv.sync(); r.Version != 2 || len(r.Stations) != 0 || len(r.Tracks) != 1 {
		t.Errorf("a song only = %+v", r)
	}
	quiet(t, phone.sync(edit(jazz, "name", "jazz", "blues")))
	if r = tv.sync(); r.Version != 3 || len(r.Stations) != 1 || len(r.Tracks) != 0 {
		t.Errorf("a station only = %+v", r)
	}
}

// lofi is another station, and lofiTrack a song from it.
var lofi = stationID(2)

func lofiTrack(title string) Track {
	t := track(title)
	t.StationID = lofi
	return t
}

// twoWithStation returns two devices of one user that both have jazz, with songs
// 1 and 2, and song 3 from another station.
func twoWithStation(t *testing.T) (phone, tv *device) {
	t.Helper()
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv = f.device(user), f.device(user)
	quiet(t, phone.sync(add(jazz, station("jazz")), star(trackID(1), track("a")), star(trackID(2), track("b")),
		star(trackID(3), lofiTrack("c"))))
	tv.sync()
	return phone, tv
}

func TestRemovingStationRemovesSongs(t *testing.T) {
	phone, tv := twoWithStation(t)
	bob := phone.fixture.device(phone.fixture.user("bob@example.com"))
	quiet(t, bob.sync(add(jazz, station("jazz")), star(song, track("a"))))
	quiet(t, tv.sync(star(trackID(4), track("d")))) // the phone does not know this one

	r := quiet(t, phone.sync(remove(jazz)))
	if r.Version != 3 {
		t.Errorf("version = %d, want 3", r.Version)
	}
	wantRemoved(t, r, jazz)
	wantTracks(t, r, nil, trackID(1), trackID(2), trackID(4))
	r = tv.sync()
	wantRemoved(t, r, jazz)
	wantTracks(t, r, nil, trackID(1), trackID(2), trackID(4))
	if n := phone.count(`SELECT count(*) FROM starred_tracks WHERE removed_at IS NOT NULL AND title || raw_title || artist || cover_url = ''`); n != 3 {
		t.Errorf("%d blank markers, want 3", n)
	}

	tv.since = 0
	wantTracks(t, tv.sync(), []Track{lofiTrack("c")})
	bob.since = 0
	wantTracks(t, bob.sync(), []Track{track("a")})
}

// The songs go even if the station was changed elsewhere in the meantime.
func TestRemovingChangedStationRemovesSongs(t *testing.T) {
	phone, tv := twoWithStation(t)
	quiet(t, tv.sync(edit(jazz, "name", "jazz", "blues")))
	wantTracks(t, quiet(t, phone.sync(remove(jazz))), nil, trackID(1), trackID(2))
}

func TestStationAndSongsInOneBatch(t *testing.T) {
	gone := remove(jazz)
	late := track("late")
	for name, c := range map[string]struct {
		changes []any
		want    []Track
		removed []string
	}{
		"starred, then removed":       {[]any{star(trackID(4), late), gone}, nil, []string{trackID(1), trackID(2), trackID(4)}},
		"removed, then starred":       {[]any{gone, star(trackID(4), late)}, []Track{late}, []string{trackID(1), trackID(2)}},
		"removed, then starred again": {[]any{gone, star(trackID(2), late)}, []Track{late}, []string{trackID(1)}},
		"unstarred as well":           {[]any{gone, unstar(trackID(1)), unstar(trackID(2))}, nil, []string{trackID(1), trackID(2)}},
		"edited as well":              {[]any{editTrack(trackID(1), obj{"title": "x"}), gone}, nil, []string{trackID(1), trackID(2)}},
	} {
		t.Run(name, func(t *testing.T) {
			phone, tv := twoWithStation(t)
			phone.batch++
			req := phone.request(c.changes...)
			for range 2 { // a repeat gets the same answer
				wantTracks(t, quiet(t, phone.send(req)), c.want, c.removed...)
			}
			wantTracks(t, tv.sync(), c.want, c.removed...)
		})
	}
}

// The phone removes a station and then saves a song from it. That song stays,
// even if the station has a newer version than the phone knows.
func TestStarAfterOwnRemoval(t *testing.T) {
	phone, tv := twoWithStation(t)
	quiet(t, tv.sync(edit(jazz, "name", "jazz", "blues")))
	quiet(t, tv.sync(edit(jazz, "name", "blues", "jazz")))
	r := quiet(t, phone.sync(remove(jazz), star(trackID(4), track("d"))))
	wantTracks(t, r, []Track{track("d")}, trackID(1), trackID(2))
}

// Removed songs make room at once.
func TestRemovedStationMakesRoom(t *testing.T) {
	phone, _ := twoWithStation(t)
	phone.exec(`INSERT INTO starred_tracks (user_id, track_id, station_id, title, raw_title, artist, cover_url, starred_at, version)
		SELECT $1, gen_random_uuid(), $2, 'x', '', '', '', now(), 1 FROM generate_series(1, $3::int)`, phone.user, lofi, maxTracks-3)
	if r := phone.sync(star(trackID(4), track("d"))); len(r.Refused) != 1 {
		t.Fatalf("not full: %+v", r.Refused)
	}
	gone := remove(jazz)
	// Song 2 is in the batch as well, and must not make room twice.
	r := phone.sync(gone, unstar(trackID(2)), star(trackID(5), lofiTrack("e")), star(trackID(6), lofiTrack("f")), star(trackID(7), lofiTrack("g")))
	if len(r.Refused) != 1 || r.Refused[0].ID != trackID(7) {
		t.Errorf("refused = %+v, want only the third song", r.Refused)
	}
}

// The TV saved a song before it knew that the station and its songs were
// removed. Saving it would leave a song without its station.
func TestStarForStationRemovedElsewhere(t *testing.T) {
	phone, tv := twoWithStation(t)
	quiet(t, phone.sync(remove(jazz)))

	tv.batch++
	req := tv.request(star(trackID(4), track("d")), star(trackID(2), track("b")), star(trackID(5), lofiTrack("e")))
	for range 2 {
		r := quiet(t, tv.send(req))
		wantRemoved(t, r, jazz)
		wantTracks(t, r, []Track{lofiTrack("e")}, trackID(1), trackID(2), trackID(4))
		if r.Version != 3 {
			t.Errorf("version = %d, want 3", r.Version)
		}
	}
	tv.since = 3
	wantTracks(t, phone.sync(), []Track{lofiTrack("e")}, trackID(2), trackID(4))

	// Now it knows. A station can be played, and its songs saved, without having
	// it in the library.
	wantTracks(t, quiet(t, tv.sync(star(trackID(4), track("d")))), []Track{track("d")})
	// And with the station back.
	quiet(t, tv.sync(add(jazz, station("jazz")), star(trackID(2), track("b"))))
	if n := tv.count(`SELECT count(*) FROM starred_tracks WHERE removed_at IS NULL`); n != 4 {
		t.Errorf("%d songs, want 4", n)
	}
}

// The same for a song that both knew was removed before: a repeat must not take
// the old marker as a sign that the library was full.
func TestRepeatedStarForStationRemovedElsewhere(t *testing.T) {
	phone, tv := twoWithStation(t)
	quiet(t, phone.sync(unstar(trackID(1))))
	tv.sync()
	quiet(t, phone.sync(remove(jazz)))

	tv.batch++
	req := tv.request(star(trackID(1), track("a")))
	for range 2 {
		wantTracks(t, quiet(t, tv.send(req)), nil, trackID(1), trackID(2))
	}
}

// Changing the station does not bring it back, and so not its songs either.
// Adding it does.
func TestStarWithChangeToRemovedStation(t *testing.T) {
	phone, tv := twoWithStation(t)
	quiet(t, phone.sync(remove(jazz)))
	since := tv.since
	r := quiet(t, tv.sync(edit(jazz, "name", "jazz", "blues"), star(trackID(4), track("d"))))
	wantRemoved(t, r, jazz)
	wantTracks(t, r, nil, trackID(1), trackID(2), trackID(4))

	tv.since = since
	r = quiet(t, tv.sync(add(jazz, station("blues")), star(trackID(4), track("d"))))
	only(t, r)
	wantTracks(t, r, []Track{track("d")}, trackID(1), trackID(2))
}

// Both devices saved the song before they knew of each other.
func TestStarOnBoth(t *testing.T) {
	bare := track("a")
	bare.Artist, bare.CoverURL = "", ""
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv := f.device(user), f.device(user)
	quiet(t, phone.sync(star(song, bare)))

	other := track("b")
	c := star(song, other)
	c["starred_at"] = added.Add(time.Hour)
	r := quiet(t, tv.sync(c))
	want := bare // the account's copy, with what it lacked
	want.Artist, want.CoverURL = other.Artist, other.CoverURL
	wantTracks(t, r, []Track{want})
	if !r.Tracks[0].StarredAt.Equal(added) {
		t.Errorf("starred_at = %s, want the account's", r.Tracks[0].StarredAt)
	}
	wantTracks(t, phone.sync(), []Track{want})
	if n := f.count(`SELECT count(*) FROM starred_tracks`); n != 1 {
		t.Errorf("%d rows for one song", n)
	}
}

func TestUnstar(t *testing.T) {
	phone, tv := twoWithSong(t, track("a"))
	quiet(t, phone.sync(editTrack(song, obj{"title": "A"}))) // the TV does not know, and removes it anyway
	wantTracks(t, quiet(t, tv.sync(unstar(song))), nil, song)
	r := phone.sync()
	wantTracks(t, r, nil, song)

	version := r.Version
	if r = quiet(t, phone.sync(unstar(song), unstar(trackID(9)))); r.Version != version {
		t.Error("removing nothing raised the version")
	}
	wantTracks(t, r, nil, song, trackID(9)) // also one the account never had
	if n := phone.count(`SELECT count(*) FROM starred_tracks WHERE station_id IS NULL AND title || raw_title || artist || cover_url = ''`); n != 1 {
		t.Error("the marker keeps details of the removed song")
	}
}

func TestStarAgain(t *testing.T) {
	phone, tv := twoWithSong(t, track("a"))
	quiet(t, phone.sync(unstar(song)))
	again := star(song, track("b"))
	again["starred_at"] = added.Add(time.Hour)

	r := quiet(t, tv.sync(again)) // even without knowing it was removed
	wantTracks(t, r, []Track{track("b")})
	if !r.Tracks[0].StarredAt.Equal(added.Add(time.Hour)) {
		t.Errorf("starred_at = %s, want the new one", r.Tracks[0].StarredAt)
	}
	wantTracks(t, phone.sync(), []Track{track("b")})

	// Off and on in one go, even if the song changed elsewhere.
	quiet(t, tv.sync(editTrack(song, obj{"title": "B"})))
	quiet(t, phone.sync(unstar(song), star(song, track("c"))))
	wantTracks(t, tv.sync(), []Track{track("c")})
}

// A corrected title can make two songs of a station the same. The one that
// already had the title stays.
func TestSameTitleTwice(t *testing.T) {
	a, b := trackID(1), trackID(2)
	titled := func(s Track, title string) Track { s.Title = title; return s }
	clean, other := titled(track("a"), "Take Five"), titled(track("b"), " take FIVE ")
	fromLofi := other
	fromLofi.StationID = lofi
	renamed := titled(clean, "Blue Rondo")
	for name, c := range map[string]struct {
		before, changes []any
		want            []Track
		removed         []string
	}{
		"saved":             {[]any{star(a, clean)}, []any{star(b, other)}, []Track{clean}, []string{b}},
		"in one batch":      {nil, []any{star(a, clean), star(b, other)}, []Track{clean}, []string{b}},
		"corrected":         {[]any{star(a, clean), star(b, track("b"))}, []any{editTrack(b, obj{"title": "TAKE FIVE"})}, []Track{clean}, []string{b}},
		"saved, corrected":  {[]any{star(a, clean)}, []any{star(b, track("b")), editTrack(b, obj{"title": "take five"})}, []Track{clean}, []string{b}},
		"other station":     {[]any{star(a, clean)}, []any{star(b, fromLofi)}, []Track{clean, fromLofi}, nil},
		"first one removed": {[]any{star(a, clean)}, []any{unstar(a), star(b, other)}, []Track{other}, []string{a}},
		"first one renamed": {[]any{star(a, clean)}, []any{editTrack(a, obj{"title": "Blue Rondo"}), star(b, other)}, []Track{renamed, other}, nil},
		"station removed":   {[]any{add(jazz, station("jazz")), star(a, clean)}, []any{remove(jazz), star(b, other)}, []Track{other}, []string{a}},
		"swapped": {[]any{star(a, clean), star(b, titled(track("b"), "Blue Rondo"))},
			[]any{editTrack(a, obj{"title": "Blue Rondo"}), editTrack(b, obj{"title": "Take Five"})},
			[]Track{renamed, titled(track("b"), "Take Five")}, nil},
		"renamed after": {[]any{star(a, clean)}, []any{star(b, other), editTrack(a, obj{"title": "Blue Rondo"})}, []Track{renamed, other}, nil},
		"removed after": {[]any{star(a, clean)}, []any{star(b, other), unstar(a)}, []Track{other}, []string{a}},
		"both in batch": {[]any{star(b, other)}, []any{star(a, clean), editTrack(b, obj{"artist": "x"})}, []Track{other}, []string{a}},
		"its own title": {[]any{star(a, clean)}, []any{editTrack(a, obj{"title": "take five"})}, []Track{titled(clean, "take five")}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			user := f.user("alice@example.com")
			phone, tv := f.device(user), f.device(user)
			quiet(t, f.device(f.user("bob@example.com")).sync(star(trackID(3), clean)))
			quiet(t, phone.sync(c.before...))
			tv.since = phone.since
			if c.before != nil { // the TV only knows what was there before
				phone.sync()
			}
			tv.batch++
			req := tv.request(c.changes...)
			for range 2 { // a repeat gets the same answer
				r := quiet(t, tv.send(req))
				if !slices.Equal(r.RemovedTracks, c.removed) {
					t.Errorf("removed tracks = %v, want %v", r.RemovedTracks, c.removed)
				}
				wantTracks(t, f.device(user).sync(), c.want)
			}
		})
	}
}

// The device that sent the second song learns that it is gone, and gets the
// other one if it did not have it.
func TestSameTitleOnTwoDevices(t *testing.T) {
	f := setup(t)
	user := f.user("alice@example.com")
	phone, tv := f.device(user), f.device(user)
	first, second := track("a"), track("b")
	first.Title, second.Title = "Take Five", "Take Five"
	quiet(t, phone.sync(star(trackID(1), first)))
	tv.batch++
	req := tv.request(star(trackID(2), second))
	for range 2 {
		wantTracks(t, quiet(t, tv.send(req)), []Track{first}, trackID(2))
	}
}

func TestEditTrack(t *testing.T) {
	bare := track("a")
	bare.Artist, bare.CoverURL = "", ""
	phone, tv := twoWithSong(t, bare)

	r := quiet(t, phone.sync(editTrack(song, obj{"title": "Clean", "artist": "Nina", "station_id": trackID(7), "raw_title": "x"})))
	want := bare // the station and raw title never change
	want.Title, want.Artist = "Clean", "Nina"
	wantTracks(t, r, []Track{want})

	// The TV found another artist. The account's stays, and the TV is told so
	// although it already has that version.
	tv.sync()
	want.CoverURL = "https://img.test/tv"
	wantTracks(t, quiet(t, tv.sync(editTrack(song, obj{"artist": "Someone", "cover_url": want.CoverURL}))), []Track{want})
	r = quiet(t, tv.sync(editTrack(song, obj{"artist": "Someone"})))
	wantTracks(t, r, []Track{want})
	if r.Version != 3 {
		t.Errorf("version = %d: an edit without effect must not raise it", r.Version)
	}

	// An edit never brings a removed song back.
	quiet(t, phone.sync(unstar(song)))
	wantTracks(t, quiet(t, tv.sync(editTrack(song, obj{"title": "Late"}))), nil, song)
	wantTracks(t, quiet(t, tv.sync(editTrack(song, obj{"title": "Later"}))), nil, song)
	wantTracks(t, quiet(t, tv.sync(editTrack(trackID(9), obj{"title": "Unknown"}))), nil, trackID(9))
}

func TestTrackRefusals(t *testing.T) {
	f := setup(t)
	d := f.device(f.user("alice@example.com"))
	with := func(change func(*Track)) obj {
		s := track("a")
		change(&s)
		return star(song, s)
	}
	at := func(when any) obj {
		c := star(song, track("a"))
		c["starred_at"] = when
		return c
	}
	bad := []obj{
		{"op": "star", "id": song, "starred_at": added},
		{"op": "star", "id": "nonsense", "track": track("a"), "starred_at": added},
		{"op": "star", "id": song, "track": "text", "starred_at": added},
		with(func(s *Track) { s.StationID = "" }),
		with(func(s *Track) { s.StationID = "nonsense" }),
		with(func(s *Track) { s.Title = " " }),
		with(func(s *Track) { s.Title = "a\x00b" }),
		with(func(s *Track) { s.RawTitle = "\x00" }),
		with(func(s *Track) { s.Artist = "\x00" }),
		with(func(s *Track) { s.CoverURL = "\x00" }),
		with(func(s *Track) { s.CoverURL = "data:image/png;base64," + strings.Repeat("A", maxTrackSize) }),
		at(nil), at("1969-12-31T23:59:59Z"), at("2100-01-01T00:00:00Z"), at("9999-12-31T23:59:59-14:00"),
		{"op": "edit_track", "id": song},
		editTrack(song, obj{}),
		editTrack(song, obj{"raw_title": "x"}),
		editTrack(song, obj{"title": " "}),
		editTrack(song, obj{"title": "a\x00b"}),
		editTrack(song, obj{"artist": strings.Repeat("A", maxTrackSize+1)}),
		{"op": "Star", "id": song, "track": track("a"), "starred_at": added},
	}
	var changes []any
	for _, c := range bad {
		changes = append(changes, c)
	}
	// Good changes around them still count.
	r := d.sync(slices.Concat([]any{star(trackID(2), track("b"))}, changes, []any{add(jazz, station("jazz"))})...)
	if len(r.Refused) != len(bad) || len(r.Tracks) != 1 || len(r.Stations) != 1 {
		t.Errorf("refused %d of %d: %+v", len(r.Refused), len(bad), r)
	}
	for i, refusal := range r.Refused {
		if refusal.Index != i+1 || refusal.Reason != ReasonInvalid {
			t.Errorf("refusal %d = %+v", i, refusal)
		}
	}
}

func TestTrackSize(t *testing.T) {
	f := setup(t)
	d := f.device(f.user("alice@example.com"))
	s := Track{StationID: jazz, Title: "é"} // counted in bytes
	s.CoverURL = strings.Repeat("a", maxTrackSize-2)
	quiet(t, d.sync(star(song, s)))
	s.CoverURL += "a"
	if r := d.sync(star(trackID(2), s)); len(r.Refused) != 1 {
		t.Errorf("too large, and not refused: %+v", r)
	}
	// Each part is small enough, but not together with what is stored.
	if r := d.sync(editTrack(song, obj{"title": "longer"})); len(r.Refused) != 1 || r.Tracks[0].Track.Title != "é" {
		t.Errorf("an edit that makes it too large: %+v", r)
	}
}

func TestTracksFull(t *testing.T) {
	f := setup(t)
	user := f.user("alice@example.com")
	d := f.device(user)
	fill := func(from, to int, removed bool) {
		f.exec(`INSERT INTO starred_tracks (user_id, track_id, station_id, title, raw_title, artist, cover_url, starred_at, version, removed_at)
			SELECT $1, ('00000000-0000-5000-8000-' || lpad(n::text, 12, '0'))::uuid, CASE WHEN NOT $4 THEN gen_random_uuid() END,
				'x', '', '', '', now(), 1, CASE WHEN $4 THEN now() END FROM generate_series($2::int, $3::int) n`, user, from, to, removed)
	}
	fill(1, maxTracks-1, false)
	f.exec(`UPDATE users SET sync_version = 1`)
	d.sync()

	last, extra := trackID(maxTracks), trackID(maxTracks+1)
	req := func(changes ...any) Request { d.batch++; return d.request(changes...) }
	r := req(star(last, track("last")), star(extra, track("extra")), star(song, track("again")))
	for range 2 { // the answer to a repeat is the same
		res := d.send(r)
		if want := []Refusal{{1, extra, "star", ReasonLibraryFull}}; !reflect.DeepEqual(res.Refused, want) {
			t.Errorf("refused = %+v, want %+v", res.Refused, want)
		}
	}
	// The same for a song that was removed before.
	f.exec(`INSERT INTO starred_tracks VALUES (1, now(), now(), $1, $2, NULL, '', '', '', '')`, user, trackID(maxTrackRows))
	d.sync()
	r = req(star(trackID(maxTrackRows), track("removed")))
	for range 2 {
		res := d.send(r)
		if len(res.Refused) != 1 {
			t.Errorf("refused = %+v", res.Refused)
		}
		wantTracks(t, res, nil) // the device keeps the song
	}
	quiet(t, d.sync(add(jazz, station("jazz")))) // stations have their own limit
	quiet(t, d.sync(unstar(song), star(extra, track("extra"))))
}

func TestRepeatedTrackBatch(t *testing.T) {
	phone, tv := twoWithSong(t, track("a"))
	phone.batch++
	req := phone.request(star(trackID(2), track("b")), unstar(song))
	first := phone.send(req) // and the answer is lost
	tv.sync()
	quiet(t, tv.sync(unstar(trackID(2)), star(song, track("c"))))
	again := quiet(t, phone.send(req))
	if first.Version != 2 || again.Version != 3 {
		t.Errorf("versions %d and %d: the repeat was applied", first.Version, again.Version)
	}
	wantTracks(t, again, []Track{track("c")}, trackID(2))
}

func TestTracksAreSeparate(t *testing.T) {
	f := setup(t)
	alice, bob := f.device(f.user("alice@example.com")), f.device(f.user("bob@example.com"))
	quiet(t, alice.sync(star(song, track("a"))))

	wantTracks(t, bob.sync(), nil)
	wantTracks(t, quiet(t, bob.sync(editTrack(song, obj{"title": "Hacked"}), unstar(song))), nil, song)
	quiet(t, bob.sync(star(song, track("b")))) // the same song, in his own list
	quiet(t, bob.sync(unstar(song)))

	alice.since = 0
	wantTracks(t, alice.sync(), []Track{track("a")})
	f.exec(`DELETE FROM users WHERE id = $1`, alice.user)
	if n := f.count(`SELECT count(*) FROM starred_tracks`); n != 1 { // Bob's marker
		t.Errorf("%d rows after deleting Alice, want only Bob's", n)
	}
}

func TestStarringAtOnce(t *testing.T) {
	f := setup(t)
	user := f.user("alice@example.com")
	var wg sync.WaitGroup
	for i := range 10 {
		d := f.device(user)
		wg.Go(func() {
			for j := range 5 {
				d.sync(star(song, track("same")), star(trackID(100*i+j+2), track("own")))
			}
		})
	}
	wg.Wait()
	if n := f.count(`SELECT count(*) FROM starred_tracks`); n != 51 {
		t.Errorf("%d songs, want 51", n)
	}
	if n, v := f.count(`SELECT count(DISTINCT version) FROM starred_tracks`), f.count(`SELECT sync_version FROM users`); n != 50 || v != 50 {
		t.Errorf("%d versions used, now at %d, want 50", n, v)
	}
}

// Devices that change songs at random, go offline and lose answers must end up
// with the same songs as the account.
func TestSongsConverge(t *testing.T) {
	f := setup(t)
	for seed := range uint64(15) {
		rng := rand.New(rand.NewPCG(seed, 1))
		user := f.user(fmt.Sprintf("u%d@example.com", seed))
		type phone struct {
			*device
			songs   map[string]Track
			queue   []obj
			pending *Request
		}
		do := func(p *phone, c obj) {
			switch id := c["id"].(string); c["op"] {
			case "star":
				p.songs[id] = c["track"].(Track)
			case "unstar":
				delete(p.songs, id)
			default:
				if s, ok := p.songs[id]; ok {
					s.Title = c["track"].(obj)["title"].(string)
					p.songs[id] = s
				}
			}
		}
		phones := make([]*phone, 3)
		for i := range phones {
			phones[i] = &phone{device: f.device(user), songs: map[string]Track{}}
		}
		exchange := func(p *phone, lose bool) {
			if p.pending == nil {
				p.batch++
				var changes []any
				for _, c := range p.queue {
					changes = append(changes, c)
				}
				req := p.request(changes...)
				p.pending, p.queue = &req, nil
			}
			r := p.send(*p.pending)
			if lose {
				return
			}
			quiet(t, r)
			p.pending, p.since = nil, r.Version
			for _, id := range r.RemovedTracks {
				delete(p.songs, id)
			}
			for _, e := range r.Tracks {
				p.songs[e.ID] = e.Track
			}
			for _, c := range p.queue { // what was done while waiting stays on top
				do(p, c)
			}
		}
		for range 150 {
			p, id, title := phones[rng.IntN(3)], trackID(rng.IntN(6)), fmt.Sprint(rng.IntN(8))
			_, has := p.songs[id]
			var c obj
			switch what := rng.IntN(6); {
			case what < 2:
				exchange(p, rng.IntN(3) == 0)
				continue
			case has && what < 4:
				c = unstar(id)
			case slices.ContainsFunc(slices.Collect(maps.Values(p.songs)), func(s Track) bool { return s.Title == title }):
				continue // the app does not save a song twice either
			case has:
				c = editTrack(id, obj{"title": title})
			default:
				c = star(id, track(title))
			}
			do(p, c)
			p.queue = append(p.queue, c)
		}
		for range 3 {
			for _, p := range phones {
				exchange(p, false)
			}
		}
		account, titles := map[string]Track{}, map[string]bool{}
		for _, e := range f.device(user).sync().Tracks {
			account[e.ID] = e.Track
			titles[e.Track.Title] = true
		}
		if len(titles) != len(account) {
			t.Errorf("seed %d: a song is there twice: %+v", seed, account)
		}
		for i, p := range phones {
			if !reflect.DeepEqual(p.songs, account) {
				t.Fatalf("seed %d: device %d has %+v, account %+v", seed, i, p.songs, account)
			}
		}
	}
}

// appPhone works out its changes like the app: from what it has, compared with
// what the account had. It takes whatever the server answers, except for what
// the user did since the request was sent. Removing a station removes its songs
// on the device too.
type appPhone struct {
	*device
	stations, knownStations map[string]string // names
	songs, knownSongs       map[string]Track
	sent                    *Request
	stationsThen            map[string]string // when it was sent
	songsThen               map[string]Track
}

// named is a station of which only the name differs.
func named(name string) Station {
	s := station("jazz")
	s.Name = name
	return s
}

func (p *appPhone) removeStation(id string) {
	delete(p.stations, id)
	maps.DeleteFunc(p.songs, func(_ string, s Track) bool { return s.StationID == id })
}

// signInAgain keeps the library, but forgets all about the account.
func (p *appPhone) signInAgain() {
	p.device = p.fixture.device(p.user)
	p.sent, p.knownStations, p.knownSongs = nil, map[string]string{}, map[string]Track{}
}

func (p *appPhone) changes() (changes []any) {
	for _, id := range slices.Sorted(maps.Keys(p.knownStations)) {
		if _, ok := p.stations[id]; !ok {
			changes = append(changes, remove(id))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.stations)) {
		name := p.stations[id]
		if known, ok := p.knownStations[id]; !ok {
			changes = append(changes, add(id, named(name)))
		} else if known != name {
			changes = append(changes, edit(id, "name", known, name))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.knownSongs)) {
		station := p.knownSongs[id].StationID
		_, have := p.stations[station]
		_, known := p.knownStations[station]
		if _, ok := p.songs[id]; !ok && (have || !known) { // the others go with their station
			changes = append(changes, unstar(id))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.songs)) {
		if _, ok := p.knownSongs[id]; !ok {
			changes = append(changes, star(id, p.songs[id]))
		}
	}
	return changes
}

func (p *appPhone) exchange(lose bool) {
	if p.sent == nil {
		p.batch++
		req := p.request(p.changes()...)
		p.sent, p.stationsThen, p.songsThen = &req, maps.Clone(p.stations), maps.Clone(p.songs)
	}
	r := p.send(*p.sent)
	if lose {
		return
	}
	if len(r.Refused) > 0 {
		p.t.Fatalf("refused %+v", r.Refused)
	}
	p.sent, p.since = nil, r.Version
	for _, e := range r.Stations {
		now, have := p.stations[e.ID]
		then, had := p.stationsThen[e.ID]
		if have == had && now == then {
			p.stations[e.ID] = e.Station.Name
		}
		p.knownStations[e.ID] = e.Station.Name
	}
	for _, id := range r.Removed {
		if _, had := p.stationsThen[id]; had { // or it was added again
			p.removeStation(id)
		}
		delete(p.knownStations, id)
	}
	for _, id := range r.RemovedTracks {
		if _, had := p.songsThen[id]; had {
			delete(p.songs, id)
		}
		delete(p.knownSongs, id)
	}
	for _, e := range r.Tracks {
		_, have := p.songs[e.ID]
		_, had := p.songsThen[e.ID]
		if have == had {
			p.songs[e.ID] = e.Track
		}
		p.knownSongs[e.ID] = e.Track
	}
}

// Whatever devices do to stations and songs, and even if they sign out and in
// again, they end up the same, and no song is left without its station.
func TestSongsFollowTheirStations(t *testing.T) {
	f := setup(t)
	kept := 0
	for seed := range uint64(15) {
		rng := rand.New(rand.NewPCG(seed, 2))
		user := f.user(fmt.Sprintf("u%d@example.com", seed))
		phones := make([]*appPhone, 3)
		for i := range phones {
			phones[i] = &appPhone{device: f.device(user), stations: map[string]string{}, knownStations: map[string]string{},
				songs: map[string]Track{}, knownSongs: map[string]Track{}}
		}
		for step := range 150 {
			p, n := phones[rng.IntN(3)], rng.IntN(3)
			id := stationID(n + 1)
			_, has := p.stations[id]
			switch what := rng.IntN(10); {
			case what < 3:
				p.exchange(rng.IntN(3) == 0)
			case rng.IntN(20) == 0:
				p.signInAgain()
			case !has:
				p.stations[id] = "jazz"
			case what == 3:
				p.removeStation(id)
			case what == 4:
				p.stations[id] = fmt.Sprint("name", step)
			default:
				song := trackID(10*n + rng.IntN(4))
				if _, saved := p.songs[song]; saved {
					delete(p.songs, song)
				} else {
					s := track(song) // always the same: this is not about corrected titles
					s.StationID = id
					p.songs[song] = s
				}
			}
		}
		for range 5 {
			for _, p := range phones {
				p.exchange(false)
			}
		}
		stations, songs := map[string]string{}, map[string]Track{}
		r := f.device(user).sync()
		for _, e := range r.Stations {
			stations[e.ID] = e.Station.Name
		}
		for _, e := range r.Tracks {
			songs[e.ID] = e.Track
			if _, ok := stations[e.Track.StationID]; !ok {
				t.Errorf("seed %d: song %s is left without its station", seed, e.ID)
			}
		}
		kept += len(songs)
		for i, p := range phones {
			if !maps.Equal(p.stations, stations) || !maps.Equal(p.songs, songs) {
				t.Fatalf("seed %d: device %d has %v and %v, account %v and %v", seed, i, p.stations, p.songs, stations, songs)
			}
		}
	}
	removed := f.count(`SELECT count(*) FROM starred_tracks WHERE removed_at IS NOT NULL`)
	if kept == 0 || removed == 0 {
		t.Errorf("%d songs kept and %d removed: the test checks nothing", kept, removed)
	}
}
