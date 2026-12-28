// Package httpapi is the JSON API used by the app.
package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
	"github.com/armanmaurya/InternetRadio-cloud/internal/site"
)

const (
	maxBody     = 16 << 10
	maxSyncBody = 2 << 20
)

type api struct {
	auth      *auth.Service
	library   *library.Service
	syncs     *syncLimits
	log       *slog.Logger
	proxyHops int
	publicURL string
}

// Options configures the API.
type Options struct {
	Auth    *auth.Service
	Library *library.Service
	Log     *slog.Logger
	// ProxyHops is the number of trusted proxies in front of the server, which
	// decides how the client's IP address is found.
	ProxyHops int
	// PublicURL is the server's address as phones reach it, with no path.
	PublicURL string
	// Admin, if not nil, serves the admin pages under /admin/.
	Admin http.Handler
	// DevicePage, if not nil, serves the TV sign-in approval page under /device.
	DevicePage http.Handler
}

// New returns the API's handler.
func New(o Options) http.Handler {
	a := &api{auth: o.Auth, library: o.Library, syncs: newSyncLimits(), log: o.Log, proxyHops: o.ProxyHops, publicURL: o.PublicURL}

	mux := http.NewServeMux()
	site.Register(mux, o.Auth, func(r *http.Request) netip.Addr { return clientIP(r, o.ProxyHops) }, o.Log)
	mux.HandleFunc("GET /health", a.health)
	mux.HandleFunc("GET /.well-known/assetlinks.json", assetLinks)
	mux.HandleFunc("POST /v1/auth/code", a.requestCode)
	mux.HandleFunc("POST /v1/auth/verify", a.verify)
	mux.HandleFunc("POST /v1/auth/device", a.startDevice)
	mux.HandleFunc("POST /v1/auth/device/token", a.pollDevice)
	mux.HandleFunc("GET /v1/auth/device/{user_code}", a.signedIn(a.findDevice))
	mux.HandleFunc("POST /v1/auth/device/approve", a.signedIn(a.decideDevice))
	mux.HandleFunc("POST /v1/auth/logout", a.signedIn(a.logout))
	mux.HandleFunc("GET /v1/me", a.signedIn(a.me))
	mux.HandleFunc("DELETE /v1/me", a.signedIn(a.deleteMe))
	mux.HandleFunc("GET /v1/me/sessions", a.signedIn(a.sessions))
	mux.HandleFunc("DELETE /v1/me/sessions/{id}", a.signedIn(a.deleteSession))
	mux.HandleFunc("POST /v1/me/sync", a.signedIn(a.sync))
	if o.Admin != nil {
		mux.Handle("/admin/", o.Admin)
	}
	if o.DevicePage != nil {
		mux.Handle("/device", o.DevicePage)
		mux.Handle("/device/", o.DevicePage)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "There is nothing here.")
	})
	return a.logged(mux)
}

// caller is who a signed-in request comes from.
type caller struct {
	user    auth.User
	session auth.Session
}

// signedIn wraps a handler that needs a valid session token.
func (a *api) signedIn(next func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") {
			token = ""
		}
		user, session, err := a.auth.Authenticate(r.Context(), token)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		next(w, r, caller{user, session})
	}
}

// logged records each request and turns a panic into a 500. It logs the route
// pattern, not the URL, and never bodies or headers, to keep private data out.
func (a *api) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		defer func() {
			if v := recover(); v != nil {
				a.log.Error("panic", "route", r.Pattern, "value", v, "stack", string(debug.Stack()))
				if rec.status == 0 {
					writeError(rec, http.StatusInternalServerError, "internal", "Something went wrong.")
				}
			}
			a.log.Info("request", "method", r.Method, "route", r.Pattern, "status", rec.status,
				"ms", time.Since(start).Milliseconds())
		}()
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(rec, r)
	})
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets the standard library reach the original writer.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// fail turns an error into a response. Unexpected errors are logged and hidden.
func (a *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	var limited *auth.RateLimitError
	switch {
	case errors.As(err, &limited):
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(limited.RetryAfter.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many codes requested. Try again later.")
	case errors.Is(err, auth.ErrInvalidEmail):
		writeError(w, http.StatusBadRequest, "invalid_email", "That is not a valid email address.")
	case errors.Is(err, auth.ErrInvalidCode):
		writeError(w, http.StatusUnauthorized, "invalid_code", "That code is wrong or has expired.")
	case errors.Is(err, library.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalid_request", "The sync request is not valid.")
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, library.ErrSignedOut):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthenticated", "Sign in first.")
	case errors.Is(err, auth.ErrInvalidUserCode):
		writeError(w, http.StatusNotFound, "invalid_user_code", "That code is wrong, has expired or was already used.")
	case errors.Is(err, auth.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Not found.")
	default:
		a.log.Error("request failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "Something went wrong.")
	}
}

// readJSON decodes the request body, or responds with an error and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64, into any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(into)
	if err == nil {
		return true
	}
	if errors.As(err, new(*http.MaxBytesError)) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "The request is too large.")
	} else {
		writeError(w, http.StatusBadRequest, "invalid_request", "The request body is not valid JSON.")
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // fails only if the client has gone
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
