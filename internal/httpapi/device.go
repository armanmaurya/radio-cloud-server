package httpapi

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
)

// TV sign-in, following the OAuth device authorization grant (RFC 8628). The
// rules are in docs/design.md, step 4.

func (a *api) startDevice(w http.ResponseWriter, r *http.Request) {
	var in struct {
		DeviceName string `json:"device_name"`
	}
	if !readJSON(w, r, maxBody, &in) {
		return
	}
	start, err := a.auth.StartDeviceLogin(r.Context(), in.DeviceName, clientIP(r, a.proxyHops))
	var limited *auth.RateLimitError
	if errors.As(err, &limited) {
		retryAfter(w, limited)
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many sign-ins started. Try again later.")
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	page := a.publicURL + "/device"
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":               start.DeviceCode,
		"user_code":                 auth.FormatUserCode(start.UserCode),
		"verification_uri":          page,
		"verification_uri_complete": page + "?code=" + url.QueryEscape(start.UserCode),
		"expires_in":                int(auth.DeviceLoginLifetime / time.Second),
		"interval":                  int(auth.PollInterval / time.Second),
	})
}

func (a *api) pollDevice(w http.ResponseWriter, r *http.Request) {
	var in struct {
		DeviceCode string `json:"device_code"`
	}
	if !readJSON(w, r, maxBody, &in) {
		return
	}
	token, user, err := a.auth.PollDeviceLogin(r.Context(), in.DeviceCode)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": userJSON(user)})
	case errors.Is(err, auth.ErrAuthorizationPending):
		writeError(w, http.StatusBadRequest, "authorization_pending", "Not approved yet.")
	case errors.Is(err, auth.ErrSlowDown):
		writeError(w, http.StatusBadRequest, "slow_down", "Polling too fast. Wait 5 seconds longer between polls.")
	case errors.Is(err, auth.ErrExpiredToken):
		writeError(w, http.StatusBadRequest, "expired_token", "This sign-in has expired. Start again.")
	case errors.Is(err, auth.ErrAccessDenied):
		writeError(w, http.StatusBadRequest, "access_denied", "The sign-in was denied.")
	default:
		a.fail(w, r, err)
	}
}

func (a *api) findDevice(w http.ResponseWriter, r *http.Request, c caller) {
	d, err := a.auth.FindDeviceLogin(r.Context(), r.PathValue("user_code"), auth.SessionSubject(c.session.ID))
	if err != nil {
		a.failDevice(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_name": d.DeviceName,
		"user_code":   auth.FormatUserCode(d.UserCode),
		"expires_at":  d.ExpiresAt,
	})
}

func (a *api) decideDevice(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		UserCode string `json:"user_code"`
		Approve  *bool  `json:"approve"`
	}
	if !readJSON(w, r, maxBody, &in) {
		return
	}
	if in.Approve == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "approve must be true or false.")
		return
	}
	err := a.auth.DecideDeviceLogin(r.Context(), in.UserCode, c.user.ID, *in.Approve, auth.SessionSubject(c.session.ID))
	if err != nil {
		a.failDevice(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// failDevice is fail with a message that fits wrong user codes.
func (a *api) failDevice(w http.ResponseWriter, r *http.Request, err error) {
	var limited *auth.RateLimitError
	if errors.As(err, &limited) {
		retryAfter(w, limited)
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many wrong codes. Try again later.")
		return
	}
	a.fail(w, r, err)
}

func retryAfter(w http.ResponseWriter, limited *auth.RateLimitError) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(limited.RetryAfter.Seconds()))))
}
