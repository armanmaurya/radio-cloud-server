package auth

import (
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// age makes TV sign-ins and wrong-code records look older by d.
func (f *fixture) age(d time.Duration) {
	f.t.Helper()
	for _, q := range []string{
		`UPDATE device_logins SET created_at = created_at - $1::interval, expires_at = expires_at - $1::interval,
			last_polled_at = last_polled_at - $1::interval`,
		`UPDATE device_code_misses SET created_at = created_at - $1::interval`,
	} {
		if _, err := f.pool.Exec(f.t.Context(), q, d); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) startTV(name string) DeviceStart {
	f.t.Helper()
	start, err := f.StartDeviceLogin(f.t.Context(), name, home)
	if err != nil {
		f.t.Fatal(err)
	}
	return start
}

func (f *fixture) wantPoll(deviceCode string, want error) (string, User) {
	f.t.Helper()
	f.age(PollInterval) // not too fast
	token, user, err := f.PollDeviceLogin(f.t.Context(), deviceCode)
	if !errors.Is(err, want) {
		f.t.Fatalf("PollDeviceLogin error = %v, want %v", err, want)
	}
	return token, user
}

func TestUserCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		c := newUserCode()
		if normalizeUserCode(c) != c {
			t.Fatalf("newUserCode() = %q is not a valid code", c)
		}
		seen[c] = true
	}
	if len(seen) < 990 {
		t.Errorf("only %d different codes in 1000", len(seen))
	}
	for in, want := range map[string]string{
		"WDJBMJHT":    "WDJBMJHT",
		"wdjb-mjht":   "WDJBMJHT",
		" wdjb mjht ": "WDJBMJHT",
		"WDJB-MJH":    "",
		"WDJB-MJHA":   "", // vowel
		"WDJB-MJH1":   "",
		"":            "",
	} {
		if got := normalizeUserCode(in); got != want {
			t.Errorf("normalizeUserCode(%q) = %q, want %q", in, got, want)
		}
	}
	if got := FormatUserCode("WDJBMJHT"); got != "WDJB-MJHT" {
		t.Errorf("FormatUserCode = %q", got)
	}
}

func TestDeviceLoginApprovedInApp(t *testing.T) {
	f := setup(t, 90)
	phoneToken, alice := f.signIn(alice, "Phone")
	_, phone, _ := f.Authenticate(t.Context(), phoneToken)
	start := f.startTV("Living room TV")

	if len(start.DeviceCode) < 40 || normalizeUserCode(start.UserCode) == "" {
		t.Fatalf("start = %+v", start)
	}
	if n := f.count(`SELECT count(*) FROM device_logins WHERE device_code_hash = $1`, hashToken(start.DeviceCode)); n != 1 {
		t.Fatal("the device code is not stored as a hash")
	}
	f.wantPoll(start.DeviceCode, ErrAuthorizationPending)

	// The phone sees the TV, in whatever form the code was typed.
	typed := strings.ToLower(FormatUserCode(start.UserCode))
	d, err := f.FindDeviceLogin(t.Context(), typed, SessionSubject(phone.ID))
	if err != nil {
		t.Fatal(err)
	}
	if d.DeviceName != "Living room TV" || d.UserCode != start.UserCode || time.Until(d.ExpiresAt) > DeviceLoginLifetime {
		t.Errorf("FindDeviceLogin = %+v", d)
	}
	if err := f.DecideDeviceLogin(t.Context(), typed, alice.ID, true, SessionSubject(phone.ID)); err != nil {
		t.Fatal(err)
	}
	// Approved codes cannot be approved again, or looked up.
	if err := f.DecideDeviceLogin(t.Context(), typed, alice.ID, true, SessionSubject(phone.ID)); !errors.Is(err, ErrInvalidUserCode) {
		t.Errorf("second approval error = %v", err)
	}

	token, user := f.wantPoll(start.DeviceCode, nil)
	if user.ID != alice.ID {
		t.Errorf("TV signed in as %+v, want %+v", user, alice)
	}
	_, tv, err := f.Authenticate(t.Context(), token)
	if err != nil || tv.DeviceName != "Living room TV" {
		t.Fatalf("TV session %+v, error %v", tv, err)
	}
	// The token is given once only.
	f.wantPoll(start.DeviceCode, ErrExpiredToken)
	if n := f.count(`SELECT count(*) FROM sessions WHERE user_id = $1`, alice.ID); n != 2 {
		t.Errorf("%d sessions, want the phone and the TV", n)
	}
}

func TestDeviceLoginApprovedOnWeb(t *testing.T) {
	f := setup(t, 90)
	start := f.startTV("TV")
	web := IPSubject(home)

	code := f.request("new@example.com")
	// A wrong emailed code is refused, and still counts as an attempt.
	if _, err := f.ApproveDeviceLoginWithCode(t.Context(), start.UserCode, "new@example.com", wrong(code), web); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code error = %v", err)
	}
	if n := f.count(`SELECT attempts FROM otps WHERE email = 'new@example.com'`); n != 1 {
		t.Errorf("attempts = %d, want 1", n)
	}
	f.wantPoll(start.DeviceCode, ErrAuthorizationPending)

	user, err := f.ApproveDeviceLoginWithCode(t.Context(), start.UserCode, " New@Example.com ", code, web)
	if err != nil {
		t.Fatal(err)
	}
	if user.Email != "new@example.com" {
		t.Errorf("approved as %+v", user)
	}
	// The account is new, and the browser got no session.
	if n := f.count(`SELECT count(*) FROM sessions`); n != 0 {
		t.Errorf("%d sessions before the TV collects its own", n)
	}
	_, got := f.wantPoll(start.DeviceCode, nil)
	if got.ID != user.ID {
		t.Errorf("TV signed in as %+v, want %+v", got, user)
	}
	// The emailed code is used up.
	if _, err := f.ApproveDeviceLoginWithCode(t.Context(), f.startTV("TV 2").UserCode, "new@example.com", code, web); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("reused code error = %v", err)
	}
}

func TestDeviceLoginDenied(t *testing.T) {
	f := setup(t, 90)
	start := f.startTV("TV")
	if err := f.DenyDeviceLogin(t.Context(), start.UserCode, IPSubject(home)); err != nil {
		t.Fatal(err)
	}
	f.wantPoll(start.DeviceCode, ErrAccessDenied)
	f.wantPoll(start.DeviceCode, ErrAccessDenied)
	// A denied code cannot be approved afterwards.
	code := f.request(alice)
	if _, err := f.ApproveDeviceLoginWithCode(t.Context(), start.UserCode, alice, code, IPSubject(home)); !errors.Is(err, ErrInvalidUserCode) {
		t.Errorf("approving a denied code: %v", err)
	}
	f.age(DeviceLoginLifetime)
	f.wantPoll(start.DeviceCode, ErrExpiredToken)
}

func TestDeviceLoginExpiry(t *testing.T) {
	f := setup(t, 90)
	_, alice := f.signIn(alice, "Phone")
	start := f.startTV("TV")
	f.age(DeviceLoginLifetime)

	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, alice.ID, true, "session:x"); !errors.Is(err, ErrInvalidUserCode) {
		t.Errorf("approving an expired code: %v", err)
	}
	f.wantPoll(start.DeviceCode, ErrExpiredToken)
	f.wantPoll("not a device code", ErrExpiredToken)

	// Approved but collected too late.
	start = f.startTV("TV")
	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, alice.ID, true, "session:x"); err != nil {
		t.Fatal(err)
	}
	f.age(DeviceLoginLifetime)
	f.wantPoll(start.DeviceCode, ErrExpiredToken)
}

func TestDeviceLoginSlowDown(t *testing.T) {
	f := setup(t, 90)
	start := f.startTV("TV")
	poll := func(want error) {
		t.Helper()
		if _, _, err := f.PollDeviceLogin(t.Context(), start.DeviceCode); !errors.Is(err, want) {
			t.Fatalf("poll error = %v, want %v", err, want)
		}
	}
	poll(ErrAuthorizationPending) // the first poll may come at once
	poll(ErrSlowDown)
	f.age(PollInterval - pollSlack)
	poll(ErrAuthorizationPending)

	// An approved TV gets its token even if it polls early.
	_, alice := f.signIn(alice, "Phone")
	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, alice.ID, true, "session:x"); err != nil {
		t.Fatal(err)
	}
	poll(nil)
}

func TestDeviceLoginApproverDeleted(t *testing.T) {
	f := setup(t, 90)
	_, alice := f.signIn(alice, "Phone")
	start := f.startTV("TV")
	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, alice.ID, true, "session:x"); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteAccount(t.Context(), alice.ID); err != nil {
		t.Fatal(err)
	}
	f.wantPoll(start.DeviceCode, ErrExpiredToken)
}

func TestWrongUserCodeLimit(t *testing.T) {
	f := setup(t, 90)
	start := f.startTV("TV")
	guesser, other := "session:guesser", "session:other"

	for i := range maxCodeMisses {
		if _, err := f.FindDeviceLogin(t.Context(), "BBBB-BBBB", guesser); !errors.Is(err, ErrInvalidUserCode) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	// Now even the right code is refused for the guesser, but not for others.
	var limited *RateLimitError
	if _, err := f.FindDeviceLogin(t.Context(), start.UserCode, guesser); !errors.As(err, &limited) || limited.RetryAfter > time.Hour {
		t.Fatalf("after %d misses: %v", maxCodeMisses, err)
	}
	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, "", false, guesser); !errors.As(err, &limited) {
		t.Fatalf("deciding after %d misses: %v", maxCodeMisses, err)
	}
	if _, err := f.FindDeviceLogin(t.Context(), start.UserCode, other); err != nil {
		t.Fatal(err)
	}
	// Right codes do not count.
	if n := f.count(`SELECT count(*) FROM device_code_misses WHERE subject = $1`, other); n != 0 {
		t.Errorf("%d misses for a right code", n)
	}
	f.age(time.Hour)
	if _, err := f.FindDeviceLogin(t.Context(), "BBBB-BBBB", guesser); !errors.Is(err, ErrInvalidUserCode) {
		t.Errorf("an hour later: %v", err)
	}

	// IPv6 guesses count per /64.
	a, b := netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2")
	if IPSubject(a) != IPSubject(b) {
		t.Errorf("IPSubject(%s) = %s, IPSubject(%s) = %s", a, IPSubject(a), b, IPSubject(b))
	}
}

func TestParallelWrongUserCodes(t *testing.T) {
	f := setup(t, 90)
	var wg sync.WaitGroup
	for range 3 * maxCodeMisses {
		wg.Go(func() { _, _ = f.FindDeviceLogin(t.Context(), "BBBB-BBBB", "session:guesser") })
	}
	wg.Wait()
	if n := f.count(`SELECT count(*) FROM device_code_misses`); n != maxCodeMisses {
		t.Errorf("%d misses recorded, want the limit, %d", n, maxCodeMisses)
	}
}

func TestDeviceStartLimit(t *testing.T) {
	f := setup(t, 90)
	for range maxDeviceStarts {
		f.startTV("TV")
	}
	var limited *RateLimitError
	if _, err := f.StartDeviceLogin(t.Context(), "TV", home); !errors.As(err, &limited) || limited.RetryAfter > time.Hour {
		t.Fatalf("start %d: %v", maxDeviceStarts+1, err)
	}
	if _, err := f.StartDeviceLogin(t.Context(), "TV", netip.MustParseAddr("198.51.100.1")); err != nil {
		t.Errorf("another IP: %v", err)
	}
	f.age(time.Hour)
	f.startTV("TV")
}

func TestParallelPolls(t *testing.T) {
	f := setup(t, 90)
	_, alice := f.signIn(alice, "Phone")
	start := f.startTV("TV")
	if err := f.DecideDeviceLogin(t.Context(), start.UserCode, alice.ID, true, "session:x"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	tokens := 0
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			token, _, err := f.PollDeviceLogin(t.Context(), start.DeviceCode)
			if err == nil && token != "" {
				mu.Lock()
				tokens++
				mu.Unlock()
			} else if !errors.Is(err, ErrExpiredToken) {
				t.Errorf("poll: %v", err)
			}
		})
	}
	wg.Wait()
	if tokens != 1 {
		t.Errorf("%d tokens given, want 1", tokens)
	}
}

func TestDeviceLoginCleanup(t *testing.T) {
	f := setup(t, 90)
	f.startTV("Old")
	_, _ = f.FindDeviceLogin(t.Context(), "BBBB-BBBB", "session:x")
	f.age(24 * time.Hour)
	f.startTV("New") // starting cleans up
	if n := f.count(`SELECT count(*) FROM device_logins`); n != 1 {
		t.Errorf("%d TV sign-ins left, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM device_code_misses`); n != 0 {
		t.Errorf("%d misses left, want 0", n)
	}
}

func TestDeviceName(t *testing.T) {
	f := setup(t, 90)
	start := f.startTV("  Bad\x00 name\n ")
	d, err := f.FindDeviceLogin(t.Context(), start.UserCode, "session:x")
	if err != nil || d.DeviceName != "Bad name" {
		t.Errorf("FindDeviceLogin = %+v, %v", d, err)
	}
}
