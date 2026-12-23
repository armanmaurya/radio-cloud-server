package config

import (
	"strings"
	"testing"
)

var secret = strings.Repeat("ab", 32)

func TestLoad(t *testing.T) {
	t.Chdir(t.TempDir()) // keep the developer's own .env out of the test

	const (
		dev, prod = "development", "production"
		db        = "postgres://localhost/test"
		key       = "re_real"
		from      = "InternetRadio <login@radio.test>"
		fakeKey   = "re_your_api_key_here"
		fakeFrom  = "InternetRadio <login@your-domain.example>"
	)
	tests := []struct {
		name               string
		env, db, key, from string
		wantErr            bool
		wantPrint          bool
	}{
		{"development with placeholders", dev, db, fakeKey, fakeFrom, false, true},
		{"development with nothing set", dev, db, "", "", false, true},
		{"development never uses a real key", dev, db, key, from, false, true},
		{"production", prod, db, key, from, false, false},
		{"production without a key", prod, db, "", from, true, false},
		{"production with the placeholder key", prod, db, fakeKey, from, true, false},
		{"production without a sender", prod, db, key, "", true, false},
		{"production with the placeholder sender", prod, db, key, fakeFrom, true, false},
		{"sender is not an address", prod, db, key, "InternetRadio", true, false},
		{"unknown environment is not treated as development", "dev", db, "", "", true, false},
		{"missing APP_ENV", "", db, key, from, true, false},
		{"missing DATABASE_URL", dev, "", key, from, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("APP_ENV", tt.env)
			t.Setenv("DATABASE_URL", tt.db)
			t.Setenv("RESEND_API_KEY", tt.key)
			t.Setenv("EMAIL_FROM", tt.from)
			t.Setenv("OTP_SECRET", secret)
			t.Setenv("EMAIL_DAILY_LIMIT", "")
			t.Setenv("HTTP_ADDR", ":9000")
			t.Setenv("TRUSTED_PROXY_HOPS", "")

			cfg, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			want := Config{Env: tt.env, DatabaseURL: tt.db, HTTPAddr: ":9000", OTPSecret: secret, EmailDailyLimit: 90, PrintEmails: tt.wantPrint}
			if !tt.wantPrint {
				want.ResendAPIKey, want.EmailFrom = tt.key, tt.from
			}
			if cfg != want {
				t.Errorf("Load() = %+v, want %+v", cfg, want)
			}
		})
	}
}

func TestLoadCodeSettings(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("APP_ENV", Development)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")

	tests := []struct {
		name, secret, limit string
		wantLimit           int // 0 means an error is expected
	}{
		{"limit set", secret, "500", 500},
		{"missing secret", "", "", 0},
		{"short secret", "abc", "", 0},
		{"placeholder secret", "replace-with-output-of-openssl-rand-hex-32", "", 0},
		{"limit is zero", secret, "0", 0},
		{"limit is not a number", secret, "many", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTP_SECRET", tt.secret)
			t.Setenv("EMAIL_DAILY_LIMIT", tt.limit)
			cfg, err := Load()
			if (err != nil) != (tt.wantLimit == 0) || cfg.EmailDailyLimit != tt.wantLimit {
				t.Errorf("limit = %d, error = %v, want limit %d", cfg.EmailDailyLimit, err, tt.wantLimit)
			}
		})
	}
}

func TestLoadServerSettings(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("APP_ENV", Development)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)

	for _, tt := range []struct {
		addr, port, hops string
		wantAddr         string // empty means an error is expected
		wantHops         int
	}{
		{"", "", "", ":8080", 0},
		{"", "3000", "1", ":3000", 1},
		{":9000", "3000", "0", ":9000", 0},
		{"", "", "-1", "", 0},
		{"", "", "all", "", 0},
	} {
		t.Setenv("HTTP_ADDR", tt.addr)
		t.Setenv("PORT", tt.port)
		t.Setenv("TRUSTED_PROXY_HOPS", tt.hops)
		cfg, err := Load()
		if (err != nil) != (tt.wantAddr == "") || cfg.HTTPAddr != tt.wantAddr || cfg.TrustedProxyHops != tt.wantHops {
			t.Errorf("%+v: got %q, %d, error %v", tt, cfg.HTTPAddr, cfg.TrustedProxyHops, err)
		}
	}
}
