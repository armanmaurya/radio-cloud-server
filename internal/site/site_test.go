package site

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"regexp"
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
	pool *pgxpool.Pool
	auth *auth.Service
	mail outbox
	mux  *http.ServeMux
}

var home = netip.MustParseAddr("203.0.113.7")

func setup(t *testing.T) *fixture {
	t.Helper()
	pool, mail, mux := dbtest.Migrated(t), outbox{}, http.NewServeMux()
	service := auth.NewService(pool, mail, strings.Repeat("k", 32), 90)
	Register(mux, service, func(*http.Request) netip.Addr { return home }, slog.New(slog.DiscardHandler))
	return &fixture{t, pool, service, mail, mux}
}

// post sends a form, checks the status and returns the page.
func (f *fixture) post(path, origin string, status int, form url.Values) string {
	f.t.Helper()
	r := httptest.NewRequestWithContext(f.t.Context(), "POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", origin)
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	if rec.Code != status {
		f.t.Fatalf("POST %s = %d, want %d\n%s", path, rec.Code, status, rec.Body)
	}
	return rec.Body.String()
}

const here = "http://example.com" // httptest's host

// signUp creates an account and frees its code limit for the next request.
func (f *fixture) signUp(email string) (token string) {
	f.t.Helper()
	if err := f.auth.RequestCode(f.t.Context(), email, home); err != nil {
		f.t.Fatal(err)
	}
	token, _, err := f.auth.Verify(f.t.Context(), email, f.mail[email], "Phone", home)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.t.Context(), `UPDATE otps SET created_at = created_at - interval '2 minutes'`); err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f *fixture) users() (n int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), `SELECT count(*) FROM users`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestDeleteAccount(t *testing.T) {
	f := setup(t)
	ann, bob := f.signUp("ann@example.com"), f.signUp("bob@example.com")

	f.post("/delete-account", here, 200, url.Values{"email": {" Ann@Example.com "}})
	if f.users() != 2 {
		t.Fatal("asking for a code already deleted something")
	}
	body := f.post("/delete-account/confirm", here, 200,
		url.Values{"email": {"ann@example.com"}, "code": {f.mail["ann@example.com"]}})
	if !strings.Contains(body, "Your account is deleted") {
		t.Errorf("no confirmation:\n%s", body)
	}
	if _, _, err := f.auth.Authenticate(t.Context(), ann); err == nil {
		t.Error("the deleted account's device is still signed in")
	}
	if _, _, err := f.auth.Authenticate(t.Context(), bob); err != nil {
		t.Errorf("another account was touched: %v", err)
	}
	var left int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM otps WHERE email = 'ann@example.com'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d codes still hold the address (%v)", left, err)
	}
}

func TestDeleteAccountWrongCode(t *testing.T) {
	f := setup(t)
	f.signUp("ann@example.com")
	f.post("/delete-account", here, 200, url.Values{"email": {"ann@example.com"}})
	wrong := "000000"
	if f.mail["ann@example.com"] == wrong {
		wrong = "111111"
	}
	form := url.Values{"email": {"ann@example.com"}, "code": {wrong}}
	for range 5 {
		if body := f.post("/delete-account/confirm", here, 401, form); !strings.Contains(body, "wrong or has expired") {
			t.Fatalf("no reason given:\n%s", body)
		}
	}
	// Wrong tries are counted, so the right code is dead now.
	form.Set("code", f.mail["ann@example.com"])
	f.post("/delete-account/confirm", here, 401, form)
	if f.users() != 1 {
		t.Error("the account was deleted")
	}
}

func TestDeleteAccountThatDoesNotExist(t *testing.T) {
	f := setup(t)
	f.post("/delete-account", here, 200, url.Values{"email": {"new@example.com"}})
	body := f.post("/delete-account/confirm", here, 200,
		url.Values{"email": {"new@example.com"}, "code": {f.mail["new@example.com"]}})
	if !strings.Contains(body, "no account") {
		t.Errorf("page does not say so:\n%s", body)
	}
	if f.users() != 0 {
		t.Error("an account was created")
	}
}

func TestDeleteAccountRefusals(t *testing.T) {
	f := setup(t)
	form := url.Values{"email": {"ann@example.com"}}
	f.post("/delete-account", "https://evil.test", 403, form)
	f.post("/delete-account/confirm", "https://evil.test", 403, form)
	if len(f.mail) != 0 {
		t.Error("a form from another site sent an email")
	}
	f.post("/delete-account", here, 400, url.Values{"email": {"nonsense"}})
	f.post("/delete-account", here, 200, form)
	f.post("/delete-account", here, 429, form)
}

func TestPages(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil, nil, slog.New(slog.DiscardHandler))
	link := regexp.MustCompile(`(?:href|src)="(/[^"#]*)`)
	for _, path := range []string{"/", "/privacy", "/delete-account", "/docs"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s = %d, headers %v", path, rec.Code, rec.Header())
		}
		for _, m := range link.FindAllStringSubmatch(rec.Body.String(), -1) {
			if m[1] == "/device" { // served by another package
				continue
			}
			to := httptest.NewRecorder()
			mux.ServeHTTP(to, httptest.NewRequest("GET", m[1], nil))
			if to.Code != 200 {
				t.Errorf("%s links to %s, which gives %d", path, m[1], to.Code)
			}
		}
	}
}

// A new route must be described in the docs.
func TestDocsCoverEveryRoute(t *testing.T) {
	source, err := os.ReadFile("../httpapi/httpapi.go")
	if err != nil {
		t.Fatal(err)
	}
	docs, err := files.ReadFile("templates/docs.html")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`HandleFunc\("([A-Z]+ /(?:v1/|health)[^"]*)"`).FindAllStringSubmatch(string(source), -1)
	if len(routes) < 10 {
		t.Fatalf("found only %d routes", len(routes))
	}
	for _, r := range routes {
		if !strings.Contains(string(docs), ">"+r[1]+"<") {
			t.Errorf("docs do not describe %s", r[1])
		}
	}
}
