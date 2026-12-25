package mail

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeBrevo returns a mailer that talks to handler instead of Brevo.
func fakeBrevo(t *testing.T, from string, handler http.HandlerFunc) *Brevo {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	m, err := NewBrevo("xkeysib-secret", from)
	if err != nil {
		t.Fatal(err)
	}
	m.url = srv.URL + "/v3/smtp/email"
	return m
}

func TestBrevoRequest(t *testing.T) {
	var got *http.Request
	var body []byte
	m := fakeBrevo(t, "Radio Cloud <noreply@radio.test>", func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"messageId":"<1@smtp-relay.mailin.fr>"}`)
	})
	if err := m.SendCode(t.Context(), "a@example.com", "012345", 10*time.Minute); err != nil {
		t.Fatal(err)
	}

	if got.Method != http.MethodPost || got.URL.Path != "/v3/smtp/email" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	for header, want := range map[string]string{"api-key": "xkeysib-secret", "Content-Type": "application/json"} {
		if v := got.Header.Get(header); v != want {
			t.Errorf("%s = %q, want %q", header, v, want)
		}
	}

	var msg struct {
		Sender struct{ Name, Email string }
		To     []struct{ Email string }
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(body, &raw)
	if msg.Sender.Name != "Radio Cloud" || msg.Sender.Email != "noreply@radio.test" {
		t.Errorf("sender = %+v", msg.Sender)
	}
	if len(msg.To) != 1 || msg.To[0].Email != "a@example.com" {
		t.Errorf("to = %+v", msg.To)
	}
	subject, _ := raw["subject"].(string)
	text, _ := raw["textContent"].(string)
	htmlBody, _ := raw["htmlContent"].(string)
	if subject == "" || strings.Contains(subject, "012345") {
		t.Errorf("subject = %q, want one without the code", subject)
	}
	for _, part := range []string{text, htmlBody} {
		if !strings.Contains(part, "012345") || !strings.Contains(part, "10 minutes") {
			t.Errorf("body %q lacks the code or how long it lasts", part)
		}
	}
	if !strings.HasPrefix(htmlBody, "<p>") {
		t.Errorf("htmlContent = %q", htmlBody)
	}
}

func TestBrevoSenderWithoutName(t *testing.T) {
	var body []byte
	m := fakeBrevo(t, "noreply@radio.test", func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	})
	if err := m.SendCode(t.Context(), "a@example.com", "012345", time.Minute); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"sender":{"email":"noreply@radio.test"}`) {
		t.Errorf("body = %s", body)
	}
	if _, err := NewBrevo("k", "not an address"); err == nil {
		t.Error("want an error for a bad sender")
	}
}

func TestBrevoErrors(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		want   []string
	}{
		{401, `{"code":"unauthorized","message":"unrecognised IP address 198.51.100.4"}`,
			[]string{"401", "unauthorized", "Authorized IPs"}},
		{401, `{"code":"unauthorized","message":"Key not found"}`, []string{"401", "unauthorized"}},
		{400, `{"code":"invalid_parameter","message":"email is not valid for a@example.com, code 012345"}`,
			[]string{"400", "invalid_parameter"}},
		{402, `not json`, []string{"402"}},
	} {
		m := fakeBrevo(t, "noreply@radio.test", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tt.status)
			io.WriteString(w, tt.body)
		})
		err := m.SendCode(t.Context(), "a@example.com", "012345", time.Minute)
		if err == nil {
			t.Fatalf("%d: want an error", tt.status)
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
		if tt.body == `{"code":"unauthorized","message":"Key not found"}` && strings.Contains(err.Error(), "Authorized IPs") {
			t.Errorf("error %q blames the IP for a bad key", err)
		}
		for _, private := range []string{"a@example.com", "012345", "xkeysib-secret"} {
			if strings.Contains(err.Error(), private) {
				t.Errorf("error %q reveals %q", err, private)
			}
		}
	}
}
