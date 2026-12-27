package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
)

type outbox map[string]string

func (o outbox) SendCode(_ context.Context, to, code string, _ time.Duration) error {
	o[to] = code
	return nil
}

type client struct {
	t       *testing.T
	handler http.Handler
	mail    outbox
	logs    *bytes.Buffer
}

func setup(t *testing.T) *client {
	t.Helper()
	mail, logs := outbox{}, &bytes.Buffer{}
	pool := dbtest.Migrated(t)
	service := auth.NewService(pool, mail, strings.Repeat("k", 32), 90)
	return &client{t, New(Options{Auth: service, Library: library.NewService(pool), Log: slog.New(slog.NewTextHandler(logs, nil)), PublicURL: "https://radio.test"}), mail, logs}
}

type response struct {
	Token string
	User  struct {
		ID, Email string
	}
	Sessions []struct {
		ID      string
		Device  string `json:"device_name"`
		Current bool
	}
	Error struct {
		Code, Message string
	}
	Version  int64
	Stations []library.Entry
	Tracks   []library.TrackEntry
	Removed  []string `json:"removed_tracks"`

	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int
	DeviceName              string    `json:"device_name"`
	ExpiresAt               time.Time `json:"expires_at"`
}

// do sends a request and checks the status and error code.
func (c *client) do(method, path, token, body string, status int, errCode string) (response, http.Header) {
	c.t.Helper()
	req := httptest.NewRequestWithContext(c.t.Context(), method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)

	var out response
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			c.t.Fatalf("%s %s: body %q is not JSON", method, path, rec.Body)
		}
	}
	if rec.Code != status || out.Error.Code != errCode {
		c.t.Fatalf("%s %s = %d %q, want %d %q", method, path, rec.Code, out.Error.Code, status, errCode)
	}
	return out, rec.Header()
}

func (c *client) signIn(email, device string) string {
	c.t.Helper()
	c.do("POST", "/v1/auth/code", "", `{"email":"`+email+`"}`, 202, "")
	out, _ := c.do("POST", "/v1/auth/verify", "",
		`{"email":"`+email+`","code":"`+c.mail[email]+`","device_name":"`+device+`"}`, 200, "")
	if out.Token == "" || out.User.Email != email {
		c.t.Fatalf("verify returned %+v", out)
	}
	return out.Token
}

func TestAccountLifecycle(t *testing.T) {
	c := setup(t)
	alice, bob := c.signIn("alice@example.com", "Phone"), c.signIn("bob@example.com", "TV")

	if out, _ := c.do("GET", "/v1/me", alice, "", 200, ""); out.User.Email != "alice@example.com" || out.User.ID == "" {
		t.Errorf("me = %+v", out.User)
	}
	mine, _ := c.do("GET", "/v1/me/sessions", alice, "", 200, "")
	if len(mine.Sessions) != 1 || mine.Sessions[0].Device != "Phone" || !mine.Sessions[0].Current {
		t.Fatalf("sessions = %+v", mine.Sessions)
	}

	// Another user's session looks the same as one that does not exist.
	c.do("DELETE", "/v1/me/sessions/"+mine.Sessions[0].ID, bob, "", 404, "not_found")
	c.do("DELETE", "/v1/me/sessions/nonsense", bob, "", 404, "not_found")

	c.do("DELETE", "/v1/me/sessions/"+mine.Sessions[0].ID, alice, "", 204, "")
	c.do("GET", "/v1/me", alice, "", 401, "unauthenticated")

	c.do("POST", "/v1/auth/logout", bob, "", 204, "")
	c.do("POST", "/v1/auth/logout", bob, "", 401, "unauthenticated")

	carol := c.signIn("carol@example.com", "Phone")
	c.do("DELETE", "/v1/me", carol, "", 204, "")
	c.do("GET", "/v1/me", carol, "", 401, "unauthenticated")

	for _, private := range []string{"@example.com", c.mail["alice@example.com"], alice} {
		if strings.Contains(c.logs.String(), private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

func TestErrors(t *testing.T) {
	c := setup(t)
	for _, route := range []string{"POST /v1/auth/logout", "GET /v1/me", "DELETE /v1/me",
		"GET /v1/me/sessions", "POST /v1/me/sync", "DELETE /v1/me/sessions/x"} {
		method, path, _ := strings.Cut(route, " ")
		c.do(method, path, "", "", 401, "unauthenticated")
		c.do(method, path, "wrong", "", 401, "unauthenticated")
	}

	c.do("POST", "/v1/auth/code", "", `{"email":"nope"}`, 400, "invalid_email")
	c.do("POST", "/v1/auth/code", "", `not json`, 400, "invalid_request")
	c.do("POST", "/v1/auth/code", "", ``, 400, "invalid_request")
	c.do("POST", "/v1/auth/code", "", `{"email":"`+strings.Repeat("a", maxBody)+`"}`, 413, "too_large")
	c.do("POST", "/v1/auth/verify", "", `{"email":"a@example.com","code":"000000"}`, 401, "invalid_code")
	c.do("GET", "/v1/nothing", "", "", 404, "not_found")

	c.do("POST", "/v1/auth/code", "", `{"email":"a@example.com"}`, 202, "")
	_, header := c.do("POST", "/v1/auth/code", "", `{"email":"a@example.com"}`, 429, "rate_limited")
	if n, err := strconv.Atoi(header.Get("Retry-After")); err != nil || n < 1 || n > 60 {
		t.Errorf("Retry-After = %q", header.Get("Retry-After"))
	}
}

func TestHealthNeedsNoDatabase(t *testing.T) {
	c := &client{t: t, handler: New(Options{Log: slog.New(slog.DiscardHandler)})}
	c.do("GET", "/health", "", "", 200, "")
}

func TestAdminMount(t *testing.T) {
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	c := &client{t: t, handler: New(Options{Log: slog.New(slog.DiscardHandler), Admin: admin})}
	c.do("GET", "/admin/users", "", "", http.StatusTeapot, "")
	c = &client{t: t, handler: New(Options{Log: slog.New(slog.DiscardHandler)})}
	c.do("GET", "/admin/users", "", "", 404, "not_found")
}

func TestPanicBecomes500(t *testing.T) {
	c := &client{t: t, handler: New(Options{Log: slog.New(slog.DiscardHandler)})} // no service to call
	c.do("GET", "/v1/me", "x", "", 500, "internal")
}

func TestClientIP(t *testing.T) {
	const direct = "192.0.2.1"
	for _, tt := range []struct {
		name      string
		hops      int
		forwarded []string
		want      string
	}{
		{"no proxy ignores the header", 0, []string{"1.1.1.1"}, direct},
		{"one proxy", 1, []string{"203.0.113.7"}, "203.0.113.7"},
		{"one proxy, client sent a fake", 1, []string{"1.1.1.1, 203.0.113.7"}, "203.0.113.7"},
		{"fake in a separate header", 1, []string{"1.1.1.1", "203.0.113.7"}, "203.0.113.7"},
		{"two proxies", 2, []string{"1.1.1.1, 203.0.113.7, 10.0.0.1"}, "203.0.113.7"},
		{"IPv6", 1, []string{"2001:db8::1"}, "2001:db8::1"},
		{"header missing", 1, nil, direct},
		{"fewer entries than proxies", 2, []string{"203.0.113.7"}, direct},
		{"not an address", 1, []string{"unknown"}, direct},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = direct + ":1234"
			for _, v := range tt.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := clientIP(r, tt.hops).String(); got != tt.want {
				t.Errorf("clientIP = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestSync(t *testing.T) {
	c := setup(t)
	alice, bob := c.signIn("alice@example.com", "Phone"), c.signIn("bob@example.com", "TV")
	add := `{"since":0,"batch":1,"changes":[{"op":"add","id":"960761d5-0601-11e8-ae97-52543be04c81",
		"station":{"name":"Jazz FM","stream":{"url":"https://radio.test/jazz"}},"position":"V","added_at":"2026-12-01T10:00:00Z"}]}`

	out, _ := c.do("POST", "/v1/me/sync", alice, add, 200, "")
	if out.Version != 1 || len(out.Stations) != 1 || out.Stations[0].Station.Name != "Jazz FM" {
		t.Errorf("sync = %+v", out)
	}
	if out, _ := c.do("POST", "/v1/me/sync", bob, `{"since":0}`, 200, ""); len(out.Stations) != 0 {
		t.Errorf("another user sees %+v", out.Stations)
	}
	c.do("POST", "/v1/me/sync", alice, `{"since":-1}`, 400, "invalid_request")
	c.do("POST", "/v1/me/sync", alice, `{"since":0,"pad":"`+strings.Repeat("a", maxBody)+`"}`, 200, "") // over the usual limit
	c.do("POST", "/v1/me/sync", alice, `{"since":0,"pad":"`+strings.Repeat("a", maxSyncBody)+`"}`, 413, "too_large")
}

func TestSyncSongs(t *testing.T) {
	c := setup(t)
	alice, bob := c.signIn("alice@example.com", "Phone"), c.signIn("bob@example.com", "TV")
	const id = "5e1f1c2a-7d1f-5b7e-9d3a-0c9f3f0f8a11"
	star := `{"since":0,"batch":1,"changes":[{"op":"star","id":"` + id + `","starred_at":"2026-12-27T10:00:00Z","track":{
		"station_id":"960761d5-0601-11e8-ae97-52543be04c81","title":"Feeling Good","raw_title":"NINA SIMONE - Feeling Good",
		"artist":"Nina Simone","cover_url":"https://img.test/1.jpg"}}]}`

	out, _ := c.do("POST", "/v1/me/sync", alice, star, 200, "")
	if out.Version != 1 || len(out.Tracks) != 1 || out.Tracks[0].ID != id || out.Tracks[0].Track.Title != "Feeling Good" {
		t.Errorf("sync = %+v", out)
	}
	if out, _ := c.do("POST", "/v1/me/sync", bob, `{"since":0}`, 200, ""); len(out.Tracks)+len(out.Removed) != 0 {
		t.Errorf("another user sees %+v", out)
	}
	out, _ = c.do("POST", "/v1/me/sync", alice, `{"since":1,"batch":2,"changes":[{"op":"unstar","id":"`+id+`"}]}`, 200, "")
	if len(out.Tracks) != 0 || len(out.Removed) != 1 || out.Removed[0] != id {
		t.Errorf("after removing it: %+v", out)
	}
	c.do("POST", "/v1/me/sync", "", star, 401, "unauthenticated")
	if logs := c.logs.String(); strings.Contains(logs, "status=0") || strings.Contains(logs, "Feeling Good") {
		t.Errorf("logs lack the status or name a song:\n%s", logs)
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
