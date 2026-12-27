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
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	codeLifetime = 10 * time.Minute
	maxAttempts  = 5 // for each code, from the network that requested it
	awayAttempts = 3 // for each code, from all other networks together

	// requestLock is the Postgres advisory lock that makes code requests take
	// turns, so parallel ones cannot slip past the limits.
	requestLock = 7_201_001

	// adminCodes goes before the address of codes for the admin pages, where
	// codes are stored. No valid address starts with it, so codes requested in
	// the app, which anyone can do for any address, never touch an admin's.
	adminCodes = "admin:"
)

// RequestCode emails a new sign-in code and cancels the previous one requested
// from the same network. It does the same thing whether or not the account exists. It returns a
// *RateLimitError if too many codes were requested.
func (s *Service) RequestCode(ctx context.Context, email string, ip netip.Addr) error {
	return s.requestCode(ctx, "", email, ip)
}

// RequestAdminCode is RequestCode for the admin pages, which have to ask for
// the admin password first. The code only works there. Only the limits per email
// apply, and only to other admin codes, so nobody else can use them up.
func (s *Service) RequestAdminCode(ctx context.Context, email string, ip netip.Addr) error {
	return s.requestCode(ctx, adminCodes, email, ip)
}

func (s *Service) requestCode(ctx context.Context, prefix, email string, ip netip.Addr) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Errorf("generate code: %w", err)
	}
	code := fmt.Sprintf("%06d", n)

	if err := s.storeCode(ctx, prefix+email, code, limitedIP(ip)); err != nil {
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

// storeCode saves a code for its owner: an address, for admin codes after
// adminCodes.
func (s *Service) storeCode(ctx context.Context, owner, code string, ip netip.Addr) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, requestLock); err != nil {
		return fmt.Errorf("lock code requests: %w", err)
	}
	wait, err := s.limitWait(ctx, tx, owner, ip)
	if err != nil {
		return fmt.Errorf("check code limits: %w", err)
	}
	if wait > 0 {
		return &RateLimitError{RetryAfter: wait}
	}

	// Only the network's own code, or anyone could keep cancelling a user's.
	if _, err := tx.Exec(ctx, `UPDATE otps SET consumed_at = now()
		WHERE email = $1 AND consumed_at IS NULL AND (request_ip = $2 OR $3)`, owner, ip, isAdmin(owner)); err != nil {
		return fmt.Errorf("cancel previous code: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO otps (email, code_hash, request_ip, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval)`,
		owner, s.hashCode(owner, code), ip, codeLifetime); err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store code: %w", err)
	}
	return nil
}

// limitWait returns how long to wait before another code may be requested, or
// zero if one may be sent now.
func (s *Service) limitWait(ctx context.Context, tx pgx.Tx, owner string, ip netip.Addr) (time.Duration, error) {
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

	type limit struct {
		where  string
		args   []any
		count  int
		window time.Duration
	}
	var limits []limit
	if isAdmin(owner) {
		limits = []limit{
			{`email = $3`, []any{owner}, 1, time.Minute},
			{`email = $3`, []any{owner}, 5, time.Hour},
		}
	} else {
		// Counted for each network, so that nobody can use up a user's codes from
		// elsewhere. The limit over all networks is high, but still keeps guessing
		// from many of them in check.
		here := []any{owner, ip}
		limits = []limit{
			{`email = $3 AND request_ip = $4`, here, 1, time.Minute},
			{`email = $3 AND request_ip = $4`, here, 5, time.Hour},
			{`email = $3 AND request_ip = $4`, here, 10, 24 * time.Hour},
			{`email = $3`, []any{owner}, 60, 24 * time.Hour},
			{`request_ip = $3`, []any{ip}, 20, time.Hour},
			{`request_ip = $3`, []any{ip}, 30, 24 * time.Hour},
		}
	}
	for _, l := range limits {
		// The count-th newest code leaving the window frees up a place.
		err := check(`SELECT extract(epoch FROM created_at + $1::interval - now())::float8
			FROM otps WHERE `+l.where+` AND created_at > now() - $1::interval
			ORDER BY created_at DESC OFFSET $2 LIMIT 1`, append([]any{l.window, l.count - 1}, l.args...)...)
		if err != nil {
			return 0, err
		}
	}
	if isAdmin(owner) {
		return longest, nil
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
func (s *Service) Verify(ctx context.Context, email, code, deviceName string, ip netip.Addr) (token string, user User, err error) {
	email, err = normalizeEmail(email)
	if err != nil {
		return "", User{}, ErrInvalidCode
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", User{}, fmt.Errorf("verify code: %w", err)
	}
	defer tx.Rollback(ctx)

	used, err := s.useCode(ctx, tx, email, code, ip)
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

// CheckAdminCode uses up a code from RequestAdminCode, without signing in to the
// app. It returns the address in standard form, or ErrInvalidCode.
func (s *Service) CheckAdminCode(ctx context.Context, email, code string) (string, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return "", ErrInvalidCode
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("check code: %w", err)
	}
	defer tx.Rollback(ctx)
	used, err := s.useCode(ctx, tx, adminCodes+email, code, netip.Addr{})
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

// useCode consumes the live code of the owner that matches code, and otherwise
// counts a wrong attempt. Either way the caller must commit tx.
//
// Each network that requested a code has its own live one. A code can be entered
// from another network, as phones change networks, but those tries are counted
// apart, so that they cannot use up the tries of the user it was sent to.
func (s *Service) useCode(ctx context.Context, tx pgx.Tx, owner, code string, ip netip.Addr) (bool, error) {
	type liveCode struct {
		ID       string
		Hash     []byte
		IP       netip.Addr
		Attempts int
	}
	// The row locks make parallel attempts at the same code take turns. Locking
	// in one order keeps attempts from waiting for each other.
	rows, err := tx.Query(ctx, `SELECT id::text, code_hash, request_ip, attempts FROM otps
		WHERE email = $1 AND consumed_at IS NULL AND expires_at > now() ORDER BY id FOR UPDATE`, owner)
	if err != nil {
		return false, fmt.Errorf("find code: %w", err)
	}
	live, err := pgx.CollectRows(rows, pgx.RowToStructByPos[liveCode])
	if err != nil {
		return false, fmt.Errorf("find code: %w", err)
	}

	var own, away []string // the codes this attempt counts against
	for _, c := range live {
		if !isAdmin(owner) && c.IP != limitedIP(ip) {
			away = append(away, awaySubject(c.ID))
		} else if c.Attempts < maxAttempts {
			own = append(own, c.ID)
		}
	}
	// Read after locking, so that parallel attempts are seen.
	rows, err = tx.Query(ctx, `SELECT subject FROM unnest($1::text[]) AS subject
		WHERE (SELECT count(*) FROM device_code_misses m WHERE m.subject = subject.subject) < $2`, away, awayAttempts)
	if err != nil {
		return false, fmt.Errorf("count attempts: %w", err)
	}
	if away, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return false, fmt.Errorf("count attempts: %w", err)
	}

	devMatch := s.devCode != "" && subtle.ConstantTimeCompare([]byte(code), []byte(s.devCode)) == 1
	given := s.hashCode(owner, code)
	for _, c := range live {
		open := slices.Contains(own, c.ID) || slices.Contains(away, awaySubject(c.ID))
		if !open || !devMatch && !hmac.Equal(c.Hash, given) {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE otps SET consumed_at = now() WHERE id = $1`, c.ID); err != nil {
			return false, fmt.Errorf("use code: %w", err)
		}
		return true, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE otps SET attempts = attempts + 1 WHERE id = ANY($1::text[]::uuid[])`, own); err != nil {
		return false, fmt.Errorf("count attempt: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO device_code_misses (subject) SELECT unnest($1::text[])`, away); err != nil {
		return false, fmt.Errorf("count attempt: %w", err)
	}
	return false, nil
}

// awaySubject is what attempts at a code from other networks are counted
// against, in device_code_misses.
func awaySubject(codeID string) string { return "otp:" + codeID }

func isAdmin(owner string) bool { return strings.HasPrefix(owner, adminCodes) }

// hashCode is keyed because a plain hash of 6 digits is trivial to reverse.
func (s *Service) hashCode(owner, code string) []byte {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(owner + "\x00" + code))
	return h.Sum(nil)
}

// limitedIP returns the address that limits apply to. IPv6 is reduced to its
// /48 network, because one person can easily get a whole /48, which holds
// 65,536 of the /64 networks a home usually has.
func limitedIP(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 48).Masked().Addr()
	}
	return ip
}
