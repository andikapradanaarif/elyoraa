package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/jackc/pgx/v5/pgxpool"
)

func cleanupAuditRows(t *testing.T, pool *pgxpool.Pool, owner, repo string) {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM agent_messages WHERE run_id IN (SELECT id FROM agent_runs WHERE owner = $1 AND repo = $2)`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM agent_runs WHERE owner = $1 AND repo = $2`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM publications WHERE owner = $1 AND repo = $2`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	})
}

func writeAuditTestRepo(t *testing.T) (workspace, base, head string) {
	t.Helper()
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	base = strings.TrimSpace(baseOut)
	write("b.go", "package main\n")
	runGit(t, root, "commit", "-m", "head")
	headOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace = t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))
	return workspace, base, head
}

func auditReviewConfig(bin, dir string) *config.Config {
	return &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, RespondTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond}, CrushPreflightCheck: true,
		PromptsDir: "../../prompts", PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100,
		GitBaseURL: "https://github.example",
	}
}

func TestReviewAuditPersistenceEndToEnd(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	projects := repository.NewProjectStore(pool)
	cleanupAuditRows(t, pool, "o", "r")
	workspace, base, head := writeAuditTestRepo(t)

	const token = "ghp_abcdefghijklmnopqrstuvwxyz123456"
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
if [ -n "${CRUSH_EVAL_TELEMETRY:-}" ]; then
  printf '%s' '{"model":"provider/model","tokens":{"input":100,"output":40,"cache_read":20,"cache_write":5}}' > "$CRUSH_EVAL_TELEMETRY"
fi
echo '{"summary":"found one blocking issue","comments":[{"path":"b.go","line":1,"severity":"high","body":"leaked token ` + token + ` in source"}]}'
`
	bin, dir := writeFakeCrush(t, script)
	var postedState, postedBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"title":"audit PR","base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":1,"patch":"@@ -0,0 +1 @@\n+package main"}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event string `json:"event"`
					Body  string `json:"body"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
					postedBody.Store(payload.Body)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := auditReviewConfig(bin, dir)
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), fixtureClient(t, server.URL), dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	worker.SetProjectStore(projects)
	worker.SetAuditStore(audit)
	project, err := projects.Upsert(context.Background(), repository.Project{Owner: "o", Repo: "r", Enabled: true, PRReviewEnabled: true, IssueReviewEnabled: true, CloneStatus: "ready"})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-audit", Type: "review",
		TriggerKind: "issue_comment", TriggerAuthor: "octocat", Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}
	if state, _ := postedState.Load().(string); state != "REQUEST_CHANGES" {
		body, _ := postedBody.Load().(string)
		t.Fatalf("posted state %q, want REQUEST_CHANGES; body=%s", state, body)
	}

	ctx := context.Background()
	runs, err := audit.ListRuns(ctx, repository.AgentRunFilter{Repo: "o/r"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs len/error = %d/%v", len(runs), err)
	}
	run := runs[0]
	if run.Phase != "discovery" || run.JobType != "review" || run.Status != "completed" || run.Runner != "crush" {
		t.Fatalf("unexpected run metadata: %+v", run)
	}
	if run.ProjectID == nil || *run.ProjectID != project.ID {
		t.Fatalf("project id = %v, want %d", run.ProjectID, project.ID)
	}
	if run.InputTokens != 100 || run.OutputTokens != 40 || run.CachedTokens != 20 || run.CacheWriteTokens != 5 || run.ResolvedModel != "provider/model" {
		t.Fatalf("usage did not persist: %+v", run)
	}
	if run.FinishedAt == nil || run.DurationMS < 0 {
		t.Fatalf("run was not finalized: %+v", run)
	}

	pubs, err := audit.ListPublications(ctx, repository.PublicationFilter{Repo: "o/r"})
	if err != nil || len(pubs) != 1 {
		t.Fatalf("publications len/error = %d/%v", len(pubs), err)
	}
	pub := pubs[0]
	if pub.JobType != "review" || pub.Verdict != "request_changes" || pub.GitHubKind != "pr_review" || pub.GitHubID != 999 {
		t.Fatalf("unexpected publication metadata: %+v", pub)
	}
	if pub.FindingsCount != 1 || pub.BlockingCount != 1 || len(pub.Findings) != 1 {
		t.Fatalf("structured findings did not persist: %+v", pub)
	}
	if strings.Contains(pub.Body, token) || strings.Contains(pub.Findings[0].Body, token) {
		t.Fatalf("secret was persisted unredacted: body=%q finding=%q", pub.Body, pub.Findings[0].Body)
	}
	if !strings.Contains(pub.Findings[0].Body, "[redacted]") {
		t.Fatalf("secret redaction missing from finding: %q", pub.Findings[0].Body)
	}
	wantURL := fmt.Sprintf("https://github.example/o/r/pull/7#pullrequestreview-%d", pub.GitHubID)
	if pub.GitHubURL != wantURL {
		t.Fatalf("github url %q, want %q", pub.GitHubURL, wantURL)
	}
	linked, err := audit.ListPublicationRuns(ctx, pub.ID)
	if err != nil || len(linked) != 1 || linked[0].ID != run.ID {
		t.Fatalf("linked runs = %+v/%v, want discovery run %d", linked, err, run.ID)
	}
}

func TestReplayedReviewSkipsPublicationAudit(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	cleanupAuditRows(t, pool, "o", "r")
	workspace, base, head := writeAuditTestRepo(t)
	marker := buildPublicationMarker("o/r", 7, head, "delivery-replay")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":1,"patch":"@@ -0,0 +1 @@\n+package main"}]`)
		case "/repos/o/r/pulls/7/reviews":
			_, _ = fmt.Fprintf(w, `[{"id":555,"user":{"login":"bot[bot]"},"commit_id":%q,"state":"CHANGES_REQUESTED","body":"findings\n%s\n"}]`, head, marker)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := auditReviewConfig("missing-model", t.TempDir())
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), fixtureClient(t, server.URL), dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	worker.SetAuditStore(audit)
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-replay", Type: "review", Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("replay process: %v", err)
	}
	pubs, err := audit.ListPublications(context.Background(), repository.PublicationFilter{Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pubs) != 0 {
		t.Fatalf("replayed review inserted publications: %+v", pubs)
	}
	runs, err := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("replayed review spent model runs: %+v", runs)
	}
}

func TestCrushAuditRunsAcrossAllPhases(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditphases")
	cleanupAuditRows(t, pool, owner, repo)
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo done
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(audit)
	j := &domain.Review{Owner: owner, Repo: repo, PRNumber: 3, JobKey: owner + "/" + repo + "/3", DeliveryID: "delivery-phases", Type: "issue"}
	for _, phase := range []string{"discovery", "reconcile", "gate", "split", "issue", "respond"} {
		if _, _, _, err := r.runCrushCore(context.Background(), j, t.TempDir(), "prompt", phase, nil, nil, nil, true, nil); err != nil {
			t.Fatalf("%s crush: %v", phase, err)
		}
	}
	runs, listErr := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: owner + "/" + repo, Limit: 20})
	if listErr != nil {
		t.Fatal(listErr)
	}
	byPhase := make(map[string]repository.AgentRun, len(runs))
	for _, run := range runs {
		byPhase[run.Phase] = run
	}
	for _, phase := range []string{"discovery", "reconcile", "gate", "split", "issue", "respond"} {
		run, ok := byPhase[phase]
		if !ok || run.Status != "completed" || run.Runner != "crush" || run.FinishedAt == nil {
			t.Fatalf("phase %s missing or unfinished: %+v (all %+v)", phase, run, runs)
		}
	}
}

func TestCrushFailureFinalizesAuditRun(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditfail")
	cleanupAuditRows(t, pool, owner, repo)
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo 'boom ghp_abcdefghijklmnopqrstuvwxyz123456' >&2
exit 1
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(audit)
	j := &domain.Review{Owner: owner, Repo: repo, PRNumber: 3, JobKey: owner + "/" + repo + "/3/head", DeliveryID: "delivery-fail", Type: "issue", HeadSHA: "head", BaseSHA: "base"}
	_, _, _, err := r.runCrushCore(context.Background(), j, t.TempDir(), "prompt", "issue", nil, nil, nil, true, nil)
	if err == nil {
		t.Fatal("failing crush unexpectedly succeeded")
	}
	runs, listErr := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: owner + "/" + repo})
	if listErr != nil || len(runs) == 0 {
		t.Fatalf("runs len/error = %d/%v", len(runs), listErr)
	}
	for _, run := range runs {
		if run.Status == "running" || run.FinishedAt == nil {
			t.Fatalf("terminal crush failure left run unfinished: %+v", run)
		}
		if run.Status != "failed" || run.Error == "" {
			t.Fatalf("unexpected terminal failure state: %+v", run)
		}
		if strings.Contains(run.Error, "ghp_abcdefghijklmnopqrstuvwxyz123456") {
			t.Fatalf("secret persisted in run error: %q", run.Error)
		}
	}
}

func TestIssueAnalysisAuditPersistence(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditissue")
	cleanupAuditRows(t, pool, owner, repo)

	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"if [ \"$1\" = --version ]; then echo crush-test; exit 0; fi\n" +
		"cat >/dev/null\n" +
		"cat <<'OUT'\n" +
		"Here is the breakdown you approved.\n\n" +
		"```json\n" +
		"{\"create_issues\": [{\"title\": \"Split queue\", \"body\": \"Do it\", \"labels\": [\"refactor\"]}]}\n" +
		"```\n" +
		"OUT\n"

	bin, dir := writeFakeCrush(t, script)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/" + owner + "/" + repo + "/issues/3/comments":
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"id":10}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/" + owner + "/" + repo + "/issues/comments/10":
			_, _ = fmt.Fprint(w, `{"id":10}`)
		case "/repos/" + owner + "/" + repo + "/labels":
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"name":"bot"}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/" + owner + "/" + repo + "/issues":
			_, _ = fmt.Fprintf(w, `{"number":44,"html_url":"https://github.example/%s/%s/issues/44","title":"Split queue"}`, owner, repo)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := auditReviewConfig(bin, dir)
	worker := NewReviewUsecase(cfg, nil, fixtureClient(t, server.URL), dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	worker.SetAuditStore(audit)
	j := domain.Review{
		JobKey: owner + "/" + repo + "/3", Owner: owner, Repo: repo, InstallationID: 1, PRNumber: 3,
		DeliveryID: "delivery-issue", Type: "issue", Title: "large issue", TriggerAssociation: "COLLABORATOR",
		PriorBotReply: true, Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process issue: %v", err)
	}

	ctx := context.Background()
	runs, err := audit.ListRuns(ctx, repository.AgentRunFilter{Repo: owner + "/" + repo, Phase: "issue"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("issue runs len/error = %d/%v", len(runs), err)
	}
	if runs[0].SubjectType != "issue" || runs[0].Status != "completed" {
		t.Fatalf("unexpected issue run: %+v", runs[0])
	}
	pubs, err := audit.ListPublications(ctx, repository.PublicationFilter{Repo: owner + "/" + repo})
	if err != nil || len(pubs) != 1 {
		t.Fatalf("issue publications len/error = %d/%v", len(pubs), err)
	}
	pub := pubs[0]
	if pub.SubjectType != "issue" || pub.JobType != "issue" || pub.GitHubKind != "issue_comment" || pub.GitHubID != 10 {
		t.Fatalf("unexpected issue publication: %+v", pub)
	}
	if len(pub.CreatedIssues) != 1 || pub.CreatedIssues[0].Number != 44 || pub.CreatedIssues[0].Title != "Split queue" {
		t.Fatalf("created issues did not persist: %+v", pub.CreatedIssues)
	}
	linked, err := audit.ListPublicationRuns(ctx, pub.ID)
	if err != nil || len(linked) != 1 || linked[0].ID != runs[0].ID {
		t.Fatalf("issue publication linked runs = %+v/%v", linked, err)
	}
}

func TestRespondAuditPersistence(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditrespond")
	cleanupAuditRows(t, pool, owner, repo)

	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo 'I can help with that.'
`
	bin, dir := writeFakeCrush(t, script)
	var editedBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/" + owner + "/" + repo + "/issues/4/comments":
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"id":20}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/" + owner + "/" + repo + "/issues/comments/20":
			var payload struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			editedBody.Store(payload.Body)
			_, _ = fmt.Fprint(w, `{"id":20}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := auditReviewConfig(bin, dir)
	worker := NewReviewUsecase(cfg, nil, fixtureClient(t, server.URL), dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	worker.SetAuditStore(audit)
	j := domain.Review{
		JobKey: "respond/" + owner + "/" + repo + "/4/99", Owner: owner, Repo: repo, InstallationID: 1, PRNumber: 4,
		DeliveryID: "delivery-respond", Type: "respond", Title: "question", TriggerKind: "issue_comment",
		TriggerAuthor: "octocat", TriggerAssociation: "COLLABORATOR", Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process respond: %v", err)
	}
	if body, _ := editedBody.Load().(string); !strings.Contains(body, "I can help") {
		t.Fatalf("respond body not edited into pending comment: %q", body)
	}

	ctx := context.Background()
	runs, err := audit.ListRuns(ctx, repository.AgentRunFilter{Repo: owner + "/" + repo, Phase: "respond"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("respond runs len/error = %d/%v", len(runs), err)
	}
	pubs, err := audit.ListPublications(ctx, repository.PublicationFilter{Repo: owner + "/" + repo})
	if err != nil || len(pubs) != 1 {
		t.Fatalf("respond publications len/error = %d/%v", len(pubs), err)
	}
	pub := pubs[0]
	if pub.JobType != "respond" || pub.SubjectType != "issue" || pub.GitHubKind != "issue_comment" || pub.GitHubID != 20 || !strings.Contains(pub.Body, "I can help") {
		t.Fatalf("unexpected respond publication: %+v", pub)
	}
	linked, err := audit.ListPublicationRuns(ctx, pub.ID)
	if err != nil || len(linked) != 1 || linked[0].ID != runs[0].ID {
		t.Fatalf("respond publication linked runs = %+v/%v", linked, err)
	}
}

func TestCrushCancellationFinalizesAuditRun(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditcancel")
	cleanupAuditRows(t, pool, owner, repo)
	marker := filepath.Join(t.TempDir(), "started")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null &
touch "` + marker + `"
sleep 10
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(audit)
	j := &domain.Review{Owner: owner, Repo: repo, PRNumber: 3, JobKey: owner + "/" + repo + "/3", DeliveryID: "delivery-cancel", Type: "issue"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_, _, _, err := r.runCrushCore(ctx, j, t.TempDir(), "prompt", "issue", nil, nil, nil, true, nil)
	if err == nil {
		t.Fatal("cancelled crush unexpectedly succeeded")
	}
	runs, listErr := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: owner + "/" + repo})
	if listErr != nil || len(runs) == 0 {
		t.Fatalf("runs len/error = %d/%v", len(runs), listErr)
	}
	for _, run := range runs {
		if run.Status != "cancelled" || run.FinishedAt == nil {
			t.Fatalf("cancelled crush run not finalized as cancelled: %+v", run)
		}
	}
}

func TestCrushTimeoutFinalizesAuditRun(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("audittimeout")
	cleanupAuditRows(t, pool, owner, repo)
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
sleep 10
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(audit)
	j := &domain.Review{Owner: owner, Repo: repo, PRNumber: 3, JobKey: owner + "/" + repo + "/3", DeliveryID: "delivery-timeout", Type: "issue"}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, _, err := r.runCrushCore(ctx, j, t.TempDir(), "prompt", "issue", nil, nil, nil, true, nil)
	if err == nil {
		t.Fatal("timed-out crush unexpectedly succeeded")
	}
	runs, listErr := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: owner + "/" + repo})
	if listErr != nil || len(runs) != 1 {
		t.Fatalf("runs len/error = %d/%v", len(runs), listErr)
	}
	if runs[0].Status != "timeout" || runs[0].FinishedAt == nil {
		t.Fatalf("timed-out crush run not finalized as timeout: %+v", runs[0])
	}
}

func TestCrushPreflightCancellationFinalizesAuditRun(t *testing.T) {
	pool := testProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueRegistrarParts("auditpreflight")
	cleanupAuditRows(t, pool, owner, repo)
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then sleep 10; fi
cat >/dev/null
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(audit)
	j := &domain.Review{Owner: owner, Repo: repo, PRNumber: 3, JobKey: owner + "/" + repo + "/3", DeliveryID: "delivery-preflight-cancel", Type: "issue"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, _, _, err := r.runCrushCore(ctx, j, t.TempDir(), "prompt", "issue", nil, nil, nil, true, nil)
	if err == nil {
		t.Fatal("cancelled preflight unexpectedly succeeded")
	}
	runs, listErr := audit.ListRuns(context.Background(), repository.AgentRunFilter{Repo: owner + "/" + repo})
	if listErr != nil || len(runs) != 1 {
		t.Fatalf("runs len/error = %d/%v", len(runs), listErr)
	}
	if runs[0].Status != "cancelled" || runs[0].FinishedAt == nil {
		t.Fatalf("cancelled preflight run not finalized as cancelled: %+v", runs[0])
	}
}

type brokenAuditStore struct {
	repository.AuditStore
}

func (brokenAuditStore) CreateRun(context.Context, repository.AgentRun) (int64, error) {
	return 0, fmt.Errorf("audit write unavailable")
}
func (brokenAuditStore) FinishRun(context.Context, int64, repository.AgentRunFinish) error {
	return fmt.Errorf("audit write unavailable")
}
func (brokenAuditStore) CreatePublication(context.Context, repository.Publication) (int64, error) {
	return 0, fmt.Errorf("audit write unavailable")
}
func (brokenAuditStore) LinkRunsToPublication(context.Context, string, string, int64) error {
	return fmt.Errorf("audit write unavailable")
}

func TestAuditFailureDoesNotBreakCrushRun(t *testing.T) {
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.SetAuditStore(brokenAuditStore{})
	out, _, _, err := r.runCrushCore(context.Background(), &domain.Review{}, t.TempDir(), "prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err != nil || !strings.Contains(out, "clean") {
		t.Fatalf("audit failure changed crush outcome: out=%q err=%v", out, err)
	}
	pubID := r.recordPublication(context.Background(), &domain.Review{JobKey: "job"}, repository.Publication{Owner: "o", Repo: "r"})
	if pubID != 0 {
		t.Fatalf("broken audit store returned publication id %d", pubID)
	}
}
