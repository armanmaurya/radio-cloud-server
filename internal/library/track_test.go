package library

import (
	"encoding/json"
	"fmt"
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
	// Removing the station leaves its songs.
	s := station("jazz")
	s.Name = "blues"
	quiet(t, phone.sync(remove(jazz, s, "V")))
	if n := f.count(`SELECT count(*) FROM starred_tracks WHERE removed_at IS NULL`); n != 2 {
		t.Errorf("%d songs left, want 2", n)
	}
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
	wantTracks(t, r, nil, song)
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

	// Off and on in one go.
	quiet(t, phone.sync(unstar(song), star(song, track("c"))))
	wantTracks(t, tv.sync(), []Track{track("c")})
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
	wantTracks(t, quiet(t, tv.sync(editTrack(trackID(9), obj{"title": "Unknown"}))), nil)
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
	r = req(star(trackID(maxTrackRows), track("removed")))
	for range 2 {
		if res := d.send(r); len(res.Refused) != 1 {
			t.Errorf("refused = %+v", res.Refused)
		}
	}
	quiet(t, d.sync(add(jazz, station("jazz")))) // stations have their own limit
	quiet(t, d.sync(unstar(song), star(extra, track("extra"))))
}

func TestRepeatedTrackBatch(t *testing.T) {
	phone, tv := twoWithSong(t, track("a"))
	phone.batch++
	req := phone.request(star(trackID(2), track("b")), unstar(song))
	first := phone.send(req) // and the answer is lost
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
	wantTracks(t, quiet(t, bob.sync(editTrack(song, obj{"title": "Hacked"}), unstar(song))), nil)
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
			queue   []any
			pending *Request
		}
		phones := make([]*phone, 3)
		for i := range phones {
			phones[i] = &phone{device: f.device(user), songs: map[string]Track{}}
		}
		exchange := func(p *phone, lose bool) {
			if p.pending == nil {
				p.batch++
				req := p.request(p.queue...)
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
				c := c.(obj)
				if c["op"] == "star" {
					p.songs[c["id"].(string)] = c["track"].(Track)
				} else {
					delete(p.songs, c["id"].(string))
				}
			}
		}
		for step := range 150 {
			p, id := phones[rng.IntN(3)], trackID(rng.IntN(6))
			switch _, has := p.songs[id]; {
			case rng.IntN(3) == 0:
				exchange(p, rng.IntN(3) == 0)
			case has:
				delete(p.songs, id)
				p.queue = append(p.queue, unstar(id))
			default:
				p.songs[id] = track(fmt.Sprint(step))
				p.queue = append(p.queue, star(id, p.songs[id]))
			}
		}
		for range 3 {
			for _, p := range phones {
				exchange(p, false)
			}
		}
		account := map[string]Track{}
		for _, e := range f.device(user).sync().Tracks {
			account[e.ID] = e.Track
		}
		for i, p := range phones {
			if !reflect.DeepEqual(p.songs, account) {
				t.Fatalf("seed %d: device %d has %+v, account %+v", seed, i, p.songs, account)
			}
		}
	}
}
