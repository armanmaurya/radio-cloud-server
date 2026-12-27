package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
)

func TestSyncLimits(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	l := newSyncLimits()
	l.now = func() time.Time { return now }
	want := func(user string, wait time.Duration) {
		t.Helper()
		got := l.start(user)
		if got != wait {
			t.Fatalf("at %s: %s waits %s, want %s", now.Format(time.TimeOnly), user, got, wait)
		}
		if got == 0 {
			l.done(user)
		}
	}

	// 20 a minute, for each account on its own.
	for range syncsPerMinute {
		want("alice", 0)
	}
	now = now.Add(10 * time.Second)
	want("alice", 50*time.Second)
	want("bob", 0)
	now = now.Add(50 * time.Second)

	// 120 an hour. Refused syncs were not counted.
	for range syncsPerHour/syncsPerMinute - 1 {
		for range syncsPerMinute {
			want("alice", 0)
		}
		now = now.Add(time.Minute)
	}
	want("alice", 54*time.Minute)
	now = now.Add(54 * time.Minute)
	want("alice", 0)

	// 30,000 stations a day, counted from the first sync at 10:00.
	l.sent("alice", library.Result{Stations: make([]library.Entry, stationsPerDay-1)})
	want("alice", 0)
	l.sent("alice", library.Result{Stations: make([]library.Entry, 1)})
	want("alice", 23*time.Hour)
	want("bob", 0)
	now = now.Add(23 * time.Hour)
	want("alice", 0)

	// So are 150,000 songs, and 600,000 IDs of what was removed.
	want("erin", 0)
	l.sent("erin", library.Result{Tracks: make([]library.TrackEntry, tracksPerDay-1)})
	want("erin", 0)
	l.sent("erin", library.Result{Tracks: make([]library.TrackEntry, 1)})
	want("erin", 24*time.Hour)
	want("dave", 0)
	l.sent("dave", library.Result{Removed: make([]string, removedPerDay-1)})
	want("dave", 0)
	l.sent("dave", library.Result{RemovedTracks: make([]string, 1)})
	want("dave", 24*time.Hour)

	// Accounts that stopped syncing are forgotten.
	now = now.Add(25 * time.Hour)
	want("carol", 0)
	if len(l.users) != 1 {
		t.Errorf("%d accounts remembered, want only carol", len(l.users))
	}
}

func TestSyncsAtOnce(t *testing.T) {
	l := newSyncLimits()
	for range syncsAtOnce {
		if wait := l.start("alice"); wait != 0 {
			t.Fatalf("waits %s", wait)
		}
	}
	if wait := l.start("alice"); wait <= 0 || wait > time.Minute {
		t.Errorf("one too many waits %s", wait)
	}
	if wait := l.start("bob"); wait != 0 {
		t.Errorf("another account waits %s", wait)
	}
	l.done("alice")
	if wait := l.start("alice"); wait != 0 {
		t.Errorf("after one finished: waits %s", wait)
	}
}

// The answer is written in pieces, and must be what encoding it whole gives.
func TestWriteResult(t *testing.T) {
	when := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	full := library.Result{Version: 7, Full: true,
		Stations:      []library.Entry{{ID: "a", Station: library.Station{Name: "\"<é>\n\x01"}, AddedAt: when}, {ID: "b"}},
		Removed:       []string{"c", "d"},
		Conflicts:     []library.Conflict{{ID: "a", Field: "removed", Account: true, Device: false}},
		Refused:       []library.Refusal{{Index: 3, ID: "e", Op: "add", Reason: "invalid"}},
		Tracks:        []library.TrackEntry{{ID: "f", Track: library.Track{Title: "t"}, StarredAt: when}},
		RemovedTracks: []string{"g"},
	}
	empty := library.Result{Stations: []library.Entry{}, Removed: []string{}, Conflicts: []library.Conflict{},
		Refused: []library.Refusal{}, Tracks: []library.TrackEntry{}, RemovedTracks: []string{}}
	for _, r := range []library.Result{full, empty} {
		whole, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		writeResult(rec, r)
		var got, want any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, rec.Body)
		}
		_ = json.Unmarshal(whole, &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %s\nwant %s", rec.Body, whole)
		}
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("status %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestSyncTooOften(t *testing.T) {
	c := setup(t)
	alice, bob := c.signIn("alice@example.com", "Phone"), c.signIn("bob@example.com", "TV")
	for range syncsPerMinute {
		c.do("POST", "/v1/me/sync", alice, `{"since":0}`, 200, "")
	}
	_, header := c.do("POST", "/v1/me/sync", alice, `{"since":0}`, 429, "rate_limited")
	if n, err := strconv.Atoi(header.Get("Retry-After")); err != nil || n < 1 || n > 60 {
		t.Errorf("Retry-After = %q", header.Get("Retry-After"))
	}
	c.do("GET", "/v1/me", alice, "", 200, "") // only syncing is limited
	c.do("POST", "/v1/me/sync", bob, `{"since":0}`, 200, "")
}

// Large answers have only a few places, which must be free again afterwards.
func TestLargeSyncsInTurn(t *testing.T) {
	c := setup(t)
	alice := c.signIn("alice@example.com", "Phone")
	for batch := range 2 {
		var changes []string
		for i := range 70 {
			changes = append(changes, fmt.Sprintf(`{"op":"add","id":"00000000-0000-4000-8000-%012d","position":"V","added_at":"2026-12-01T10:00:00Z",
				"station":{"name":"S","stream":{"url":"https://radio.test"},"favicon":"%s"}}`, 100*batch+i, strings.Repeat("a", 16_000)))
		}
		c.do("POST", "/v1/me/sync", alice, fmt.Sprintf(`{"since":%d,"batch":%d,"changes":[%s]}`, batch, batch+1, strings.Join(changes, ",")), 200, "")
	}
	for range 8 {
		if out, _ := c.do("POST", "/v1/me/sync", alice, `{"since":0}`, 200, ""); len(out.Stations) != 140 {
			t.Fatalf("%d stations", len(out.Stations))
		}
	}
}

// The limit is on the stations sent, not on full downloads: with since at 1
// nearly the whole library can be asked for again and again.
func TestSyncDownloadLimit(t *testing.T) {
	c := setup(t)
	alice := c.signIn("alice@example.com", "Phone")
	sent, id := 0, 0
	for i, count := range []int{1, 500, 500, 500, 499} { // the largest library
		var changes []string
		for range count {
			id++
			changes = append(changes, fmt.Sprintf(`{"op":"add","id":"00000000-0000-4000-8000-%012d",
				"station":{"name":"S","stream":{"url":"https://radio.test"}},"position":"V","added_at":"2026-12-01T10:00:00Z"}`, id))
		}
		out, _ := c.do("POST", "/v1/me/sync", alice,
			fmt.Sprintf(`{"since":%d,"batch":%d,"changes":[%s]}`, i, i+1, strings.Join(changes, ",")), 200, "")
		sent += len(out.Stations)
	}
	for sent < stationsPerDay {
		out, _ := c.do("POST", "/v1/me/sync", alice, `{"since":1}`, 200, "")
		sent += len(out.Stations)
	}
	_, header := c.do("POST", "/v1/me/sync", alice, `{"since":1}`, 429, "rate_limited")
	if n, _ := strconv.Atoi(header.Get("Retry-After")); n < 23*3600 || n > 24*3600 {
		t.Errorf("Retry-After = %q, want about a day", header.Get("Retry-After"))
	}
}
