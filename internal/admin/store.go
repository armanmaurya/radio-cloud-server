package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	sessionLifetime = 12 * time.Hour // from sign-in, never extended
	pageSize        = 50
)

// Actions recorded in the audit log.
const (
	actionSignIn        = "sign_in"
	actionSignOut       = "sign_out"
	actionSignOutDevice = "sign_out_device"
	actionDeleteUser    = "delete_user"
	actionViewStations  = "view_stations"
	actionViewHolders   = "view_station_users"
)

var errNotFound = errors.New("not found")

// userRow is a user as the admin pages show it.
type userRow struct {
	ID         string
	Email      string
	CreatedAt  time.Time
	LastActive *time.Time // the latest use of any session, if there is one
	Stations   int
	Devices    int
}

// stationRow is a station as the admin pages show it.
type stationRow struct {
	Name        string
	URL         string
	CountryCode string
	Tags        []string
	IsCustom    bool
	AddedAt     time.Time
}

// stationGroup is one station ID over every library that has it.
type stationGroup struct {
	ID          string
	Name        string // the most common of the users' names for it
	URL         string
	CountryCode string
	IsCustom    bool
	Users       int
}

// holder is a user who has a station, with their own copy's details.
type holder struct {
	UserID  string
	Email   string
	Name    string
	URL     string
	AddedAt time.Time
}

type dashboardStats struct {
	Users            int
	NewUsers7d       int
	ActiveUsers7d    int
	ActiveSessions   int
	ActiveStations   int
	DistinctStations int
	RemovedStations  int
	ActiveSongs      int
	RemovedSongs     int
	EmailsTodayApp   int
	EmailsTodayAdmin int
	OTPAwayMisses1h  int
}

// dashboardStats returns aggregate counts for the dashboard page.
func (h *Handler) dashboardStats(ctx context.Context) (dashboardStats, error) {
	var s dashboardStats
	err := h.db.QueryRow(ctx, `WITH today AS (SELECT date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS start)
		SELECT
			(SELECT count(*) FROM users)::int,
			(SELECT count(*) FROM users WHERE created_at >= now() - interval '7 days')::int,
			(SELECT count(DISTINCT user_id) FROM sessions WHERE expires_at > now() AND last_used_at >= now() - interval '7 days')::int,
			(SELECT count(*) FROM sessions WHERE expires_at > now())::int,
			(SELECT count(*) FROM stations WHERE removed_at IS NULL)::int,
			(SELECT count(DISTINCT station_id) FROM stations WHERE removed_at IS NULL)::int,
			(SELECT count(*) FROM stations WHERE removed_at IS NOT NULL)::int,
			(SELECT count(*) FROM starred_tracks WHERE removed_at IS NULL)::int,
			(SELECT count(*) FROM starred_tracks WHERE removed_at IS NOT NULL)::int,
			(SELECT count(*) FROM otps, today WHERE created_at >= today.start AND email NOT LIKE 'admin:%')::int,
			(SELECT count(*) FROM otps, today WHERE created_at >= today.start AND email LIKE 'admin:%')::int,
			(SELECT count(*) FROM device_code_misses WHERE created_at >= now() - interval '1 hour' AND subject LIKE 'otp:%')::int`).
		Scan(&s.Users, &s.NewUsers7d, &s.ActiveUsers7d, &s.ActiveSessions,
			&s.ActiveStations, &s.DistinctStations, &s.RemovedStations,
			&s.ActiveSongs, &s.RemovedSongs,
			&s.EmailsTodayApp, &s.EmailsTodayAdmin, &s.OTPAwayMisses1h)
	if err != nil {
		return dashboardStats{}, fmt.Errorf("load dashboard stats: %w", err)
	}
	return s, nil
}

type auditRow struct {
	At           time.Time
	AdminEmail   string
	Action       string
	TargetUserID *string
	TargetEmail  string
	Detail       string
	IP           *netip.Addr
}

func newToken() (token string, hash []byte) {
	raw := make([]byte, 32)
	rand.Read(raw) // never returns an error
	token = base64.RawURLEncoding.EncodeToString(raw)
	return token, hashToken(token)
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// createSession signs an admin in and records it. It also deletes expired
// admin sessions, which are only kept to save looking them up.
func (h *Handler) createSession(ctx context.Context, email string, ip netip.Addr) (string, error) {
	token, hash := newToken()
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("create admin session: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM admin_sessions WHERE expires_at <= now()`); err != nil {
		return "", fmt.Errorf("delete expired admin sessions: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO admin_sessions (email, token_hash, expires_at)
		VALUES ($1, $2, now() + $3::interval)`, email, hash, sessionLifetime); err != nil {
		return "", fmt.Errorf("create admin session: %w", err)
	}
	if err := audit(ctx, tx, email, actionSignIn, "", "", "", ip); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("create admin session: %w", err)
	}
	return token, nil
}

// sessionEmail returns who a session token belongs to, or errNotFound.
func (h *Handler) sessionEmail(ctx context.Context, token string) (id, email string, err error) {
	err = h.db.QueryRow(ctx, `SELECT id::text, email FROM admin_sessions
		WHERE token_hash = $1 AND expires_at > now()`, hashToken(token)).Scan(&id, &email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("find admin session: %w", err)
	}
	return id, email, nil
}

func (h *Handler) deleteSession(ctx context.Context, id, email string, ip netip.Addr) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sign admin out: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM admin_sessions WHERE id = $1`, id); err != nil {
		return fmt.Errorf("sign admin out: %w", err)
	}
	if err := audit(ctx, tx, email, actionSignOut, "", "", "", ip); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// audit records an admin action. targetUserID may be empty.
func audit(ctx context.Context, tx pgx.Tx, admin, action, targetUserID, targetEmail, detail string, ip netip.Addr) error {
	var target, addr any
	if targetUserID != "" {
		target = targetUserID
	}
	if ip.IsValid() {
		addr = ip
	}
	_, err := tx.Exec(ctx, `INSERT INTO admin_audit (admin_email, action, target_user_id, target_email, detail, ip)
		VALUES ($1, $2, $3, $4, $5, $6)`, admin, action, target, targetEmail, detail, addr)
	if err != nil {
		return fmt.Errorf("record admin action: %w", err)
	}
	return nil
}

const userColumns = `u.id::text, u.email, u.created_at,
	(SELECT max(last_used_at) FROM sessions WHERE user_id = u.id AND expires_at > now()),
	(SELECT count(*) FROM stations WHERE user_id = u.id AND removed_at IS NULL)::int,
	(SELECT count(*) FROM sessions WHERE user_id = u.id AND expires_at > now())::int`

// listUsers returns one page of users, newest first, whose email contains
// search, and whether there is another page.
func (h *Handler) listUsers(ctx context.Context, search string, page int) ([]userRow, bool, error) {
	rows, err := h.db.Query(ctx, `SELECT `+userColumns+` FROM users u
		WHERE strpos(u.email, $1) > 0
		ORDER BY u.created_at DESC, u.id LIMIT $2 OFFSET $3`, search, pageSize+1, page*pageSize)
	if err != nil {
		return nil, false, fmt.Errorf("list users: %w", err)
	}
	users, err := pgx.CollectRows(rows, pgx.RowToStructByPos[userRow])
	if err != nil {
		return nil, false, fmt.Errorf("list users: %w", err)
	}
	more := len(users) > pageSize
	return users[:min(len(users), pageSize)], more, nil
}

// user returns one user, or errNotFound.
func (h *Handler) user(ctx context.Context, id string) (userRow, error) {
	var uuid pgtype.UUID
	if err := uuid.Scan(id); err != nil {
		return userRow{}, errNotFound
	}
	rows, err := h.db.Query(ctx, `SELECT `+userColumns+` FROM users u WHERE u.id = $1`, uuid)
	if err != nil {
		return userRow{}, fmt.Errorf("find user: %w", err)
	}
	u, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[userRow])
	if errors.Is(err, pgx.ErrNoRows) {
		return userRow{}, errNotFound
	}
	if err != nil {
		return userRow{}, fmt.Errorf("find user: %w", err)
	}
	return u, nil
}

// signOutDevice deletes one of a user's sessions and records it, or returns
// errNotFound.
func (h *Handler) signOutDevice(ctx context.Context, admin string, u userRow, sessionID string, ip netip.Addr) error {
	var uuid pgtype.UUID
	if err := uuid.Scan(sessionID); err != nil {
		return errNotFound
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sign device out: %w", err)
	}
	defer tx.Rollback(ctx)
	var name string
	err = tx.QueryRow(ctx, `DELETE FROM sessions WHERE id = $1 AND user_id = $2 RETURNING device_name`,
		uuid, u.ID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return fmt.Errorf("sign device out: %w", err)
	}
	if err := audit(ctx, tx, admin, actionSignOutDevice, u.ID, u.Email, name, ip); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// listAudit returns one page of the audit log, newest first, and whether there
// is another page.
func (h *Handler) listAudit(ctx context.Context, page int) ([]auditRow, bool, error) {
	rows, err := h.db.Query(ctx, `SELECT at, admin_email, action, target_user_id::text, target_email, detail, ip
		FROM admin_audit ORDER BY id DESC LIMIT $1 OFFSET $2`, pageSize+1, page*pageSize)
	if err != nil {
		return nil, false, fmt.Errorf("list admin actions: %w", err)
	}
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[auditRow])
	if err != nil {
		return nil, false, fmt.Errorf("list admin actions: %w", err)
	}
	more := len(entries) > pageSize
	return entries[:min(len(entries), pageSize)], more, nil
}

// viewStations returns a user's stations in their order, and records that the
// admin looked at them. Nothing is shown unless the view was recorded.
func (h *Handler) viewStations(ctx context.Context, admin string, u userRow, ip netip.Addr) ([]stationRow, error) {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("list stations: %w", err)
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT name, url, country_code, tags, is_custom, added_at FROM stations
		WHERE user_id = $1 AND removed_at IS NULL ORDER BY position, station_id`, u.ID)
	if err != nil {
		return nil, fmt.Errorf("list stations: %w", err)
	}
	stations, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stationRow])
	if err != nil {
		return nil, fmt.Errorf("list stations: %w", err)
	}
	detail := fmt.Sprintf("%d stations", len(stations))
	if err := audit(ctx, tx, admin, actionViewStations, u.ID, u.Email, detail, ip); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("list stations: %w", err)
	}
	return stations, nil
}

const groupColumns = `station_id::text,
	mode() WITHIN GROUP (ORDER BY name), mode() WITHIN GROUP (ORDER BY url),
	mode() WITHIN GROUP (ORDER BY country_code), bool_or(is_custom), count(*)::int`

// listStationGroups returns one page of stations over all libraries, the most
// common first, whose name or stream URL in any library contains search.
// It also returns whether there is another page, and the totals.
func (h *Handler) listStationGroups(ctx context.Context, search string, page int) (
	groups []stationGroup, more bool, distinct, total int, err error) {
	err = h.db.QueryRow(ctx, `SELECT count(DISTINCT station_id)::int, count(*)::int FROM stations
		WHERE removed_at IS NULL`).Scan(&distinct, &total)
	if err != nil {
		return nil, false, 0, 0, fmt.Errorf("count stations: %w", err)
	}
	rows, err := h.db.Query(ctx, `SELECT `+groupColumns+` FROM stations WHERE removed_at IS NULL
		GROUP BY station_id
		HAVING bool_or(strpos(lower(name), $1) > 0 OR strpos(lower(url), $1) > 0)
		ORDER BY count(*) DESC, 2, station_id LIMIT $2 OFFSET $3`, search, pageSize+1, page*pageSize)
	if err != nil {
		return nil, false, 0, 0, fmt.Errorf("list stations: %w", err)
	}
	groups, err = pgx.CollectRows(rows, pgx.RowToStructByPos[stationGroup])
	if err != nil {
		return nil, false, 0, 0, fmt.Errorf("list stations: %w", err)
	}
	more = len(groups) > pageSize
	return groups[:min(len(groups), pageSize)], more, distinct, total, nil
}

// viewHolders returns a station and the users who have it, and records that
// the admin looked. It returns errNotFound if no library has the station.
func (h *Handler) viewHolders(ctx context.Context, admin, stationID string, ip netip.Addr) (stationGroup, []holder, error) {
	var uuid pgtype.UUID
	if err := uuid.Scan(stationID); err != nil {
		return stationGroup{}, nil, errNotFound
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return stationGroup{}, nil, fmt.Errorf("list station users: %w", err)
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT `+groupColumns+` FROM stations
		WHERE station_id = $1 AND removed_at IS NULL GROUP BY station_id`, uuid)
	if err != nil {
		return stationGroup{}, nil, fmt.Errorf("find station: %w", err)
	}
	group, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[stationGroup])
	if errors.Is(err, pgx.ErrNoRows) {
		return stationGroup{}, nil, errNotFound
	}
	if err != nil {
		return stationGroup{}, nil, fmt.Errorf("find station: %w", err)
	}
	rows, err = tx.Query(ctx, `SELECT u.id::text, u.email, s.name, s.url, s.added_at
		FROM stations s JOIN users u ON u.id = s.user_id
		WHERE s.station_id = $1 AND s.removed_at IS NULL ORDER BY s.added_at, u.email`, uuid)
	if err != nil {
		return stationGroup{}, nil, fmt.Errorf("list station users: %w", err)
	}
	holders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[holder])
	if err != nil {
		return stationGroup{}, nil, fmt.Errorf("list station users: %w", err)
	}
	detail := fmt.Sprintf("%s (%s), %d users", group.Name, group.ID, len(holders))
	if err := audit(ctx, tx, admin, actionViewHolders, "", "", detail, ip); err != nil {
		return stationGroup{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return stationGroup{}, nil, fmt.Errorf("list station users: %w", err)
	}
	return group, holders, nil
}
