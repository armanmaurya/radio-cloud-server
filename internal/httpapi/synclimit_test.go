package httpapi

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSyncLimits(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	l := newSyncLimits()
	l.now = func() time.Time { return now }
	want := func(user string, wait time.Duration) {
		t.Helper()
		if got := l.start(user); got != wait {
			t.Fatalf("at %s: %s waits %s, want %s", now.Format(time.TimeOnly), user, got, wait)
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
	l.sent("alice", stationsPerDay-1)
	want("alice", 0)
	l.sent("alice", 1)
	want("alice", 23*time.Hour)
	want("bob", 0)
	now = now.Add(23 * time.Hour)
	want("alice", 0)

	// Accounts that stopped syncing are forgotten.
	now = now.Add(25 * time.Hour)
	want("carol", 0)
	if len(l.users) != 1 {
		t.Errorf("%d accounts remembered, want only carol", len(l.users))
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
