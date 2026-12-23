package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	sessionLifetime = 180 * 24 * time.Hour // counted from the last use
	touchInterval   = 24 * time.Hour       // how often a use is written down
	maxDeviceName   = 100
)

// Session is one signed-in device.
type Session struct {
	ID         string
	DeviceName string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

func createSession(ctx context.Context, tx pgx.Tx, userID, deviceName string) (string, error) {
	raw := make([]byte, 32)
	rand.Read(raw) // never returns an error
	token := base64.RawURLEncoding.EncodeToString(raw)

	_, err := tx.Exec(ctx, `INSERT INTO sessions (user_id, token_hash, device_name, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval)`,
		userID, hashToken(token), cleanDeviceName(deviceName), sessionLifetime)
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return token, nil
}

// Authenticate returns the user and session that a token belongs to, and keeps
// the session from expiring. It returns ErrUnauthenticated for a bad token.
func (s *Service) Authenticate(ctx context.Context, token string) (User, Session, error) {
	var u User
	var sess Session
	var stale bool
	err := s.db.QueryRow(ctx, `SELECT u.id::text, u.email, u.created_at,
			s.id::text, s.device_name, s.created_at, s.last_used_at,
			s.last_used_at < now() - $2::interval
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now()`, hashToken(token), touchInterval).
		Scan(&u.ID, &u.Email, &u.CreatedAt, &sess.ID, &sess.DeviceName, &sess.CreatedAt, &sess.LastUsedAt, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, Session{}, ErrUnauthenticated
	}
	if err != nil {
		return User{}, Session{}, fmt.Errorf("find session: %w", err)
	}
	if stale {
		_, err := s.db.Exec(ctx, `UPDATE sessions SET last_used_at = now(), expires_at = now() + $2::interval
			WHERE id = $1`, sess.ID, sessionLifetime)
		if err != nil {
			return User{}, Session{}, fmt.Errorf("extend session: %w", err)
		}
	}
	return u, sess, nil
}

// Sessions lists a user's signed-in devices, most recently used first.
func (s *Service) Sessions(ctx context.Context, userID string) ([]Session, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, device_name, created_at, last_used_at FROM sessions
		WHERE user_id = $1 AND expires_at > now() ORDER BY last_used_at DESC, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	sessions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Session])
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return sessions, nil
}

// DeleteSession signs a device out. It returns ErrNotFound unless the session
// belongs to the user.
func (s *Service) DeleteSession(ctx context.Context, userID, sessionID string) error {
	var id pgtype.UUID
	if err := id.Scan(sessionID); err != nil {
		return ErrNotFound
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// cleanDeviceName makes a name sent by a client safe to store and display.
func cleanDeviceName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > maxDeviceName {
		name = string(r[:maxDeviceName])
	}
	if name == "" {
		return "Unknown device"
	}
	return name
}
