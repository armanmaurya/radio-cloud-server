// Package dbtest gives tests their own temporary Postgres database.
package dbtest

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/armanmaurya/InternetRadio-cloud/internal/database"
	"github.com/armanmaurya/InternetRadio-cloud/migrations"
)

// New creates an empty temporary database on the server that DATABASE_URL
// points at, so tests never touch the development data.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	_ = godotenv.Load("../../.env") // optional: DATABASE_URL may already be set
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Fatal("DATABASE_URL is not set: these tests need Postgres")
	}
	admin, err := database.Connect(ctx, url)
	if err != nil {
		t.Fatalf("these tests need Postgres running: %v", err)
	}
	t.Cleanup(admin.Close)

	name := "test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})

	cfg := admin.Config()
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Migrated is New with every migration applied.
func Migrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := New(t)
	if _, err := database.Migrate(t.Context(), pool, migrations.Files); err != nil {
		t.Fatal(err)
	}
	return pool
}
