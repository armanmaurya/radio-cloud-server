// Package devicepage is the web page where a phone approves a TV signing in.
// The QR code on the TV opens it. The rules are in docs/design.md, step 4.
package devicepage

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
)

//go:embed templates static
var files embed.FS

const maxForm = 16 << 10

// Handler serves /device and everything under it.
type Handler struct {
	auth     *auth.Service
	clientIP func(*http.Request) netip.Addr
	log      *slog.Logger
	pages    map[string]*template.Template
	mux      *http.ServeMux
}

// New returns the approval page.
func New(accounts *auth.Service, clientIP func(*http.Request) netip.Addr, log *slog.Logger) *Handler {
	h := &Handler{auth: accounts, clientIP: clientIP, log: log, pages: map[string]*template.Template{}}
	funcs := template.FuncMap{"minutesLeft": minutesLeft, "showCode": auth.FormatUserCode}
	for _, name := range []string{"enter", "confirm", "code", "done", "denied", "error"} {
		h.pages[name] = template.Must(template.New("").Funcs(funcs).
			ParseFS(files, "templates/layout.html", "templates/"+name+".html"))
	}
	static, _ := fs.Sub(files, "static")
	m := http.NewServeMux()
	m.Handle("GET /device/static/", http.StripPrefix("/device/static/", http.FileServerFS(static)))
	m.HandleFunc("GET /device", h.start)
	m.HandleFunc("POST /device", h.sendCode)
	m.HandleFunc("POST /device/approve", h.approve)
	m.HandleFunc("POST /device/deny", h.deny)
	m.HandleFunc("/device/", func(w http.ResponseWriter, r *http.Request) {
		h.render(w, http.StatusNotFound, "error", page{Error: "There is nothing here."})
	})
	h.mux = m
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The address holds the TV's code, so it must not leak to other sites. Not
	// no-referrer: with that, browsers send "Origin: null" on this page's forms.
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.Method == http.MethodPost {
		// There is no session to steal here, but forms are still only taken from
		// this page, so another site cannot deny a TV's sign-in.
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r) {
			h.render(w, http.StatusForbidden, "error", page{Error: "This form was sent from another site."})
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

// page is what every template gets.
type page struct {
	Code   string // the user code as typed or scanned
	Device auth.DeviceLogin
	Email  string
	Error  string
}

// start shows the TV that the scanned or typed code belongs to, or a box for
// the code.
func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		h.render(w, http.StatusOK, "enter", page{})
		return
	}
	d, ok := h.find(w, r, code)
	if !ok {
		return
	}
	h.render(w, http.StatusOK, "confirm", page{Code: code, Device: d})
}

// sendCode emails a sign-in code to the address given on the confirm page.
func (h *Handler) sendCode(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PostFormValue("code"))
	d, ok := h.find(w, r, code)
	if !ok {
		return
	}
	p := page{Code: code, Device: d, Email: strings.TrimSpace(r.PostFormValue("email"))}
	err := h.auth.RequestCode(r.Context(), p.Email, h.clientIP(r))
	var limited *auth.RateLimitError
	switch {
	case err == nil:
		email, _ := auth.NormalizeEmail(p.Email)
		h.render(w, http.StatusOK, "code", page{Code: code, Device: d, Email: email})
	case errors.Is(err, auth.ErrInvalidEmail):
		p.Error = "That is not a valid email address."
		h.render(w, http.StatusBadRequest, "confirm", p)
	case errors.As(err, &limited):
		p.Error = fmt.Sprintf("Too many codes requested. Try again in %s.", wait(limited.RetryAfter))
		h.render(w, http.StatusTooManyRequests, "confirm", p)
	default:
		h.fail(w, r, err)
	}
}

// approve signs in with the emailed code and approves the TV.
func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PostFormValue("code"))
	email := strings.TrimSpace(r.PostFormValue("email"))
	user, err := h.auth.ApproveDeviceLoginWithCode(r.Context(), code, email,
		strings.TrimSpace(r.PostFormValue("otp")), auth.IPSubject(h.clientIP(r)))
	if errors.Is(err, auth.ErrInvalidCode) {
		// Still waiting, so look it up again to show the TV's name.
		d, ok := h.find(w, r, code)
		if ok {
			h.render(w, http.StatusUnauthorized, "code",
				page{Code: code, Device: d, Email: email, Error: "That code is wrong or has expired."})
		}
		return
	}
	if err != nil {
		h.failCode(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "done", page{Email: user.Email})
}

func (h *Handler) deny(w http.ResponseWriter, r *http.Request) {
	err := h.auth.DenyDeviceLogin(r.Context(), r.PostFormValue("code"), auth.IPSubject(h.clientIP(r)))
	if err != nil {
		h.failCode(w, r, err)
		return
	}
	h.render(w, http.StatusOK, "denied", page{})
}

// find looks up the TV waiting for code. If there is none, it shows the page
// for typing a code, with the reason, and returns false.
func (h *Handler) find(w http.ResponseWriter, r *http.Request, code string) (auth.DeviceLogin, bool) {
	d, err := h.auth.FindDeviceLogin(r.Context(), code, auth.IPSubject(h.clientIP(r)))
	if err != nil {
		h.failCode(w, r, err)
		return auth.DeviceLogin{}, false
	}
	return d, true
}

// failCode shows the page for typing a code, saying what went wrong.
func (h *Handler) failCode(w http.ResponseWriter, r *http.Request, err error) {
	var limited *auth.RateLimitError
	switch {
	case errors.Is(err, auth.ErrInvalidUserCode):
		h.render(w, http.StatusNotFound, "enter", page{Error: "That code is wrong, has expired or was already used. " +
			"Check the code on your TV, or start again there to get a new one."})
	case errors.As(err, &limited):
		h.render(w, http.StatusTooManyRequests, "enter",
			page{Error: fmt.Sprintf("Too many wrong codes. Try again in %s.", wait(limited.RetryAfter))})
	default:
		h.fail(w, r, err)
	}
}

func (h *Handler) render(w http.ResponseWriter, status int, name string, p page) {
	var b strings.Builder
	if err := h.pages[name].ExecuteTemplate(&b, "layout", p); err != nil {
		h.log.Error("render device page", "page", name, "error", err)
		http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(b.String()))
}

// fail logs an unexpected error and hides it.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("device page failed", "route", r.Pattern, "error", err)
	h.render(w, http.StatusInternalServerError, "error", page{Error: "Something went wrong. Try again in a moment."})
}

func wait(d time.Duration) string {
	if m := int(math.Ceil(d.Minutes())); m > 1 {
		return fmt.Sprintf("%d minutes", m)
	}
	return "a minute"
}

func minutesLeft(until time.Time) int {
	return max(int(math.Ceil(time.Until(until).Minutes())), 1)
}
