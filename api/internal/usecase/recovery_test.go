package usecase

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func recoveryFixture(t *testing.T, responseJSON string) (*ReviewUsecase, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	script := `#!/bin/sh
if [ "${1:-}" = "--version" ]; then echo crush-test; exit 0; fi
if [ -n "${CRUSH_EVAL_TELEMETRY:-}" ]; then
  printf '%s' '{"model":"test/model","tokens":{"input":11,"output":7,"cache_read":3}}' > "$CRUSH_EVAL_TELEMETRY"
fi
cat <<'RECOVERY_RESPONSE'
` + responseJSON + `
RECOVERY_RESPONSE
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	prompts := filepath.Join(dir, "prompts")
	if err := os.Mkdir(prompts, 0755); err != nil {
		t.Fatal(err)
	}
	templateBytes, err := os.ReadFile(filepath.Join("..", "..", "prompts", "review_recovery.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prompts, "review_recovery.md"), templateBytes, 0644); err != nil {
		t.Fatal(err)
	}
	r := &ReviewUsecase{cfg: &config.Config{
		CrushBin:               bin,
		PromptsDir:             prompts,
		ReviewTimeout:          10 * time.Second,
		CrushAttemptTimeout:    5 * time.Second,
		CrushPreflightCheck:    false,
		ReviewRecoveryAttempts: 1,
		ReviewRecoveryTimeout:  3 * time.Second,
	}}
	return r, filepath.Join(dir, "worktree")
}

func testRecoveryBudget(attempts int) *recoveryBudget {
	return newRecoveryBudget(attempts, time.Minute)
}

func TestRecoveryPromptExcludesHistoricalStatuses(t *testing.T) {
	r, _ := recoveryFixture(t, `{}`)
	review := &domain.Output{
		Summary:       "current assessment",
		Comments:      []domain.Comment{{Path: "a.go", Line: 3, Severity: "high", RootCause: "race", Body: "concurrent writes panic"}},
		PriorFindings: []domain.PriorFindingStatus{{Path: "old.go", Line: 9, Status: "still_present", Evidence: "secret-prior-evidence-marker"}},
	}
	prompt, err := r.renderRecoveryPrompt(&domain.Review{Owner: "o", Repo: "r"}, review, nil, recoveryObjective{Kind: "location", Reason: "test", FindingIndices: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"secret-prior-evidence-marker", "old.go", "mem0"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("recovery prompt leaked %q", forbidden)
		}
	}
	for _, want := range []string{"untrusted evidence", "Recovery objective", "concurrent writes panic"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("recovery prompt missing %q", want)
		}
	}
}

func TestReviewRecoveryPreservesConfirmedCheckpoint(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	saved := saveTestCheckpoint(t, p, `{"files_reviewed":["a.go"],"comments":[{"path":"a.go","line":3,"severity":"high","root_cause":"race on shared cache","body":"Concurrent cache writes panic"}]}`)
	id := saved["findings"].([]any)[0].(map[string]any)["checkpoint_id"].(string)
	response := "```json\n" + fmt.Sprintf(`{"partial":false,"summary":"corrected","high_severity_sweep":"checked shared cache concurrency","passes_completed":["correctness"],"files_reviewed":["a.go"],"comments":[{"checkpoint_id":"%s","path":"a.go","line":8,"severity":"high","root_cause":"race on shared cache","baseline":"base serializes cache population","symbol":"LoadCache","body":"Concurrent cache writes panic on a shared miss","verification":"two misses write the shared map concurrently"}],"follow_ups":[],"prior_findings_status":[]}`, id) + "\n```\n"
	r, worktree := recoveryFixture(t, response)
	if err := os.Mkdir(worktree, 0755); err != nil {
		t.Fatal(err)
	}
	base := &domain.Output{HighSeveritySweep: "checked shared cache concurrency", Comments: []domain.Comment{{Path: "a.go", Line: 3, Severity: "high", RootCause: "race on shared cache", Body: "Concurrent cache writes panic"}}}
	budget := testRecoveryBudget(1)
	obs := &queue.ReviewAttempt{Tries: 3, ModelMS: 100, InputTokens: 100, OutputTokens: 50, CachedTokens: 10, UsageReports: 1}
	p.observation = obs
	j := &domain.Review{Owner: "o", Repo: "r", Title: "t", BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40)}
	candidate, err := r.attemptReviewRecovery(context.Background(), j, worktree, pr, p, base, recoveryObjective{Kind: "semantic", Reason: "test", FindingIndices: []int{0}}, budget, obs)
	if err != nil {
		t.Fatal(err)
	}
	if budget.attempts != 0 || obs.RecoverySuccesses != 1 || len(candidate.Comments) != 1 || candidate.Comments[0].CheckpointID != id || candidate.Comments[0].Line != 8 {
		t.Fatalf("bad recovery: budget=%+v obs=%+v candidate=%+v", budget, obs, candidate.Comments)
	}
	if obs.Tries != 4 || obs.ModelMS < 100 || len(obs.ModelTriesMS) != 1 {
		t.Fatalf("recovery telemetry overwrote independent-run cost: %+v", obs)
	}
	if obs.InputTokens != 111 || obs.OutputTokens != 57 || obs.CachedTokens != 13 || obs.UsageReports != 2 || obs.RecoveryInputTokens != 11 || obs.RecoveryOutputTokens != 7 || obs.RecoveryCachedTokens != 3 || obs.RecoveryUsageReports != 1 || obs.RecoveryModelCalls != 1 {
		t.Fatalf("recovery token usage not separated from independent-run cost: %+v", obs)
	}
}

func TestReviewRecoveryRejectsSilentDropAndScopeExpansion(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	original := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{{Path: "a.go", Line: 3, Severity: "high", RootCause: "race on shared cache", Baseline: "base serializes writes", Body: "Concurrent cache writes panic", Verification: "two writes race"}}}

	// A validator may correct or explicitly retract checkpointed evidence, but
	// may not make a final finding vanish merely because recovery is easier that way.
	dropped := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{}, FilesReviewed: []string{"a.go"}, PassesCompleted: []string{"correctness"}}
	if err := validateRecoveryCandidate(original, dropped, nil, nil, pr.Files, recoveryObjective{Kind: "semantic"}); err == nil || !strings.Contains(err.Error(), "silently dropped") {
		t.Fatalf("silent drop accepted: %v", err)
	}
	lowOriginal := cloneOutput(original)
	lowOriginal.Comments = []domain.Comment{{Path: "a.go", Line: 4, Severity: "low", RootCause: "off by one in diagnostics", Baseline: "base reports the correct line", Body: "Diagnostic line is wrong", Verification: "input reports line 4 instead of 5"}}
	if err := validateRecoveryCandidate(lowOriginal, dropped, nil, nil, pr.Files, recoveryObjective{Kind: "semantic"}); err == nil || !strings.Contains(err.Error(), "silently dropped") {
		t.Fatalf("low-severity silent drop accepted: %v", err)
	}
	downgraded := cloneOutput(original)
	downgraded.Comments[0].Severity = "low"
	if err := validateRecoveryCandidate(original, downgraded, nil, nil, pr.Files, recoveryObjective{Kind: "semantic"}); err == nil || !strings.Contains(err.Error(), "lowered severity") {
		t.Fatalf("recovery severity downgrade accepted: %v", err)
	}

	// Location/checkpoint repair is localized: unrelated new blockers are not
	// a valid side effect of recovery.
	expanded := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{
		original.Comments[0],
		{Path: "a.go", Line: 20, Severity: "high", RootCause: "unrelated SQL injection", Baseline: "base escapes input", Body: "unrelated", Verification: "payload reaches query"},
	}}
	if err := validateRecoveryCandidate(original, expanded, nil, nil, pr.Files, recoveryObjective{Kind: "location"}); err == nil || !strings.Contains(err.Error(), "unrelated") {
		t.Fatalf("scope expansion accepted: %v", err)
	}
	// Evidence continuation is the bounded place where a directly encountered
	// new finding can be added.
	if err := validateRecoveryCandidate(original, expanded, nil, nil, pr.Files, recoveryObjective{Kind: "evidence"}); err != nil {
		t.Fatalf("evidence continuation rejected direct scope addition: %v", err)
	}

	// A checkpoint created inside a localized repair cannot authorize its own
	// scope expansion; only leads already owned by the server before the pass
	// are exempt from the no-new-blockers rule.
	newlyCheckpointed := []checkpointRecord{{ID: "cp_0002", State: checkpointSaved, Comment: expanded.Comments[1]}}
	if err := validateRecoveryCandidate(original, expanded, nil, newlyCheckpointed, pr.Files, recoveryObjective{Kind: "location"}); err == nil || !strings.Contains(err.Error(), "unrelated") {
		t.Fatalf("self-authorizing checkpoint scope expansion accepted: %v", err)
	}
	preexisting := []checkpointRecord{{ID: "cp_0002", State: checkpointSaved, Comment: expanded.Comments[1]}}
	if err := validateRecoveryCandidate(original, expanded, preexisting, preexisting, pr.Files, recoveryObjective{Kind: "location"}); err != nil {
		t.Fatalf("pre-existing checkpoint confirmation rejected: %v", err)
	}
}

func TestStructuredRepairCannotInventEvidence(t *testing.T) {
	base := &domain.Output{}
	finding := domain.Comment{Path: "a.go", Line: 3, Severity: "high", RootCause: "race on shared cache", Baseline: "base serializes writes", Body: "Concurrent cache writes panic", Verification: "two writes race"}
	candidate := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", FilesReviewed: []string{"a.go"}, PassesCompleted: []string{"correctness"}, Comments: []domain.Comment{finding}}
	raw := `{"partial":false,"summary":"assessment","high_severity_sweep":"checked","files_reviewed":["a.go"],"passes_completed":["correctness"],"comments":[{"path":"a.go","line":3,"severity":"high","root_cause":"race on shared cache","baseline":"base serializes writes","body":"Concurrent cache writes panic","verification":"two writes race"}]`
	validate := func(raw string, got *domain.Output) error {
		return validateRecoveryCandidate(base, got, nil, nil, nil, recoveryObjective{Kind: "structured_output", MalformedExcerpt: raw})
	}
	if err := validate(raw, candidate); err != nil {
		t.Fatalf("complete finding inside truncated object rejected: %v", err)
	}
	for _, broken := range []string{"", "not even json", raw[:len(raw)-2], strings.Replace(raw, `"files_reviewed":["a.go"],`, "", 1), strings.Replace(raw, `"passes_completed":["correctness"],`, "", 1)} {
		if err := validate(broken, candidate); err == nil {
			t.Fatalf("unverified evidence accepted: %s", broken)
		}
	}
	for _, severity := range []string{"medium", "low", "unknown"} {
		changed := cloneOutput(candidate)
		changed.Comments[0].Severity = severity
		if err := validate(raw, changed); err == nil {
			t.Fatalf("formatting changed severity to %s", severity)
		}
	}
}

func TestCheckpointIDsAreAttemptScoped(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p1 := newReviewProgress(pr)
	p1.start(time.Now().Add(time.Minute))
	saveTestCheckpoint(t, p1, `{"comments":[{"path":"a.go","line":3,"severity":"medium","body":"first attempt finding"}]}`)
	id := p1.checkpointLedger()[0].ID

	// A new attempt deliberately starts an independent ledger. Reusing the old
	// ID is unknown rather than cross-contaminating independent discovery.
	p2 := newReviewProgress(pr)
	final := &domain.Output{Comments: []domain.Comment{{CheckpointID: id, Path: "a.go", Line: 3, Severity: "medium", Body: "first attempt finding"}}}
	rec, reason := applyCheckpointReconciliation(final, p2.checkpointLedger(), pr.Files)
	if reason == "" || len(rec.Invalid) == 0 {
		t.Fatalf("cross-attempt checkpoint reference accepted: %+v", rec)
	}
}

func TestConcurrentCheckpointWritesHaveStableUniqueIDs(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	done := make(chan string, 8)
	for i := range 8 {
		go func(i int) {
			raw, err := p.save([]byte(fmt.Sprintf(`{"comments":[{"path":"a.go","line":%d,"severity":"low","body":"distinct issue %d"}]}`, i+1, i)))
			if err != nil {
				done <- err.Error()
				return
			}
			done <- raw
		}(i)
	}
	ids := map[string]bool{}
	for range 8 {
		raw := <-done
		if strings.Contains(raw, "error") || strings.Contains(raw, "invalid") {
			t.Fatalf("concurrent checkpoint failed: %s", raw)
		}
	}
	for _, rec := range p.checkpointLedger() {
		if ids[rec.ID] {
			t.Fatalf("duplicate checkpoint id %s", rec.ID)
		}
		ids[rec.ID] = true
	}
	if len(ids) != 8 || len(p.snapshot().Comments) != 8 {
		t.Fatalf("lost concurrent checkpoint writes: ids=%v snapshot=%+v", ids, p.snapshot())
	}
}

func TestReviewRecoveryCanRetractDisprovenCheckpoint(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	saved := saveTestCheckpoint(t, p, `{"files_reviewed":["a.go"],"comments":[{"path":"a.go","line":3,"severity":"high","root_cause":"missing mutex","baseline":"base serializes writes","body":"Concurrent cache writes panic","verification":"two writes race"}]}`)
	id := saved["findings"].([]any)[0].(map[string]any)["checkpoint_id"].(string)

	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	script := `#!/bin/sh
if [ "${1:-}" = "--version" ]; then echo crush-test; exit 0; fi
url=$(awk -F'"' '/"url"/{print $4}' crush.json)
auth=$(awk -F'"' '/"Authorization"/{print $4}' crush.json)
curl --noproxy '*' -fsS -H "Authorization: $auth" -d '{"id":2,"method":"tools/call","params":{"name":"git","arguments":{"args":["show","'"${FIXTURE_REVIEW_HEAD}"':a.go"]}}}' "$url" >/dev/null || exit 7
curl --noproxy '*' -fsS -H "Authorization: $auth" -d '{"id":1,"method":"tools/call","params":{"name":"checkpoint","arguments":{"retract":{"checkpoint_id":"` + id + `","evidence":"func write() { mutex.Lock() }","rationale":"The current implementation serializes both the read-modify-write and store path with the mutex, so the claimed concurrent write cannot occur."}}}}' "$url" >/dev/null || exit 7
cat <<'RECOVERY_RESPONSE'
` + "```json\n" + `{"partial":false,"summary":"The only checkpoint was disproven by current synchronization.","high_severity_sweep":"checked cache mutation concurrency","passes_completed":["correctness"],"files_reviewed":["a.go"],"comments":[],"follow_ups":[],"prior_findings_status":[]}
` + "```" + `
RECOVERY_RESPONSE
`
	prompts := filepath.Join(dir, "prompts")
	if err := os.Mkdir(prompts, 0755); err != nil {
		t.Fatal(err)
	}
	templateBytes, err := os.ReadFile(filepath.Join("..", "..", "prompts", "review_recovery.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prompts, "review_recovery.md"), templateBytes, 0644); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(dir, "worktree")
	if err := os.Mkdir(worktree, 0755); err != nil {
		t.Fatal(err)
	}
	runGit(t, worktree, "init")
	runGit(t, worktree, "config", "user.email", "fixture@example.com")
	runGit(t, worktree, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(worktree, "a.go"), []byte("func write() { mutex.Lock() }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, worktree, "add", "a.go")
	runGit(t, worktree, "commit", "-m", "fixture")
	p.head = strings.TrimSpace(runGitOutput(t, worktree, "rev-parse", "HEAD"))
	p.base = p.head
	script = strings.ReplaceAll(script, "${FIXTURE_REVIEW_HEAD}", p.head)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &ReviewUsecase{cfg: &config.Config{CrushBin: bin, PromptsDir: prompts, ReviewTimeout: 10 * time.Second, CrushAttemptTimeout: 5 * time.Second, CrushPreflightCheck: false, ReviewRecoveryAttempts: 1, ReviewRecoveryTimeout: 3 * time.Second}}
	base := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{{CheckpointID: id, Path: "a.go", Line: 3, Severity: "high", RootCause: "missing mutex", Baseline: "base serializes writes", Body: "Concurrent cache writes panic", Verification: "two writes race"}}}
	budget := testRecoveryBudget(1)
	obs := &queue.ReviewAttempt{}
	j := &domain.Review{Owner: "o", Repo: "r", Title: "t", BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40)}
	candidate, err := r.attemptReviewRecovery(context.Background(), j, worktree, pr, p, base, recoveryObjective{Kind: "checkpoint", Reason: "test", CheckpointIDs: []string{id}}, budget, obs)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidate.Comments) != 0 || p.checkpointLedger()[0].State != checkpointRetracted || obs.RecoverySuccesses != 1 {
		t.Fatalf("retraction recovery failed: candidate=%+v ledger=%+v obs=%+v", candidate.Comments, p.checkpointLedger(), obs)
	}
	if obs.RecoveryToolCalls != 2 || obs.RecoveryModelCalls != 1 {
		t.Fatalf("recovery call telemetry missing: %+v", obs)
	}
}

func TestReviewRecoveryBudgetAndDeadlineFailClosed(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{ReviewRecoveryAttempts: 1, ReviewRecoveryTimeout: time.Second}}
	obs := &queue.ReviewAttempt{}
	budget := testRecoveryBudget(0)
	if _, err := r.attemptReviewRecovery(context.Background(), &domain.Review{}, "", &github.PRInfo{}, nil, &domain.Output{}, recoveryObjective{Kind: "semantic"}, budget, obs); err == nil {
		t.Fatal("zero recovery budget was spent")
	}
	if obs.RecoveryAttempts != 0 || len(obs.RecoveryEvents) != 1 || obs.RecoveryEvents[0].Result != "skipped" || obs.RecoveryEvents[0].Detail != "budget_exhausted" {
		t.Fatalf("bad exhausted-budget telemetry: %+v", obs)
	}

	obs = &queue.ReviewAttempt{}
	budget = testRecoveryBudget(1)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Second))
	defer cancel()
	if _, err := r.attemptReviewRecovery(ctx, &domain.Review{}, "", &github.PRInfo{}, nil, &domain.Output{}, recoveryObjective{Kind: "semantic"}, budget, obs); err == nil {
		t.Fatal("insufficient finalization time started a recovery pass")
	}
	if budget.attempts != 1 || obs.RecoveryAttempts != 0 || len(obs.RecoveryEvents) != 1 || obs.RecoveryEvents[0].Detail != "insufficient_time" {
		t.Fatalf("bad insufficient-time telemetry: budget=%+v obs=%+v", budget, obs)
	}
}

func TestTargetedRecoveryPatchScopePreservesOnlyValidatedEvidence(t *testing.T) {
	newProgress := func() *reviewProgress {
		pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}}
		p := newReviewProgress(pr)
		p.patches = map[string]string{
			"a.go": "diff --git a/a.go b/a.go\n+new a\n",
			"b.go": "diff --git a/b.go b/b.go\n+new b\n",
		}
		p.start(time.Now().Add(time.Minute))
		return p
	}

	p := newProgress()
	p.setRecoveryTargets([]string{"a.go"})
	targets, targeted := p.recoveryTargetSnapshot()
	if !targeted || len(targets) != 1 || targets[0] != "a.go" {
		t.Fatalf("recovery targets not exposed to runner: %v %v", targets, targeted)
	}
	p.startTargeted(time.Now().Add(time.Minute), targets)
	if got := p.pendingPatchPaths(); len(got) != 2 || got[0] != "a.go" || got[1] != "b.go" {
		t.Fatalf("targeted recovery lost existing patch receipts: %v", got)
	}
	if _, err := p.save([]byte(`{"files_reviewed":["b.go"]}`)); err == nil || !strings.Contains(err.Error(), "complete scoped diff") {
		t.Fatalf("untargeted omitted patch checkpoint accepted: %v", err)
	}
	if _, err := p.save([]byte(`{"files_reviewed":["a.go"]}`)); err == nil || !strings.Contains(err.Error(), "complete scoped diff") {
		t.Fatalf("target checkpoint accepted before complete diff: %v", err)
	}
	if _, err := p.diffPage("a.go", p.patches["a.go"], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.save([]byte(`{"files_reviewed":["a.go"]}`)); err != nil {
		t.Fatalf("targeted checkpoint rejected after complete diff: %v", err)
	}

	// A path already checkpointed after complete receipt in the failed pass is
	// durable validated evidence and does not have to be re-downloaded merely
	// because a localized recovery session is running.
	p = newProgress()
	p.start(time.Now().Add(time.Minute))
	if _, err := p.diffPage("b.go", p.patches["b.go"], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.save([]byte(`{"files_reviewed":["b.go"]}`)); err != nil {
		t.Fatal(err)
	}
	p.setRecoveryTargets([]string{"a.go"})
	targets, _ = p.recoveryTargetSnapshot()
	p.startTargeted(time.Now().Add(time.Minute), targets)
	if _, err := p.save([]byte(`{"files_reviewed":["b.go"]}`)); err != nil {
		t.Fatalf("previously validated patch evidence was not preserved: %v", err)
	}
}

func TestCoverageContinuationRequiresMeasurableTargetedEvidence(t *testing.T) {
	base := &domain.Output{
		Summary: "partial", HighSeveritySweep: "checked core correctness",
		FilesReviewed:   []string{"backend/internal/usecase/merchant_qr_sale_usecase.go"},
		PassesCompleted: []string{"correctness"},
		Comments:        []domain.Comment{},
	}
	candidate := &domain.Output{
		Summary: "complete", HighSeveritySweep: base.HighSeveritySweep,
		FilesReviewed: []string{
			"backend/internal/usecase/merchant_qr_sale_usecase.go",
			"contract/src/generated/openapi.ts",
		},
		PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"},
		Comments:        []domain.Comment{},
	}
	obj := recoveryObjective{Kind: "coverage", MissingFiles: []string{"contract/src/generated/openapi.ts"}, MissingPasses: []string{"error_handling", "security", "concurrency", "compatibility", "maintainability"}}
	if err := validateRecoveryCandidate(base, candidate, nil, nil, nil, obj); err != nil {
		t.Fatalf("targeted generated-file continuation rejected: %v", err)
	}

	// Partial completion is useful progress: the coordinator may spend another
	// bounded pass on the still-missing generated file instead of restarting.
	partialProgress := cloneOutput(candidate)
	partialProgress.FilesReviewed = partialProgress.FilesReviewed[:1]
	partialProgress.Partial = true
	if err := validateRecoveryCandidate(base, partialProgress, nil, nil, nil, obj); err != nil {
		t.Fatalf("measurable partial continuation rejected: %v", err)
	}

	// A valid-looking response that adds none of the targeted evidence is not a
	// successful continuation and must not invite an endless chain of no-op passes.
	noProgress := cloneOutput(base)
	if err := validateRecoveryCandidate(base, noProgress, nil, nil, nil, obj); err == nil || !strings.Contains(err.Error(), "none of the targeted") {
		t.Fatalf("no-op continuation accepted: %v", err)
	}

	// Progress is append-only; a continuation cannot erase prior coverage.
	regressed := cloneOutput(candidate)
	regressed.FilesReviewed = []string{"contract/src/generated/openapi.ts"}
	if err := validateRecoveryCandidate(base, regressed, nil, nil, nil, obj); err == nil || !strings.Contains(err.Error(), "erased prior file evidence") {
		t.Fatalf("evidence regression accepted: %v", err)
	}

	// Once every targeted item is complete, the candidate may not keep the
	// partial flag set merely to avoid final validation.
	candidatePartial := cloneOutput(candidate)
	candidatePartial.Partial = true
	if err := validateRecoveryCandidate(base, candidatePartial, nil, nil, nil, obj); err == nil || !strings.Contains(err.Error(), "remained partial") {
		t.Fatalf("complete coverage marked partial accepted: %v", err)
	}
}
