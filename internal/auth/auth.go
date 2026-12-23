// Package auth signs users in with emailed one-time codes and manages their
// accounts and sessions.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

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
}

// NewService returns a Service that hashes codes with secret and sends at most
// dailyLimit of them per UTC day.
func NewService(db *pgxpool.Pool, mailer appmail.Mailer, secret string, dailyLimit int) *Service {
	return &Service{db: db, mailer: mailer, secret: []byte(secret), dailyLimit: dailyLimit}
}

// DeleteAccount deletes a user and their sessions. Their recent codes lose the
// email address but still count towards the IP and daily limits, so repeatedly
// creating and deleting an account cannot get around those.
func (s *Service) DeleteAccount(ctx context.Context, userID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `UPDATE otps SET email = 'deleted-' || id, consumed_at = coalesce(consumed_at, now())
		WHERE email = (SELECT email FROM users WHERE id = $1)`, userID); err != nil {
		return fmt.Errorf("strip email from codes: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	return nil
}

// cleanup deletes codes too old to count towards any limit, and expired
// sessions. It only saves space: neither would be accepted anyway.
func (s *Service) cleanup(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM otps WHERE created_at < now() - interval '1 day'`); err != nil {
		return fmt.Errorf("delete old codes: %w", err)
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`); err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	return nil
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
