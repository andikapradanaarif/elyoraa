package usecase

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

type projectStatusStore struct {
	updates []projectStatusUpdate
}

type projectStatusUpdate struct {
	delivery string
	status   string
	err      string
}

func (s *projectStatusStore) Record(context.Context, *domain.WebhookEvent) error { return nil }
func (s *projectStatusStore) UpdateStatus(_ context.Context, deliveryID, status, errMsg string) error {
	s.updates = append(s.updates, projectStatusUpdate{delivery: deliveryID, status: status, err: errMsg})
	return nil
}
func (s *projectStatusStore) DeleteOlderThan(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func upsertEnabledProject(t *testing.T, store *repository.ProjectStore, owner, repo string) repository.Project {
	t.Helper()
	project, err := store.Upsert(context.Background(), repository.Project{
		Owner: owner, Repo: repo, Enabled: true, PRReviewEnabled: true, IssueReviewEnabled: true, CloneStatus: "ready",
	})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	return project
}

func testProjectWebhookUsecase(store *repository.ProjectStore) (*WebhookUsecase, *projectStatusStore) {
	cfg := p2Config()
	cfg.CheckRuns = false
	cfg.ReviewThreadAck = false
	audit := &projectStatusStore{}
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, nil, dedup.New(), q, audit, nil, nil)
	u.SetProjectStore(store)
	return u, audit
}

func TestWebhookProjectPolicyDropsDisabledMissingAndTypeSpecificProjects(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()

	cases := []struct {
		name     string
		mutate   func(*repository.Project)
		issueJob bool
		seed     bool
		wantDrop string
	}{
		{name: "missing project", seed: false, wantDrop: "repo not registered"},
		{name: "project disabled", seed: true, mutate: func(p *repository.Project) { p.Enabled = false }, wantDrop: "project disabled"},
		{name: "pr reviews disabled", seed: true, mutate: func(p *repository.Project) { p.PRReviewEnabled = false }, wantDrop: "pr review disabled"},
		{name: "issue reviews disabled", seed: true, issueJob: true, mutate: func(p *repository.Project) { p.IssueReviewEnabled = false }, wantDrop: "issue review disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, repo := uniqueRegistrarParts("webpolicy")
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
			})
			if tc.seed {
				project := upsertEnabledProject(t, store, owner, repo)
				if tc.mutate != nil {
					tc.mutate(&project)
					_, err := store.UpdatePolicy(ctx, owner, repo, repository.ProjectPatch{
						Enabled:            &project.Enabled,
						PRReviewEnabled:    &project.PRReviewEnabled,
						IssueReviewEnabled: &project.IssueReviewEnabled,
					})
					if err != nil {
						t.Fatal(err)
					}
				}
			}

			u, audit := testProjectWebhookUsecase(store)
			j := domain.Review{
				Owner: owner, Repo: repo, PRNumber: 7, DeliveryID: "delivery-" + tc.name,
				JobKey: fmt.Sprintf("%s/%s/7/head", owner, repo), InstallationID: 1,
			}
			if tc.issueJob {
				j.Type = "issue"
			} else {
				j.HeadSHA = "head"
			}
			got, err := u.enqueueReview(ctx, j, nil, domain.RepoConfig{})
			if err != nil {
				t.Fatalf("enqueueReview: %v", err)
			}
			if got.JobKey != "" {
				t.Fatalf("dropped job unexpectedly admitted: %+v", got)
			}
			if len(audit.updates) == 0 || audit.updates[len(audit.updates)-1].status != "dropped" || audit.updates[len(audit.updates)-1].err != tc.wantDrop {
				t.Fatalf("drop update = %+v, want dropped/%q", audit.updates, tc.wantDrop)
			}
		})
	}
}

func TestWebhookProjectAcceptanceTouchesActivityAndRegistryErrorFailsClosed(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("webactivity")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
	upsertEnabledProject(t, store, owner, repo)

	u, _ := testProjectWebhookUsecase(store)
	j := domain.Review{
		Owner: strings.ToUpper(owner), Repo: strings.ToUpper(repo), PRNumber: 8, HeadSHA: "head", DeliveryID: "accepted-delivery",
		InstallationID: 1, PendingCommentID: 99,
	}
	got, err := u.enqueueReview(ctx, j, nil, domain.RepoConfig{})
	if err != nil {
		t.Fatalf("accepted enqueueReview: %v", err)
	}
	if got.JobKey == "" {
		t.Fatal("accepted job did not receive a job key")
	}
	if got.Owner != owner || got.Repo != repo {
		t.Fatalf("DB-backed job slug = %s/%s, want normalized %s/%s", got.Owner, got.Repo, owner, repo)
	}
	project, err := store.Get(ctx, owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if project.LastActivityAt == nil {
		t.Fatal("accepted webhook did not advance project last_activity_at")
	}

	closedPool := testProjectPool(t)
	closedStore := repository.NewProjectStore(closedPool)
	closedPool.Close()
	u, _ = testProjectWebhookUsecase(closedStore)
	_, err = u.enqueueReview(ctx, domain.Review{Owner: owner, Repo: repo, PRNumber: 9, HeadSHA: "head", DeliveryID: "db-error"}, nil, domain.RepoConfig{})
	if err == nil || !strings.Contains(err.Error(), "project registry") {
		t.Fatalf("registry outage error = %v, want fail-closed project registry error", err)
	}
}

func TestWebhookProjectPolicyStillHonorsRepoConfigDisable(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	owner, repo := uniqueRegistrarParts("webrepoconf")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
	upsertEnabledProject(t, store, owner, repo)

	u, audit := testProjectWebhookUsecase(store)
	enabled := false
	j := domain.Review{
		Owner: owner, Repo: repo, PRNumber: 10, HeadSHA: "head", DeliveryID: "repo-config-disabled",
		JobKey: owner + "/" + repo + "/10/head", InstallationID: 1,
	}
	got, err := u.enqueueReview(ctx, j, nil, domain.RepoConfig{Enabled: &enabled})
	if err != nil {
		t.Fatalf("enqueueReview: %v", err)
	}
	if got.JobKey != "" {
		t.Fatalf("repo-config-disabled job unexpectedly admitted: %+v", got)
	}
	if len(audit.updates) == 0 || audit.updates[len(audit.updates)-1].status != "dropped" || !strings.Contains(audit.updates[len(audit.updates)-1].err, "repo disabled") {
		t.Fatalf("drop update = %+v, want repo disabled drop", audit.updates)
	}
}

func TestIntakePolicyDBModeSkipsGitHubForIneligibleProjects(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()
	enabledOwner, enabledRepo := uniqueRegistrarParts("webremote")
	disabledOwner, disabledRepo := uniqueRegistrarParts("webdisabled")
	missingOwner, missingRepo := uniqueRegistrarParts("webmissing")
	t.Cleanup(func() {
		for _, slug := range [][2]string{{enabledOwner, enabledRepo}, {disabledOwner, disabledRepo}, {missingOwner, missingRepo}} {
			_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, slug[0], slug[1])
		}
	})
	upsertEnabledProject(t, store, enabledOwner, enabledRepo)
	if _, err := store.Upsert(ctx, repository.Project{
		Owner: disabledOwner, Repo: disabledRepo, Enabled: false, PRReviewEnabled: true, IssueReviewEnabled: true, CloneStatus: "ready",
	}); err != nil {
		t.Fatalf("upsert disabled project: %v", err)
	}

	var apiCalls atomic.Int32
	var contentReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/" + enabledOwner + "/" + enabledRepo + "/contents/.elyoraa.yml":
			contentReads.Add(1)
			_, _ = fmt.Fprint(w, `{"type":"file","encoding":"base64","content":"ZW5hYmxlZDogZmFsc2UK"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := cache.New(t.TempDir(), "", t.TempDir(), "file://"+t.TempDir())
	u := NewWebhookUsecase(p2Config(), fixtureClient(t, server.URL), dedup.New(), nil, nil, c, nil)
	u.SetProjectStore(store)

	assertNoGitHubCall := func(name, owner, repo string) {
		t.Helper()
		before := apiCalls.Load()
		rc, err := u.intakePolicy(ctx, 1, owner, repo)
		if err != nil {
			t.Fatalf("%s intakePolicy: %v", name, err)
		}
		if rc.Enabled != nil {
			t.Fatalf("%s policy = %+v, want zero config", name, rc)
		}
		if got := apiCalls.Load(); got != before {
			t.Fatalf("%s made %d GitHub API calls, want 0", name, got-before)
		}
	}
	assertNoGitHubCall("unregistered project", missingOwner, missingRepo)
	assertNoGitHubCall("disabled project", disabledOwner, disabledRepo)

	before := apiCalls.Load()
	rc, err := u.intakePolicy(ctx, 1, enabledOwner, enabledRepo)
	if err != nil {
		t.Fatalf("enabled project intakePolicy: %v", err)
	}
	if rc.Enabled == nil || *rc.Enabled {
		t.Fatalf("remote uncloned project policy = %+v, want enabled:false", rc)
	}
	if got := contentReads.Load(); got != 1 {
		t.Fatalf("remote policy content reads = %d, want 1", got)
	}
	if got := apiCalls.Load(); got == before {
		t.Fatal("enabled uncloned project made no GitHub API calls, want remote policy fetch")
	}

	for _, slug := range [][2]string{{enabledOwner, enabledRepo}, {disabledOwner, disabledRepo}, {missingOwner, missingRepo}} {
		if _, err := pool.Exec(ctx, `DELETE FROM projects WHERE owner = $1 AND repo = $2`, slug[0], slug[1]); err != nil {
			t.Fatalf("cleanup before closing pool: %v", err)
		}
	}
	pool.Close()
	before = apiCalls.Load()
	_, err = u.intakePolicy(ctx, 1, enabledOwner, enabledRepo)
	if err == nil || !strings.Contains(err.Error(), "project registry") {
		t.Fatalf("closed DB intakePolicy error = %v, want project registry failure", err)
	}
	if got := apiCalls.Load(); got != before {
		t.Fatalf("closed DB made %d GitHub API calls, want 0", got-before)
	}
}

func TestReviewProjectPolicySkipsDisabledTypesAndAppliesModelOverride(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	ctx := context.Background()

	cases := []struct {
		name     string
		issueJob bool
		mutate   func(*repository.ProjectPatch)
	}{
		{name: "project disabled", mutate: func(p *repository.ProjectPatch) { off := false; p.Enabled = &off }},
		{name: "pr reviews disabled", mutate: func(p *repository.ProjectPatch) { off := false; p.PRReviewEnabled = &off }},
		{name: "issue reviews disabled", issueJob: true, mutate: func(p *repository.ProjectPatch) { off := false; p.IssueReviewEnabled = &off }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, repo := uniqueRegistrarParts("reviewpolicy")
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
			})
			upsertEnabledProject(t, store, owner, repo)
			patch := repository.ProjectPatch{}
			tc.mutate(&patch)
			if _, err := store.UpdatePolicy(ctx, owner, repo, patch); err != nil {
				t.Fatal(err)
			}

			cfg := p2Config()
			r := &ReviewUsecase{cfg: cfg, d: dedup.New(), projects: store}
			j := domain.Review{
				Owner: owner, Repo: repo, PRNumber: 11, DeliveryID: "review-policy-" + tc.name,
				JobKey: fmt.Sprintf("%s/%s/11/head-%d", owner, repo, time.Now().UnixNano()), InstallationID: 1,
			}
			if tc.issueJob {
				j.Type = "issue"
			} else {
				j.HeadSHA = "head"
			}
			_, err := r.Process(ctx, j)
			if !errors.Is(err, queue.ErrJobCancelled) {
				t.Fatalf("Process error = %v, want ErrJobCancelled", err)
			}
		})
	}

	owner, repo := uniqueRegistrarParts("reviewmodel")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
	upsertEnabledProject(t, store, owner, repo)
	override := "provider/project-specific"
	if _, err := store.UpdatePolicy(ctx, owner, repo, repository.ProjectPatch{ModelOverride: &override}); err != nil {
		t.Fatal(err)
	}
	cfg := p2Config()
	cfg.CrushModel = "global/review"
	cfg.RespondModel = "global/respond"
	r := &ReviewUsecase{cfg: cfg, d: dedup.New(), projects: store}
	j := domain.Review{Owner: strings.ToUpper(owner), Repo: strings.ToUpper(repo), PRNumber: 12, HeadSHA: "head", Type: "respond"}
	if err := r.enforceProjectPolicy(ctx, &j); err != nil {
		t.Fatalf("enforceProjectPolicy: %v", err)
	}
	if j.Owner != owner || j.Repo != repo {
		t.Fatalf("worker job slug = %s/%s, want normalized %s/%s", j.Owner, j.Repo, owner, repo)
	}
	if got := r.jobModel(&j); got != override {
		t.Fatalf("jobModel = %q, want project override %q", got, override)
	}
}

func TestReviewProjectRegistryErrorFailsClosed(t *testing.T) {
	pool := testProjectPool(t)
	store := repository.NewProjectStore(pool)
	pool.Close()

	r := &ReviewUsecase{cfg: p2Config(), d: dedup.New(), projects: store}
	j := domain.Review{Owner: "o", Repo: "r", PRNumber: 13, HeadSHA: "head", DeliveryID: "db-error-review", JobKey: "o/r/13/head"}
	_, err := r.Process(context.Background(), j)
	if err == nil || !strings.Contains(err.Error(), "project registry") || errors.Is(err, queue.ErrJobCancelled) {
		t.Fatalf("Process registry outage error = %v, want fail-closed project registry error", err)
	}
}
