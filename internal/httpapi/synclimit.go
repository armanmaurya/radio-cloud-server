package httpapi

import (
	"maps"
	"sync"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
)

const day = 24 * time.Hour

// Limits on syncing for each account, so that one cannot keep the server busy
// or run up its traffic. The app in normal use stays far below them.
const (
	syncsAtOnce    = 4 // each may hold a 2 MB request in memory
	syncsPerMinute = 20
	syncsPerHour   = 120

	// Sent to the account's devices: at least 10 times the largest library.
	stationsPerDay = 30_000
	tracksPerDay   = 150_000
	removedPerDay  = 600_000 // IDs of removed stations and songs
)

// syncLimits counts what each account uses. The counts are only in memory, to
// save a database write for every sync: a restart clears them, and each copy of
// the server counts on its own. That is good enough against abuse.
type syncLimits struct {
	now func() time.Time

	mu    sync.Mutex
	users map[string]*syncUse
	swept time.Time
}

type syncUse struct {
	active       int
	minute, hour window // syncs

	// Sent in a day.
	stations, tracks, removed window
}

// window counts from its first use until its length has passed.
type window struct {
	start time.Time
	used  int
}

func newSyncLimits() *syncLimits {
	return &syncLimits{now: time.Now, users: map[string]*syncUse{}}
}

// start counts a sync and returns zero, after which done must be called, or
// returns how long the account has to wait. A refused sync does not count.
func (l *syncLimits) start(userID string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)
	u := l.users[userID]
	if u == nil {
		u = &syncUse{}
		l.users[userID] = u
	}
	wait := max(
		u.minute.wait(now, time.Minute, syncsPerMinute),
		u.hour.wait(now, time.Hour, syncsPerHour),
		u.stations.wait(now, day, stationsPerDay),
		u.tracks.wait(now, day, tracksPerDay),
		u.removed.wait(now, day, removedPerDay),
	)
	if wait == 0 && u.active >= syncsAtOnce {
		wait = 5 * time.Second
	}
	if wait == 0 {
		u.active++
		u.minute.used++
		u.hour.used++
	}
	return wait
}

// done ends a sync.
func (l *syncLimits) done(userID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.users[userID].active--
}

// sent counts what is in the answer to a sync, before it is done.
func (l *syncLimits) sent(userID string, r library.Result) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.users[userID]
	u.stations.used += len(r.Stations)
	u.tracks.used += len(r.Tracks)
	u.removed.used += len(r.Removed) + len(r.RemovedTracks)
}

// sweep forgets accounts that have not synced for a day, once an hour.
func (l *syncLimits) sweep(now time.Time) {
	if now.Sub(l.swept) < time.Hour {
		return
	}
	l.swept = now
	maps.DeleteFunc(l.users, func(_ string, u *syncUse) bool {
		return u.active == 0 && now.Sub(u.hour.start) >= time.Hour && now.Sub(u.stations.start) >= day
	})
}

// wait returns how long until the window has room, or zero if it has now.
func (w *window) wait(now time.Time, length time.Duration, limit int) time.Duration {
	if now.Sub(w.start) >= length {
		*w = window{start: now}
	}
	if w.used < limit {
		return 0
	}
	return w.start.Add(length).Sub(now)
}
