package migration

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// scratchDB creates a throwaway database so migration tests can apply real
// DDL without disturbing the shared test database other packages use.
func scratchDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	admin, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close()

	name := fmt.Sprintf("migtest_%d", os.Getpid())
	if _, err := admin.Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Skipf("cannot create scratch database (role needs CREATEDB): %v", err)
	}
	t.Cleanup(func() {
		cleanup, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			return
		}
		defer cleanup.Close()
		_, _ = cleanup.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})

	scratch := strings.Replace(dsn, "/elyoraa_test?", "/"+name+"?", 1)
	pool, err := pgxpool.New(context.Background(), scratch)
	if err != nil {
		t.Fatalf("connect scratch: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, dsn
}

// Concurrent multi-replica startups race on schema_migrations and DDL; the
// advisory lock must serialize them so all complete without error.
func TestConcurrentUpIsSerialized(t *testing.T) {
	pool, _ := scratchDB(t)

	const racers = 4
	var wg sync.WaitGroup
	errs := make([]error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs[n] = New(pool).Up(context.Background())
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("racer %d: %v", i, err)
		}
	}

	// Every migration applied exactly once.
	var dupes int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM (SELECT version FROM schema_migrations GROUP BY version HAVING count(*) > 1) d`).Scan(&dupes); err != nil {
		t.Fatal(err)
	}
	if dupes != 0 {
		t.Fatalf("duplicate migration versions applied: %d", dupes)
	}
	var applied int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	files, err := migrationFiles(".up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if applied != len(files) {
		t.Fatalf("applied %d migrations, want %d", applied, len(files))
	}
}

// The session advisory lock must block a second acquirer until release.
func TestAdvisoryLockBlocksUntilRelease(t *testing.T) {
	pool, _ := scratchDB(t)
	m := New(pool)
	ctx := context.Background()

	first, err := m.acquireLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan struct{})
	go func() {
		second, err := m.acquireLock(ctx)
		if err == nil {
			close(acquired)
			releaseLock(ctx, second)
		}
	}()
	select {
	case <-acquired:
		releaseLock(ctx, first)
		t.Fatal("second acquirer did not block on the held lock")
	default:
	}
	releaseLock(ctx, first)
	<-acquired
}

// A one-connection pool must not deadlock: the migrator holds its pinned
// lock connection while running schema queries and migration transactions,
// so all of that work has to happen on the same connection.
func TestSingleConnectionPoolDoesNotDeadlock(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	pool, dsnBase := scratchDB(t)
	pool.Close()

	scratchDSN := strings.Replace(dsnBase, "/elyoraa_test?", fmt.Sprintf("/migtest_%d?", os.Getpid()), 1)
	cfg, err := pgxpool.ParseConfig(scratchDSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	single, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := New(single).Up(ctx); err != nil {
		t.Fatalf("up with max_conns=1: %v", err)
	}
	if err := New(single).Down(ctx); err != nil {
		t.Fatalf("down with max_conns=1: %v", err)
	}
}
