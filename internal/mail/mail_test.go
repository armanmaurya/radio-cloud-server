package mail

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTerminalPrintsCode(t *testing.T) {
	var out strings.Builder
	if err := NewTerminal(&out).SendCode(t.Context(), "a@example.com", "012345", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a@example.com", "012345"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q does not contain %q", out.String(), want)
		}
	}
}

// fakeResend returns a mailer that talks to handler instead of Resend.
func fakeResend(t *testing.T, handler http.HandlerFunc) *Resend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	m := NewResend("re_secret", "InternetRadio <login@radio.test>")
	m.url = srv.URL + "/emails"
	return m
}

func TestResendRequest(t *testing.T) {
	var got *http.Request
	var body []byte
	m := fakeResend(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		io.WriteString(w, `{"id":"1"}`)
	})
	if err := m.SendCode(t.Context(), "a@example.com", "012345", 10*time.Minute); err != nil {
		t.Fatal(err)
	}

	if got.Method != http.MethodPost || got.URL.Path != "/emails" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	for header, want := range map[string]string{
		"Authorization": "Bearer re_secret",
		"Content-Type":  "application/json",
		"User-Agent":    "InternetRadio-cloud", // Resend rejects requests without one
	} {
		if v := got.Header.Get(header); v != want {
			t.Errorf("%s = %q, want %q", header, v, want)
		}
	}

	var msg struct {
		From, Subject, Text string
		To                  []string
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.From != "InternetRadio <login@radio.test>" || len(msg.To) != 1 || msg.To[0] != "a@example.com" {
		t.Errorf("from = %q, to = %q", msg.From, msg.To)
	}
	if msg.Subject == "" || strings.Contains(msg.Subject, "012345") {
		t.Errorf("subject = %q, want one without the code", msg.Subject)
	}
	if !strings.Contains(msg.Text, "012345") || !strings.Contains(msg.Text, "10 minutes") {
		t.Errorf("text = %q, want the code and how long it lasts", msg.Text)
	}
}

func TestResendErrorsAreSafeToLog(t *testing.T) {
	m := fakeResend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"statusCode":429,"name":"daily_quota_exceeded","message":"cannot send 012345 to a@example.com"}`)
	})
	err := m.SendCode(t.Context(), "a@example.com", "012345", 10*time.Minute)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"429", "daily_quota_exceeded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	for _, private := range []string{"a@example.com", "012345", "re_secret"} {
		if strings.Contains(err.Error(), private) {
			t.Errorf("error %q reveals %q", err, private)
		}
	}
}

func TestResendStopsWhenCancelled(t *testing.T) {
	m := fakeResend(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.SendCode(ctx, "a@example.com", "012345", time.Minute); err == nil {
		t.Error("want an error")
	}
}
