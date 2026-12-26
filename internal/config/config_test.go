package config

import (
	"cmp"
	"reflect"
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
			t.Setenv("DEV_SIGNIN_CODE", "")
			t.Setenv("ADMIN_EMAILS", "")
			t.Setenv("ADMIN_PASSWORD", "")
			base := "https://radio.test"
			if tt.env == dev {
				base = "" // defaults to localhost
			}
			t.Setenv("PUBLIC_BASE_URL", base)
			t.Setenv("EMAIL_PROVIDER", "")

			cfg, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			want := Config{Env: tt.env, DatabaseURL: tt.db, HTTPAddr: ":9000", OTPSecret: secret, EmailDailyLimit: 90,
				PrintEmails: tt.wantPrint, EmailProvider: Resend, PublicBaseURL: cmp.Or(base, "http://localhost:9000")}
			if !tt.wantPrint {
				want.ResendAPIKey, want.EmailFrom = tt.key, tt.from
			}
			if !reflect.DeepEqual(cfg, want) {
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

func TestLoadDevSigninCode(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)
	t.Setenv("RESEND_API_KEY", "re_real")
	t.Setenv("EMAIL_FROM", "InternetRadio <login@radio.test>")
	t.Setenv("PORT", "")
	t.Setenv("PUBLIC_BASE_URL", "https://radio.test")

	for _, tt := range []struct {
		env, addr, code string
		ok              bool
	}{
		{"development", "", "", true},
		{"development", "127.0.0.1:8080", "000000", true},
		{"development", "localhost:8080", "123456", true},
		{"development", "[::1]:8080", "000000", true},
		{"development", "127.8.0.1:8080", "000000", true},
		{"development", ":8080", "000000", false}, // every interface
		{"development", "", "000000", false},      // the default is every interface
		{"development", "0.0.0.0:8080", "000000", false},
		{"development", "192.168.1.5:8080", "000000", false},
		{"development", "localhost.evil.test:8080", "000000", false},
		{"development", "127.0.0.1:8080", "00000", false},
		{"development", "127.0.0.1:8080", "abcdef", false},
		{"production", "127.0.0.1:8080", "000000", false},
	} {
		t.Setenv("APP_ENV", tt.env)
		t.Setenv("HTTP_ADDR", tt.addr)
		t.Setenv("DEV_SIGNIN_CODE", tt.code)
		cfg, err := Load()
		if (err == nil) != tt.ok || (err == nil && cfg.DevSigninCode != tt.code) {
			t.Errorf("%+v: code %q, error %v", tt, cfg.DevSigninCode, err)
		}
	}
}

func TestLoadAdminEmails(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("APP_ENV", Development)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)

	for _, tt := range []struct {
		value string
		want  []string
		ok    bool
	}{
		{"", nil, true},
		{" Ann@Radio.test , bob@radio.test,", []string{"ann@radio.test", "bob@radio.test"}, true},
		{"Ann <ann@radio.test>", nil, false},
		{"not an address", nil, false},
	} {
		t.Setenv("ADMIN_EMAILS", tt.value)
		cfg, err := Load()
		if (err == nil) != tt.ok || !reflect.DeepEqual(cfg.AdminEmails, tt.want) {
			t.Errorf("%q: got %q, error %v", tt.value, cfg.AdminEmails, err)
		}
	}
}

func TestLoadAdminPassword(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)
	t.Setenv("RESEND_API_KEY", "re_real")
	t.Setenv("EMAIL_FROM", "InternetRadio <login@radio.test>")
	t.Setenv("PUBLIC_BASE_URL", "https://radio.test")
	t.Setenv("DEV_SIGNIN_CODE", "")

	const ann = "ann@radio.test"
	for _, tt := range []struct {
		env, admins, value, want string
		ok                       bool
	}{
		{"production", ann, secret + "\n", secret, true},
		{"production", ann, "", "", false},
		{"production", ann, "short", "", false},
		{"production", ann, "replace-with-output-of-openssl-rand-hex-32", "", false},
		{"production", "", "", "", true},
		{"development", ann, "", "", true},
		{"development", ann, "short", "", false},
	} {
		t.Setenv("APP_ENV", tt.env)
		t.Setenv("ADMIN_EMAILS", tt.admins)
		t.Setenv("ADMIN_PASSWORD", tt.value)
		cfg, err := Load()
		if (err == nil) != tt.ok || cfg.AdminPassword != tt.want {
			t.Errorf("%+v: got %q, error %v", tt, cfg.AdminPassword, err)
		}
	}
}

func TestLoadPublicBaseURL(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)
	t.Setenv("RESEND_API_KEY", "re_real")
	t.Setenv("EMAIL_FROM", "InternetRadio <login@radio.test>")
	t.Setenv("DEV_SIGNIN_CODE", "")
	t.Setenv("PORT", "")

	for _, tt := range []struct {
		env, addr, value, want string
		ok                     bool
	}{
		{"development", "127.0.0.1:8081", "", "http://localhost:8081", true},
		{"development", "", "", "http://localhost:8080", true},
		{"development", ":8080", "http://192.168.1.5:8080/", "http://192.168.1.5:8080", true},
		{"production", ":8080", "https://radio.test", "https://radio.test", true},
		{"production", ":8080", "", "", false},
		{"production", ":8080", "http://radio.test", "", false},
		{"production", ":8080", "https://radio.test/app", "", false},
		{"production", ":8080", "https://radio.test?x=1", "", false},
		{"production", ":8080", "radio.test", "", false},
		{"development", ":8080", "ftp://radio.test", "", false},
	} {
		t.Setenv("APP_ENV", tt.env)
		t.Setenv("HTTP_ADDR", tt.addr)
		t.Setenv("PUBLIC_BASE_URL", tt.value)
		cfg, err := Load()
		if (err == nil) != tt.ok || cfg.PublicBaseURL != tt.want {
			t.Errorf("%+v: got %q, error %v", tt, cfg.PublicBaseURL, err)
		}
	}
}

func TestLoadEmailProvider(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OTP_SECRET", secret)
	t.Setenv("EMAIL_FROM", "Radio Cloud <noreply@radio.test>")
	t.Setenv("PUBLIC_BASE_URL", "https://radio.test")
	t.Setenv("DEV_SIGNIN_CODE", "")
	t.Setenv("EMAIL_DAILY_LIMIT", "")

	for _, tt := range []struct {
		env, provider, resend, brevo string
		ok                           bool
		want                         Config // only the email fields
	}{
		{"production", "", "re_real", "", true, Config{EmailProvider: Resend, ResendAPIKey: "re_real", EmailDailyLimit: 90}},
		{"production", "Brevo", "re_real", "xkeysib-real", true, Config{EmailProvider: Brevo, BrevoAPIKey: "xkeysib-real", EmailDailyLimit: 290}},
		{"production", "brevo", "re_real", "", false, Config{}},
		{"production", "brevo", "", "xkeysib-your_api_key_here", false, Config{}},
		{"production", "resend", "", "xkeysib-real", false, Config{}},
		{"production", "mailgun", "re_real", "xkeysib-real", false, Config{}},
		{"development", "brevo", "", "", true, Config{EmailProvider: Brevo, EmailDailyLimit: 290}}, // prints codes
		{"development", "mailgun", "", "", false, Config{}},
	} {
		t.Setenv("APP_ENV", tt.env)
		t.Setenv("EMAIL_PROVIDER", tt.provider)
		t.Setenv("RESEND_API_KEY", tt.resend)
		t.Setenv("BREVO_API_KEY", tt.brevo)
		cfg, err := Load()
		got := Config{EmailProvider: cfg.EmailProvider, ResendAPIKey: cfg.ResendAPIKey, BrevoAPIKey: cfg.BrevoAPIKey,
			EmailDailyLimit: cfg.EmailDailyLimit}
		if (err == nil) != tt.ok || (err == nil && !reflect.DeepEqual(got, tt.want)) {
			t.Errorf("%+v: got %+v, error %v", tt, got, err)
		}
	}
}
