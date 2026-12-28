package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testServerProjectPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := migration.New(pool).Up(context.Background()); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func bootstrapParts(prefix string) (string, string) {
	n := time.Now().UnixNano()
	return fmt.Sprintf("%s-o-%d", prefix, n), fmt.Sprintf("%s-r-%d", prefix, n)
}

func TestBootstrapProjectRegistryImportsWithoutClobberingAndResetsInterrupted(t *testing.T) {
	pool := testServerProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	workspace := t.TempDir()

	diskOwner, diskRepo := bootstrapParts("bootdisk")
	envOwner, envRepo := bootstrapParts("bootenv")
	existingOwner, existingRepo := bootstrapParts("bootexisting")
	interruptedOwner, interruptedRepo := bootstrapParts("bootinterrupted")
	for _, slug := range [][2]string{{diskOwner, diskRepo}, {envOwner, envRepo}, {existingOwner, existingRepo}, {interruptedOwner, interruptedRepo}} {
		owner, repo := slug[0], slug[1]
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
		})
	}

	if err := os.MkdirAll(filepath.Join(workspace, diskOwner, diskRepo+".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	existing, err := store.Upsert(ctx, repository.Project{
		Owner: existingOwner, Repo: existingRepo, Enabled: false,
		CloneStatus: "failed", CloneError: "operator state", AddedBy: "admin@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(ctx, repository.Project{
		Owner: interruptedOwner, Repo: interruptedRepo, Enabled: true, CloneStatus: "cloning",
	}); err != nil {
		t.Fatal(err)
	}

	c := cache.New(workspace, "", t.TempDir(), "")
	registered := strings.ToUpper(existingOwner+"/"+existingRepo) + ", " + strings.ToUpper(envOwner+"/"+envRepo)
	if err := bootstrapProjectRegistry(ctx, c, store, registered); err != nil {
		t.Fatalf("bootstrapProjectRegistry: %v", err)
	}

	disk, err := store.Get(ctx, diskOwner, diskRepo)
	if err != nil {
		t.Fatalf("disk import missing: %v", err)
	}
	if disk.CloneStatus != "ready" || disk.AddedBy != "import" {
		t.Fatalf("unexpected disk import: %+v", disk)
	}
	env, err := store.Get(ctx, envOwner, envRepo)
	if err != nil {
		t.Fatalf("env import missing: %v", err)
	}
	if env.CloneStatus != "pending" || env.AddedBy != "env" {
		t.Fatalf("unexpected env import: %+v", env)
	}
	preserved, err := store.Get(ctx, existingOwner, existingRepo)
	if err != nil {
		t.Fatal(err)
	}
	if preserved.ID != existing.ID || preserved.Enabled || preserved.CloneStatus != "failed" || preserved.CloneError != "operator state" || preserved.AddedBy != "admin@example.com" {
		t.Fatalf("bootstrap clobbered existing project: %+v", preserved)
	}
	interrupted, err := store.Get(ctx, interruptedOwner, interruptedRepo)
	if err != nil {
		t.Fatal(err)
	}
	if interrupted.CloneStatus != "failed" || interrupted.CloneError != "interrupted by server restart" {
		t.Fatalf("interrupted clone was not reset: %+v", interrupted)
	}
}

func TestBootstrapProjectRegistryRejectsInvalidRegisteredRepos(t *testing.T) {
	pool := testServerProjectPool(t)
	store := repository.NewProjectStore(pool)
	c := cache.New(t.TempDir(), "", t.TempDir(), "")
	if err := bootstrapProjectRegistry(context.Background(), c, store, "owner/repo,bad-entry"); err == nil {
		t.Fatal("invalid REGISTERED_REPOS entry was accepted")
	}
}
