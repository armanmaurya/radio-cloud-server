package admin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
)

const boss, alice = "boss@example.com", "alice@example.com"

type outbox struct {
	mu    sync.Mutex
	codes map[string]string
}

func (o *outbox) SendCode(_ context.Context, to, code string, _ time.Duration) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.codes[to] = code
	return nil
}

func (o *outbox) code(to string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.codes[to]
}

type fixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	auth   *auth.Service
	mail   *outbox
	h      *Handler
	cookie string // the admin session cookie, once signed in
}

func setup(t *testing.T, secure bool) *fixture {
	t.Helper()
	pool := dbtest.Migrated(t)
	mail := &outbox{codes: map[string]string{}}
	service := auth.NewService(pool, mail, strings.Repeat("k", 32), 1000)
	f := &fixture{t: t, pool: pool, auth: service, mail: mail}
	f.h = f.handler([]string{boss}, secure)
	return f
}

func (f *fixture) handler(admins []string, secure bool) *Handler {
	return New(Options{DB: f.pool, Auth: f.auth, Admins: admins, Secure: secure,
		ClientIP: func(*http.Request) netip.Addr { return netip.MustParseAddr("198.51.100.4") },
		Log:      slog.New(slog.DiscardHandler)})
}

// do sends a request with the fixture's cookie. A non-nil form is posted.
func (f *fixture) do(method, path string, form url.Values) *http.Response {
	f.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if f.cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: f.cookie})
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w.Result()
}

func (f *fixture) page(method, path string, form url.Values, wantStatus int) string {
	f.t.Helper()
	res := f.do(method, path, form)
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != wantStatus {
		f.t.Fatalf("%s %s = %d, want %d\n%s", method, path, res.StatusCode, wantStatus, b)
	}
	return string(b)
}

func (f *fixture) count(query string, args ...any) (n int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// age makes codes old enough that another may be requested.
func (f *fixture) age() {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `UPDATE otps SET created_at = created_at - interval '2 minutes'`); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) signIn() {
	f.t.Helper()
	f.page("POST", "/admin/login", url.Values{"email": {boss}}, 200)
	res := f.do("POST", "/admin/login/verify", url.Values{"email": {boss}, "code": {f.mail.code(boss)}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/admin/users" {
		f.t.Fatalf("verify = %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	for _, c := range res.Cookies() {
		if c.Name == cookieName {
			f.cookie = c.Value
		}
	}
	if f.cookie == "" {
		f.t.Fatal("no session cookie")
	}
	f.age()
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (f *fixture) csrf() string {
	f.t.Helper()
	m := csrfField.FindStringSubmatch(f.page("GET", "/admin/users", nil, 200))
	if m == nil {
		f.t.Fatal("no csrf token on the page")
	}
	return m[1]
}

// appUser signs a user in to the app and gives them a station.
func (f *fixture) appUser(email, device string) auth.User {
	f.t.Helper()
	ctx := f.t.Context()
	if err := f.auth.RequestCode(ctx, email, netip.MustParseAddr("203.0.113.9")); err != nil {
		f.t.Fatal(err)
	}
	_, user, err := f.auth.Verify(ctx, email, f.mail.code(email), device)
	if err != nil {
		f.t.Fatal(err)
	}
	f.age()
	var sessionID string
	if err := f.pool.QueryRow(ctx, `SELECT id::text FROM sessions WHERE user_id = $1`, user.ID).Scan(&sessionID); err != nil {
		f.t.Fatal(err)
	}
	add, _ := json.Marshal(map[string]any{"op": "add", "id": "0b5f3c1e-8f2d-4c1a-9e7b-2d4f6a8c0e12",
		"station":  map[string]any{"name": "Jazz", "stream": map[string]any{"url": "https://radio.test/jazz"}},
		"position": "V", "added_at": time.Now()})
	_, err = library.NewService(f.pool).Sync(ctx, user.ID, sessionID,
		library.Request{Batch: 1, Changes: []json.RawMessage{add}})
	if err != nil {
		f.t.Fatal(err)
	}
	return user
}

func TestNoAdmins(t *testing.T) {
	if New(Options{}) != nil {
		t.Error("New with no admins must return nil")
	}
}

func TestSignIn(t *testing.T) {
	f := setup(t, true)

	res := f.do("GET", "/admin/users", nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/admin/login" {
		t.Fatalf("signed out = %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
	// no-referrer would make browsers send "Origin: null" with the pages' own forms.
	if p := res.Header.Get("Referrer-Policy"); p != "same-origin" {
		t.Errorf("Referrer-Policy = %q", p)
	}

	// Someone who is not an admin sees the same page, but no code is sent.
	notAdmin := f.page("POST", "/admin/login", url.Values{"email": {alice}}, 200)
	if !strings.Contains(notAdmin, "a 6-digit code is on its way") || f.mail.code(alice) != "" {
		t.Error("a non-admin must get the same page and no code")
	}
	f.page("POST", "/admin/login", url.Values{"email": {"nonsense"}}, 400)

	f.page("POST", "/admin/login", url.Values{"email": {" Boss@Example.com "}}, 200)
	if f.mail.code(boss) == "" {
		t.Fatal("no code sent to the admin")
	}
	f.page("POST", "/admin/login/verify", url.Values{"email": {boss}, "code": {"999999"}}, 401)
	res = f.do("POST", "/admin/login/verify", url.Values{"email": {boss}, "code": {f.mail.code(boss)}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("verify = %d", res.StatusCode)
	}
	var c *http.Cookie
	for _, k := range res.Cookies() {
		if k.Name == cookieName {
			c = k
		}
	}
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/admin" ||
		c.MaxAge != int(sessionLifetime.Seconds()) {
		t.Fatalf("cookie = %+v", c)
	}
	if f.count(`SELECT count(*) FROM users`) != 0 {
		t.Error("admin sign-in must not create an app user")
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'sign_in' AND admin_email = $1 AND ip = '198.51.100.4'`, boss) != 1 {
		t.Error("sign-in not recorded")
	}
	f.cookie = c.Value
	if !strings.Contains(f.page("GET", "/admin/users", nil, 200), boss) {
		t.Error("users page does not show who is signed in")
	}
	if loc := f.do("GET", "/admin/login", nil).Header.Get("Location"); loc != "/admin/users" {
		t.Errorf("login page when signed in redirects to %q", loc)
	}
}

func TestInsecureCookieInDevelopment(t *testing.T) {
	f := setup(t, false)
	f.page("POST", "/admin/login", url.Values{"email": {boss}}, 200)
	res := f.do("POST", "/admin/login/verify", url.Values{"email": {boss}, "code": {f.mail.code(boss)}})
	for _, c := range res.Cookies() {
		if c.Name == cookieName && c.Secure {
			t.Error("cookie is Secure in development")
		}
	}
}

func TestAppCodeOfNonAdminIsNotUsedUp(t *testing.T) {
	f := setup(t, true)
	if err := f.auth.RequestCode(t.Context(), alice, netip.MustParseAddr("203.0.113.9")); err != nil {
		t.Fatal(err)
	}
	f.page("POST", "/admin/login/verify", url.Values{"email": {alice}, "code": {f.mail.code(alice)}}, 401)
	if _, _, err := f.auth.Verify(t.Context(), alice, f.mail.code(alice), "Phone"); err != nil {
		t.Errorf("the app code stopped working: %v", err)
	}
}

func TestDevCodeWorksForAdmins(t *testing.T) {
	f := setup(t, false)
	f.auth.AllowDevCode("000000")
	f.page("POST", "/admin/login", url.Values{"email": {boss}}, 200)
	if res := f.do("POST", "/admin/login/verify", url.Values{"email": {boss}, "code": {"000000"}}); res.StatusCode != http.StatusSeeOther {
		t.Errorf("dev code = %d", res.StatusCode)
	}
}

func TestUsers(t *testing.T) {
	f := setup(t, true)
	user := f.appUser(alice, `<script>alert(1)</script>`)
	f.appUser("bob@example.com", "TV")
	f.signIn()

	list := f.page("GET", "/admin/users", nil, 200)
	if !strings.Contains(list, alice) || !strings.Contains(list, "bob@example.com") {
		t.Errorf("users page lacks users:\n%s", list)
	}
	found := f.page("GET", "/admin/users?q=ALI", nil, 200)
	if !strings.Contains(found, alice) || strings.Contains(found, "bob@example.com") {
		t.Errorf("search for ALI:\n%s", found)
	}
	if strings.Contains(f.page("GET", "/admin/users?q=%25", nil, 200), alice) {
		t.Error("% must be searched for literally")
	}

	detail := f.page("GET", "/admin/users/"+user.ID, nil, 200)
	if strings.Contains(detail, "<script>alert") || !strings.Contains(detail, "&lt;script&gt;") {
		t.Error("device name is not escaped")
	}
	if !strings.Contains(detail, "<dt>Stations</dt><dd>1 · <a href=\"/admin/users/"+user.ID+"/stations\">View stations</a></dd>") || strings.Contains(detail, "radio.test") {
		t.Error("user page must show the station count and no station details")
	}
	f.page("GET", "/admin/users/not-a-uuid", nil, 404)
	f.page("GET", "/admin/users/00000000-0000-0000-0000-000000000000", nil, 404)
	f.page("GET", "/admin/nothing", nil, 404)
}

func TestForms(t *testing.T) {
	f := setup(t, true)
	user := f.appUser(alice, "Phone")
	f.signIn()
	path := "/admin/users/" + user.ID + "/delete"

	f.page("POST", path, url.Values{"confirm": {alice}}, 403)
	f.page("POST", path, url.Values{"confirm": {alice}, "csrf": {"forged"}}, 403)

	r := httptest.NewRequest("POST", path, strings.NewReader(url.Values{"confirm": {alice}, "csrf": {f.csrf()}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://evil.test")
	r.AddCookie(&http.Cookie{Name: cookieName, Value: f.cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("POST from another origin = %d", w.Code)
	}

	saved := f.cookie
	f.cookie = ""
	f.page("POST", path, url.Values{"confirm": {alice}}, 401)
	f.cookie = saved
	if f.count(`SELECT count(*) FROM users`) != 1 {
		t.Error("a refused form deleted the user")
	}
}

func TestDeleteUser(t *testing.T) {
	f := setup(t, true)
	user := f.appUser(alice, "Phone")
	f.signIn()
	csrf := f.csrf()
	path := "/admin/users/" + user.ID + "/delete"

	f.page("POST", path, url.Values{"confirm": {"bob@example.com"}, "csrf": {csrf}}, 400)
	if f.count(`SELECT count(*) FROM users`) != 1 {
		t.Fatal("deleted with the wrong confirmation")
	}
	res := f.do("POST", path, url.Values{"confirm": {" ALICE@example.com"}, "csrf": {csrf}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/admin/users?notice=deleted" {
		t.Fatalf("delete = %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if n := f.count(`SELECT count(*) FROM users`) + f.count(`SELECT count(*) FROM stations`); n != 0 {
		t.Errorf("%d users or stations left", n)
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'delete_user' AND target_email = $1
		AND target_user_id = $2 AND detail = '1 stations, 1 devices'`, alice, user.ID) != 1 {
		t.Error("deletion not recorded")
	}
	if !strings.Contains(f.page("GET", "/admin/audit", nil, 200), alice) {
		t.Error("audit page does not show the deletion")
	}
	f.page("POST", path, url.Values{"confirm": {alice}, "csrf": {csrf}}, 404)
}

func TestSignOutDevice(t *testing.T) {
	f := setup(t, true)
	user := f.appUser(alice, "Pixel")
	other := f.appUser("bob@example.com", "TV")
	f.signIn()
	csrf := f.csrf()
	var mine, theirs string
	f.pool.QueryRow(t.Context(), `SELECT id::text FROM sessions WHERE user_id = $1`, user.ID).Scan(&mine)
	f.pool.QueryRow(t.Context(), `SELECT id::text FROM sessions WHERE user_id = $1`, other.ID).Scan(&theirs)

	// A session must belong to the user in the path.
	f.page("POST", "/admin/users/"+user.ID+"/sessions/"+theirs+"/delete", url.Values{"csrf": {csrf}}, 404)

	res := f.do("POST", "/admin/users/"+user.ID+"/sessions/"+mine+"/delete", url.Values{"csrf": {csrf}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign out device = %d", res.StatusCode)
	}
	if f.count(`SELECT count(*) FROM sessions WHERE user_id = $1`, user.ID) != 0 ||
		f.count(`SELECT count(*) FROM sessions WHERE user_id = $1`, other.ID) != 1 {
		t.Error("wrong sessions deleted")
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'sign_out_device' AND detail = 'Pixel'`) != 1 {
		t.Error("device sign-out not recorded")
	}
}

func TestAccessEnds(t *testing.T) {
	t.Run("sign out", func(t *testing.T) {
		f := setup(t, true)
		f.signIn()
		res := f.do("POST", "/admin/logout", url.Values{"csrf": {f.csrf()}})
		if res.StatusCode != http.StatusSeeOther || f.count(`SELECT count(*) FROM admin_sessions`) != 0 {
			t.Fatalf("logout = %d", res.StatusCode)
		}
		if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'sign_out'`) != 1 {
			t.Error("sign-out not recorded")
		}
		f.page("GET", "/admin/users", nil, 303)
	})
	t.Run("removed from ADMIN_EMAILS", func(t *testing.T) {
		f := setup(t, true)
		f.signIn()
		f.h = f.handler([]string{"someone@example.com"}, true)
		f.page("GET", "/admin/users", nil, 303)
	})
	t.Run("expired", func(t *testing.T) {
		f := setup(t, true)
		f.signIn()
		f.pool.Exec(t.Context(), `UPDATE admin_sessions SET expires_at = now() - interval '1 second'`)
		f.page("GET", "/admin/users", nil, 303)
	})
}

func TestStations(t *testing.T) {
	f := setup(t, true)
	user := f.appUser(alice, "Phone") // has Jazz at position V
	var sessionID string
	f.pool.QueryRow(t.Context(), `SELECT id::text FROM sessions WHERE user_id = $1`, user.ID).Scan(&sessionID)
	change := func(c map[string]any) json.RawMessage { b, _ := json.Marshal(c); return b }
	station := func(name string) map[string]any {
		return map[string]any{"name": name, "stream": map[string]any{"url": "https://radio.test/" + name},
			"region": map[string]any{"country_code": "IT"}, "tags": []string{"pop", "news"}}
	}
	_, err := library.NewService(f.pool).Sync(t.Context(), user.ID, sessionID, library.Request{Since: 1, Batch: 2,
		Changes: []json.RawMessage{
			change(map[string]any{"op": "add", "id": "11111111-1111-4111-8111-111111111111",
				"station": station("<b>Early</b>"), "position": "1", "added_at": time.Now()}),
			change(map[string]any{"op": "add", "id": "22222222-2222-4222-8222-222222222222",
				"station": station("Gone"), "position": "a", "added_at": time.Now()}),
			change(map[string]any{"op": "remove", "id": "22222222-2222-4222-8222-222222222222",
				"station": station("Gone"), "position": "a"}),
		}})
	if err != nil {
		t.Fatal(err)
	}
	f.signIn()

	if strings.Contains(f.page("GET", "/admin/users/"+user.ID, nil, 200), "radio.test") {
		t.Error("the user page must not show stations")
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'view_stations'`) != 0 {
		t.Error("opening the user page recorded a station view")
	}

	list := f.page("GET", "/admin/users/"+user.ID+"/stations", nil, 200)
	early, jazz := strings.Index(list, "&lt;b&gt;Early&lt;/b&gt;"), strings.Index(list, "https://radio.test/jazz")
	if early < 0 || jazz < 0 || early > jazz {
		t.Errorf("stations missing, unescaped or out of order:\n%s", list)
	}
	if strings.Contains(list, "Gone") || !strings.Contains(list, "pop, news") {
		t.Errorf("removed station shown, or tags missing:\n%s", list)
	}
	if strings.Contains(list, "<form method=\"post\" action=\"/admin/users/"+user.ID) {
		t.Error("the stations page must be read-only")
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'view_stations' AND target_email = $1
		AND detail = '2 stations'`, alice) != 1 {
		t.Error("station view not recorded")
	}
	f.page("GET", "/admin/users/00000000-0000-0000-0000-000000000000/stations", nil, 404)
}

// addStations adds stations to a user's library through sync. Each change is
// {id, name, op}; op is "add" or "remove".
func (f *fixture) addStations(user auth.User, batch int64, changes ...[3]string) {
	f.t.Helper()
	var sessionID string
	f.pool.QueryRow(f.t.Context(), `SELECT id::text FROM sessions WHERE user_id = $1`, user.ID).Scan(&sessionID)
	var raw []json.RawMessage
	for _, c := range changes {
		st := map[string]any{"name": c[1], "stream": map[string]any{"url": "https://radio.test/" + c[0][:4]},
			"region": map[string]any{"country_code": "IT"}, "is_custom": strings.HasPrefix(c[0], "c")}
		b, _ := json.Marshal(map[string]any{"op": c[2], "id": c[0], "station": st, "position": "k", "added_at": time.Now()})
		raw = append(raw, b)
	}
	r, err := library.NewService(f.pool).Sync(f.t.Context(), user.ID, sessionID,
		library.Request{Since: 0, Batch: batch, Changes: raw})
	if err != nil || len(r.Refused) > 0 {
		f.t.Fatalf("sync: %v %+v", err, r.Refused)
	}
}

func TestAllStations(t *testing.T) {
	const shared, custom, gone = "aaaaaaaa-1111-4111-8111-111111111111", "cccccccc-2222-4222-8222-222222222222",
		"dddddddd-3333-4333-8333-333333333333"
	f := setup(t, true)
	a, b, c := f.appUser(alice, "Phone"), f.appUser("bob@example.com", "TV"), f.appUser("carol@example.com", "Tab")
	f.addStations(a, 2, [3]string{shared, "Jazz FM", "add"}, [3]string{custom, "My Stream", "add"})
	f.addStations(b, 2, [3]string{shared, "Jazz FM", "add"}, [3]string{gone, "Gone", "add"})
	f.addStations(b, 3, [3]string{gone, "Gone", "remove"})
	f.addStations(c, 2, [3]string{shared, "jazz", "add"})
	f.signIn()

	// appUser also gives every user the same Jazz station, so 3 + 3 + 1 rows.
	list := f.page("GET", "/admin/stations", nil, 200)
	if !strings.Contains(list, "3 different stations, 7 in all libraries together") {
		t.Errorf("totals:\n%s", list)
	}
	first := strings.Index(list, `<a href="/admin/stations/`+shared+`">Jazz FM</a>`)
	if first < 0 || first > strings.Index(list, "My Stream") || !strings.Contains(list, `<td class="num">3</td>`) {
		t.Errorf("the shared station must come first with 3 users and its most common name:\n%s", list)
	}
	if strings.Contains(list, "Gone") || strings.Contains(list, "@example.com</a>") {
		t.Errorf("removed station or user emails on the list:\n%s", list)
	}
	if !strings.Contains(list, `My Stream</a> <span class="tag">custom</span>`) {
		t.Error("custom station not marked")
	}
	found := f.page("GET", "/admin/stations?q=JAZZ%20F", nil, 200)
	if !strings.Contains(found, "Jazz FM") || strings.Contains(found, "My Stream") {
		t.Errorf("search:\n%s", found)
	}
	if !strings.Contains(f.page("GET", "/admin/stations?q=radio.test/cccc", nil, 200), "My Stream") {
		t.Error("search by stream URL")
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action LIKE 'view%'`) != 0 {
		t.Error("the list must not be recorded as viewing anyone's stations")
	}

	detail := f.page("GET", "/admin/stations/"+shared, nil, 200)
	for _, want := range []string{alice, "bob@example.com", "carol@example.com", "<td>jazz</td>"} {
		if !strings.Contains(detail, want) {
			t.Errorf("station page lacks %q:\n%s", want, detail)
		}
	}
	if f.count(`SELECT count(*) FROM admin_audit WHERE action = 'view_station_users' AND detail = $1`,
		"Jazz FM ("+shared+"), 3 users") != 1 {
		t.Error("station view not recorded")
	}
	f.page("GET", "/admin/stations/"+gone, nil, 404)
	f.page("GET", "/admin/stations/nonsense", nil, 404)
}
