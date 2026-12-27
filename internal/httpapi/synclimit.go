package httpapi

import (
	"maps"
	"sync"
	"time"
)

// Limits on syncing for each account, so that one cannot keep the server busy
// or run up its traffic. The app in normal use stays far below them.
const (
	syncsPerMinute = 20
	syncsPerHour   = 120
	stationsPerDay = 30_000 // sent to the account's devices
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
	minute, hour window // syncs
	day          window // stations
}

// window counts from its first use until its length has passed.
type window struct {
	start time.Time
	used  int
}

func newSyncLimits() *syncLimits {
	return &syncLimits{now: time.Now, users: map[string]*syncUse{}}
}

// start counts a sync and returns zero, or returns how long the account has to
// wait. A refused sync does not count.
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
		u.day.wait(now, 24*time.Hour, stationsPerDay),
	)
	if wait == 0 {
		u.minute.used++
		u.hour.used++
	}
	return wait
}

// sent counts the stations in the answer to a sync.
func (l *syncLimits) sent(userID string, stations int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if u := l.users[userID]; u != nil {
		u.day.used += stations
	}
}

// sweep forgets accounts that have not synced for a day, once an hour.
func (l *syncLimits) sweep(now time.Time) {
	if now.Sub(l.swept) < time.Hour {
		return
	}
	l.swept = now
	maps.DeleteFunc(l.users, func(_ string, u *syncUse) bool {
		return now.Sub(u.hour.start) >= time.Hour && now.Sub(u.day.start) >= 24*time.Hour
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
