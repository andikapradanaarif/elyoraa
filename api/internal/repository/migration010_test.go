package repository

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

// scratchMigration010Pool creates an isolated database because the down/up
// round-trip intentionally drops the migration 010 tables.
func scratchMigration010Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close()

	name := fmt.Sprintf("repo_mig010_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Skipf("cannot create scratch database (role needs CREATEDB): %v", err)
	}
	t.Cleanup(func() {
		cleanup, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			return
		}
		defer cleanup.Close()
		_, _ = cleanup.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})

	scratchDSN, err := replaceDatabaseName(dsn, name)
	if err != nil {
		t.Skipf("TEST_DATABASE_URL is not a URL-style Postgres DSN: %v", err)
	}
	pool, err := pgxpool.New(ctx, scratchDSN)
	if err != nil {
		t.Fatalf("connect scratch: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func replaceDatabaseName(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || strings.Trim(u.Path, "/") == "" {
		return "", fmt.Errorf("missing database path")
	}
	u.Path = "/" + name
	return u.String(), nil
}

func migration010TableExists(ctx context.Context, pool *pgxpool.Pool, table string) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists)
	return exists, err
}

func TestMigration010UpDownUpRoundTrip(t *testing.T) {
	pool := scratchMigration010Pool(t)
	ctx := context.Background()
	migrator := migration.New(pool)

	if err := migrator.Up(ctx); err != nil {
		t.Fatalf("initial up: %v", err)
	}
	tables := []string{"projects", "publications", "agent_runs", "agent_messages"}
	for _, table := range tables {
		exists, err := migration010TableExists(ctx, pool, table)
		if err != nil {
			t.Fatalf("check %s after up: %v", table, err)
		}
		if !exists {
			t.Fatalf("table %s missing after up", table)
		}
	}
	for _, index := range []string{"publications_repo_published", "agent_runs_publication"} {
		exists, err := migration010TableExists(ctx, pool, index)
		if err != nil {
			t.Fatalf("check index %s after up: %v", index, err)
		}
		if !exists {
			t.Fatalf("index %s missing after up", index)
		}
	}

	if err := migrator.Down(ctx); err != nil {
		t.Fatalf("down migration 010: %v", err)
	}
	for _, table := range tables {
		exists, err := migration010TableExists(ctx, pool, table)
		if err != nil {
			t.Fatalf("check %s after down: %v", table, err)
		}
		if exists {
			t.Fatalf("table %s still exists after down", table)
		}
	}

	if err := migrator.Up(ctx); err != nil {
		t.Fatalf("second up: %v", err)
	}
	for _, table := range tables {
		exists, err := migration010TableExists(ctx, pool, table)
		if err != nil {
			t.Fatalf("check %s after second up: %v", table, err)
		}
		if !exists {
			t.Fatalf("table %s missing after second up", table)
		}
	}

	var version10 bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = 10)`).Scan(&version10); err != nil {
		t.Fatalf("check migration version: %v", err)
	}
	if !version10 {
		t.Fatal("migration version 10 missing after round-trip")
	}
}
