// Package config reads the server's settings from environment variables.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/mail"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Development is the APP_ENV value for local work.
const Development = "development"

// Values from .env.example, which must never be used for real.
const (
	placeholderAPIKey = "re_your_api_key_here"
	placeholderDomain = "your-domain.example"
	placeholderSecret = "replace-with-output-of-openssl-rand-hex-32"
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

	// PrintEmails means codes go to the terminal and the Resend settings are
	// empty. It is always true in development and never true elsewhere.
	PrintEmails  bool
	ResendAPIKey string
	EmailFrom    string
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

	cfg.EmailDailyLimit = 90
	if v := os.Getenv("EMAIL_DAILY_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, errors.New("EMAIL_DAILY_LIMIT must be a whole number above 0")
		}
		cfg.EmailDailyLimit = n
	}

	// Development never sends real email, even if a real key is set.
	if cfg.Env == Development {
		cfg.PrintEmails = true
		return cfg, nil
	}

	key, from := os.Getenv("RESEND_API_KEY"), os.Getenv("EMAIL_FROM")
	if key == "" || key == placeholderAPIKey {
		return Config{}, errors.New("RESEND_API_KEY is not set, or is still the placeholder")
	}
	if addr, err := mail.ParseAddress(from); err != nil || strings.HasSuffix(addr.Address, "@"+placeholderDomain) {
		return Config{}, errors.New("EMAIL_FROM is not a valid sender address, or is still the placeholder")
	}
	cfg.ResendAPIKey, cfg.EmailFrom = key, from
	return cfg, nil
}
