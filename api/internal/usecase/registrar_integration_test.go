package usecase

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testProjectPool(t *testing.T) *pgxpool.Pool {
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

func uniqueRegistrarParts(prefix string) (string, string) {
	n := time.Now().UnixNano()
	return fmt.Sprintf("%s-o-%d", prefix, n), fmt.Sprintf("%s-r-%d", prefix, n)
}

func cleanupRegistrarProject(t *testing.T, pool *pgxpool.Pool, owner, repo string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
}

func waitForCloneStatus(t *testing.T, store *repository.ProjectStore, owner, repo, want string) repository.Project {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last repository.Project
	for time.Now().Before(deadline) {
		proj, err := store.Get(context.Background(), owner, repo)
		if err == nil {
			last = proj
			if proj.CloneStatus == want {
				return proj
			}
			if proj.CloneStatus == "failed" && want != "failed" {
				t.Fatalf("%s/%s failed while waiting for %q: %s", owner, repo, want, proj.CloneError)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s/%s did not reach clone status %q; last=%+v", owner, repo, want, last)
	return repository.Project{}
}

func committedBareClone(t *testing.T, workspace, owner, repo string) string {
	t.Helper()
	seed := t.TempDir()
	runGit(t, seed, "init", "-b", "main")
	runGit(t, seed, "config", "user.email", "fixture@example.com")
	runGit(t, seed, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, seed, "add", "README.md")
	runGit(t, seed, "commit", "-m", "initial")
	out, err := exec.Command("git", "-C", seed, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse fixture HEAD: %v", err)
	}
	bare := filepath.Join(workspace, owner, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, filepath.Dir(bare), "clone", "--bare", seed, bare)
	return strings.TrimSpace(string(out))
}

func TestProjectRegistrarDBRemoveWithActiveWorktreeKeepsRowAndClone(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("regactive")
	cleanupRegistrarProject(t, pool, owner, repo)

	workspace := t.TempDir()
	head := committedBareClone(t, workspace, owner, repo)
	c := cache.New(workspace, "", t.TempDir(), "")
	registrar := NewProjectRegistrar(ctx, c, nil, store)
	if err := store.EnsureImported(ctx, owner, repo, "ready", "test"); err != nil {
		t.Fatal(err)
	}
	_, cleanup, err := c.AddWorktree(ctx, owner, repo, 7, head)
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	err = registrar.Remove(ctx, owner, repo)
	if !errors.Is(err, cache.ErrActiveWorktrees) {
		cleanup()
		t.Fatalf("Remove error = %v, want ErrActiveWorktrees", err)
	}
	if _, err := store.Get(ctx, owner, repo); err != nil {
		cleanup()
		t.Fatalf("active-worktree removal deleted project row: %v", err)
	}
	if !c.IsCloned(owner, repo) {
		cleanup()
		t.Fatal("active-worktree removal deleted the bare clone")
	}

	cleanup()
	if err := registrar.Remove(ctx, owner, repo); err != nil {
		t.Fatalf("Remove after worktree cleanup: %v", err)
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("project lookup after cleanup removal error = %v", err)
	}
}

func TestProjectRegistrarDBRegisterPolicyRetryAndRemoveWithExistingClone(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("reglife")
	cleanupRegistrarProject(t, pool, owner, repo)

	workspace := t.TempDir()
	bare := filepath.Join(workspace, owner, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, filepath.Dir(bare), "init", "--bare", "-b", "main", bare)
	c := cache.New(workspace, "", t.TempDir(), "")
	registrar := NewProjectRegistrar(context.Background(), c, nil, store)

	if err := registrar.Register(ctx, strings.ToUpper(owner), strings.ToUpper(repo), "admin@example.com"); err != nil {
		t.Fatalf("Register existing clone: %v", err)
	}
	project, err := store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatalf("Get after register: %v", err)
	}
	if project.CloneStatus != "ready" || project.DefaultBranch != "main" || project.AddedBy != "admin@example.com" {
		t.Fatalf("unexpected registered project: %+v", project)
	}
	if !project.Enabled || !project.PRReviewEnabled || !project.IssueReviewEnabled {
		t.Fatalf("registered project did not default to enabled policy: %+v", project)
	}

	disablePR := false
	model := "provider/project-model"
	project, err = registrar.UpdatePolicy(ctx, owner, repo, repository.ProjectPatch{PRReviewEnabled: &disablePR, ModelOverride: &model})
	if err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}
	if project.PRReviewEnabled || !project.Enabled || project.ModelOverride != model {
		t.Fatalf("policy patch not applied selectively: %+v", project)
	}

	if err := registrar.RetryClone(ctx, owner, repo); err != nil {
		t.Fatalf("RetryClone with existing disk clone: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.CloneStatus != "ready" || project.CloneError != "" {
		t.Fatalf("retry did not preserve ready clone state: %+v", project)
	}

	if err := registrar.Remove(ctx, owner, repo); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("removed project lookup error = %v, want ErrProjectNotFound", err)
	}
	if c.IsCloned(owner, repo) {
		t.Fatal("Remove left the bare clone on disk")
	}
}

func TestProjectRegistrarDBCloneUsesGitHubInstallationAndPersistsMetadata(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("regclone")
	cleanupRegistrarProject(t, pool, owner, repo)

	seed := t.TempDir()
	runGit(t, seed, "init", "-b", "main")
	runGit(t, seed, "config", "user.email", "fixture@example.com")
	runGit(t, seed, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, seed, "add", "README.md")
	runGit(t, seed, "commit", "-m", "initial")

	remoteRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(remoteRoot, owner), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, filepath.Join(remoteRoot, owner), "clone", "--bare", seed, repo+".git")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/repos/" + owner + "/" + repo + "/installation":
			_, _ = fmt.Fprint(w, `{"id":123}`)
		case "/app/installations/123/access_tokens":
			_, _ = fmt.Fprintf(w, `{"token":"clone-token","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workspace := t.TempDir()
	c := cache.New(workspace, "", t.TempDir(), "file://"+remoteRoot)
	registrar := NewProjectRegistrar(ctx, c, fixtureClient(t, srv.URL), store)
	if err := registrar.Register(ctx, owner, repo, "admin@example.com"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	project := waitForCloneStatus(t, store, owner, repo, "ready")
	if project.InstallationID != 123 || project.DefaultBranch != "main" || project.CloneError != "" {
		t.Fatalf("clone metadata not persisted: %+v", project)
	}
	if !c.IsCloned(owner, repo) {
		t.Fatal("background registration did not install the bare clone")
	}
}

func TestProjectRegistrarDBRetryAndRemovePendingOrFailedWithoutClone(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("regretry")
	cleanupRegistrarProject(t, pool, owner, repo)
	if err := store.EnsureImported(ctx, owner, repo, "pending", "test"); err != nil {
		t.Fatal(err)
	}

	registrar := NewProjectRegistrar(ctx, cache.New(t.TempDir(), "", t.TempDir(), ""), nil, store)
	registrar.cloneSem <- struct{}{}
	registrar.cloneSem <- struct{}{}
	if err := registrar.RetryClone(ctx, owner, repo); !errors.Is(err, ErrTooManyConcurrentClones) {
		t.Fatalf("saturated retry error = %v, want ErrTooManyConcurrentClones", err)
	}
	<-registrar.cloneSem
	<-registrar.cloneSem
	project, err := store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.CloneStatus != "pending" {
		t.Fatalf("saturated retry changed clone status to %q", project.CloneStatus)
	}

	if err := store.UpdateCloneState(ctx, owner, repo, "cloning", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := registrar.RetryClone(ctx, owner, repo); !errors.Is(err, ErrCloneInProgress) {
		t.Fatalf("active retry error = %v, want ErrCloneInProgress", err)
	}
	if err := registrar.Remove(ctx, owner, repo); !errors.Is(err, ErrCloneInProgress) {
		t.Fatalf("active remove error = %v, want ErrCloneInProgress", err)
	}

	if err := store.UpdateCloneState(ctx, owner, repo, "failed", "boom", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := registrar.Remove(ctx, owner, repo); err != nil {
		t.Fatalf("remove failed project without disk clone: %v", err)
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("removed pending/failed project lookup error = %v", err)
	}
}

func TestProjectRegistrarDBConcurrentRegisterAndRetrySameSlugConflict(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("regrace")
	cleanupRegistrarProject(t, pool, owner, repo)

	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/api/v3") == "/repos/"+owner+"/"+repo+"/installation" {
			startedOnce.Do(func() { close(started) })
			<-release
			http.Error(w, "aborted fixture clone", http.StatusInternalServerError)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		srv.Close()
	})

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	registrar := NewProjectRegistrar(parent, cache.New(t.TempDir(), "", t.TempDir(), ""), fixtureClient(t, srv.URL), store)
	if err := registrar.Register(ctx, owner, repo, "test"); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first clone did not reach the installation lookup")
	}

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- registrar.Register(ctx, owner, repo, "test")
	}()
	go func() {
		defer wg.Done()
		errs <- registrar.RetryClone(ctx, owner, repo)
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, ErrCloneInProgress) {
			t.Fatalf("concurrent same-slug caller error = %v, want ErrCloneInProgress", err)
		}
	}

	releaseOnce.Do(func() { close(release) })
	waitForCloneStatus(t, store, owner, repo, "failed")
}

func TestProjectRegistrarSlugCloneGuard(t *testing.T) {
	registrar := NewProjectRegistrar(context.Background(), cache.New(t.TempDir(), "", t.TempDir(), ""), nil, nil)
	key := "octo/repo"
	if !registrar.beginSlugClone(key) {
		t.Fatal("first beginSlugClone = false, want true")
	}
	if registrar.beginSlugClone(key) {
		t.Fatal("second beginSlugClone = true, want false")
	}
	registrar.endSlugClone(key)
	if !registrar.beginSlugClone(key) {
		t.Fatal("beginSlugClone after end = false, want true")
	}
	registrar.endSlugClone(key)
}

func TestProjectRegistrarDBSemaphoreSaturationLeavesNoCloningRow(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("regsem")
	cleanupRegistrarProject(t, pool, owner, repo)

	registrar := NewProjectRegistrar(ctx, cache.New(t.TempDir(), "", t.TempDir(), ""), nil, store)
	registrar.cloneSem <- struct{}{}
	registrar.cloneSem <- struct{}{}
	if err := registrar.Register(ctx, owner, repo, "test"); !errors.Is(err, ErrTooManyConcurrentClones) {
		t.Fatalf("saturated register error = %v, want ErrTooManyConcurrentClones", err)
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("saturated register left project row/error = %v, want not found", err)
	}
}
