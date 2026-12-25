package devicepage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
)

type outbox map[string]string

func (o outbox) SendCode(_ context.Context, to, code string, _ time.Duration) error {
	o[to] = code
	return nil
}

type fixture struct {
	t    *testing.T
	auth *auth.Service
	pool *pgxpool.Pool
	mail outbox
	page *Handler
}

func setup(t *testing.T) *fixture {
	t.Helper()
	pool := dbtest.Migrated(t)
	mail := outbox{}
	service := auth.NewService(pool, mail, strings.Repeat("k", 32), 90)
	ip := func(*http.Request) netip.Addr { return netip.MustParseAddr("203.0.113.7") }
	return &fixture{t, service, pool, mail, New(service, ip, slog.New(slog.DiscardHandler))}
}

// do sends a request, checks the status and returns the page.
func (f *fixture) do(method, target string, form url.Values, status int) string {
	f.t.Helper()
	var req *http.Request
	if form != nil {
		req = httptest.NewRequestWithContext(f.t.Context(), method, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.com") // httptest's host
	} else {
		req = httptest.NewRequestWithContext(f.t.Context(), method, target, nil)
	}
	rec := httptest.NewRecorder()
	f.page.ServeHTTP(rec, req)
	if rec.Code != status {
		f.t.Fatalf("%s %s = %d, want %d\n%s", method, target, rec.Code, status, rec.Body)
	}
	return rec.Body.String()
}

func (f *fixture) startTV(name string) auth.DeviceStart {
	f.t.Helper()
	start, err := f.auth.StartDeviceLogin(f.t.Context(), name, netip.MustParseAddr("198.51.100.1"))
	if err != nil {
		f.t.Fatal(err)
	}
	return start
}

func (f *fixture) poll(start auth.DeviceStart, want error) auth.User {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `UPDATE device_logins SET last_polled_at = NULL`); err != nil {
		f.t.Fatal(err)
	}
	_, user, err := f.auth.PollDeviceLogin(f.t.Context(), start.DeviceCode)
	if !errors.Is(err, want) {
		f.t.Fatalf("poll error = %v, want %v", err, want)
	}
	return user
}

func wantText(t *testing.T, body string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(body, text) {
			t.Errorf("page lacks %q:\n%s", text, body)
		}
	}
}

func TestApprove(t *testing.T) {
	f := setup(t)
	start := f.startTV("Living room TV")
	shown := auth.FormatUserCode(start.UserCode)

	wantText(t, f.do("GET", "/device", nil, 200), `name="code"`, "Enter the code shown on your TV")
	// The QR link and a typed code both lead to the TV.
	for _, code := range []string{start.UserCode, strings.ToLower(shown)} {
		page := f.do("GET", "/device?code="+url.QueryEscape(code), nil, 200)
		wantText(t, page, "Sign in “Living room TV”?", shown, "Only continue if you started this on your own TV", "Deny")
	}

	form := url.Values{"code": {start.UserCode}, "email": {" Alice@Example.com "}}
	page := f.do("POST", "/device", form, 200)
	wantText(t, page, "alice@example.com", `name="otp"`)
	code := f.mail["alice@example.com"]
	if code == "" {
		t.Fatal("no code emailed")
	}

	approve := url.Values{"code": {start.UserCode}, "email": {"alice@example.com"}, "otp": {"999999"}}
	if code == "999999" {
		approve.Set("otp", "999998")
	}
	wantText(t, f.do("POST", "/device/approve", approve, 401), "That code is wrong or has expired", "Living room TV")
	f.poll(start, auth.ErrAuthorizationPending)

	approve.Set("otp", code)
	wantText(t, f.do("POST", "/device/approve", approve, 200), "Your TV is signed in", "alice@example.com")
	if user := f.poll(start, nil); user.Email != "alice@example.com" {
		t.Errorf("TV signed in as %+v", user)
	}

	// The code is used up.
	wantText(t, f.do("GET", "/device?code="+start.UserCode, nil, 404), "That code is wrong, has expired or was already used")
	var sessions int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM sessions`).Scan(&sessions); err != nil || sessions != 1 {
		t.Errorf("%d sessions, want the TV's only (%v)", sessions, err)
	}
}

func TestDeny(t *testing.T) {
	f := setup(t)
	start := f.startTV("TV")
	wantText(t, f.do("POST", "/device/deny", url.Values{"code": {start.UserCode}}, 200), "Sign-in denied")
	f.poll(start, auth.ErrAccessDenied)
	wantText(t, f.do("POST", "/device/deny", url.Values{"code": {start.UserCode}}, 404), "That code is wrong")
}

func TestWrongCodes(t *testing.T) {
	f := setup(t)
	start := f.startTV("TV")
	f.do("POST", "/device", url.Values{"code": {start.UserCode}, "email": {"not an address"}}, 400)
	for range 10 {
		wantText(t, f.do("GET", "/device?code=BBBB-BBBB", nil, 404), "That code is wrong")
	}
	wantText(t, f.do("GET", "/device?code="+start.UserCode, nil, 429), "Too many wrong codes")
	f.do("POST", "/device", url.Values{"code": {start.UserCode}, "email": {"a@example.com"}}, 429)
	if len(f.mail) != 0 {
		t.Error("a code was emailed after too many wrong codes")
	}
}

func TestPageSafety(t *testing.T) {
	f := setup(t)
	start := f.startTV(`<script>alert(1)</script>`)
	rec := httptest.NewRecorder()
	f.page.ServeHTTP(rec, httptest.NewRequest("GET", "/device?code="+start.UserCode, nil))
	if strings.Contains(rec.Body.String(), "<script>") || !strings.Contains(rec.Body.String(), "&lt;script&gt;") {
		t.Error("the device name is not escaped")
	}
	h := rec.Header()
	if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") ||
		h.Get("Referrer-Policy") != "same-origin" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", h)
	}

	// Forms from other sites are refused.
	req := httptest.NewRequest("POST", "/device/deny", strings.NewReader("code="+start.UserCode))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.test")
	rec = httptest.NewRecorder()
	f.page.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site form = %d", rec.Code)
	}
	f.poll(start, auth.ErrAuthorizationPending)

	f.do("GET", "/device/static/device.css", nil, 200)
	f.do("GET", "/device/nothing", nil, 404)
}
