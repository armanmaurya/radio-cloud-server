// Package auth signs users in with emailed one-time codes and manages their
// accounts and sessions.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	appmail "github.com/armanmaurya/InternetRadio-cloud/internal/mail"
)

var (
	ErrInvalidEmail = errors.New("invalid email address")
	// ErrInvalidCode covers wrong, expired, used and cancelled codes alike.
	ErrInvalidCode     = errors.New("invalid code")
	ErrUnauthenticated = errors.New("not signed in")
	ErrNotFound        = errors.New("not found")
)

// RateLimitError means too many codes were requested.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("too many codes requested, retry in %s", e.RetryAfter)
}

// User is an account.
type User struct {
	ID        string
	Email     string
	CreatedAt time.Time
}

// Service holds the sign-in rules. It is safe for concurrent use.
type Service struct {
	db         *pgxpool.Pool
	mailer     appmail.Mailer
	secret     []byte
	dailyLimit int
	devCode    string // also accepted, in development only
}

// NewService returns a Service that hashes codes with secret and sends at most
// dailyLimit of them per UTC day.
func NewService(db *pgxpool.Pool, mailer appmail.Mailer, secret string, dailyLimit int) *Service {
	return &Service{db: db, mailer: mailer, secret: []byte(secret), dailyLimit: dailyLimit}
}

// AllowDevCode makes code accepted for every email as well as the real code.
// A code must still have been requested. Config only allows this in development
// on loopback.
func (s *Service) AllowDevCode(code string) {
	s.devCode = code
}

// DeleteAccount deletes a user and their sessions. Their recent codes lose the
// email address but still count towards the IP and daily limits, so repeatedly
// creating and deleting an account cannot get around those.
func (s *Service) DeleteAccount(ctx context.Context, userID string) error {
	return s.DeleteAccountWith(ctx, userID, nil)
}

// DeleteAccountWith is DeleteAccount that also runs also, if not nil, in the
// same transaction, so that both happen or neither does.
func (s *Service) DeleteAccountWith(ctx context.Context, userID string, also func(context.Context, pgx.Tx) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := deleteAccount(ctx, tx, userID); err != nil {
		return err
	}
	if also != nil {
		if err := also(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	return nil
}

func deleteAccount(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, `UPDATE otps SET email = 'deleted-' || id, consumed_at = coalesce(consumed_at, now())
		WHERE email = (SELECT email FROM users WHERE id = $1)`, userID); err != nil {
		return fmt.Errorf("strip email from codes: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	return nil
}

// DeleteAccountWithCode deletes the account of someone who proves with an
// emailed code that the address is theirs, for the web page. It reports whether
// there was an account, never creates one, and returns ErrInvalidCode for a
// wrong code.
func (s *Service) DeleteAccountWithCode(ctx context.Context, email, code string, ip netip.Addr) (deleted bool, err error) {
	email, err = normalizeEmail(email)
	if err != nil {
		return false, ErrInvalidCode
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("delete account: %w", err)
	}
	defer tx.Rollback(ctx)

	used, err := s.useCode(ctx, tx, email, code, ip)
	if err != nil {
		return false, err
	}
	if used {
		var userID string
		err := tx.QueryRow(ctx, `SELECT id::text FROM users WHERE email = $1`, email).Scan(&userID)
		if err == nil {
			err, deleted = deleteAccount(ctx, tx, userID), true
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, fmt.Errorf("delete account: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil { // keeps a counted wrong attempt too
		return false, fmt.Errorf("delete account: %w", err)
	}
	if !used {
		return false, ErrInvalidCode
	}
	return deleted, nil
}

// cleanup deletes codes and TV sign-ins too old to count towards any limit,
// and expired sessions. It only saves space: none would be accepted anyway.
func (s *Service) cleanup(ctx context.Context) error {
	for _, q := range []string{
		`DELETE FROM otps WHERE created_at < now() - interval '1 day'`,
		`DELETE FROM device_logins WHERE created_at < now() - interval '1 day'`,
		`DELETE FROM device_code_misses WHERE created_at < now() - interval '1 hour'`,
	} {
		if _, err := s.db.Exec(ctx, q); err != nil {
			return fmt.Errorf("delete old codes: %w", err)
		}
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`); err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	return nil
}

// NormalizeEmail returns an address in the form it is stored in, or
// ErrInvalidEmail.
func NormalizeEmail(email string) (string, error) {
	return normalizeEmail(email)
}

// normalizeEmail trims and lowercases an address, and rejects anything that is
// not a plain address such as name@example.com.
func normalizeEmail(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return "", ErrInvalidEmail
	}
	return email, nil
}
