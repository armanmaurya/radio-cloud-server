// Package admin serves HTML pages for looking after accounts. Admins are the
// addresses in ADMIN_EMAILS. The rules are in docs/design.md, step 6.
package admin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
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

const cookieName = "admin_session"

//go:embed templates static
var files embed.FS

// Options configures the admin pages.
type Options struct {
	DB     *pgxpool.Pool
	Auth   *auth.Service
	Admins []string // in standard form, see auth.NormalizeEmail
	// Secure marks the cookie HTTPS-only. Browsers only accept that over HTTPS
	// or from localhost, so it is off in development.
	Secure   bool
	ClientIP func(*http.Request) netip.Addr
	Log      *slog.Logger
}

// Handler serves everything under /admin/.
type Handler struct {
	db       *pgxpool.Pool
	auth     *auth.Service
	admins   []string
	secure   bool
	clientIP func(*http.Request) netip.Addr
	log      *slog.Logger
	pages    map[string]*template.Template
	mux      *http.ServeMux
}

// New returns the admin pages, or nil if there are no admins.
func New(o Options) *Handler {
	if len(o.Admins) == 0 {
		return nil
	}
	h := &Handler{db: o.DB, auth: o.Auth, admins: o.Admins, secure: o.Secure, clientIP: o.ClientIP, log: o.Log,
		pages: map[string]*template.Template{}}
	funcs := template.FuncMap{"when": when, "add": func(a, b int) int { return a + b }}
	for _, page := range []string{"login", "code", "users", "user", "stations", "allstations", "station", "audit", "error"} {
		h.pages[page] = template.Must(template.New("").Funcs(funcs).
			ParseFS(files, "templates/layout.html", "templates/"+page+".html"))
	}

	static, _ := fs.Sub(files, "static")
	m := http.NewServeMux()
	m.Handle("GET /admin/static/", http.StripPrefix("/admin/static/", http.FileServerFS(static)))
	m.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
	})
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
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	h.render(w, http.StatusOK, "login", page{})
}

// requestCode sends a code only to admins, but answers the same for anyone so
// that the page does not reveal who is an admin.
func (h *Handler) requestCode(w http.ResponseWriter, r *http.Request) {
	email, err := auth.NormalizeEmail(r.PostFormValue("email"))
	if err != nil {
		h.render(w, http.StatusBadRequest, "login", page{Error: "That is not a valid email address."})
		return
	}
	if h.isAdmin(email) {
		err := h.auth.RequestCode(r.Context(), email, h.clientIP(r))
		var limited *auth.RateLimitError
		if errors.As(err, &limited) {
			minutes := int(math.Ceil(limited.RetryAfter.Minutes()))
			h.render(w, http.StatusTooManyRequests, "login",
				page{Error: fmt.Sprintf("Too many codes requested. Try again in %d minutes.", minutes)})
			return
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.render(w, http.StatusOK, "code", page{Data: email})
}

func (h *Handler) verify(w http.ResponseWriter, r *http.Request) {
	email, err := auth.NormalizeEmail(r.PostFormValue("email"))
	if err != nil {
		h.render(w, http.StatusBadRequest, "login", page{Error: "That is not a valid email address."})
		return
	}
	wrong := page{Data: email, Error: "That code is wrong or has expired."}
	// Checked first, so a code requested in the app for another address is not
	// used up here.
	if !h.isAdmin(email) {
		h.render(w, http.StatusUnauthorized, "code", wrong)
		return
	}
	if _, err := h.auth.CheckCode(r.Context(), email, strings.TrimSpace(r.PostFormValue("code"))); err != nil {
		if errors.Is(err, auth.ErrInvalidCode) {
			h.render(w, http.StatusUnauthorized, "code", wrong)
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
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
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
