// Package admin serves HTML pages for looking after accounts. Admins are the
// addresses in ADMIN_EMAILS. The rules are in docs/design.md, step 6.
package admin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
)

const (
	cookieName = "admin_session"
	maxForm    = 16 << 10
)

//go:embed templates static
var files embed.FS

// Options configures the admin pages.
type Options struct {
	DB     *pgxpool.Pool
	Auth   *auth.Service
	Admins []string // in standard form, see auth.NormalizeEmail
	// Password is asked for before a code is sent. Empty means none is needed,
	// which config only allows in development.
	Password string
	// Secure marks the cookie HTTPS-only. Browsers only accept that over HTTPS
	// or from localhost, so it is off in development.
	Secure   bool
	ClientIP func(*http.Request) netip.Addr
	Log      *slog.Logger
	// EmailProvider and EmailDailyLimit are shown on the dashboard's email
	// quota section. Leave EmailDailyLimit zero to hide the limit bar.
	EmailProvider   string
	EmailDailyLimit int
}

// Handler serves everything under /admin/.
type Handler struct {
	db              *pgxpool.Pool
	auth            *auth.Service
	admins          []string
	password        string
	secure          bool
	clientIP        func(*http.Request) netip.Addr
	log             *slog.Logger
	emailProvider   string
	emailDailyLimit int
	pages           map[string]*template.Template
	mux             *http.ServeMux
}

// New returns the admin pages, or nil if there are no admins.
func New(o Options) *Handler {
	if len(o.Admins) == 0 {
		return nil
	}
	h := &Handler{db: o.DB, auth: o.Auth, admins: o.Admins, password: o.Password, secure: o.Secure, clientIP: o.ClientIP, log: o.Log,
		emailProvider: o.EmailProvider, emailDailyLimit: o.EmailDailyLimit,
		pages: map[string]*template.Template{}}
	funcs := template.FuncMap{"when": when, "add": func(a, b int) int { return a + b }}
	for _, page := range []string{"dashboard", "login", "code", "users", "user", "stations", "allstations", "station", "audit", "error"} {
		h.pages[page] = template.Must(template.New("").Funcs(funcs).
			ParseFS(files, "templates/layout.html", "templates/"+page+".html"))
	}

	static, _ := fs.Sub(files, "static")
	m := http.NewServeMux()
	m.Handle("GET /admin/static/", http.StripPrefix("/admin/static/", http.FileServerFS(static)))
	m.HandleFunc("GET /admin/{$}", h.signedIn(h.dashboard))
	m.HandleFunc("GET /admin/login", h.loginPage)
	m.HandleFunc("POST /admin/login", h.requestCode)
	m.HandleFunc("POST /admin/login/verify", h.verify)
	m.HandleFunc("POST /admin/logout", h.signedIn(h.logout))
	m.HandleFunc("GET /admin/users", h.signedIn(h.users))
	m.HandleFunc("GET /admin/users/{id}", h.signedIn(h.userPage))
	m.HandleFunc("GET /admin/users/{id}/stations", h.signedIn(h.stations))
	m.HandleFunc("POST /admin/users/{id}/delete", h.signedIn(h.deleteUser))
	m.HandleFunc("POST /admin/users/{id}/sessions/{session}/delete", h.signedIn(h.signOutDeviceAction))
	m.HandleFunc("GET /admin/stations", h.signedIn(h.allStations))
	m.HandleFunc("GET /admin/stations/{id}", h.signedIn(h.station))
	m.HandleFunc("GET /admin/audit", h.signedIn(h.audit))
	m.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		h.showError(w, r, "", http.StatusNotFound, "There is nothing here.")
	})
	h.mux = m
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Not no-referrer: with that, browsers send "Origin: null" on these pages'
	// own forms, and the check below refuses them.
	w.Header().Set("Referrer-Policy", "same-origin")
	// Forms are only accepted from these pages. Browsers send Origin with every
	// POST; SameSite and the form token cover those that do not.
	if r.Method == http.MethodPost {
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r) {
			h.showError(w, r, "", http.StatusForbidden, "This form was sent from another site.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	}
	h.mux.ServeHTTP(w, r)
}

func sameOrigin(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

// admin is the signed-in admin making a request.
type admin struct {
	sessionID string
	email     string
	csrf      string
}

// signedIn wraps a page that needs an admin. Other visitors are sent to the
// sign-in page, and forms must carry the session's token.
func (h *Handler) signedIn(next func(http.ResponseWriter, *http.Request, admin)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, err := h.current(r)
		if errors.Is(err, errNotFound) {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			} else {
				h.showError(w, r, "", http.StatusUnauthorized, "Your admin session has ended. Sign in again.")
			}
			return
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if r.Method == http.MethodPost && !hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(a.csrf)) {
			h.showError(w, r, a.csrf, http.StatusForbidden, "This form has expired. Go back, reload the page and try again.")
			return
		}
		next(w, r, a)
	}
}

// current returns the signed-in admin, or errNotFound. An address removed from
// ADMIN_EMAILS loses access at once.
func (h *Handler) current(r *http.Request) (admin, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil || cookie.Value == "" {
		return admin{}, errNotFound
	}
	id, email, err := h.sessionEmail(r.Context(), cookie.Value)
	if err != nil {
		return admin{}, err
	}
	if !h.isAdmin(email) {
		return admin{}, errNotFound
	}
	return admin{sessionID: id, email: email, csrf: csrfToken(cookie.Value)}, nil
}

func (h *Handler) isAdmin(email string) bool {
	return slices.Contains(h.admins, email)
}

// csrfToken is derived from the session token, which other sites cannot read.
func csrfToken(sessionToken string) string {
	m := hmac.New(sha256.New, []byte(sessionToken))
	m.Write([]byte("admin form"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (h *Handler) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/admin", MaxAge: maxAge,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteStrictMode,
	})
}

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, err := h.current(r); err == nil {
		http.Redirect(w, r, "/admin/", http.StatusSeeOther)
		return
	}
	h.renderLogin(w, http.StatusOK, "")
}

func (h *Handler) renderLogin(w http.ResponseWriter, status int, problem string) {
	h.render(w, status, "login", page{Error: problem, Data: map[string]any{"Password": h.password != ""}})
}

func (h *Handler) renderCode(w http.ResponseWriter, status int, email, pass, problem string) {
	h.render(w, status, "code", page{Error: problem, Data: map[string]any{"Email": email, "Pass": pass}})
}

// requestCode sends a code only to admins who gave the password, but answers
// the same for anyone so that the page does not reveal who is an admin or
// whether the password was right. That includes when a limit is reached or
// sending fails. All of these are only logged.
func (h *Handler) requestCode(w http.ResponseWriter, r *http.Request) {
	email, err := auth.NormalizeEmail(r.PostFormValue("email"))
	if err != nil {
		h.renderLogin(w, http.StatusBadRequest, "That is not a valid email address.")
		return
	}
	key := []byte(rand.Text()) // makes a pass that will not be accepted
	switch {
	case !h.isAdmin(email):
		h.logRefused(r, "not an admin")
	case !h.rightPassword(r.PostFormValue("password")):
		h.logRefused(r, "wrong password")
	default:
		key = []byte(h.password)
		err := h.auth.RequestAdminCode(r.Context(), email, h.clientIP(r))
		var limited *auth.RateLimitError
		if errors.As(err, &limited) {
			h.log.Warn("admin code not sent: limit reached", "retry_after", limited.RetryAfter.Round(time.Second))
		} else if err != nil {
			h.log.Error("admin code not sent", "error", err)
		}
	}
	h.renderCode(w, http.StatusOK, email, newPass(key, email, time.Now().Add(passLifetime)), "")
}

// logRefused records a failed sign-in, so that an attack can be noticed. It
// leaves out what was typed. Failures are not in the audit log, as anyone could
// fill the database with them.
func (h *Handler) logRefused(r *http.Request, reason string) {
	h.log.Warn("admin sign-in refused", "reason", reason, "ip", h.clientIP(r))
}

// rightPassword compares hashes, so that timing does not reveal the length.
func (h *Handler) rightPassword(given string) bool {
	a, b := sha256.Sum256([]byte(strings.TrimSpace(given))), sha256.Sum256([]byte(h.password))
	return h.password == "" || hmac.Equal(a[:], b[:])
}

// passLifetime is as long as a code lasts.
const passLifetime = 10 * time.Minute

// newPass returns proof, for the code form, that the password was given for
// email.
func newPass(key []byte, email string, expires time.Time) string {
	until := strconv.FormatInt(expires.Unix(), 10)
	m := hmac.New(sha256.New, key)
	m.Write([]byte("admin login\x00" + email + "\x00" + until))
	return until + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (h *Handler) validPass(pass, email string) bool {
	until, _, _ := strings.Cut(pass, ".")
	n, err := strconv.ParseInt(until, 10, 64)
	expires := time.Unix(n, 0)
	return err == nil && time.Now().Before(expires) &&
		hmac.Equal([]byte(pass), []byte(newPass([]byte(h.password), email, expires)))
}

func (h *Handler) verify(w http.ResponseWriter, r *http.Request) {
	email, err := auth.NormalizeEmail(r.PostFormValue("email"))
	if err != nil {
		h.renderLogin(w, http.StatusBadRequest, "That is not a valid email address.")
		return
	}
	pass := r.PostFormValue("pass")
	const wrong = "That did not work. The code may be wrong or expired, or the email or password was wrong."
	// Checked first, so guesses without the password do not count against a
	// real code.
	if !h.isAdmin(email) || !h.validPass(pass, email) {
		reason := "no valid password step"
		if !h.isAdmin(email) {
			reason = "not an admin"
		}
		h.logRefused(r, reason)
		h.renderCode(w, http.StatusUnauthorized, email, pass, wrong)
		return
	}
	if _, err := h.auth.CheckAdminCode(r.Context(), email, strings.TrimSpace(r.PostFormValue("code"))); err != nil {
		if errors.Is(err, auth.ErrInvalidCode) {
			h.logRefused(r, "wrong code")
			h.renderCode(w, http.StatusUnauthorized, email, pass, wrong)
		} else {
			h.fail(w, r, err)
		}
		return
	}
	token, err := h.createSession(r.Context(), email, h.clientIP(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.setCookie(w, token, int(sessionLifetime.Seconds()))
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

func (h *Handler) dashboard(w http.ResponseWriter, r *http.Request, a admin) {
	stats, err := h.dashboardStats(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	days, err := h.signups(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	entries, more, err := h.listAudit(r.Context(), 0)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	const recentLimit = 10
	recentMore := more || len(entries) > recentLimit
	entries = entries[:min(len(entries), recentLimit)]
	h.render(w, http.StatusOK, "dashboard", page{Admin: a.email, CSRF: a.csrf, Nav: "dashboard",
		Data: map[string]any{
			"Stats":           stats,
			"Warnings":        warnings(stats, h.emailDailyLimit),
			"Signups":         newChart(days),
			"EmailsToday":     stats.EmailsTodayApp + stats.EmailsTodayAdmin,
			"EmailProvider":   h.emailProvider,
			"EmailDailyLimit": h.emailDailyLimit,
			"Entries":         entries,
			"More":            recentMore,
		}})
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request, a admin) {
	if err := h.deleteSession(r.Context(), a.sessionID, a.email, h.clientIP(r)); err != nil {
		h.fail(w, r, err)
		return
	}
	h.setCookie(w, "", -1)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (h *Handler) users(w http.ResponseWriter, r *http.Request, a admin) {
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	n := pageNumber(r)
	list, more, err := h.listUsers(r.Context(), search, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	notice := ""
	if r.URL.Query().Get("notice") == "deleted" {
		notice = "The account was deleted."
	}
	h.render(w, http.StatusOK, "users", page{Admin: a.email, CSRF: a.csrf, Nav: "users", Notice: notice,
		Data: map[string]any{"Users": list, "Search": search, "Page": n, "More": more}})
}

func (h *Handler) userPage(w http.ResponseWriter, r *http.Request, a admin) {
	h.showUser(w, r, a, http.StatusOK, "")
}

func (h *Handler) showUser(w http.ResponseWriter, r *http.Request, a admin, status int, problem string) {
	u, err := h.user(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		h.showError(w, r, a.csrf, http.StatusNotFound, "There is no such user. They may have been deleted.")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	devices, err := h.auth.Sessions(r.Context(), u.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, status, "user", page{Admin: a.email, CSRF: a.csrf, Nav: "users", Error: problem,
		Data: map[string]any{"User": u, "Devices": devices}})
}

// stations shows a user's stations, read-only. Each view is recorded.
func (h *Handler) stations(w http.ResponseWriter, r *http.Request, a admin) {
	u, err := h.user(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		h.showError(w, r, a.csrf, http.StatusNotFound, "There is no such user. They may have been deleted.")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	list, err := h.viewStations(r.Context(), a.email, u, h.clientIP(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "stations", page{Admin: a.email, CSRF: a.csrf, Nav: "users",
		Data: map[string]any{"User": u, "Stations": list}})
}

// allStations lists stations over all libraries, without saying whose they are.
func (h *Handler) allStations(w http.ResponseWriter, r *http.Request, a admin) {
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	n := pageNumber(r)
	groups, more, distinct, total, err := h.listStationGroups(r.Context(), search, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "allstations", page{Admin: a.email, CSRF: a.csrf, Nav: "stations",
		Data: map[string]any{"Stations": groups, "Search": search, "Page": n, "More": more,
			"Distinct": distinct, "Total": total}})
}

// station shows who has a station. Each view is recorded.
func (h *Handler) station(w http.ResponseWriter, r *http.Request, a admin) {
	group, holders, err := h.viewHolders(r.Context(), a.email, r.PathValue("id"), h.clientIP(r))
	if errors.Is(err, errNotFound) {
		h.showError(w, r, a.csrf, http.StatusNotFound, "No library has this station.")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "station", page{Admin: a.email, CSRF: a.csrf, Nav: "stations",
		Data: map[string]any{"Station": group, "Holders": holders}})
}

func (h *Handler) deleteUser(w http.ResponseWriter, r *http.Request, a admin) {
	u, err := h.user(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		h.showError(w, r, a.csrf, http.StatusNotFound, "There is no such user. They may have been deleted.")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if strings.ToLower(strings.TrimSpace(r.PostFormValue("confirm"))) != u.Email {
		h.showUser(w, r, a, http.StatusBadRequest, "The email you typed does not match. Nothing was deleted.")
		return
	}
	ip := h.clientIP(r)
	detail := fmt.Sprintf("%d stations, %d devices", u.Stations, u.Devices)
	err = h.auth.DeleteAccountWith(r.Context(), u.ID, func(ctx context.Context, tx pgx.Tx) error {
		return audit(ctx, tx, a.email, actionDeleteUser, u.ID, u.Email, detail, ip)
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/users?notice=deleted", http.StatusSeeOther)
}

func (h *Handler) signOutDeviceAction(w http.ResponseWriter, r *http.Request, a admin) {
	u, err := h.user(r.Context(), r.PathValue("id"))
	if err == nil {
		err = h.signOutDevice(r.Context(), a.email, u, r.PathValue("session"), h.clientIP(r))
	}
	if errors.Is(err, errNotFound) {
		h.showError(w, r, a.csrf, http.StatusNotFound, "That device is already signed out.")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/users/"+url.PathEscape(u.ID), http.StatusSeeOther)
}

func (h *Handler) audit(w http.ResponseWriter, r *http.Request, a admin) {
	n := pageNumber(r)
	entries, more, err := h.listAudit(r.Context(), n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "audit", page{Admin: a.email, CSRF: a.csrf, Nav: "audit",
		Data: map[string]any{"Entries": entries, "Page": n, "More": more}})
}

// page is what every template gets.
type page struct {
	Admin  string // empty when signed out
	CSRF   string
	Nav    string // the menu entry to mark as current
	Notice string
	Error  string
	Data   any
}

func (h *Handler) render(w http.ResponseWriter, status int, name string, p page) {
	var b strings.Builder
	if err := h.pages[name].ExecuteTemplate(&b, "layout", p); err != nil {
		h.log.Error("render admin page", "page", name, "error", err)
		http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(b.String()))
}

func (h *Handler) showError(w http.ResponseWriter, r *http.Request, csrf string, status int, message string) {
	p := page{CSRF: csrf, Error: message}
	if csrf != "" {
		if a, err := h.current(r); err == nil {
			p.Admin = a.email
		}
	}
	h.render(w, status, "error", p)
}

// fail logs an unexpected error and hides it.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("admin request failed", "route", r.Pattern, "error", err)
	h.showError(w, r, "", http.StatusInternalServerError, "Something went wrong. The details are in the server log.")
}

func pageNumber(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 0 || n > 1_000_000 {
		return 0
	}
	return n
}

func when(t any) string {
	switch v := t.(type) {
	case time.Time:
		return v.UTC().Format("2006-01-02 15:04 UTC")
	case *time.Time:
		if v == nil {
			return "never"
		}
		return v.UTC().Format("2006-01-02 15:04 UTC")
	}
	return ""
}
