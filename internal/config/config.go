// Package config reads the server's settings from environment variables.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Development is the APP_ENV value for local work.
const Development = "development"

// Email providers, for EMAIL_PROVIDER.
const (
	Resend = "resend"
	Brevo  = "brevo"
)

// Values from .env.example, which must never be used for real.
const (
	placeholderAPIKey      = "re_your_api_key_here"
	placeholderBrevoAPIKey = "xkeysib-your_api_key_here"
	placeholderDomain      = "your-domain.example"
	placeholderSecret      = "replace-with-output-of-openssl-rand-hex-32"
	minAdminPassword       = 32
)

// Config holds the server's settings.
type Config struct {
	Env         string
	DatabaseURL string
	HTTPAddr    string

	// TrustedProxyHops is how many proxies in front of the server add to
	// X-Forwarded-For. Zero means clients connect directly.
	TrustedProxyHops int

	OTPSecret       string // key for hashing sign-in codes
	EmailDailyLimit int    // most codes sent per UTC day, over all users

	// PrintEmails means codes go to the terminal and the provider settings
	// are empty. It is always true in development and never true elsewhere.
	PrintEmails   bool
	EmailProvider string // Resend or Brevo
	ResendAPIKey  string
	BrevoAPIKey   string
	EmailFrom     string

	// DevSigninCode is accepted as well as real codes. It is only ever set in
	// development, with the server listening on loopback.
	DevSigninCode string

	// AdminEmails may use the admin pages. Empty turns the pages off.
	AdminEmails []string
	// AdminPassword is needed as well as an emailed code to sign in to the admin
	// pages. It may only be empty in development, or with no admins.
	AdminPassword string

	// PublicBaseURL is the server's address as phones reach it, such as
	// https://example.com, with no path. TV sign-in links and QR codes use it.
	PublicBaseURL string
}

// Load reads settings from the environment, filling in unset ones from a .env
// file in the working directory if there is one.
func Load() (Config, error) {
	// godotenv errors can quote the file's contents, so the cause is not included.
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Config{}, errors.New("could not read .env: check its permissions and syntax")
	}

	cfg := Config{
		Env:         os.Getenv("APP_ENV"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
	}
	for name, value := range map[string]string{
		"APP_ENV":      cfg.Env,
		"DATABASE_URL": cfg.DatabaseURL,
	} {
		if value == "" {
			return Config{}, fmt.Errorf("%s is not set", name)
		}
	}

	// Hosts such as Cloud Run say which port to use through PORT.
	cfg.HTTPAddr = os.Getenv("HTTP_ADDR")
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = ":" + cmp.Or(os.Getenv("PORT"), "8080")
	}
	if v := os.Getenv("TRUSTED_PROXY_HOPS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Config{}, errors.New("TRUSTED_PROXY_HOPS must be a whole number, 0 or more")
		}
		cfg.TrustedProxyHops = n
	}

	cfg.OTPSecret = os.Getenv("OTP_SECRET")
	if len(cfg.OTPSecret) < 32 || cfg.OTPSecret == placeholderSecret {
		return Config{}, errors.New("OTP_SECRET is too short or still the placeholder: generate one with openssl rand -hex 32")
	}

	cfg.EmailProvider = cmp.Or(strings.ToLower(strings.TrimSpace(os.Getenv("EMAIL_PROVIDER"))), Resend)
	if cfg.EmailProvider != Resend && cfg.EmailProvider != Brevo {
		return Config{}, errors.New("EMAIL_PROVIDER must be resend or brevo")
	}

	// Just under each free plan's daily sends: 100 for Resend, 300 for Brevo.
	cfg.EmailDailyLimit = 90
	if cfg.EmailProvider == Brevo {
		cfg.EmailDailyLimit = 290
	}
	if v := os.Getenv("EMAIL_DAILY_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, errors.New("EMAIL_DAILY_LIMIT must be a whole number above 0")
		}
		cfg.EmailDailyLimit = n
	}

	cfg.DevSigninCode = os.Getenv("DEV_SIGNIN_CODE")
	if cfg.DevSigninCode != "" {
		if !sixDigits.MatchString(cfg.DevSigninCode) {
			return Config{}, errors.New("DEV_SIGNIN_CODE must be 6 digits")
		}
		if cfg.Env != Development {
			return Config{}, errors.New("DEV_SIGNIN_CODE is only allowed when APP_ENV=development")
		}
		if !loopback(cfg.HTTPAddr) {
			return Config{}, errors.New("DEV_SIGNIN_CODE needs HTTP_ADDR on loopback, such as 127.0.0.1:8080, so that no other machine can use it")
		}
	}

	for _, email := range strings.Split(os.Getenv("ADMIN_EMAILS"), ",") {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" {
			continue
		}
		if addr, err := mail.ParseAddress(email); err != nil || addr.Address != email {
			return Config{}, errors.New("ADMIN_EMAILS must be plain addresses separated by commas")
		}
		cfg.AdminEmails = append(cfg.AdminEmails, email)
	}

	cfg.AdminPassword = strings.TrimSpace(os.Getenv("ADMIN_PASSWORD"))
	if cfg.AdminPassword == "" {
		if len(cfg.AdminEmails) > 0 && cfg.Env != Development {
			return Config{}, errors.New("ADMIN_PASSWORD is not set, and ADMIN_EMAILS needs it: generate one with openssl rand -hex 32")
		}
	} else if len(cfg.AdminPassword) < minAdminPassword || cfg.AdminPassword == placeholderSecret {
		return Config{}, errors.New("ADMIN_PASSWORD is too short or still the placeholder: generate one with openssl rand -hex 32")
	}

	cfg.PublicBaseURL = strings.TrimSuffix(os.Getenv("PUBLIC_BASE_URL"), "/")
	if cfg.PublicBaseURL == "" && cfg.Env == Development {
		_, port, _ := net.SplitHostPort(cfg.HTTPAddr)
		cfg.PublicBaseURL = "http://localhost:" + cmp.Or(port, "8080")
	}
	if err := checkBaseURL(cfg.PublicBaseURL, cfg.Env == Development); err != nil {
		return Config{}, err
	}

	// Development never sends real email, even if a real key is set.
	if cfg.Env == Development {
		cfg.PrintEmails = true
		return cfg, nil
	}

	from := os.Getenv("EMAIL_FROM")
	if addr, err := mail.ParseAddress(from); err != nil || strings.HasSuffix(addr.Address, "@"+placeholderDomain) {
		return Config{}, errors.New("EMAIL_FROM is not a valid sender address, or is still the placeholder")
	}
	cfg.EmailFrom = from
	switch cfg.EmailProvider {
	case Resend:
		cfg.ResendAPIKey = os.Getenv("RESEND_API_KEY")
		if cfg.ResendAPIKey == "" || cfg.ResendAPIKey == placeholderAPIKey {
			return Config{}, errors.New("RESEND_API_KEY is not set, or is still the placeholder")
		}
	case Brevo:
		cfg.BrevoAPIKey = os.Getenv("BREVO_API_KEY")
		if cfg.BrevoAPIKey == "" || cfg.BrevoAPIKey == placeholderBrevoAPIKey {
			return Config{}, errors.New("BREVO_API_KEY is not set, or is still the placeholder")
		}
	}
	return cfg, nil
}

// checkBaseURL accepts an https address with no path, query or fragment, and
// also http in development.
func checkBaseURL(raw string, development bool) error {
	if raw == "" {
		return errors.New("PUBLIC_BASE_URL is not set: give the address phones reach the server at, such as https://example.com")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil ||
		(u.Scheme != "https" && !(development && u.Scheme == "http")) {
		return errors.New("PUBLIC_BASE_URL must be an https address with no path, such as https://example.com (http is allowed in development)")
	}
	return nil
}

var sixDigits = regexp.MustCompile(`^[0-9]{6}$`)

// loopback reports whether a listen address only accepts connections from
// this machine. An empty host means every interface.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
