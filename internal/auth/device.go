package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TV sign-in, following the OAuth device authorization grant (RFC 8628). The
// rules are in docs/design.md, step 4.

const (
	// DeviceLoginLifetime is how long a TV sign-in can wait for approval.
	DeviceLoginLifetime = 10 * time.Minute
	// PollInterval is how often the TV may ask whether it was approved.
	PollInterval = 5 * time.Second
	// pollSlack lets polls arrive a little early, as timers on TVs are not exact.
	pollSlack = time.Second

	maxDeviceStarts = 20 // per IP per hour
	maxCodeMisses   = 10 // wrong user codes per subject per hour

	userCodeLetters = "BCDFGHJKLMNPQRSTVWXZ"
	userCodeLength  = 8
)

var (
	// ErrAuthorizationPending means the TV has not been approved yet.
	ErrAuthorizationPending = errors.New("authorization pending")
	// ErrSlowDown means the TV polled sooner than PollInterval allows.
	ErrSlowDown = errors.New("polling too fast")
	// ErrExpiredToken covers expired, unknown and already collected device codes.
	ErrExpiredToken = errors.New("device code expired")
	// ErrAccessDenied means the user denied the TV.
	ErrAccessDenied = errors.New("access denied")
	// ErrInvalidUserCode covers unknown, expired, used and denied user codes alike.
	ErrInvalidUserCode = errors.New("invalid user code")
)

// DeviceStart is what a TV gets when it starts signing in.
type DeviceStart struct {
	DeviceCode string // secret, never shown
	UserCode   string // shown as XXXX-XXXX
}

// DeviceLogin is a TV waiting for approval, as the approving person sees it.
type DeviceLogin struct {
	UserCode   string // shown as XXXX-XXXX
	DeviceName string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// FormatUserCode shows a stored user code as XXXX-XXXX.
func FormatUserCode(code string) string {
	if len(code) != userCodeLength {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// normalizeUserCode turns what a person typed into the stored form, ignoring
// case, spaces and dashes. It returns "" for anything that cannot be a code.
func normalizeUserCode(code string) string {
	code = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.ToUpper(code))
	if len(code) != userCodeLength {
		return ""
	}
	for _, r := range code {
		if !strings.ContainsRune(userCodeLetters, r) {
			return ""
		}
	}
	return code
}

func newUserCode() string {
	b := make([]byte, userCodeLength)
	for i := range b {
		// 256 is not a multiple of 20, so bytes from the incomplete last round
		// are drawn again: otherwise the first letters would come up more often.
		for {
			var c [1]byte
			rand.Read(c[:]) // never returns an error
			if int(c[0]) < 256/len(userCodeLetters)*len(userCodeLetters) {
				b[i] = userCodeLetters[int(c[0])%len(userCodeLetters)]
				break
			}
		}
	}
	return string(b)
}

// IPSubject is the subject that wrong user codes are counted against for a
// request from ip, such as on the web page.
func IPSubject(ip netip.Addr) string {
	return "ip:" + limitedIP(ip).String()
}

// SessionSubject is the subject that wrong user codes are counted against for
// a signed-in app.
func SessionSubject(sessionID string) string {
	return "session:" + sessionID
}

// StartDeviceLogin begins a TV sign-in. It returns a *RateLimitError if the IP
// has started too many.
func (s *Service) StartDeviceLogin(ctx context.Context, deviceName string, ip netip.Addr) (DeviceStart, error) {
	ip = limitedIP(ip)
	raw := make([]byte, 32)
	rand.Read(raw) // never returns an error
	deviceCode := base64.RawURLEncoding.EncodeToString(raw)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return DeviceStart{}, fmt.Errorf("start device login: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock per IP so that parallel starts cannot slip past the limit.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('device start ' || $1::text))`, ip.String()); err != nil {
		return DeviceStart{}, fmt.Errorf("lock device starts: %w", err)
	}
	var seconds float64
	err = tx.QueryRow(ctx, `SELECT extract(epoch FROM created_at + interval '1 hour' - now())::float8
		FROM device_logins WHERE request_ip = $1 AND created_at > now() - interval '1 hour'
		ORDER BY created_at DESC OFFSET $2 LIMIT 1`, ip, maxDeviceStarts-1).Scan(&seconds)
	if err == nil {
		return DeviceStart{}, &RateLimitError{RetryAfter: max(time.Duration(seconds*float64(time.Second)), time.Second)}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return DeviceStart{}, fmt.Errorf("check device start limit: %w", err)
	}

	// A clash with a code from the last day is very unlikely, but possible.
	for attempt := 0; ; attempt++ {
		userCode := newUserCode()
		_, err = tx.Exec(ctx, `SAVEPOINT code`)
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO device_logins (device_code_hash, user_code, device_name, request_ip, expires_at)
				VALUES ($1, $2, $3, $4, now() + $5::interval)`,
				hashToken(deviceCode), userCode, cleanDeviceName(deviceName), ip, DeviceLoginLifetime)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && attempt < 5 {
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT code`); err != nil {
				return DeviceStart{}, fmt.Errorf("start device login: %w", err)
			}
			continue
		}
		if err != nil {
			return DeviceStart{}, fmt.Errorf("start device login: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return DeviceStart{}, fmt.Errorf("start device login: %w", err)
		}
		if err := s.cleanup(ctx); err != nil {
			slog.Error("cleanup failed", "error", err)
		}
		return DeviceStart{DeviceCode: deviceCode, UserCode: userCode}, nil
	}
}

// PollDeviceLogin is the TV asking whether it was approved. Once approved, it
// returns a new session's token, exactly once. Otherwise it returns
// ErrAuthorizationPending, ErrSlowDown, ErrExpiredToken or ErrAccessDenied.
func (s *Service) PollDeviceLogin(ctx context.Context, deviceCode string) (token string, user User, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", User{}, fmt.Errorf("poll device login: %w", err)
	}
	defer tx.Rollback(ctx)

	// The row lock makes parallel polls take turns, so only one gets a token.
	var id, deviceName string
	var userID *string
	var denied, tooSoon bool
	err = tx.QueryRow(ctx, `SELECT id::text, device_name, user_id::text, denied_at IS NOT NULL,
			coalesce(last_polled_at > now() - $2::interval, false)
		FROM device_logins
		WHERE device_code_hash = $1 AND claimed_at IS NULL AND expires_at > now()
		FOR UPDATE`, hashToken(deviceCode), PollInterval-pollSlack).
		Scan(&id, &deviceName, &userID, &denied, &tooSoon)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", User{}, ErrExpiredToken
	}
	if err != nil {
		return "", User{}, fmt.Errorf("find device login: %w", err)
	}

	switch {
	case denied:
		return "", User{}, ErrAccessDenied
	case userID != nil:
		err = tx.QueryRow(ctx, `SELECT id::text, email, created_at FROM users WHERE id = $1`, *userID).
			Scan(&user.ID, &user.Email, &user.CreatedAt)
		if err != nil {
			return "", User{}, fmt.Errorf("find approving user: %w", err)
		}
		if token, err = createSession(ctx, tx, user.ID, deviceName); err != nil {
			return "", User{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE device_logins SET claimed_at = now(), last_polled_at = now() WHERE id = $1`, id); err != nil {
			return "", User{}, fmt.Errorf("claim device login: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return "", User{}, fmt.Errorf("claim device login: %w", err)
		}
		return token, user, nil
	}

	if _, err := tx.Exec(ctx, `UPDATE device_logins SET last_polled_at = now() WHERE id = $1`, id); err != nil {
		return "", User{}, fmt.Errorf("record poll: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", User{}, fmt.Errorf("record poll: %w", err)
	}
	if tooSoon {
		return "", User{}, ErrSlowDown
	}
	return "", User{}, ErrAuthorizationPending
}

// FindDeviceLogin returns the TV waiting for userCode, for a confirmation
// screen. Wrong codes count against subject (see IPSubject and
// SessionSubject); too many return a *RateLimitError.
func (s *Service) FindDeviceLogin(ctx context.Context, userCode, subject string) (DeviceLogin, error) {
	var d DeviceLogin
	err := s.withPendingLogin(ctx, userCode, subject, func(tx pgx.Tx, id string) error {
		return tx.QueryRow(ctx, `SELECT user_code, device_name, created_at, expires_at FROM device_logins WHERE id = $1`, id).
			Scan(&d.UserCode, &d.DeviceName, &d.CreatedAt, &d.ExpiresAt)
	})
	return d, err
}

// DecideDeviceLogin approves the TV waiting for userCode for the user, or
// denies it. Wrong codes count against subject, as in FindDeviceLogin.
func (s *Service) DecideDeviceLogin(ctx context.Context, userCode, userID string, approve bool, subject string) error {
	return s.withPendingLogin(ctx, userCode, subject, func(tx pgx.Tx, id string) error {
		return decide(ctx, tx, id, userID, approve)
	})
}

// DenyDeviceLogin denies the TV waiting for userCode without anyone signing in,
// for the web page. Wrong codes count against subject.
func (s *Service) DenyDeviceLogin(ctx context.Context, userCode, subject string) error {
	return s.DecideDeviceLogin(ctx, userCode, "", false, subject)
}

// ApproveDeviceLoginWithCode signs in with an emailed code and approves the TV
// waiting for userCode, for the web page. The account is created if the email
// is new, as when signing in on the app. No session is created for the browser.
// It returns ErrInvalidUserCode or ErrInvalidCode for wrong codes.
func (s *Service) ApproveDeviceLoginWithCode(ctx context.Context, userCode, email, code string, ip netip.Addr) (User, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return User{}, ErrInvalidCode
	}
	var user User
	err = s.withPendingLogin(ctx, userCode, IPSubject(ip), func(tx pgx.Tx, id string) error {
		used, err := s.useCode(ctx, tx, email, code, ip)
		if err != nil {
			return err
		}
		if !used {
			return errKeepAttempt
		}
		err = tx.QueryRow(ctx, `INSERT INTO users (email) VALUES ($1)
			ON CONFLICT (email) DO UPDATE SET email = excluded.email
			RETURNING id::text, email, created_at`, email).Scan(&user.ID, &user.Email, &user.CreatedAt)
		if err != nil {
			return fmt.Errorf("find or create user: %w", err)
		}
		return decide(ctx, tx, id, user.ID, true)
	})
	if errors.Is(err, errKeepAttempt) {
		return User{}, ErrInvalidCode
	}
	return user, err
}

// errKeepAttempt makes withPendingLogin commit, so that a wrong emailed code
// is still counted, and is then turned into ErrInvalidCode.
var errKeepAttempt = errors.New("wrong emailed code")

func decide(ctx context.Context, tx pgx.Tx, id, userID string, approve bool) error {
	query := `UPDATE device_logins SET denied_at = now() WHERE id = $1`
	args := []any{id}
	if approve {
		query = `UPDATE device_logins SET user_id = $2, approved_at = now() WHERE id = $1`
		args = append(args, userID)
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("decide device login: %w", err)
	}
	return nil
}

// withPendingLogin runs do on the TV waiting for userCode, locked, in a
// transaction that it then commits. A code that matches no waiting TV is
// recorded as a miss for subject and gives ErrInvalidUserCode; too many misses
// in the last hour give a *RateLimitError before the code is even looked at.
func (s *Service) withPendingLogin(ctx context.Context, userCode, subject string, do func(tx pgx.Tx, id string) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("find device login: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock per subject so that parallel guesses cannot slip past the limit.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('device miss ' || $1))`, subject); err != nil {
		return fmt.Errorf("lock code misses: %w", err)
	}
	var seconds float64
	err = tx.QueryRow(ctx, `SELECT extract(epoch FROM created_at + interval '1 hour' - now())::float8
		FROM device_code_misses WHERE subject = $1 AND created_at > now() - interval '1 hour'
		ORDER BY created_at DESC OFFSET $2 LIMIT 1`, subject, maxCodeMisses-1).Scan(&seconds)
	if err == nil {
		return &RateLimitError{RetryAfter: max(time.Duration(seconds*float64(time.Second)), time.Second)}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check code misses: %w", err)
	}

	var id string
	err = tx.QueryRow(ctx, `SELECT id::text FROM device_logins
		WHERE user_code = $1 AND expires_at > now() AND approved_at IS NULL AND denied_at IS NULL
		FOR UPDATE`, normalizeUserCode(userCode)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `INSERT INTO device_code_misses (subject) VALUES ($1)`, subject); err != nil {
			return fmt.Errorf("record code miss: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("record code miss: %w", err)
		}
		return ErrInvalidUserCode
	}
	if err != nil {
		return fmt.Errorf("find device login: %w", err)
	}

	err = do(tx, id)
	if err != nil && !errors.Is(err, errKeepAttempt) {
		return err
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return fmt.Errorf("decide device login: %w", cerr)
	}
	return err
}
