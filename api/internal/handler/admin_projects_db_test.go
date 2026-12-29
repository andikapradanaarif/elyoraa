package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testHandlerProjectPool(t *testing.T) *pgxpool.Pool {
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

func uniqueHandlerProjectParts(prefix string) (string, string) {
	n := time.Now().UnixNano()
	return fmt.Sprintf("%s-o-%d", prefix, n), fmt.Sprintf("%s-r-%d", prefix, n)
}

func cleanupHandlerProject(t *testing.T, pool *pgxpool.Pool, owner, repo string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
}

func memberProjectRequest(method, target, body string) (*http.Request, *httptest.ResponseRecorder) {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := context.WithValue(req.Context(), memberKey, repository.AdminMember{ID: 1, Email: "admin@example.com", Role: "admin"})
	return req.WithContext(ctx), httptest.NewRecorder()
}

func TestAdminProjectDBLifecycleEndpoints(t *testing.T) {
	pool := testHandlerProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueHandlerProjectParts("adminlife")
	cleanupHandlerProject(t, pool, owner, repo)

	workspace := t.TempDir()
	bare := filepath.Join(workspace, owner, repo+".git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	c := cache.New(workspace, "", t.TempDir(), "")
	registrar := usecase.NewProjectRegistrar(ctx, c, nil, store)
	a := NewAdmin(nil, registrar, nil, false)

	req, rec := memberProjectRequest("POST", "/admin/api/projects", fmt.Sprintf(`{"owner":%q,"repo":%q}`, strings.ToUpper(owner), strings.ToUpper(repo)))
	a.addProject(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("add status = %d body=%s", rec.Code, rec.Body.String())
	}
	var added repository.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil {
		t.Fatalf("add response: %v", err)
	}
	if added.Owner != owner || added.Repo != repo || added.CloneStatus != "ready" || added.AddedBy != "admin@example.com" || !added.Enabled {
		t.Fatalf("unexpected add response: %+v", added)
	}

	req, rec = memberProjectRequest("GET", "/admin/api/projects", "")
	a.listProjects(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var listed struct {
		Projects         []repository.Project `json:"projects"`
		ExplicitRegistry bool                 `json:"explicit_registry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, project := range listed.Projects {
		if project.Owner == owner && project.Repo == repo {
			found = true
			if project.CloneStatus != "ready" || project.AddedBy != "admin@example.com" {
				t.Fatalf("listed project missing DB fields: %+v", project)
			}
		}
	}
	if !found || listed.ExplicitRegistry {
		t.Fatalf("project missing from DB list or explicit registry true: found=%v explicit=%v", found, listed.ExplicitRegistry)
	}

	patchBody := `{"enabled":false,"pr_review_enabled":false,"issue_review_enabled":true,"model_override":"provider/project-model","settings":{"budget_minutes":20}}`
	req, rec = memberProjectRequest("PATCH", "/admin/api/projects/"+owner+"/"+repo, patchBody)
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.updateProject(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", rec.Code, rec.Body.String())
	}
	var patched repository.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Enabled || patched.PRReviewEnabled || !patched.IssueReviewEnabled || patched.ModelOverride != "provider/project-model" || patched.Settings["budget_minutes"] != float64(20) {
		t.Fatalf("patch response did not apply policy: %+v", patched)
	}

	if err := store.UpdateCloneState(ctx, owner, repo, "failed", "boom", "", 0); err != nil {
		t.Fatal(err)
	}
	req, rec = memberProjectRequest("POST", "/admin/api/projects/"+owner+"/"+repo+"/retry-clone", "")
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.retryProjectClone(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d body=%s", rec.Code, rec.Body.String())
	}
	var retried repository.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &retried); err != nil {
		t.Fatal(err)
	}
	if retried.CloneStatus != "ready" || retried.CloneError != "" {
		t.Fatalf("retry did not restore existing clone readiness: %+v", retried)
	}

	req, rec = memberProjectRequest("DELETE", "/admin/api/projects/"+owner+"/"+repo, "")
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.removeProject(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("deleted project lookup error = %v", err)
	}
	if c.IsCloned(owner, repo) {
		t.Fatal("delete left bare clone on disk")
	}
}

func TestAdminProjectDBErrorStatuses(t *testing.T) {
	pool := testHandlerProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	registrar := usecase.NewProjectRegistrar(ctx, cache.New(t.TempDir(), "", t.TempDir(), ""), nil, store)
	a := NewAdmin(nil, registrar, nil, false)

	missingOwner, missingRepo := uniqueHandlerProjectParts("adminmissing")
	req, rec := memberProjectRequest("PATCH", "/admin/api/projects/bad..slug/"+missingRepo, `{"enabled":false}`)
	req.SetPathValue("owner", "bad..slug")
	req.SetPathValue("repo", missingRepo)
	a.updateProject(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch slug status = %d, want 400", rec.Code)
	}
	req, rec = memberProjectRequest("PATCH", "/admin/api/projects/"+missingOwner+"/"+missingRepo, `{"enabled":`)
	req.SetPathValue("owner", missingOwner)
	req.SetPathValue("repo", missingRepo)
	a.updateProject(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch body status = %d, want 400", rec.Code)
	}

	req, rec = memberProjectRequest("PATCH", "/admin/api/projects/"+missingOwner+"/"+missingRepo, `{"enabled":false}`)
	req.SetPathValue("owner", missingOwner)
	req.SetPathValue("repo", missingRepo)
	a.updateProject(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing patch status = %d, want 404", rec.Code)
	}

	owner, repo := uniqueHandlerProjectParts("admincloning")
	cleanupHandlerProject(t, pool, owner, repo)
	if err := store.EnsureImported(ctx, owner, repo, "cloning", "test"); err != nil {
		t.Fatal(err)
	}
	req, rec = memberProjectRequest("POST", "/admin/api/projects/"+owner+"/"+repo+"/retry-clone", "")
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.retryProjectClone(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("active retry status = %d, want 409", rec.Code)
	}
	req, rec = memberProjectRequest("DELETE", "/admin/api/projects/"+owner+"/"+repo, "")
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.removeProject(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("active delete status = %d, want 409", rec.Code)
	}
}

func runHandlerGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func committedHandlerBareClone(t *testing.T, workspace, owner, repo string) string {
	t.Helper()
	seed := t.TempDir()
	runHandlerGit(t, seed, "init", "-b", "main")
	runHandlerGit(t, seed, "config", "user.email", "fixture@example.com")
	runHandlerGit(t, seed, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runHandlerGit(t, seed, "add", "README.md")
	runHandlerGit(t, seed, "commit", "-m", "initial")
	out, err := exec.Command("git", "-C", seed, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse fixture HEAD: %v", err)
	}
	bare := filepath.Join(workspace, owner, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	runHandlerGit(t, filepath.Dir(bare), "clone", "--bare", seed, bare)
	return strings.TrimSpace(string(out))
}

func TestAdminProjectDeleteWithActiveWorktreeReturnsConflictAndKeepsRow(t *testing.T) {
	pool := testHandlerProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueHandlerProjectParts("adminactive")
	cleanupHandlerProject(t, pool, owner, repo)

	workspace := t.TempDir()
	head := committedHandlerBareClone(t, workspace, owner, repo)
	c := cache.New(workspace, "", t.TempDir(), "")
	registrar := usecase.NewProjectRegistrar(ctx, c, nil, store)
	a := NewAdmin(nil, registrar, nil, false)
	if err := store.EnsureImported(ctx, owner, repo, "ready", "test"); err != nil {
		t.Fatal(err)
	}
	_, cleanup, err := c.AddWorktree(ctx, owner, repo, 7, head)
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	defer cleanup()

	req, rec := memberProjectRequest("DELETE", "/admin/api/projects/"+owner+"/"+repo, "")
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	a.removeProject(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("active-worktree delete status = %d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if _, err := store.Get(ctx, owner, repo); err != nil {
		t.Fatalf("active-worktree delete removed project row: %v", err)
	}
	if !c.IsCloned(owner, repo) {
		t.Fatal("active-worktree delete removed bare clone")
	}
}
