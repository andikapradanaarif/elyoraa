package migration

import (
	"context"
	"embed"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations
var migrationsFS embed.FS

// Migrator applies versioned SQL migrations.
type Migrator struct {
	pool *pgxpool.Pool
}

// New creates a Migrator.
func New(pool *pgxpool.Pool) *Migrator {
	return &Migrator{pool: pool}
}

// migrationLockKey serializes migrations across replicas: concurrent
// multi-replica startups otherwise race on schema_migrations and DDL.
const migrationLockKey = 0x656c796f72616121 // "elyoraa!" truncated to int64 bits

// acquireLock takes a session-level advisory lock on one pinned connection.
// Session (not transaction) scope is required because each migration runs in
// its own transaction — the lock must outlive them all.
func (m *Migrator) acquireLock(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := m.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		conn.Release()
		return nil, fmt.Errorf("advisory lock: %w", err)
	}
	return conn, nil
}

func releaseLock(conn *pgxpool.Conn) {
	// Unlock before releasing so a lock leak can't outlive the migration —
	// the connection returns to the pool and would otherwise hold it forever.
	// Bounded: a hung server must not stall shutdown, and if the unlock can't
	// be confirmed the connection is destroyed instead — a session-level lock
	// dies with its session, which is the only safe way to return it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey)
	cancel()
	if err != nil {
		// Unlock unconfirmed — hijack and close the connection instead of
		// releasing it into the pool. The session-level lock dies with the
		// session.
		_ = conn.Hijack().Close(context.Background())
		return
	}
	conn.Release()
}

// Up applies all unapplied up migrations in order.
func (m *Migrator) Up(ctx context.Context) error {
	if m.pool == nil {
		return nil
	}

	lockConn, err := m.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer releaseLock(lockConn)

	// Everything runs on the pinned lock connection: the pool may have a
	// single connection, and going back to the pool while holding it would
	// deadlock startup.
	if err := ensureSchemaMigrations(ctx, lockConn); err != nil {
		return fmt.Errorf("schema migrations table: %w", err)
	}

	files, err := migrationFiles(".up.sql")
	if err != nil {
		return err
	}

	for _, f := range files {
		version, err := parseVersion(f)
		if err != nil {
			return err
		}

		applied, err := isApplied(ctx, lockConn, version)
		if err != nil {
			return err
		}
		if applied {
			continue
		}

		sql, err := migrationsFS.ReadFile(filepath.Join("migrations", f))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", f, err)
		}

		if err := apply(ctx, lockConn, version, string(sql)); err != nil {
			return fmt.Errorf("apply migration %s: %w", f, err)
		}
	}

	return nil
}

// Down reverts the last applied up migration.
func (m *Migrator) Down(ctx context.Context) error {
	if m.pool == nil {
		return nil
	}

	lockConn, err := m.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer releaseLock(lockConn)

	var version int
	err = lockConn.QueryRow(ctx, `
		SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1
	`).Scan(&version)
	if err != nil {
		return fmt.Errorf("find last migration: %w", err)
	}

	downFile := fmt.Sprintf("%03d_%s.down.sql", version, migrationName(version))
	sql, err := migrationsFS.ReadFile(filepath.Join("migrations", downFile))
	if err != nil {
		return fmt.Errorf("read down migration %s: %w", downFile, err)
	}

	tx, err := lockConn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, string(sql)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM schema_migrations WHERE version = $1`, version); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// execer is the pinned lock connection — every schema query and migration
// transaction must run on it, both because the advisory lock is
// session-scoped to that connection and because the pool may not have a
// second connection to spare.
func ensureSchemaMigrations(ctx context.Context, conn *pgxpool.Conn) error {
	_, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT PRIMARY KEY,
		applied_at TIMESTAMPTZ DEFAULT NOW()
	)`)
	return err
}

func isApplied(ctx context.Context, conn *pgxpool.Conn, version int) (bool, error) {
	var exists bool
	err := conn.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)
	`, version).Scan(&exists)
	return exists, err
}

func apply(ctx context.Context, conn *pgxpool.Conn, version int, sql string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, sql); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, version); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func migrationFiles(suffix string) ([]string, error) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		files = append(files, e.Name())
	}

	sort.Strings(files)
	return files, nil
}

func parseVersion(name string) (int, error) {
	parts := strings.SplitN(name, "_", 2)
	if len(parts) < 2 {
		return 0, fmt.Errorf("invalid migration filename: %s", name)
	}
	v, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, fmt.Errorf("invalid migration version in %s: %w", name, err)
	}
	return v, nil
}

func migrationName(version int) string {
	// The down file name is derived from the up file name. In a real system
	// we'd parse the actual up file, but for now we look it up at runtime.
	files, _ := migrationFiles(".up.sql")
	for _, f := range files {
		v, _ := parseVersion(f)
		if v == version {
			return strings.SplitN(strings.TrimSuffix(f, ".up.sql"), "_", 2)[1]
		}
	}
	return ""
}
