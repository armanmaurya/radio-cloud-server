package httpapi

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDeviceLogin(t *testing.T) {
	c := setup(t)
	phone := c.signIn("alice@example.com", "Phone")

	start, _ := c.do("POST", "/v1/auth/device", "", `{"device_name":"Living room TV"}`, 200, "")
	if start.DeviceCode == "" || len(start.UserCode) != 9 || start.UserCode[4] != '-' ||
		start.VerificationURI != "https://radio.test/device" ||
		start.VerificationURIComplete != "https://radio.test/device?code="+strings.ReplaceAll(start.UserCode, "-", "") ||
		start.ExpiresIn != 600 || start.Interval != 5 {
		t.Fatalf("start = %+v", start)
	}
	poll := `{"device_code":"` + start.DeviceCode + `"}`
	c.do("POST", "/v1/auth/device/token", "", poll, 400, "authorization_pending")
	c.do("POST", "/v1/auth/device/token", "", poll, 400, "slow_down")

	// The phone looks the TV up, then approves it.
	found, _ := c.do("GET", "/v1/auth/device/"+strings.ToLower(start.UserCode), phone, "", 200, "")
	if found.DeviceName != "Living room TV" || found.UserCode != start.UserCode || time.Until(found.ExpiresAt) > 10*time.Minute {
		t.Errorf("found = %+v", found)
	}
	c.do("POST", "/v1/auth/device/approve", phone, `{"user_code":"`+start.UserCode+`"}`, 400, "invalid_request")
	c.do("POST", "/v1/auth/device/approve", phone, `{"user_code":"`+start.UserCode+`","approve":true}`, 204, "")
	c.do("POST", "/v1/auth/device/approve", phone, `{"user_code":"`+start.UserCode+`","approve":true}`, 404, "invalid_user_code")

	tv, _ := c.do("POST", "/v1/auth/device/token", "", poll, 200, "")
	if tv.Token == "" || tv.User.Email != "alice@example.com" {
		t.Fatalf("token = %+v", tv)
	}
	c.do("POST", "/v1/auth/device/token", "", poll, 400, "expired_token")
	sessions, _ := c.do("GET", "/v1/me/sessions", tv.Token, "", 200, "")
	if len(sessions.Sessions) != 2 {
		t.Errorf("sessions = %+v", sessions.Sessions)
	}

	// Denied in the app.
	start, _ = c.do("POST", "/v1/auth/device", "", `{"device_name":"TV"}`, 200, "")
	c.do("POST", "/v1/auth/device/approve", phone, `{"user_code":"`+start.UserCode+`","approve":false}`, 204, "")
	c.do("POST", "/v1/auth/device/token", "", `{"device_code":"`+start.DeviceCode+`"}`, 400, "access_denied")

	for _, private := range []string{start.DeviceCode, start.UserCode, strings.ReplaceAll(start.UserCode, "-", ""), tv.Token} {
		if strings.Contains(c.logs.String(), private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

func TestDeviceLoginErrors(t *testing.T) {
	c := setup(t)
	phone := c.signIn("alice@example.com", "Phone")

	c.do("GET", "/v1/auth/device/BBBB-BBBB", "", "", 401, "unauthenticated")
	c.do("POST", "/v1/auth/device/approve", "", `{"user_code":"BBBB-BBBB","approve":true}`, 401, "unauthenticated")
	c.do("POST", "/v1/auth/device/token", "", `{"device_code":"nope"}`, 400, "expired_token")
	c.do("POST", "/v1/auth/device/token", "", `nope`, 400, "invalid_request")
	c.do("POST", "/v1/auth/device", "", `nope`, 400, "invalid_request")

	for range 10 {
		c.do("GET", "/v1/auth/device/BBBB-BBBB", phone, "", 404, "invalid_user_code")
	}
	_, header := c.do("POST", "/v1/auth/device/approve", phone, `{"user_code":"BBBB-BBBB","approve":true}`, 429, "rate_limited")
	if header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}

	for range 20 {
		c.do("POST", "/v1/auth/device", "", `{"device_name":"TV"}`, 200, "")
	}
	_, header = c.do("POST", "/v1/auth/device", "", `{"device_name":"TV"}`, 429, "rate_limited")
	if header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
}

func TestDevicePageMount(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	c := &client{t: t, handler: New(Options{Log: discard(), DevicePage: page})}
	c.do("GET", "/device", "", "", http.StatusTeapot, "")
	c.do("POST", "/device/approve", "", "", http.StatusTeapot, "")
	c.do("GET", "/devices", "", "", 404, "not_found")
}
