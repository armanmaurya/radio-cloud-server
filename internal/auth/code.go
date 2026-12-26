package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	codeLifetime = 10 * time.Minute
	maxAttempts  = 5

	// requestLock is the Postgres advisory lock that makes code requests take
	// turns, so parallel ones cannot slip past the limits.
	requestLock = 7_201_001
)

// RequestCode emails a new sign-in code and cancels the previous one. It does
// the same thing whether or not the account exists. It returns a
// *RateLimitError if too many codes were requested.
func (s *Service) RequestCode(ctx context.Context, email string, ip netip.Addr) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Errorf("generate code: %w", err)
	}
	code := fmt.Sprintf("%06d", n)

	if err := s.storeCode(ctx, email, code, limitedIP(ip)); err != nil {
		return err
	}
	// If sending fails the code still counts towards the limits, so a broken
	// mail service is not hammered with retries.
	if err := s.mailer.SendCode(ctx, email, code, codeLifetime); err != nil {
		return fmt.Errorf("send code: %w", err)
	}
	// Tidy up here because a serverless host has no place for a timer. The limits
	// keep it rare, and the code is already sent, so a failure is only logged.
	if err := s.cleanup(ctx); err != nil {
		slog.Error("cleanup failed", "error", err)
	}
	return nil
}

func (s *Service) storeCode(ctx context.Context, email, code string, ip netip.Addr) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, requestLock); err != nil {
		return fmt.Errorf("lock code requests: %w", err)
	}
	wait, err := s.limitWait(ctx, tx, email, ip)
	if err != nil {
		return fmt.Errorf("check code limits: %w", err)
	}
	if wait > 0 {
		return &RateLimitError{RetryAfter: wait}
	}

	if _, err := tx.Exec(ctx, `UPDATE otps SET consumed_at = now()
		WHERE email = $1 AND consumed_at IS NULL`, email); err != nil {
		return fmt.Errorf("cancel previous code: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO otps (email, code_hash, request_ip, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval)`,
		email, s.hashCode(email, code), ip, codeLifetime); err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	return nil
}

// limitWait returns how long to wait before another code may be requested, or
// zero if one may be sent now.
func (s *Service) limitWait(ctx context.Context, tx pgx.Tx, email string, ip netip.Addr) (time.Duration, error) {
	var longest time.Duration
	check := func(query string, args ...any) error {
		var seconds float64
		err := tx.QueryRow(ctx, query, args...).Scan(&seconds)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // under the limit
		}
		if err != nil {
			return err
		}
		longest = max(longest, time.Duration(seconds*float64(time.Second)), time.Second)
		return nil
	}

	for _, l := range []struct {
		column string
		value  any
		count  int
		window time.Duration
	}{
		{"email", email, 1, time.Minute},
		{"email", email, 5, time.Hour},
		{"request_ip", ip, 20, time.Hour},
		{"request_ip", ip, 30, 24 * time.Hour},
	} {
		// The count-th newest code leaving the window frees up a place.
		err := check(`SELECT extract(epoch FROM created_at + $2::interval - now())::float8
			FROM otps WHERE `+l.column+` = $1 AND created_at > now() - $2::interval
			ORDER BY created_at DESC OFFSET $3 LIMIT 1`, l.value, l.window, l.count-1)
		if err != nil {
			return 0, err
		}
	}

	// Resend counts its daily quota from midnight UTC, so this does too.
	err := check(`WITH today AS (SELECT date_trunc('day', now() AT TIME ZONE 'UTC') AS start)
		SELECT extract(epoch FROM (start + interval '1 day') AT TIME ZONE 'UTC' - now())::float8
		FROM today
		WHERE (SELECT count(*) FROM otps WHERE created_at >= start AT TIME ZONE 'UTC') >= $1`, s.dailyLimit)
	return longest, err
}

// Verify exchanges a code for a new session, creating the account if the email
// is new. It returns the session's token, which is not stored and cannot be
// recovered later.
func (s *Service) Verify(ctx context.Context, email, code, deviceName string) (token string, user User, err error) {
	email, err = normalizeEmail(email)
	if err != nil {
		return "", User{}, ErrInvalidCode
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", User{}, fmt.Errorf("verify code: %w", err)
	}
	defer tx.Rollback(ctx)

	used, err := s.useCode(ctx, tx, email, code)
	if err != nil {
		return "", User{}, err
	}
	if !used {
		if err := tx.Commit(ctx); err != nil { // keep the counted attempt
			return "", User{}, fmt.Errorf("count attempt: %w", err)
		}
		return "", User{}, ErrInvalidCode
	}

	// The no-op update makes RETURNING work for an existing user too.
	err = tx.QueryRow(ctx, `INSERT INTO users (email) VALUES ($1)
		ON CONFLICT (email) DO UPDATE SET email = excluded.email
		RETURNING id::text, email, created_at`, email).Scan(&user.ID, &user.Email, &user.CreatedAt)
	if err != nil {
		return "", User{}, fmt.Errorf("find or create user: %w", err)
	}
	token, err = createSession(ctx, tx, user.ID, deviceName)
	if err != nil {
		return "", User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", User{}, fmt.Errorf("verify code: %w", err)
	}
	return token, user, nil
}

// CheckCode uses up a code without signing in to the app, for the admin pages.
// It returns the address in standard form, or ErrInvalidCode.
func (s *Service) CheckCode(ctx context.Context, email, code string) (string, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return "", ErrInvalidCode
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("check code: %w", err)
	}
	defer tx.Rollback(ctx)
	used, err := s.useCode(ctx, tx, email, code)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("check code: %w", err)
	}
	if !used {
		return "", ErrInvalidCode
	}
	return email, nil
}

// useCode consumes the email's current code if code matches it, and otherwise
// counts a wrong attempt. Either way the caller must commit tx.
func (s *Service) useCode(ctx context.Context, tx pgx.Tx, email, code string) (bool, error) {
	// The row lock makes parallel attempts at the same code take turns.
	var id string
	var want []byte
	err := tx.QueryRow(ctx, `SELECT id::text, code_hash FROM otps
		WHERE email = $1 AND consumed_at IS NULL AND expires_at > now() AND attempts < $2
		ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, email, maxAttempts).Scan(&id, &want)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find code: %w", err)
	}

	devMatch := s.devCode != "" && subtle.ConstantTimeCompare([]byte(code), []byte(s.devCode)) == 1
	if !devMatch && !hmac.Equal(want, s.hashCode(email, code)) {
		if _, err := tx.Exec(ctx, `UPDATE otps SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
			return false, fmt.Errorf("count attempt: %w", err)
		}
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE otps SET consumed_at = now() WHERE id = $1`, id); err != nil {
		return false, fmt.Errorf("use code: %w", err)
	}
	return true, nil
}

// hashCode is keyed because a plain hash of 6 digits is trivial to reverse.
func (s *Service) hashCode(email, code string) []byte {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(email + "\x00" + code))
	return h.Sum(nil)
}

// limitedIP returns the address that limits apply to. IPv6 is reduced to its
// /64 network, because one user usually controls a whole /64.
func limitedIP(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	return ip
}
