// Package mail sends sign-in codes by email.
package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Mailer sends a sign-in code that stays valid for the given time.
type Mailer interface {
	SendCode(ctx context.Context, to, code string, validFor time.Duration) error
}

// Terminal prints codes instead of emailing them. It is for development only.
type Terminal struct {
	out io.Writer
}

func NewTerminal(out io.Writer) *Terminal {
	return &Terminal{out: out}
}

func (m *Terminal) SendCode(_ context.Context, to, code string, _ time.Duration) error {
	_, err := fmt.Fprintf(m.out, "\n  Sign-in code for %s: %s\n\n", to, code)
	return err
}

// codeEmail is the subject and text of a sign-in code email, the same for
// every provider. The subject leaves the code out.
func codeEmail(code string, validFor time.Duration) (subject, text string) {
	return "Your Radio Cloud sign-in code", fmt.Sprintf("Your Radio Cloud sign-in code is:\n\n"+
		"%s\n\n"+
		"It expires in %d minutes. If you got more than one, use the newest. "+
		"If you did not request this, ignore this email.\n",
		code, int(validFor.Minutes()))
}

// Resend sends email through Resend's HTTP API.
// See https://resend.com/docs/api-reference/emails/send-email
type Resend struct {
	apiKey string
	from   string
	url    string
	client *http.Client
}

func NewResend(apiKey, from string) *Resend {
	return &Resend{
		apiKey: apiKey,
		from:   from,
		url:    "https://api.resend.com/emails",
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (m *Resend) SendCode(ctx context.Context, to, code string, validFor time.Duration) error {
	subject, text := codeEmail(code, validFor)
	body, err := json.Marshal(map[string]any{
		"from":    m.from,
		"to":      []string{to},
		"subject": subject,
		"text":    text,
	})
	if err != nil {
		return fmt.Errorf("encode email: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create Resend request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "InternetRadio-cloud") // required by Resend

	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("call Resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		// Only the error's name is kept: its message can contain the recipient.
		var problem struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem)
		return fmt.Errorf("Resend refused the email: status %d %s", resp.StatusCode, problem.Name)
	}
	return nil
}
