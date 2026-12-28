// Package site is the public web pages: the home page, the privacy policy, the
// API docs and deleting an account. See docs/design.md, step 8.
package site

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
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

type handler struct {
	auth     *auth.Service
	clientIP func(*http.Request) netip.Addr
	log      *slog.Logger
	pages    map[string]*template.Template
}

// Register adds the pages to mux.
func Register(mux *http.ServeMux, accounts *auth.Service, clientIP func(*http.Request) netip.Addr, log *slog.Logger) {
	h := &handler{auth: accounts, clientIP: clientIP, log: log, pages: map[string]*template.Template{}}
	for _, name := range []string{"home", "privacy", "docs", "delete", "delete-code", "deleted", "error"} {
		h.pages[name] = template.Must(template.ParseFS(files, "templates/layout.html", "templates/"+name+".html"))
	}
	for path, name := range map[string]string{
		"/{$}": "home", "/privacy": "privacy", "/docs": "docs", "/delete-account": "delete",
	} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			h.render(w, http.StatusOK, name, page{})
		})
	}
	mux.HandleFunc("POST /delete-account", h.form(h.sendCode))
	mux.HandleFunc("POST /delete-account/confirm", h.form(h.deleteAccount))
	for _, name := range []string{"site.css", "icon.png"} {
		mux.HandleFunc("GET /static/"+name, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, files, "static/"+name)
		})
	}
}

// page is what every template gets.
type page struct {
	Email string
	Found bool // there was an account to delete
	Error string
}

// form wraps a handler for a form, which is only taken from this site.
func (h *handler) form(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
				h.render(w, http.StatusForbidden, "error", page{Error: "This form was sent from another site."})
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		next(w, r)
	}
}

// sendCode emails a code. The answer is the same whether or not there is an
// account, or anyone could find out who has one.
func (h *handler) sendCode(w http.ResponseWriter, r *http.Request) {
	p := page{Email: strings.TrimSpace(r.PostFormValue("email"))}
	err := h.auth.RequestCode(r.Context(), p.Email, h.clientIP(r))
	var limited *auth.RateLimitError
	switch {
	case err == nil:
		h.render(w, http.StatusOK, "delete-code", p)
	case errors.Is(err, auth.ErrInvalidEmail):
		p.Error = "That is not a valid email address."
		h.render(w, http.StatusBadRequest, "delete", p)
	case errors.As(err, &limited):
		p.Error = fmt.Sprintf("Too many codes requested. Try again in %s.", wait(limited.RetryAfter))
		h.render(w, http.StatusTooManyRequests, "delete", p)
	default:
		h.fail(w, r, err)
	}
}

func (h *handler) deleteAccount(w http.ResponseWriter, r *http.Request) {
	p := page{Email: strings.TrimSpace(r.PostFormValue("email"))}
	var err error
	p.Found, err = h.auth.DeleteAccountWithCode(r.Context(), p.Email, strings.TrimSpace(r.PostFormValue("code")), h.clientIP(r))
	switch {
	case err == nil:
		h.render(w, http.StatusOK, "deleted", p)
	case errors.Is(err, auth.ErrInvalidCode):
		p.Error = "That code is wrong or has expired."
		h.render(w, http.StatusUnauthorized, "delete-code", p)
	default:
		h.fail(w, r, err)
	}
}

// fail logs an unexpected error and hides it.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("site page failed", "route", r.Pattern, "error", err)
	h.render(w, http.StatusInternalServerError, "error", page{Error: "Something went wrong. Try again in a few minutes."})
}

func (h *handler) render(w http.ResponseWriter, status int, name string, p page) {
	var b strings.Builder
	if err := h.pages[name].ExecuteTemplate(&b, "layout", p); err != nil {
		h.log.Error("render site page", "page", name, "error", err)
		http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		return
	}
	head := w.Header()
	head.Set("Content-Type", "text/html; charset=utf-8")
	head.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	head.Set("X-Content-Type-Options", "nosniff")
	// Not no-referrer: with that, browsers send "Origin: null" on the forms.
	head.Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(b.String()))
}

func wait(d time.Duration) string {
	switch m := int(math.Ceil(d.Minutes())); {
	case m > 90:
		return fmt.Sprintf("%d hours", int(math.Ceil(d.Hours())))
	case m > 1:
		return fmt.Sprintf("%d minutes", m)
	}
	return "a minute"
}
