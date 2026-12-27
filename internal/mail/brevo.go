package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

// Brevo sends email through Brevo's transactional email API.
// See https://developers.brevo.com/reference/sendtransacemail
type Brevo struct {
	apiKey string
	from   *mail.Address
	url    string
	client *http.Client
}

// NewBrevo returns a Brevo mailer. from is an address such as
// "Radio Cloud <noreply@example.com>".
func NewBrevo(apiKey, from string) (*Brevo, error) {
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, errors.New("the sender is not a valid address")
	}
	return &Brevo{
		apiKey: apiKey,
		from:   addr,
		url:    "https://api.brevo.com/v3/smtp/email",
		client: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (m *Brevo) SendCode(ctx context.Context, to, code string, validFor time.Duration) error {
	subject, text := codeEmail(code, validFor)
	sender := map[string]string{"email": m.from.Address}
	if m.from.Name != "" {
		sender["name"] = m.from.Name
	}
	body, err := json.Marshal(map[string]any{
		"sender":      sender,
		"to":          []map[string]string{{"email": to}},
		"subject":     subject,
		"textContent": text,
		// Brevo requires an HTML body. It says the same as the text.
		"htmlContent": codeHTML(code, validFor),
	})
	if err != nil {
		return fmt.Errorf("encode email: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create Brevo request: %w", err)
	}
	req.Header.Set("api-key", m.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("call Brevo: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		// Only the error's code is kept: its message can contain the recipient.
		var problem struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem)
		if resp.StatusCode == http.StatusUnauthorized && strings.Contains(strings.ToLower(problem.Message), "ip address") {
			return fmt.Errorf("Brevo refused the email: status 401 %s: this server's IP address is not in the API key's "+
				"Authorized IPs. Add it in Brevo under Security > Authorized IPs, or turn that setting off", problem.Code)
		}
		return fmt.Errorf("Brevo refused the email: status %d %s", resp.StatusCode, problem.Code)
	}
	return nil
}

// codeHTML is codeEmail's text as simple HTML, with the code large.
func codeHTML(code string, validFor time.Duration) string {
	return fmt.Sprintf(`<p>Your Radio Cloud sign-in code is:</p>
<p style="font-size:28px;font-weight:bold;letter-spacing:4px;font-family:monospace">%s</p>
<p>It expires in %d minutes. If you got more than one, use the newest. If you did not request this, ignore this email.</p>
`, html.EscapeString(code), int(validFor.Minutes()))
}
