package auth

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
)

const alice, bob = "alice@example.com", "bob@example.com"

var home = netip.MustParseAddr("203.0.113.7")

// outbox is a Mailer that remembers the last code sent to each address.
type outbox struct {
	mu    sync.Mutex
	codes map[string]string
	sent  int
	err   error
}

func (o *outbox) SendCode(_ context.Context, to, code string, _ time.Duration) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.codes[to] = code
	o.sent++
	return o.err
}

type fixture struct {
	*Service
	t    *testing.T
	pool *pgxpool.Pool
	mail *outbox
}

func setup(t *testing.T, dailyLimit int) *fixture {
	t.Helper()
	pool := dbtest.Migrated(t)
	mail := &outbox{codes: map[string]string{}}
	return &fixture{NewService(pool, mail, strings.Repeat("k", 32), dailyLimit), t, pool, mail}
}

// pass makes everything in the database look older by the given time.
func (f *fixture) pass(d time.Duration) {
	f.t.Helper()
	for _, q := range []string{
		`UPDATE otps SET created_at = created_at - $1::interval, expires_at = expires_at - $1::interval`,
		`UPDATE sessions SET last_used_at = last_used_at - $1::interval, expires_at = expires_at - $1::interval`,
	} {
		if _, err := f.pool.Exec(f.t.Context(), q, d); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) request(email string) string {
	f.t.Helper()
	if err := f.RequestCode(f.t.Context(), email, home); err != nil {
		f.t.Fatal(err)
	}
	return f.mail.codes[email]
}

func (f *fixture) signIn(email, device string) (string, User) {
	f.t.Helper()
	code := f.request(email)
	token, user, err := f.Verify(f.t.Context(), email, code, device)
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass(time.Minute) // allow the next code
	return token, user
}

func (f *fixture) count(query string, args ...any) (n int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) wantVerify(email, code string, want error) {
	f.t.Helper()
	if _, _, err := f.Verify(f.t.Context(), email, code, "Phone"); !errors.Is(err, want) {
		f.t.Errorf("Verify error = %v, want %v", err, want)
	}
}

// wantLimited checks that a request is refused with a wait of about max.
func (f *fixture) wantLimited(email string, ip netip.Addr, limit time.Duration) {
	f.t.Helper()
	var limited *RateLimitError
	err := f.RequestCode(f.t.Context(), email, ip)
	if !errors.As(err, &limited) {
		f.t.Fatalf("RequestCode error = %v, want a rate limit", err)
	}
	if limited.RetryAfter <= 0 || limited.RetryAfter > limit {
		f.t.Errorf("RetryAfter = %s, want up to %s", limited.RetryAfter, limit)
	}
}

func wrong(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

func TestSignIn(t *testing.T) {
	f := setup(t, 90)
	if err := f.RequestCode(t.Context(), "  Alice@Example.com ", home); err != nil {
		t.Fatal(err)
	}
	code := f.mail.codes[alice]
	if !regexp.MustCompile(`^\d{6}$`).MatchString(code) {
		t.Fatalf("code = %q, want 6 digits", code)
	}
	if n := f.count(`SELECT count(*) FROM users`); n != 0 {
		t.Error("the account was created before the code was verified")
	}

	token, user, err := f.Verify(t.Context(), "ALICE@example.com", code, "Pixel 9")
	if err != nil {
		t.Fatal(err)
	}
	if user.Email != alice {
		t.Errorf("email = %q", user.Email)
	}
	got, sess, err := f.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != user.ID || sess.DeviceName != "Pixel 9" {
		t.Errorf("Authenticate = %+v, %+v", got, sess)
	}

	f.wantVerify(alice, code, ErrInvalidCode) // a code works once
	f.pass(time.Minute)
	if _, again := f.signIn(alice, "TV"); again.ID != user.ID {
		t.Error("signing in again made a second account")
	}
}

func TestInvalidEmails(t *testing.T) {
	f := setup(t, 90)
	for _, email := range []string{"", "alice", "a@", "Alice <a@example.com>", "a@example.com, b@example.com",
		"a\x00@example.com", "a@example.com\r\nBcc: b@example.com", strings.Repeat("a", 250) + "@example.com"} {
		if err := f.RequestCode(t.Context(), email, home); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("RequestCode(%q) error = %v", email, err)
		}
		f.wantVerify(email, "000000", ErrInvalidCode)
	}
	if f.mail.sent != 0 {
		t.Errorf("%d emails sent", f.mail.sent)
	}
}

func TestCodeRules(t *testing.T) {
	f := setup(t, 90)

	first := f.request(alice)
	f.wantVerify(bob, first, ErrInvalidCode) // tied to its address
	f.pass(time.Minute)
	second := f.request(alice)
	for second == first { // one in a million
		f.pass(time.Minute)
		second = f.request(alice)
	}
	f.wantVerify(alice, first, ErrInvalidCode) // cancelled by the second
	f.wantVerify(alice, second, nil)
	f.wantVerify(alice, first, ErrInvalidCode) // and does not come back once that is used

	expired := f.request(bob)
	f.pass(codeLifetime)
	f.wantVerify(bob, expired, ErrInvalidCode)

	code := f.request(bob)
	for range maxAttempts - 1 {
		f.wantVerify(bob, wrong(code), ErrInvalidCode)
	}
	f.wantVerify(bob, code, nil) // the last try still counts

	f.pass(time.Minute)
	code = f.request(bob)
	for range maxAttempts {
		f.wantVerify(bob, wrong(code), ErrInvalidCode)
	}
	f.wantVerify(bob, code, ErrInvalidCode) // too late
}

func TestParallelVerify(t *testing.T) {
	f := setup(t, 90)
	parallel := func(code string) (ok int) {
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				_, _, err := f.Verify(t.Context(), alice, code, "Phone")
				if err == nil {
					wins.Add(1)
				} else if !errors.Is(err, ErrInvalidCode) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return int(wins.Load())
	}

	if n := parallel(f.request(alice)); n != 1 {
		t.Errorf("one code worked %d times", n)
	}
	f.pass(time.Minute)
	parallel(wrong(f.request(alice)))
	if n := f.count(`SELECT max(attempts) FROM otps`); n != maxAttempts {
		t.Errorf("%d attempts allowed, want %d", n, maxAttempts)
	}
}

func TestEmailLimits(t *testing.T) {
	f := setup(t, 90)
	for i := range 5 {
		f.request(alice)
		f.wantLimited(alice, home, time.Hour)
		if i == 0 {
			f.wantLimited(alice, home, time.Minute)
		}
		f.pass(time.Minute)
	}
	f.wantLimited(alice, home, 56*time.Minute) // the first was 5 minutes ago
	f.request(bob)                             // others are not affected
	f.pass(55 * time.Minute)
	f.request(alice)
}

func TestIPLimit(t *testing.T) {
	f := setup(t, 90)
	ask := func(i int, ip string) error {
		return f.RequestCode(t.Context(), fmt.Sprintf("u%d@example.com", i), netip.MustParseAddr(ip))
	}
	for i := range 20 {
		if err := ask(i, fmt.Sprintf("2001:db8:0:1::%x", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	f.wantLimited(alice, netip.MustParseAddr("2001:db8:0:1:ffff::1"), time.Hour) // same /64
	if err := ask(20, "2001:db8:0:2::1"); err != nil {
		t.Errorf("another network was limited: %v", err)
	}
}

func TestIPDailyLimit(t *testing.T) {
	f := setup(t, 90)
	for i := range 30 {
		if i == 20 {
			f.pass(time.Hour) // clear of the hourly limit
		}
		f.request(fmt.Sprintf("u%d@example.com", i))
	}
	f.pass(2 * time.Hour)
	f.wantLimited(alice, home, 21*time.Hour) // the first was 3 hours ago
	if err := f.RequestCode(t.Context(), alice, netip.MustParseAddr("203.0.113.8")); err != nil {
		t.Errorf("another address was limited: %v", err)
	}
	f.pass(21 * time.Hour)
	f.request(bob)
}

func TestDailyLimitWithParallelRequests(t *testing.T) {
	f := setup(t, 5)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := f.RequestCode(t.Context(), fmt.Sprintf("u%d@example.com", i), home)
			if err != nil && !errors.As(err, new(*RateLimitError)) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if f.mail.sent != 5 {
		t.Errorf("%d emails sent, want 5", f.mail.sent)
	}
	f.wantLimited(alice, home, 24*time.Hour)
}

func TestMailFailure(t *testing.T) {
	f := setup(t, 90)
	f.mail.err = errors.New("mail is down")
	if err := f.RequestCode(t.Context(), alice, home); !errors.Is(err, f.mail.err) {
		t.Errorf("error = %v", err)
	}
	f.wantLimited(alice, home, time.Minute)
}

func TestSessionExpiry(t *testing.T) {
	f := setup(t, 90)
	token, _ := f.signIn(alice, "Phone")
	day := 24 * time.Hour

	for range 2 { // each use counts as a fresh start
		f.pass(179 * day)
		if _, _, err := f.Authenticate(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	f.pass(12 * time.Hour)
	if _, _, err := f.Authenticate(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM sessions WHERE last_used_at < now() - interval '11 hours'`); n != 1 {
		t.Error("a second use within a day was written to the database")
	}

	f.pass(180 * day)
	for _, bad := range []string{token, "", "nonsense"} {
		if _, _, err := f.Authenticate(t.Context(), bad); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("Authenticate(%q) error = %v", bad, err)
		}
	}
}

func TestManageSessions(t *testing.T) {
	f := setup(t, 90)
	phone, user := f.signIn(alice, "Phone")
	tv, _ := f.signIn(alice, "TV")
	bobs, _ := f.signIn(bob, "\x00\n ")

	list, err := f.Sessions(t.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].DeviceName != "TV" || list[1].DeviceName != "Phone" {
		t.Errorf("sessions = %+v", list)
	}

	_, bobSession, err := f.Authenticate(t.Context(), bobs)
	if err != nil {
		t.Fatal(err)
	}
	if bobSession.DeviceName != "Unknown device" {
		t.Errorf("device name = %q", bobSession.DeviceName)
	}
	for _, id := range []string{bobSession.ID, "nonsense", ""} { // not alice's to remove
		if err := f.DeleteSession(t.Context(), user.ID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteSession(%q) error = %v", id, err)
		}
	}

	if err := f.DeleteSession(t.Context(), user.ID, list[1].ID); err != nil {
		t.Fatal(err)
	}
	for token, want := range map[string]error{phone: ErrUnauthenticated, tv: nil, bobs: nil} {
		if _, _, err := f.Authenticate(t.Context(), token); !errors.Is(err, want) {
			t.Errorf("Authenticate error = %v, want %v", err, want)
		}
	}
}

func TestDeleteAccount(t *testing.T) {
	f := setup(t, 90)
	token, user := f.signIn(alice, "Phone")
	bobs, _ := f.signIn(bob, "Phone")
	pending := f.request(alice)

	if err := f.DeleteAccount(t.Context(), user.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Authenticate(t.Context(), token); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("deleted user's token: error = %v", err)
	}
	if _, _, err := f.Authenticate(t.Context(), bobs); err != nil {
		t.Errorf("another user was signed out: %v", err)
	}
	f.wantVerify(alice, pending, ErrInvalidCode)
	if n := f.count(`SELECT (SELECT count(*) FROM users WHERE email = $1) + (SELECT count(*) FROM otps WHERE email = $1)`, alice); n != 0 {
		t.Error("the email address is still stored")
	}
	if n := f.count(`SELECT count(*) FROM otps`); n != 3 { // still count towards the limits
		t.Errorf("%d codes left, want 3", n)
	}
}

func TestCleanup(t *testing.T) {
	f := setup(t, 90)
	f.signIn(alice, "Old")
	f.pass(sessionLifetime)
	token, _ := f.signIn(alice, "New") // requesting a code cleans up

	if codes, sessions := f.count(`SELECT count(*) FROM otps`), f.count(`SELECT count(*) FROM sessions`); codes != 1 || sessions != 1 {
		t.Errorf("left %d codes and %d sessions, want 1 and 1", codes, sessions)
	}
	if _, _, err := f.Authenticate(t.Context(), token); err != nil {
		t.Error(err)
	}
}

func TestDevCode(t *testing.T) {
	f := setup(t, 100)
	ctx := t.Context()

	// Off unless allowed.
	f.request(alice)
	if _, _, err := f.Verify(ctx, alice, "000000", "Phone"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("dev code without AllowDevCode: %v", err)
	}

	f.AllowDevCode("000000")
	if _, _, err := f.Verify(ctx, bob, "000000", "Phone"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("dev code with no code requested: %v", err)
	}
	if _, _, err := f.Verify(ctx, alice, "000000", "Phone"); err != nil {
		t.Errorf("dev code: %v", err)
	}
	if _, _, err := f.Verify(ctx, alice, "000000", "Phone"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("dev code used twice: %v", err)
	}

	// The real code still works, and the attempt limit still applies.
	f.pass(time.Minute)
	if _, _, err := f.Verify(ctx, alice, f.request(alice), "Phone"); err != nil {
		t.Errorf("real code with dev code allowed: %v", err)
	}
	f.pass(time.Minute)
	f.request(alice)
	for range maxAttempts {
		f.Verify(ctx, alice, "999999", "Phone")
	}
	if _, _, err := f.Verify(ctx, alice, "000000", "Phone"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("dev code after too many wrong tries: %v", err)
	}
}

func TestCheckCode(t *testing.T) {
	f := setup(t, 100)
	ctx := t.Context()
	code := f.request(alice)

	if _, err := f.CheckCode(ctx, alice, "999999"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("wrong code: %v", err)
	}
	if n := f.count(`SELECT attempts FROM otps`); n != 1 {
		t.Errorf("attempts = %d, want the wrong try counted", n)
	}
	email, err := f.CheckCode(ctx, " Alice@Example.com", code)
	if err != nil || email != alice {
		t.Errorf("CheckCode = %q, %v", email, err)
	}
	if _, err := f.CheckCode(ctx, alice, code); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("code used twice: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM users`) + f.count(`SELECT count(*) FROM sessions`); n != 0 {
		t.Errorf("CheckCode created %d users or sessions", n)
	}
}

func TestDeleteAccountWith(t *testing.T) {
	f := setup(t, 100)
	ctx := t.Context()
	_, user := f.signIn(alice, "Phone")

	failure := errors.New("audit failed")
	err := f.DeleteAccountWith(ctx, user.ID, func(context.Context, pgx.Tx) error { return failure })
	if !errors.Is(err, failure) || f.count(`SELECT count(*) FROM users`) != 1 {
		t.Fatalf("a failing step must keep the account: %v", err)
	}
	ran := false
	err = f.DeleteAccountWith(ctx, user.ID, func(context.Context, pgx.Tx) error { ran = true; return nil })
	if err != nil || !ran || f.count(`SELECT count(*) FROM users`) != 0 {
		t.Errorf("DeleteAccountWith: %v, ran %v", err, ran)
	}
}
