package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
)

type userJSON struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
}

type sessionJSON struct {
	ID         string    `json:"id"`
	DeviceName string    `json:"device_name"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	Current    bool      `json:"current"`
}

// health only says that the server is running. It leaves the database alone so
// that frequent checks do not keep a serverless one awake.
func (a *api) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *api) requestCode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if !readJSON(w, r, maxBody, &in) {
		return
	}
	if err := a.auth.RequestCode(r.Context(), in.Email, clientIP(r, a.proxyHops)); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (a *api) verify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email      string `json:"email"`
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
	}
	if !readJSON(w, r, maxBody, &in) {
		return
	}
	token, user, err := a.auth.Verify(r.Context(), in.Email, in.Code, in.DeviceName, clientIP(r, a.proxyHops))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": userJSON(user)})
}

func (a *api) logout(w http.ResponseWriter, r *http.Request, c caller) {
	err := a.auth.DeleteSession(r.Context(), c.user.ID, c.session.ID)
	if err != nil && !errors.Is(err, auth.ErrNotFound) { // already gone is fine
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) me(w http.ResponseWriter, r *http.Request, c caller) {
	writeJSON(w, http.StatusOK, map[string]any{"user": userJSON(c.user)})
}

func (a *api) deleteMe(w http.ResponseWriter, r *http.Request, c caller) {
	if err := a.auth.DeleteAccount(r.Context(), c.user.ID); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) sessions(w http.ResponseWriter, r *http.Request, c caller) {
	list, err := a.auth.Sessions(r.Context(), c.user.ID)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := make([]sessionJSON, len(list))
	for i, s := range list {
		out[i] = sessionJSON{s.ID, s.DeviceName, s.CreatedAt, s.LastUsedAt, s.ID == c.session.ID}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (a *api) deleteSession(w http.ResponseWriter, r *http.Request, c caller) {
	if err := a.auth.DeleteSession(r.Context(), c.user.ID, r.PathValue("id")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) sync(w http.ResponseWriter, r *http.Request, c caller) {
	if wait := a.syncs.start(c.user.ID); wait > 0 {
		retryAfter(w, &auth.RateLimitError{RetryAfter: wait})
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too much syncing. Try again later.")
		return
	}
	// A whole library over a slow connection needs longer than other requests.
	// Failing to extend the deadline only means keeping the usual one.
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(time.Minute))
	_ = control.SetWriteDeadline(time.Now().Add(2 * time.Minute))

	var in library.Request
	if !readJSON(w, r, maxSyncBody, &in) {
		return
	}
	result, err := a.library.Sync(r.Context(), c.user.ID, c.session.ID, in)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.syncs.sent(c.user.ID, len(result.Stations))
	writeJSON(w, http.StatusOK, result)
}
