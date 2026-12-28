package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func uniqueProjectParts(prefix string) (string, string) {
	n := time.Now().UnixNano()
	return fmt.Sprintf("%s-owner-%d", prefix, n), fmt.Sprintf("%s-repo-%d", prefix, n)
}

func microTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// cleanupProjectAuditRows removes only rows owned by the test's unique slug.
// It is registered after testAdminPool, and cleanups run LIFO, so the pool is
// still open when this cleanup executes.
func cleanupProjectAuditRows(t *testing.T, pool *pgxpool.Pool, owner, repo string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM agent_messages WHERE run_id IN (SELECT id FROM agent_runs WHERE owner = $1 AND repo = $2)`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM agent_runs WHERE owner = $1 AND repo = $2`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM publications WHERE owner = $1 AND repo = $2`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
}

func TestProjectStoreUpsertNormalizesAndPreservesPolicyOnConflict(t *testing.T) {
	pool := testAdminPool(t)
	store := NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueProjectParts("upsert")
	cleanupProjectAuditRows(t, pool, owner, repo)

	activity := microTime(time.Now())
	initial, err := store.Upsert(ctx, Project{
		Owner:              " " + strings.ToUpper(owner) + " ",
		Repo:               strings.ToUpper(repo),
		Enabled:            true,
		PRReviewEnabled:    true,
		IssueReviewEnabled: true,
		InstallationID:     42,
		DefaultBranch:      "main",
		CloneStatus:        "ready",
		LastActivityAt:     &activity,
	})
	if err != nil {
		t.Fatalf("Upsert initial: %v", err)
	}
	if initial.Owner != owner || initial.Repo != repo {
		t.Fatalf("upsert did not normalize identity: %q/%q", initial.Owner, initial.Repo)
	}
	if initial.Settings == nil || len(initial.Settings) != 0 {
		t.Fatalf("empty settings = %#v, want non-nil empty object", initial.Settings)
	}

	conflict, err := store.Upsert(ctx, Project{
		Owner:           owner,
		Repo:            repo,
		Enabled:         false,
		ModelOverride:   "attacker/model",
		Settings:        map[string]any{"evil": true},
		CloneStatus:     "failed",
		CloneError:      "clone exited",
		InstallationID:  43,
		DefaultBranch:   "trunk",
		AddedBy:         "someone-else",
		PRReviewEnabled: false,
	})
	if err != nil {
		t.Fatalf("Upsert conflict: %v", err)
	}
	if conflict.ID != initial.ID {
		t.Fatalf("conflict id = %d, want existing id %d", conflict.ID, initial.ID)
	}
	if conflict.CloneStatus != "failed" || conflict.CloneError != "clone exited" || conflict.InstallationID != 43 || conflict.DefaultBranch != "trunk" {
		t.Fatalf("clone metadata not updated: %+v", conflict)
	}
	if !conflict.Enabled || !conflict.PRReviewEnabled || !conflict.IssueReviewEnabled || conflict.ModelOverride != "" || len(conflict.Settings) != 0 {
		t.Fatalf("upsert conflict clobbered admin policy: %+v", conflict)
	}

	olderActivity := activity.Add(-time.Hour)
	preserved, err := store.Upsert(ctx, Project{
		Owner:          owner,
		Repo:           repo,
		CloneStatus:    "ready",
		InstallationID: 0,
		DefaultBranch:  "",
		LastActivityAt: &olderActivity,
	})
	if err != nil {
		t.Fatalf("Upsert metadata-preserving conflict: %v", err)
	}
	if preserved.InstallationID != 43 || preserved.DefaultBranch != "trunk" {
		t.Fatalf("zero/empty conflict inputs clobbered clone metadata: %+v", preserved)
	}
	if preserved.LastActivityAt == nil || !preserved.LastActivityAt.Equal(activity) {
		t.Fatalf("older conflict activity moved timestamp backwards: got %v want %v", preserved.LastActivityAt, activity)
	}
}

func TestProjectStorePolicyCloneActivityAndDeleteLifecycle(t *testing.T) {
	pool := testAdminPool(t)
	store := NewProjectStore(pool)
	audit := NewAuditStore(pool)
	ctx := context.Background()
	owner, repo := uniqueProjectParts("lifecycle")
	cleanupProjectAuditRows(t, pool, owner, repo)

	if err := store.EnsureImported(ctx, strings.ToUpper(owner), " "+strings.ToUpper(repo)+" ", "ready", " Admin@Example.com "); err != nil {
		t.Fatalf("EnsureImported: %v", err)
	}
	project, err := store.Get(ctx, strings.ToUpper(owner), repo)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if project.Owner != owner || project.Repo != repo {
		t.Fatalf("import did not normalize identity: %q/%q", project.Owner, project.Repo)
	}
	if !project.Enabled || !project.PRReviewEnabled || !project.IssueReviewEnabled {
		t.Fatalf("import did not use default enabled policy: %+v", project)
	}
	if project.CloneStatus != "ready" || project.AddedBy != "Admin@Example.com" {
		t.Fatalf("unexpected imported clone metadata: %+v", project)
	}
	if err := store.EnsureImported(ctx, owner, repo, "failed", "other"); err != nil {
		t.Fatalf("EnsureImported second call: %v", err)
	}
	again, err := store.GetByID(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if again.CloneStatus != "ready" || again.AddedBy != "Admin@Example.com" {
		t.Fatalf("EnsureImported overwrote an existing row: %+v", again)
	}

	projects, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, item := range projects {
		if item.ID == project.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("List omitted imported project")
	}

	disable := false
	model := "provider/project-model"
	settings := map[string]any{"budget_minutes": 20, "mention_router": "agent"}
	project, err = store.UpdatePolicy(ctx, owner, repo, ProjectPatch{Enabled: &disable, ModelOverride: &model, Settings: &settings})
	if err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}
	if project.Enabled || !project.PRReviewEnabled || !project.IssueReviewEnabled {
		t.Fatalf("partial policy update changed unintended booleans: %+v", project)
	}
	if project.ModelOverride != model || project.Settings["budget_minutes"] != float64(20) {
		t.Fatalf("policy fields did not round-trip: %+v settings=%#v", project, project.Settings)
	}
	issueOff := false
	project, err = store.UpdatePolicy(ctx, owner, repo, ProjectPatch{IssueReviewEnabled: &issueOff})
	if err != nil {
		t.Fatalf("UpdatePolicy issue flag: %v", err)
	}
	if project.Enabled || project.IssueReviewEnabled || project.ModelOverride != model {
		t.Fatalf("second partial update lost prior policy: %+v", project)
	}
	if _, err := store.UpdatePolicy(ctx, "missing-owner", "missing-repo", ProjectPatch{}); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("UpdatePolicy missing error = %v, want ErrProjectNotFound", err)
	}

	if err := store.UpdateCloneState(ctx, owner, repo, "cloning", "", "main", 4242); err != nil {
		t.Fatalf("UpdateCloneState cloning: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.CloneStatus != "cloning" || project.DefaultBranch != "main" || project.InstallationID != 4242 {
		t.Fatalf("clone state not updated: %+v", project)
	}
	if err := store.UpdateCloneState(ctx, owner, repo, "failed", "network error", "", 0); err != nil {
		t.Fatalf("UpdateCloneState failed: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.CloneStatus != "failed" || project.CloneError != "network error" || project.DefaultBranch != "main" || project.InstallationID != 4242 {
		t.Fatalf("empty branch/zero installation clobbered clone metadata: %+v", project)
	}

	if err := store.UpdateCloneState(ctx, owner, repo, "cloning", "", "", 0); err != nil {
		t.Fatalf("UpdateCloneState second cloning: %v", err)
	}
	reset, err := store.ResetInterruptedClones(ctx, "process restarted during clone")
	if err != nil {
		t.Fatalf("ResetInterruptedClones: %v", err)
	}
	if reset < 1 {
		t.Fatalf("ResetInterruptedClones reset %d rows, want at least one", reset)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.CloneStatus != "failed" || project.CloneError != "process restarted during clone" {
		t.Fatalf("interrupted clone not reset: %+v", project)
	}

	activity := microTime(time.Now().Add(-time.Hour))
	if err := store.TouchActivity(ctx, owner, repo, activity); err != nil {
		t.Fatalf("TouchActivity: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.LastActivityAt == nil || !project.LastActivityAt.Equal(activity) {
		t.Fatalf("last activity = %v, want %v", project.LastActivityAt, activity)
	}
	if err := store.TouchActivity(ctx, owner, repo, activity.Add(-time.Hour)); err != nil {
		t.Fatalf("TouchActivity older: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.LastActivityAt == nil || !project.LastActivityAt.Equal(activity) {
		t.Fatalf("older activity moved timestamp backwards: %v", project.LastActivityAt)
	}
	newer := activity.Add(time.Minute)
	if err := store.TouchActivity(ctx, owner, repo, newer); err != nil {
		t.Fatalf("TouchActivity newer: %v", err)
	}
	project, err = store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.LastActivityAt == nil || !project.LastActivityAt.Equal(newer) {
		t.Fatalf("newer activity not retained: %v", project.LastActivityAt)
	}

	projectID := project.ID
	pubID, err := audit.CreatePublication(ctx, Publication{
		ProjectID:     &projectID,
		Owner:         owner,
		Repo:          repo,
		SubjectType:   "pr",
		SubjectNumber: 10,
		JobKey:        owner + "/" + repo + "/10/head",
		JobType:       "review",
		GitHubKind:    "pr_review",
	})
	if err != nil {
		t.Fatalf("CreatePublication: %v", err)
	}
	runID, err := audit.CreateRun(ctx, AgentRun{
		ProjectID:     &projectID,
		Owner:         owner,
		Repo:          repo,
		SubjectType:   "pr",
		SubjectNumber: 10,
		JobKey:        owner + "/" + repo + "/10/head",
		JobType:       "review",
		Phase:         "discovery",
		Runner:        "crush",
		Status:        "completed",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	if err := store.Delete(ctx, strings.ToUpper(owner), repo); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, owner, repo); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("Get deleted error = %v, want ErrProjectNotFound", err)
	}
	pub, err := audit.GetPublication(ctx, pubID)
	if err != nil {
		t.Fatalf("publication was not preserved after project delete: %v", err)
	}
	if pub.ProjectID != nil {
		t.Fatalf("publication project id = %v, want NULL", *pub.ProjectID)
	}
	run, err := audit.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("agent run was not preserved after project delete: %v", err)
	}
	if run.ProjectID != nil {
		t.Fatalf("agent run project id = %v, want NULL", *run.ProjectID)
	}
	if err := store.Delete(ctx, owner, repo); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("second Delete error = %v, want ErrProjectNotFound", err)
	}
}
