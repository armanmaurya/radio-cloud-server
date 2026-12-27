package library

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
)

var added = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func stationID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

var jazz = stationID(1)

type fixture struct {
	*Service
	t    *testing.T
	pool *pgxpool.Pool
}

func setup(t *testing.T) *fixture {
	pool := dbtest.Migrated(t)
	return &fixture{NewService(pool), t, pool}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) user(email string) (id string) {
	f.t.Helper()
	err := f.pool.QueryRow(f.t.Context(), `INSERT INTO users (email) VALUES ($1) RETURNING id::text`, email).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) count(query string) (n int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), query).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// device is a signed-in device that follows the protocol but keeps no library.
type device struct {
	*fixture
	user, session string
	since, batch  int64
}

func (f *fixture) device(user string) *device {
	f.t.Helper()
	d := &device{fixture: f, user: user}
	err := f.pool.QueryRow(f.t.Context(), `INSERT INTO sessions (user_id, token_hash, device_name, expires_at)
		VALUES ($1, sha256(gen_random_uuid()::text::bytea), 'Device', now() + interval '1 day')
		RETURNING id::text`, user).Scan(&d.session)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

type obj = map[string]any

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (d *device) request(changes ...any) Request {
	req := Request{Since: d.since, Batch: d.batch}
	for _, c := range changes {
		req.Changes = append(req.Changes, raw(c))
	}
	return req
}

func (d *device) send(req Request) Result {
	d.t.Helper()
	res, err := d.Sync(d.t.Context(), d.user, d.session, req)
	if err != nil {
		d.t.Fatal(err)
	}
	return res
}

func (d *device) sync(changes ...any) Result {
	d.t.Helper()
	d.batch++
	res := d.send(d.request(changes...))
	d.since = res.Version
	return res
}

func station(name string) Station {
	return Station{Name: name, Stream: Stream{URL: "https://radio.test/" + name, Codec: "MP3", Bitrate: 128},
		Tags: []string{"music"}, LanguageCodes: []string{"eng"}, Region: Region{CountryCode: "GB"}}
}

func add(id string, s Station) obj {
	return obj{"op": "add", "id": id, "station": s, "position": "V", "added_at": added}
}

func edit(id, field string, from, to any) obj {
	return obj{"op": "edit", "id": id, "fields": obj{field: obj{"from": from, "to": to}}}
}

func move(id, from, to string) obj { return obj{"op": "move", "id": id, "from": from, "to": to} }

// remove takes the station as the device knows it.
func remove(id string, s Station, position string) obj {
	return obj{"op": "remove", "id": id, "station": s, "position": position}
}

// quiet checks that nothing was refused or in conflict.
func quiet(t *testing.T, r Result) Result {
	t.Helper()
	if len(r.Refused)+len(r.Conflicts) > 0 {
		t.Fatalf("refused %+v, conflicts %+v", r.Refused, r.Conflicts)
	}
	return r
}

func only(t *testing.T, r Result) Entry {
	t.Helper()
	if len(r.Stations) != 1 {
		t.Fatalf("got %d stations, want 1: %+v", len(r.Stations), r)
	}
	return r.Stations[0]
}

func wantRemoved(t *testing.T, r Result, ids ...string) {
	t.Helper()
	if !slices.Equal(r.Removed, ids) {
		t.Errorf("removed = %v, want %v", r.Removed, ids)
	}
}

func wantConflict(t *testing.T, r Result, field string, account, device any) {
	t.Helper()
	if len(r.Conflicts) != 1 || !reflect.DeepEqual(r.Conflicts[0], Conflict{jazz, field, account, device}) {
		t.Errorf("conflicts = %+v, want %s: %v / %v", r.Conflicts, field, account, device)
	}
}

// twoDevices returns two devices that both know one station, "Jazz".
func twoDevices(t *testing.T) (phone, tv *device) {
	f := setup(t)
	user := f.user("a@example.com")
	phone, tv = f.device(user), f.device(user)
	quiet(t, phone.sync(add(jazz, station("Jazz"))))
	only(t, tv.sync())
	return phone, tv
}

func TestRoundTrip(t *testing.T) {
	f := setup(t)
	phone := f.device(f.user("a@example.com"))
	if r := phone.sync(); !r.Full || r.Version != 0 || r.Stations == nil || r.Removed == nil {
		t.Errorf("empty library = %+v", r)
	}

	lat, long := 51.5, -0.12
	s := Station{Name: "Jazz é", Stream: Stream{"https://a.test/x", "https://b.test/y", "AAC", 64},
		Homepage: "https://a.test", Favicon: "https://a.test/i.png", Tags: []string{"jazz", "smooth"},
		LanguageCodes: []string{"eng"}, Region: Region{"GB", "GB-ENG"}, GeoLat: &lat, GeoLong: &long, IsCustom: true}
	quiet(t, phone.sync(add(strings.ToUpper(jazz), s)))

	r := f.device(phone.user).sync()
	got := only(t, r)
	if got.ID != jazz || !reflect.DeepEqual(got.Station, s) || got.Position != "V" || !got.AddedAt.Equal(added) || !r.Full {
		t.Errorf("got %+v", got)
	}
	if r := phone.sync(); r.Full || len(r.Stations) != 0 || r.Version != 1 {
		t.Errorf("up to date device got %+v", r)
	}
}

func TestDifferentDetailsMerge(t *testing.T) {
	phone, tv := twoDevices(t)
	quiet(t, phone.sync(edit(jazz, "name", "Jazz", "Smooth"), move(jazz, "V", "k")))
	got := only(t, quiet(t, tv.sync(edit(jazz, "tags", []string{"music"}, []string{"jazz"}))))
	if got.Station.Name != "Smooth" || got.Station.Tags[0] != "jazz" || got.Position != "k" {
		t.Errorf("got %+v", got)
	}
}

func TestUserChoosesBetweenEdits(t *testing.T) {
	phone, tv := twoDevices(t)
	quiet(t, phone.sync(edit(jazz, "name", "Jazz", "Mine")))

	r := tv.sync(edit(jazz, "name", "Jazz", "Theirs"))
	wantConflict(t, r, "name", "Mine", "Theirs")
	if got := only(t, r); got.Station.Name != "Mine" {
		t.Errorf("account now has %q", got.Station.Name)
	}

	// The account changes again before the user answers: ask again.
	quiet(t, phone.sync(edit(jazz, "name", "Mine", "Newest")))
	wantConflict(t, tv.sync(edit(jazz, "name", "Mine", "Theirs")), "name", "Newest", "Theirs")
	if got := only(t, quiet(t, tv.sync(edit(jazz, "name", "Newest", "Theirs")))); got.Station.Name != "Theirs" {
		t.Errorf("the choice was not applied: %q", got.Station.Name)
	}

	// Both making the same change is not a conflict, and changes nothing.
	before := phone.sync().Version
	if r := quiet(t, phone.sync(edit(jazz, "name", "Old", "Theirs"), move(jazz, "a", "V"))); r.Version != before {
		t.Error("the version went up although nothing changed")
	}
}

func TestLaterChangeSettlesConflict(t *testing.T) {
	phone, tv := twoDevices(t)
	quiet(t, phone.sync(edit(jazz, "name", "Jazz", "B")))
	// Renamed twice while offline: one question, about the last name.
	wantConflict(t, tv.sync(edit(jazz, "name", "Jazz", "C"), edit(jazz, "name", "C", "D")), "name", "B", "D")
	quiet(t, tv.sync(edit(jazz, "name", "Jazz", "C"), edit(jazz, "name", "C", "B")))
	// Renamed and then removed: only the removal is left to ask about.
	wantConflict(t, tv.sync(edit(jazz, "name", "Jazz", "C"), remove(jazz, station("C"), "V")), "removed", false, true)
}

func TestStreamIsOneDetail(t *testing.T) {
	phone, tv := twoDevices(t)
	old := station("Jazz").Stream
	a, b := Stream{"https://a.test", "https://a.test/r", "AAC", 64}, Stream{"https://b.test", "https://b.test/r", "OGG", 96}
	quiet(t, phone.sync(edit(jazz, "stream", old, a)))
	r := tv.sync(edit(jazz, "stream", old, b))
	wantConflict(t, r, "stream", a, b)
	if got := only(t, r).Station.Stream; got != a {
		t.Errorf("stream = %+v", got)
	}
}

func TestMoveConflict(t *testing.T) {
	phone, tv := twoDevices(t)
	quiet(t, phone.sync(move(jazz, "V", "a")))
	r := tv.sync(move(jazz, "V", "z"))
	wantConflict(t, r, "position", "a", "z")
	if got := only(t, r); got.Position != "a" {
		t.Errorf("position = %q before the user chose", got.Position)
	}
	if got := only(t, quiet(t, tv.sync(move(jazz, "a", "z")))); got.Position != "z" {
		t.Errorf("position = %q after the user chose", got.Position)
	}
}

// The account's side has to come along even if the device saw it long ago.
func TestConflictIncludesAccountCopy(t *testing.T) {
	phone, _ := twoDevices(t)
	r := phone.sync(edit(jazz, "name", "Stale", "New"))
	wantConflict(t, r, "name", "Jazz", "New")
	if got := only(t, r); got.Station.Name != "Jazz" {
		t.Errorf("got %+v", got)
	}
}

func TestRemove(t *testing.T) {
	phone, tv := twoDevices(t)
	wantRemoved(t, quiet(t, phone.sync(remove(jazz, station("Jazz"), "V"))), jazz)
	wantRemoved(t, quiet(t, tv.sync(remove(jazz, station("Jazz"), "V"))), jazz) // both removed it

	var leftovers int
	err := tv.pool.QueryRow(t.Context(), `SELECT count(*) FROM stations
		WHERE name || url || codec || country_code || position <> '' OR tags <> '{}'`).Scan(&leftovers)
	if err != nil || leftovers != 0 {
		t.Errorf("%d removed stations still have details, error %v", leftovers, err)
	}

	// Adding back a station that the device knows was removed needs no question.
	quiet(t, tv.sync(add(jazz, station("Back"))))
	r := quiet(t, phone.sync())
	if got := only(t, r); got.Station.Name != "Back" {
		t.Errorf("got %+v", got)
	}
	wantRemoved(t, r)
}

func TestRemovedHereChangedThere(t *testing.T) {
	for name, changes := range map[string][]any{
		"edited": {edit(jazz, "name", "Jazz", "New")},
		"moved":  {move(jazz, "V", "k")},
	} {
		t.Run(name, func(t *testing.T) {
			phone, tv := twoDevices(t)
			quiet(t, phone.sync(changes...))
			r := tv.sync(remove(jazz, station("Jazz"), "V"))
			wantConflict(t, r, "removed", false, true)
			now := only(t, r) // still there

			// It changes again before the user confirms: ask again.
			quiet(t, phone.sync(edit(jazz, "homepage", "", "https://x.test")))
			r = tv.sync(remove(jazz, now.Station, now.Position))
			wantConflict(t, r, "removed", false, true)
			now = only(t, r)
			wantRemoved(t, quiet(t, tv.sync(remove(jazz, now.Station, now.Position))), jazz)
		})
	}
}

func TestChangedHereRemovedThere(t *testing.T) {
	for name, change := range map[string]any{
		"edited": edit(jazz, "name", "Jazz", "New"),
		"moved":  move(jazz, "V", "k"),
		"added":  add(jazz, station("Jazz")), // without knowing it was removed
	} {
		t.Run(name, func(t *testing.T) {
			phone, tv := twoDevices(t)
			quiet(t, phone.sync(remove(jazz, station("Jazz"), "V")))
			r := tv.sync(change)
			wantConflict(t, r, "removed", true, false)
			wantRemoved(t, r, jazz) // stays removed until the device settles it
			if len(r.Stations) != 0 {
				t.Errorf("got %+v", r.Stations)
			}
			if got := only(t, quiet(t, tv.sync(add(jazz, station("New"))))); got.Station.Name != "New" {
				t.Errorf("got %+v", got)
			}
		})
	}
	phone, _ := twoDevices(t)
	unknown := stationID(2)
	if r := phone.sync(move(unknown, "V", "k")); len(r.Conflicts) != 1 || !slices.Equal(r.Removed, []string{unknown}) {
		t.Errorf("moving an unknown station: %+v", r)
	}
}

func TestAddExisting(t *testing.T) {
	_, tv := twoDevices(t)
	if r := quiet(t, tv.sync(add(jazz, station("Jazz")))); r.Version != 1 {
		t.Error("adding an identical station changed it")
	}

	other := station("Jazz")
	other.Name, other.Favicon = "My Jazz", "https://new.test/i.png"
	c := add(jazz, other)
	c["position"] = "k"
	r := tv.sync(c)
	want := []Conflict{
		{jazz, "favicon", "", "https://new.test/i.png"},
		{jazz, "name", "Jazz", "My Jazz"},
		{jazz, "position", "V", "k"},
	}
	if !reflect.DeepEqual(r.Conflicts, want) || r.Version != 1 {
		t.Errorf("got %+v", r)
	}
}

func TestRepeatedBatch(t *testing.T) {
	phone, tv := twoDevices(t)
	two, three := stationID(2), stationID(3)
	quiet(t, tv.sync(edit(jazz, "homepage", "", "https://tv.test")))

	phone.batch++
	req := phone.request(move(jazz, "V", "k"), add(two, station("Two")), remove(two, station("Two"), "V"), add(three, station("Three")),
		edit(jazz, "homepage", "", "https://phone.test"))
	first := phone.send(req) // and the response gets lost
	wantConflict(t, first, "homepage", "https://tv.test", "https://phone.test")

	tv.sync()
	quiet(t, tv.sync(move(jazz, "k", "a"), add(two, station("Two again")), remove(three, station("Three"), "V")))
	again := phone.send(req)
	// Everything that no longer matches is reported, and nothing is written.
	var asked []string
	for _, c := range again.Conflicts {
		asked = append(asked, c.ID[len(c.ID)-1:]+" "+c.Field)
	}
	if want := []string{"1 homepage", "1 position", "2 removed", "3 removed"}; !slices.Equal(asked, want) {
		t.Errorf("conflicts = %v, want %v", asked, want)
	}
	wantRemoved(t, again, three)
	if len(again.Refused) != 0 || len(again.Stations) != 2 {
		t.Fatalf("got %+v", again)
	}
	for _, s := range again.Stations {
		if s.ID == jazz && s.Position != "a" || s.ID == two && s.Station.Name != "Two again" {
			t.Errorf("the repeat undid a newer change: %+v", s)
		}
	}
	if v := tv.sync().Version; again.Version != v || v != first.Version+1 {
		t.Errorf("versions: first %d, again %d, now %d", first.Version, again.Version, v)
	}
}

// Resending a batch must not undo what another device did after seeing it, even
// when the account is back to the value that the batch was based on.
func TestRepeatDoesNotRedo(t *testing.T) {
	phone, tv := twoDevices(t)
	phone.batch++
	req := phone.request(edit(jazz, "name", "Jazz", "New"))
	quiet(t, phone.send(req)) // the response gets lost
	only(t, tv.sync())
	quiet(t, tv.sync(edit(jazz, "name", "New", "Jazz")))
	if got := only(t, quiet(t, phone.send(req))); got.Station.Name != "Jazz" {
		t.Errorf("the repeat was applied again: %q", got.Station.Name)
	}
}

func TestRefusals(t *testing.T) {
	phone, _ := twoDevices(t)
	with := func(change func(*Station)) obj {
		s := station("X")
		change(&s)
		return add(stationID(9), s)
	}
	badPosition := add(stationID(9), station("X"))
	badPosition["position"] = "V0"
	bad := []any{
		"nonsense",
		obj{"op": "add", "id": 5},
		obj{"op": "explode", "id": jazz},
		remove("not-an-id", station("X"), "V"),
		obj{"op": "remove", "id": jazz},
		obj{"op": "add", "id": stationID(9)},
		badPosition,
		with(func(s *Station) { s.Name = "  " }),
		with(func(s *Station) { s.Stream.URL = "" }),
		with(func(s *Station) { s.Stream.Bitrate = -1 }),
		with(func(s *Station) { s.Homepage = "a\x00b" }),
		with(func(s *Station) { s.Tags = []string{strings.Repeat("a", maxStationSize)} }),
		with(func(s *Station) { s.Tags = make([]string, maxStationSize) }),
		move(jazz, "V", ""), move(jazz, "", "V"), move(jazz, "V", "a-b"), move(jazz, "V", strings.Repeat("a", 101)),
		obj{"op": "edit", "id": jazz},
		edit(jazz, "is_custom", false, true),
		edit(jazz, "name", "Jazz", ""),
		edit(jazz, "name", "Jazz", 5),
		edit(jazz, "stream", station("Jazz").Stream, obj{"url": "https://x.test", "bitrate": 1e12}),
		obj{"op": "edit", "id": jazz, "fields": obj{"name": obj{"to": "No from"}}},
	}
	r := phone.sync(append(bad, edit(jazz, "name", "Jazz", "Fine"))...)
	if len(r.Refused) != len(bad) {
		t.Errorf("%d refused, want %d", len(r.Refused), len(bad))
	}
	for i, refusal := range r.Refused {
		if refusal.Index != i || refusal.Reason != ReasonInvalid {
			t.Errorf("refusal %d = %+v", i, refusal)
		}
	}
	if got := only(t, r); got.Station.Name != "Fine" { // the good change still went through
		t.Errorf("got %+v", got)
	}
}

// JSON cannot hold every date Postgres can, so one bad date would break every
// later answer to the account.
func TestAddedAt(t *testing.T) {
	phone, _ := twoDevices(t)
	addedAt := func(date string) obj {
		c := add(stationID(9), station("X"))
		c["added_at"] = date
		return c
	}
	bad := []any{
		addedAt("0000-01-01T00:00:00+23:00"), addedAt("1969-12-31T23:59:59Z"),
		addedAt("2100-01-01T00:00:00Z"), addedAt("9999-12-31T23:59:59-23:00"),
	}
	r := phone.sync(append(bad, addedAt("1970-01-01T00:00:00Z"))...) // the app sends this when it has no date
	if len(r.Refused) != len(bad) {
		t.Errorf("refused = %+v, want the first %d", r.Refused, len(bad))
	}
	if _, err := json.Marshal(r); err != nil {
		t.Error(err)
	}
	if got := only(t, r); got.ID != stationID(9) {
		t.Errorf("got %+v", got)
	}
}

func TestStationSize(t *testing.T) {
	s := station("Jazz")
	s.Favicon = "https://radio.test/" + strings.Repeat("a", 15_000)
	if !s.valid() {
		t.Error("a long logo link was refused")
	}
	s.Favicon = "data:image/png;base64," + strings.Repeat("A", 20_000)
	if s.valid() {
		t.Error("a large image was accepted as a logo link")
	}
}

func TestLibraryFull(t *testing.T) {
	phone, _ := twoDevices(t)
	fill := func(from, to int, removed bool) {
		phone.exec(`INSERT INTO stations SELECT user_id, ('00000000-0000-4000-9000-' || lpad(n::text, 12, '0'))::uuid,
			name, url, url_resolved, codec, bitrate, homepage, favicon, tags, language_codes, country_code, subdivision,
			geo_lat, geo_long, is_custom, position, added_at, version, CASE WHEN $4 THEN now() END
			FROM stations, generate_series($2::int, $3::int) n WHERE station_id = $1`, jazz, from, to, removed)
	}
	wantFull := func(r Result) {
		t.Helper()
		if len(r.Refused) != 1 || r.Refused[0].Reason != ReasonLibraryFull {
			t.Errorf("refused = %+v", r.Refused)
		}
	}
	fill(2, maxStations, false)
	phone.batch++
	req := phone.request(add(stationID(2), station("Two")))
	wantFull(phone.send(req))
	wantFull(phone.send(req)) // the same answer when repeated
	quiet(t, phone.sync(remove(jazz, station("Jazz"), "V"), add(stationID(2), station("Two"))))

}

// Markers of removed stations and songs must not fill up an account for good.
// The oldest make room for new ones.
func TestOldestMarkersMakeRoom(t *testing.T) {
	f := setup(t)
	user, other := f.user("alice@example.com"), f.user("bob@example.com")
	fill := func(user string, version, stations, songs int) {
		f.exec(`INSERT INTO stations SELECT $1, gen_random_uuid(), '', '', '', '', 0, '', '', '{}', '{}', '', '',
			NULL, NULL, false, '', now(), $2, now() FROM generate_series(1, $3::int)`, user, version, stations)
		f.exec(`INSERT INTO starred_tracks SELECT $2, now(), now(), $1, gen_random_uuid(), NULL, '', '', '', ''
			FROM generate_series(1, $3::int)`, user, version, songs)
	}
	fill(user, 1, 2, 2) // the oldest
	fill(user, 2, maxRows-2-1, maxTrackRows-2-1)
	fill(other, 0, 5, 5) // older still, but another user's
	f.exec(`UPDATE users SET sync_version = 2 WHERE id = $1`, user)
	d := f.device(user)
	d.since = 2
	quiet(t, d.sync(add(jazz, station("Jazz")), star(song, track("a")))) // the last free row
	quiet(t, d.sync(remove(jazz, station("Jazz"), "V"), unstar(song)))

	count := func(what string, want int, query string) {
		t.Helper()
		if n := f.count(query); n != want {
			t.Errorf("%s: %d, want %d", what, n, want)
		}
	}
	for i := 2; i <= 4; i++ { // one more each time than the oldest version has room for
		r := quiet(t, d.sync(add(stationID(i), station("New")), star(trackID(i), track("new"))))
		if len(r.Stations) != 1 || len(r.Tracks) != 1 {
			t.Fatalf("not added: %+v", r)
		}
		old := max(0, 3-i)
		count("oldest stations", old, `SELECT count(*) FROM stations WHERE version = 1`)
		count("oldest songs", old, `SELECT count(*) FROM starred_tracks WHERE version = 1`)
	}
	count("stations", maxRows+5, `SELECT count(*) FROM stations`)
	count("songs", maxTrackRows+5, `SELECT count(*) FROM starred_tracks`)
	count("live ones", 6, `SELECT (SELECT count(*) FROM stations WHERE removed_at IS NULL)
		+ (SELECT count(*) FROM starred_tracks WHERE removed_at IS NULL)`)
	count("the newest markers", 2, `SELECT (SELECT count(*) FROM stations WHERE version = 4 AND removed_at IS NOT NULL)
		+ (SELECT count(*) FROM starred_tracks WHERE version = 4 AND removed_at IS NOT NULL)`)

	quiet(t, d.sync(add(jazz, station("Jazz")), star(song, track("a")))) // bringing one back needs no room
	count("stations after that", maxRows+5, `SELECT count(*) FROM stations`)
}

// Answers are held in memory until the device has read them, so only a few may
// be large at the same time.
func TestLargeAnswersTakeTurns(t *testing.T) {
	f := setup(t)
	large, small := f.device(f.user("large@example.com")), f.device(f.user("small@example.com"))
	f.exec(`INSERT INTO stations SELECT $1, gen_random_uuid(), 'n', 'u', '', '', 1, repeat('a', 16000), '', '{}', '{}', '', '',
		NULL, NULL, false, 'V', now(), 1, NULL FROM generate_series(1, 150)`, large.user)
	f.exec(`UPDATE users SET sync_version = 1 WHERE id = $1`, large.user)

	var open []Result
	for range maxLarge {
		open = append(open, large.send(Request{}))
	}
	req := Request{Batch: 1, Changes: []json.RawMessage{raw(star(song, track("a")))}}
	if _, err := f.Sync(t.Context(), large.user, large.session, req); !errors.Is(err, ErrBusy) {
		t.Fatalf("one too many: %v", err)
	}
	quiet(t, small.sync(add(jazz, station("jazz")))) // others do not notice

	open[0].Done()
	open[0].Done() // twice is harmless
	res := large.send(req)
	if len(res.Tracks) != 1 || res.Version != 2 {
		t.Errorf("the refused batch was not applied when sent again: version %d", res.Version)
	}
	if _, err := f.Sync(t.Context(), large.user, large.session, Request{}); !errors.Is(err, ErrBusy) {
		t.Errorf("one too many again: %v", err)
	}
	res.Done()
	for _, r := range open[1:] {
		r.Done()
	}
	// A sync that takes a place and then fails gives it back.
	f.exec(`ALTER TABLE starred_tracks RENAME TO gone`)
	if _, err := f.Sync(t.Context(), large.user, large.session, Request{}); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("without the songs table: %v", err)
	}
	if n := len(f.large); n != 0 {
		t.Errorf("%d places still taken", n)
	}
}

func TestRequestRules(t *testing.T) {
	phone, tv := twoDevices(t)
	for _, req := range []Request{
		{Since: -1},
		{Changes: phone.request(remove(jazz, station("Jazz"), "V")).Changes}, // no batch number
		{Batch: 2, Changes: slices.Repeat(phone.request(remove(jazz, station("Jazz"), "V")).Changes, maxChanges+1)},
	} {
		if _, err := phone.Sync(t.Context(), phone.user, phone.session, req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("error = %v", err)
		}
	}
	if r := phone.send(Request{Since: 99}); !r.Full || len(r.Stations) != 1 { // restored database
		t.Errorf("got %+v", r)
	}

	stranger := phone.fixture.device(phone.fixture.user("b@example.com"))
	if _, err := phone.Sync(t.Context(), stranger.user, phone.session, Request{}); !errors.Is(err, ErrSignedOut) {
		t.Errorf("someone else's session: error = %v", err)
	}
	quiet(t, stranger.sync(add(jazz, station("Own copy"))))
	if r := quiet(t, stranger.sync(remove(jazz, station("Own copy"), "V"))); r.Version != 2 {
		t.Errorf("got %+v", r)
	}
	if r := tv.sync(); len(r.Stations)+len(r.Removed) != 0 {
		t.Errorf("one user's changes reached another: %+v", r)
	}

	phone.exec(`DELETE FROM users WHERE id = $1`, phone.user)
	if _, err := phone.Sync(t.Context(), phone.user, phone.session, Request{}); !errors.Is(err, ErrSignedOut) {
		t.Errorf("deleted account: error = %v", err)
	}
	var left int
	if err := phone.pool.QueryRow(t.Context(), `SELECT count(*) FROM stations WHERE user_id = $1`, phone.user).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d stations left, error %v", left, err)
	}
}

func TestDevicesSyncingAtOnce(t *testing.T) {
	f := setup(t)
	user := f.user("a@example.com")
	const devices, each = 8, 5
	var wg sync.WaitGroup
	for i := range devices {
		d := f.device(user)
		wg.Go(func() {
			for n := range each {
				d.batch++
				res, err := d.Sync(t.Context(), d.user, d.session, d.request(add(stationID(i*each+n), station("S"))))
				if err != nil {
					t.Error(err)
					return
				}
				d.since = res.Version
			}
		})
	}
	wg.Wait()
	if r := f.device(user).sync(); r.Version != devices*each || len(r.Stations) != devices*each {
		t.Errorf("version %d with %d stations, want %d", r.Version, len(r.Stations), devices*each)
	}
}

// replica is a device as the app should build it: it keeps a library, works
// offline and resends batches whose response was lost.
type replica struct {
	*device
	library map[string]Entry
	pending []obj
	sent    *Request
}

// local applies a change to the device's own copy.
func (r *replica) local(c obj) {
	id := c["id"].(string)
	e, ok := r.library[id]
	switch c["op"] {
	case "add":
		r.library[id] = Entry{id, c["station"].(Station), c["position"].(string), added}
	case "remove":
		delete(r.library, id)
	case "move":
		if ok {
			e.Position = c["to"].(string)
			r.library[id] = e
		}
	case "edit":
		if ok {
			for name, v := range c["fields"].(obj) {
				fields[name].set(&e.Station, v.(obj)["to"])
			}
			r.library[id] = e
		}
	}
}

func (r *replica) act(rng *rand.Rand) {
	id := stationID(rng.IntN(6))
	e, ok := r.library[id]
	position := string(rune('a' + rng.IntN(26)))
	word := fmt.Sprintf("n%d", rng.IntN(1000))
	var c obj
	switch op := rng.IntN(6); {
	case !ok:
		c = add(id, station(word))
		c["position"] = position
	case op == 0:
		c = remove(id, e.Station, e.Position)
	case op == 1:
		c = move(id, e.Position, position)
	case op == 2:
		c = edit(id, "homepage", e.Station.Homepage, word)
	case op == 3:
		c = edit(id, "tags", e.Station.Tags, []string{word})
	default:
		c = edit(id, "name", e.Station.Name, word)
	}
	r.local(c)
	r.pending = append(r.pending, c)
}

func (r *replica) exchange(rng *rand.Rand, lose bool) {
	if r.sent == nil {
		r.batch++
		changes := make([]any, len(r.pending))
		for i, c := range r.pending {
			changes[i] = c
		}
		req := r.request(changes...)
		r.sent, r.pending = &req, nil
	}
	res := r.send(*r.sent)
	if lose {
		return
	}
	r.sent, r.since = nil, res.Version
	if len(res.Refused) > 0 {
		r.t.Fatalf("refused: %+v", res.Refused)
	}
	mine := maps.Clone(r.library)
	for _, e := range res.Stations {
		r.library[e.ID] = e
	}
	for _, id := range res.Removed {
		delete(r.library, id)
	}
	for _, c := range r.pending { // made since the batch was sent
		r.local(c)
	}
	for _, c := range res.Conflicts {
		if rng.IntN(2) == 0 { // the user keeps the account's side
			continue
		}
		var choice obj
		switch {
		case c.Field == fieldPosition:
			choice = move(c.ID, c.Account.(string), c.Device.(string))
		case c.Field == fieldRemoved && c.Device == true:
			e, ok := r.library[c.ID]
			if !ok {
				continue
			}
			choice = remove(c.ID, e.Station, e.Position)
		case c.Field == fieldRemoved:
			e, ok := mine[c.ID]
			if !ok {
				continue
			}
			choice = add(c.ID, e.Station)
			choice["position"] = e.Position
		default:
			choice = edit(c.ID, c.Field, c.Account, c.Device)
		}
		r.local(choice)
		r.pending = append(r.pending, choice)
	}
}

// TestDevicesConverge has three devices make random changes, go offline and
// lose responses, then checks that they all end up with the account's library.
func TestDevicesConverge(t *testing.T) {
	pool := dbtest.Migrated(t)
	for seed := range uint64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			converge(&fixture{NewService(pool), t, pool}, seed)
		})
	}
}

func converge(f *fixture, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 0))
	user := f.user(fmt.Sprintf("u%d@example.com", seed))
	var devices []*replica
	for range 3 {
		devices = append(devices, &replica{device: f.device(user), library: map[string]Entry{}})
	}
	for range 60 {
		d := devices[rng.IntN(3)]
		if rng.IntN(3) > 0 {
			d.act(rng)
		} else {
			d.exchange(rng, rng.IntN(3) == 0)
		}
	}

	// Everyone goes online until a whole round passes with nothing to send.
	for round, idle := 0, false; !idle; round++ {
		if round == 100 {
			f.t.Fatal("the devices never settle")
		}
		idle = true
		for _, d := range devices {
			before := d.since
			busy := len(d.pending) > 0 || d.sent != nil
			d.exchange(rng, false)
			if busy || len(d.pending) > 0 || d.since != before {
				idle = false
			}
		}
	}

	want := map[string]Entry{}
	for _, e := range f.device(user).sync().Stations {
		want[e.ID] = e
	}
	for i, d := range devices {
		if got, want := string(raw(d.library)), string(raw(want)); got != want {
			f.t.Errorf("device %d has\n%s\nwant\n%s", i, got, want)
		}
	}
}
