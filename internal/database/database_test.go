package database_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/armanmaurya/InternetRadio-cloud/internal/database"
	"github.com/armanmaurya/InternetRadio-cloud/internal/database/dbtest"
	"github.com/armanmaurya/InternetRadio-cloud/migrations"
)

const (
	uniqueViolation = "23505"
	checkViolation  = "23514"
)

func tables(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT tablename::text FROM pg_tables
		WHERE schemaname = 'public' AND tablename <> 'goose_db_version' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, " ")
}

func addUser(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(t.Context(),
		`INSERT INTO users (email) VALUES ($1) RETURNING id::text`, email).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func addSession(t *testing.T, pool *pgxpool.Pool, userID string, tokenHash []byte) error {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO sessions (user_id, token_hash, device_name, expires_at)
		VALUES ($1, $2, 'Phone', now() + interval '180 days')`, userID, tokenHash)
	return err
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Errorf("error = %v, want Postgres error %s", err, code)
	}
}

func TestMigrateUpAndDown(t *testing.T) {
	pool := dbtest.New(t)

	for i, wantAny := range []bool{true, false} { // the second run has nothing to do
		n, err := database.Migrate(t.Context(), pool, migrations.Files)
		if err != nil {
			t.Fatal(err)
		}
		if (n > 0) != wantAny {
			t.Errorf("run %d applied %d migrations", i+1, n)
		}
	}
	if got, want := tables(t, pool), "admin_audit admin_sessions device_code_misses device_logins otps sessions starred_tracks stations users"; got != want {
		t.Errorf("tables = %q, want %q", got, want)
	}

	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if got := tables(t, pool); got != "" {
		t.Errorf("tables left after rolling back: %q", got)
	}
}

func TestUserEmailRules(t *testing.T) {
	pool := dbtest.Migrated(t)
	addUser(t, pool, "a@example.com")

	for email, code := range map[string]string{
		"a@example.com":  uniqueViolation,
		"B@example.com":  checkViolation,
		" c@example.com": checkViolation,
		"":               checkViolation,
	} {
		_, err := pool.Exec(t.Context(), `INSERT INTO users (email) VALUES ($1)`, email)
		wantCode(t, err, code)
	}
}

func TestSessionRules(t *testing.T) {
	pool := dbtest.Migrated(t)
	alice, bob := addUser(t, pool, "a@example.com"), addUser(t, pool, "b@example.com")
	hash := func(b byte) []byte { return []byte(strings.Repeat(string(rune(b)), 32)) }

	for _, s := range []struct {
		user string
		hash []byte
	}{{alice, hash('1')}, {alice, hash('2')}, {bob, hash('3')}} {
		if err := addSession(t, pool, s.user, s.hash); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, addSession(t, pool, bob, hash('1')), uniqueViolation)
	wantCode(t, addSession(t, pool, bob, []byte("not a hash")), checkViolation)

	// Deleting a user removes all of their sessions and nobody else's.
	if _, err := pool.Exec(t.Context(), `DELETE FROM users WHERE id = $1`, alice); err != nil {
		t.Fatal(err)
	}
	var total, bobs int
	err := pool.QueryRow(t.Context(),
		`SELECT count(*), count(*) FILTER (WHERE user_id = $1) FROM sessions`, bob).Scan(&total, &bobs)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || bobs != 1 {
		t.Errorf("sessions left = %d (%d of them bob's), want 1 (1)", total, bobs)
	}
}

func TestOTPDefaults(t *testing.T) {
	pool := dbtest.Migrated(t)

	// No user is needed: a code is sent before the account exists.
	var attempts int
	var unused bool
	err := pool.QueryRow(t.Context(), `INSERT INTO otps (email, code_hash, request_ip, expires_at)
		VALUES ('new@example.com', $1, '203.0.113.7', now() + interval '10 minutes')
		RETURNING attempts, consumed_at IS NULL`, make([]byte, 32)).Scan(&attempts, &unused)
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || !unused {
		t.Errorf("new code has attempts = %d, unused = %v", attempts, unused)
	}
}
