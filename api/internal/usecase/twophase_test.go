package usecase

// Focused tests for the clean 2-phase pipeline contract: malformed output is
// fail-closed with at most one repair retry, and the publication body refit
// never lets prose displace verified findings.

import (
	"context"
	"errors"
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

func writeFakeCrush(t *testing.T, script string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "crush")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func testCrushUsecase(bin, dir string) *ReviewUsecase {
	return &ReviewUsecase{cfg: &config.Config{
		CrushBin: bin, CrushConfigDir: dir, CrushDataDir: dir,
		CrushMaxRetries: 3, CrushPreflightCheck: true,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		ReviewTimeout:      10 * time.Second,
	}}
}

func testLocationPlan(comments ...domain.Comment) locationPlan {
	plan := locationPlan{All: make([]resolvedFinding, 0, len(comments))}
	for _, c := range comments {
		plan.All = append(plan.All, resolvedFinding{Original: c, Resolved: c, Result: locExactInline})
	}
	return plan
}

func TestMalformedOutputRetriedAtMostOnce(t *testing.T) {
	worktree := t.TempDir()

	// Recovers when the second attempt produces valid JSON. The marker file
	// lives in the shared worktree parent so the script can be written before
	// the config dir exists.
	marker := filepath.Join(worktree, "attempted")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
if [ ! -f "` + marker + `" ]; then
  touch "` + marker + `"
  echo 'sure, looks good to me'
  exit 0
fi
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err != nil || attempts != 2 || !strings.Contains(out, "clean") {
		t.Fatalf("out=%q attempts=%d err=%v", out, attempts, err)
	}

	// Persistently malformed output fails after exactly one repair retry —
	// never the full transient chain, and never an approval.
	script = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo 'the code seems fine, nothing to report'
`
	bin, dir = writeFakeCrush(t, script)
	r = testCrushUsecase(bin, dir)
	out, attempts, _, err = r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err == nil || attempts != 2 {
		t.Fatalf("malformed output not bounded: out=%q attempts=%d err=%v", out, attempts, err)
	}
	var runErr *crushRunError
	if !errors.As(err, &runErr) || runErr.reason != "malformed output" {
		t.Fatalf("unexpected error classification: %v", err)
	}
}

func TestFitReviewBodyFallbackPreservesFindings(t *testing.T) {
	// Regression for the body-budget edge case: when inline findings fall
	// back into the summary, the body is refit — prose is trimmed, never the
	// appended verified findings or the structural tail.
	prose := strings.Repeat("Long analysis prose. ", 4000) // ~80 KiB of prose
	inline := []domain.Comment{{
		Path: "pay.go", Line: 42, Severity: "high",
		RootCause: "balance overwritten instead of adjusted",
		Body:      "Concurrent transfers lose money.",
	}}
	tail := "\n\n<!-- elyoraa-verdict -->"
	fitted := fitReviewBody(prose, "", tail+formatSummaryFindings(inline))
	if !strings.Contains(fitted, "balance overwritten instead of adjusted") || !strings.Contains(fitted, "Concurrent transfers lose money.") {
		t.Fatalf("refit body clipped verified findings (len=%d)", len(fitted))
	}
	if !strings.Contains(fitted, "elyoraa-verdict") {
		t.Fatal("refit body dropped the verdict marker")
	}
	if !strings.Contains(fitted, "truncated to fit") && len(prose)+len(tail) > github.MaxOutboundBodyBytes {
		t.Fatal("oversize prose was not trimmed")
	}
	if len(fitted) > github.MaxOutboundBodyBytes {
		t.Fatalf("fitted body still exceeds cap: %d", len(fitted))
	}
	// Small prose survives untouched.
	small := fitReviewBody("short summary", "prefix\n", tail)
	if small != "prefix\nshort summary"+tail {
		t.Fatalf("small body rewritten: %q", small)
	}
}

// --- Bug 1: unaccounted still_present never approves; clean summary replaced ---

func TestUnaccountedStillPresentNeverApproves(t *testing.T) {
	// A still-present prior finding without a corresponding REQUEST_CHANGES
	// verdict is an unaccounted blocker: reconciliation degrades and every
	// prior finding becomes unclear. This covers an empty output AND the
	// subtler case where phase 1 emitted only a fresh low nit.
	for _, comments := range [][]domain.Comment{
		nil,
		{{Path: "x.go", Line: 9, Severity: "low", Body: "nit"}},
	} {
		review := &domain.Output{
			Comments: comments,
			PriorFindings: []domain.PriorFindingStatus{
				{Path: "a.go", Line: 1, Status: "still_present"},
				{Path: "b.go", Line: 2, Status: "fixed"},
			},
		}
		// The verdict on such an output is never REQUEST_CHANGES.
		state := enforceReconciliationAccounting(review, 0, "completed", "COMMENT", domain.RepoConfig{}, nil, testLocationPlan(comments...))
		if state != "reconciliation_unavailable" {
			t.Fatalf("unaccounted still_present did not degrade reconciliation: %s", state)
		}
		for _, pf := range review.PriorFindings {
			if pf.Status != "unclear" {
				t.Fatalf("prior finding not unclear after degrade: %+v", pf)
			}
		}
		// And the universal invariant blocks approval: unclear entries mean
		// allPriorFixed is false.
		if allPriorFixed(review, len(review.PriorFindings), state, domain.RepoConfig{}, nil) {
			t.Fatal("degraded reconciliation counted as verified")
		}
		safety := approvalSafety{priorFixed: allPriorFixed(review, len(review.PriorFindings), state, domain.RepoConfig{}, nil)}
		if safety.mayApprove("APPROVE") {
			t.Fatal("approve allowed with unaccounted still_present")
		}
		if safety.verifiedClean() || safety.cleanPrefixHonest() {
			t.Fatal("degraded review counted as verified clean")
		}
	}

	// allPriorFixed truth table across recheck states.
	fixed := &domain.Output{PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 1, Status: "fixed"}}}
	if !allPriorFixed(fixed, 1, "completed", domain.RepoConfig{}, nil) {
		t.Fatal("all-fixed completed recheck not verified")
	}
	if !allPriorFixed(&domain.Output{}, 0, "not_needed", domain.RepoConfig{}, nil) {
		t.Fatal("not_needed not verified")
	}
	for _, state := range []string{"history_unavailable", "reconciliation_unavailable"} {
		if allPriorFixed(fixed, 1, state, domain.RepoConfig{}, nil) {
			t.Fatalf("%s counted as verified", state)
		}
	}
	if allPriorFixed(fixed, 2, "completed", domain.RepoConfig{}, nil) {
		t.Fatal("missing status entry counted as verified")
	}
	unclear := &domain.Output{PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 1, Status: "unclear"}}}
	if allPriorFixed(unclear, 1, "completed", domain.RepoConfig{}, nil) {
		t.Fatal("unclear entry counted as verified")
	}

	// The universal approval invariant: withheld diffs or unresolved findings
	// veto approval even with fully verified history.
	clean := approvalSafety{priorFixed: true}
	if !clean.mayApprove("APPROVE") || !clean.verifiedClean() || !clean.cleanPrefixHonest() {
		t.Fatal("fully verified review blocked from approving")
	}
	if (approvalSafety{priorFixed: true, withheld: []string{"x.gen.go"}}).mayApprove("APPROVE") {
		t.Fatal("withheld diff did not veto approval")
	}
	if (approvalSafety{priorFixed: true, unresolved: 1}).mayApprove("APPROVE") {
		t.Fatal("unresolved finding did not veto approval")
	}
	if (approvalSafety{priorFixed: true}).mayApprove("COMMENT") {
		t.Fatal("non-approve state passed mayApprove")
	}
	// All-skipped still permits the marker on nothing? No: in practice every
	// file is withheld unseen, and withheld vetoes verified clean.
	if (approvalSafety{priorFixed: true, allSkipped: true, withheld: []string{"x.wasm"}}).verifiedClean() {
		t.Fatal("all-skipped review counted as verified clean")
	}
	// A single uninspected omitted diff degrades completeness even when
	// everything else was verified.
	if (approvalSafety{priorFixed: true, withheld: []string{"big.go"}}).verifiedClean() {
		t.Fatal("partial review counted as verified clean")
	}

	// When the blocker IS reflected in a REQUEST_CHANGES verdict, the
	// reconciliation stands.
	accounted := &domain.Output{
		Comments:      []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", Body: "b"}},
		PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 1, Status: "still_present"}},
	}
	if state := enforceReconciliationAccounting(accounted, 1, "completed", "REQUEST_CHANGES", domain.RepoConfig{}, nil, testLocationPlan(accounted.Comments...)); state != "completed" {
		t.Fatalf("accounted still_present wrongly degraded: %s", state)
	}
}

func TestPhase2BlockerReplacesCleanSummary(t *testing.T) {
	review := &domain.Output{
		Summary:  "Looks clean, no issues found.",
		Comments: []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", Body: "b"}},
	}
	enforceReconciliationAccounting(review, 0, "completed", "REQUEST_CHANGES", domain.RepoConfig{}, nil, testLocationPlan(review.Comments...))
	if strings.HasPrefix(review.Summary, "Looks clean") {
		t.Fatalf("clean phase 1 summary contradicts phase 2 blockers: %q", review.Summary)
	}
	if !strings.Contains(review.Summary, "still present") {
		t.Fatalf("prepend missing: %q", review.Summary)
	}
	// A fresh pass that found its own defects keeps its summary untouched.
	fresh := &domain.Output{
		Summary:  "Looks clean, no issues found.",
		Comments: []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", Body: "b"}},
	}
	enforceReconciliationAccounting(fresh, 1, "completed", "REQUEST_CHANGES", domain.RepoConfig{}, nil, testLocationPlan(fresh.Comments...))
	if fresh.Summary != "Looks clean, no issues found." {
		t.Fatalf("fresh-defect summary rewritten: %q", fresh.Summary)
	}
}

// --- Bug 2: location validation inside phase 1 retry / before phase 2 merge ---

func TestPhase1ValidatorRejectsUnresolvableLocation(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"},
	}}
	validate := phase1Validator(t.Context(), pr, t.TempDir(), domain.RepoConfig{}, nil)
	good := `{"summary":"s","comments":[{"path":"store.go","line":9,"severity":"high","root_cause":"r","baseline":"b","body":"x","verification":"v"}]}`
	if err := validate("```json\n" + good + "\n```"); err != nil {
		t.Fatalf("valid output rejected: %v", err)
	}
	badPath := `{"summary":"s","comments":[{"path":"nope.go","line":9,"severity":"high","root_cause":"r","baseline":"b","body":"x","verification":"v"}]}`
	if err := validate("```json\n" + badPath + "\n```"); err == nil {
		t.Fatal("unresolvable location accepted")
	}
}

func TestPhase1BadLocationEarnsRepairRetry(t *testing.T) {
	worktree := t.TempDir()
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"},
	}}
	marker := filepath.Join(worktree, "attempted")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
if [ ! -f "` + marker + `" ]; then
  touch "` + marker + `"
  echo '{"summary":"s","comments":[{"path":"hallucinated.go","line":1,"severity":"high","root_cause":"r","baseline":"b","body":"x","verification":"v"}]}'
  exit 0
fi
echo '{"summary":"s","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	validate := phase1Validator(context.Background(), pr, worktree, domain.RepoConfig{}, nil)
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validate, nil, nil, true, nil)
	if err != nil || attempts != 2 {
		t.Fatalf("bad location did not earn exactly one repair retry: attempts=%d err=%v", attempts, err)
	}
	if !strings.Contains(out, `"comments":[]`) {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestReconcileExtrasBadLocationDegrades(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"},
	}}
	idx := 0
	valid := domain.Comment{Path: "store.go", Line: 9, Severity: "high", RootCause: "r", Baseline: "b", Body: "x", Verification: "v"}

	// A schema-valid extra on a resolvable inline location passes.
	rec := &reconcileOutput{AdditionalComments: []recheckedComment{{Comment: valid, PriorIndex: &idx}}}
	if !validReconcileExtras(t.Context(), pr, t.TempDir(), rec) {
		t.Fatal("valid extra rejected")
	}
	// A schema-invalid extra fails validation (so reconciliation degrades
	// instead of silently dropping a possible blocker).
	badSchema := valid
	badSchema.Severity = "maybe"
	rec = &reconcileOutput{AdditionalComments: []recheckedComment{{Comment: badSchema, PriorIndex: &idx}}}
	if validReconcileExtras(t.Context(), pr, t.TempDir(), rec) {
		t.Fatal("schema-invalid extra passed")
	}
	// A schema-valid extra on an unresolvable location fails validation.
	badLocation := valid
	badLocation.Path = "hallucinated.go"
	rec = &reconcileOutput{AdditionalComments: []recheckedComment{{Comment: badLocation, PriorIndex: &idx}}}
	if validReconcileExtras(t.Context(), pr, t.TempDir(), rec) {
		t.Fatal("unresolvable-location extra passed")
	}
	// No extras at all is trivially valid.
	if !validReconcileExtras(t.Context(), pr, t.TempDir(), &reconcileOutput{}) {
		t.Fatal("empty extras rejected")
	}
}

// --- Bug 3: phase 2 telemetry does not inflate phase 1 model time ---

func TestReconcileDoesNotInflateModelMS(t *testing.T) {
	worktree := t.TempDir()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo '{"prior_findings_status":[{"path":"store.go","line":9,"status":"still_present","evidence":"e"}],"additional_comments":[{"prior_index":0,"path":"store.go","line":9,"severity":"high","root_cause":"r","baseline":"b","body":"x","verification":"v"}]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.cfg.PromptsDir = "../../prompts"
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, BaseSHA: strings.Repeat("0", 40), HeadSHA: strings.Repeat("1", 40)}
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"},
	}}
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "store.go", Line: 9, Body: "old"}}}
	review := &domain.Output{}
	observation := queue.ReviewAttempt{}

	ok := r.reconcileFindingsWithStatus(context.Background(), j, worktree, pr, prev, domain.RepoConfig{}, review, nil, "", &observation)
	if !ok {
		t.Fatal("reconcile failed")
	}
	if len(review.Comments) != 1 {
		t.Fatalf("still-present finding not merged: %+v", review.Comments)
	}
	if observation.ModelMS != 0 || observation.Tries != 0 || len(observation.ModelTriesMS) != 0 {
		t.Fatalf("phase 2 inflated phase 1 model telemetry: model_ms=%d tries=%d tries_ms=%v",
			observation.ModelMS, observation.Tries, observation.ModelTriesMS)
	}
}

// --- Bug 4: CRUSH_MAX_RETRIES=0 means no format-repair retry ---

func TestMalformedOutputNoRetryWhenMaxRetriesZero(t *testing.T) {
	worktree := t.TempDir()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo 'the code seems fine, nothing to report'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.cfg.CrushMaxRetries = 0
	_, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err == nil || attempts != 1 {
		t.Fatalf("maxRetries=0 still retried malformed output: attempts=%d err=%v", attempts, err)
	}

	// The default budget still gets exactly one repair retry.
	r = testCrushUsecase(bin, dir)
	_, attempts, _, err = r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err == nil || attempts != 2 {
		t.Fatalf("malformed output not bounded to one repair retry: attempts=%d err=%v", attempts, err)
	}
}

func TestValidationRetryResumesSession(t *testing.T) {
	worktree := t.TempDir()
	logDir := t.TempDir()
	// Record each invocation's argv and stdin so the resume contract is
	// directly observable.
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
n=$(ls "` + logDir + `"/args-* 2>/dev/null | wc -l | tr -d ' ')
n=$((n + 1))
echo "$@" > "` + logDir + `/args-$n"
cat > "` + logDir + `/stdin-$n"
if [ "$n" = "1" ]; then
  echo 'sure, looks good to me'
  exit 0
fi
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err != nil || attempts != 2 || !strings.Contains(out, "clean") {
		t.Fatalf("out=%q attempts=%d err=%v", out, attempts, err)
	}
	args1, _ := os.ReadFile(filepath.Join(logDir, "args-1"))
	args2, _ := os.ReadFile(filepath.Join(logDir, "args-2"))
	if strings.Contains(string(args1), "--continue") {
		t.Fatalf("first attempt passed --continue: %q", args1)
	}
	if !strings.Contains(string(args2), "--continue") {
		t.Fatalf("validation retry did not resume the session: %q", args2)
	}
	stdin2, _ := os.ReadFile(filepath.Join(logDir, "stdin-2"))
	if !strings.Contains(string(stdin2), "Validation error") {
		t.Fatalf("repair prompt missing validation error: %.200q", stdin2)
	}
	// The repair prompt must NOT repeat the whole review prompt.
	if strings.Contains(string(stdin2), "test prompt") {
		t.Fatalf("repair re-ran the full review prompt: %.200q", stdin2)
	}
}

func TestUnchangedCallerResolvesSummaryOnly(t *testing.T) {
	// A finding on a file the PR does not touch — an unchanged caller broken
	// by the PR's callee change — verifies against the pinned worktree and
	// publishes as a summary-only finding instead of failing validation.
	worktree := t.TempDir()
	caller := "package main\n\nfunc handler() {\n\tresult := process(input)\n\twriteOut(result)\n}\n"
	if err := os.WriteFile(filepath.Join(worktree, "caller.go"), []byte(caller), 0o600); err != nil {
		t.Fatal(err)
	}
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "callee.go", Patch: "@@ -1 +1 @@\n-old\n+new"},
	}}
	finding := domain.Comment{
		Path: "caller.go", Line: 4, Severity: "high", Body: "process now returns two values; caller ignores the error",
		CodeAnchor: "result := process(input)",
	}
	plan := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{finding})
	if len(plan.Summary) != 1 {
		t.Fatalf("unchanged caller not verified summary-only: %+v", plan)
	}
	if len(plan.Unresolved) != 0 {
		t.Fatalf("valid caller defect unresolved: %+v", plan.Unresolved)
	}
	// Inline is impossible — unchanged files have no diff position.
	if len(plan.Inline) != 0 {
		t.Fatal("unchanged file resolved inline")
	}

	// An empty anchor never verifies: verifySourceLine treats it as
	// vacuously true, so requiring it is the only content check.
	noAnchor := finding
	noAnchor.CodeAnchor = ""
	plan = resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{noAnchor})
	if len(plan.Unresolved) != 1 {
		t.Fatalf("anchorless untouched-file finding verified: %+v", plan)
	}

	// An unverifiable claim on the same file stays unresolved — the escape
	// hatch never validates hallucinations.
	bogus := finding
	bogus.CodeAnchor = "this line does not exist anywhere"
	plan = resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{bogus})
	if len(plan.Unresolved) != 1 {
		t.Fatalf("hallucinated caller finding verified: %+v", plan)
	}
}

// Format-repair retries resume the session immediately — the provider
// backoff exists for outages, not for a one-line repair prompt.
func TestMalformedRepairSkipsProviderBackoff(t *testing.T) {
	worktree := t.TempDir()
	marker := filepath.Join(worktree, "attempted")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
if [ ! -f "` + marker + `" ]; then
  touch "` + marker + `"
  echo 'sure, looks good to me'
  exit 0
fi
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.cfg.CrushRetryBackoffs = []time.Duration{time.Hour}
	start := time.Now()
	_, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", "test", validateReviewOutput, nil, nil, true, nil)
	if err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("format repair waited on the provider backoff: %v", elapsed)
	}
}

// Advisory findings disclose but never gate: under block_on_severity medium,
// a still-present LOW prior must neither veto approval nor drag verified
// fixed blockers down into unclear.
func TestAdvisoryPriorFindingDoesNotVetoApproval(t *testing.T) {
	rc := domain.RepoConfig{BlockOnSeverity: "medium", AutoApprove: true}
	prev := &github.PreviousReview{Findings: []github.PriorFinding{
		{Path: "a.go", Line: 1, Body: "**HIGH**: blocker A"},
		{Path: "b.go", Line: 2, Body: "**LOW**: nit B"},
	}}
	review := &domain.Output{
		PriorFindings: []domain.PriorFindingStatus{
			{Path: "a.go", Line: 1, Status: "fixed", Evidence: "now validated"},
			{Path: "b.go", Line: 2, Status: "still_present"},
		},
	}
	state := enforceReconciliationAccounting(review, 0, "completed", "COMMENT", rc, prev, testLocationPlan(review.Comments...))
	if state != "completed" {
		t.Fatalf("advisory still_present degraded reconciliation: %s", state)
	}
	if review.PriorFindings[0].Status != "fixed" {
		t.Fatalf("verified fixed blocker degraded: %+v", review.PriorFindings)
	}
	if !allPriorFixed(review, 2, state, rc, prev) {
		t.Fatal("advisory still_present vetoed verified history")
	}
	safety := approvalSafety{priorFixed: allPriorFixed(review, 2, state, rc, prev)}
	if !safety.mayApprove("APPROVE") {
		t.Fatal("approval blocked by an advisory finding")
	}

	// Control: a HIGH prior in the same position DOES veto.
	review2 := &domain.Output{
		PriorFindings: []domain.PriorFindingStatus{
			{Path: "a.go", Line: 1, Status: "fixed", Evidence: "now validated"},
			{Path: "b.go", Line: 2, Status: "still_present"},
		},
	}
	prevHigh := &github.PreviousReview{Findings: []github.PriorFinding{
		{Path: "a.go", Line: 1, Body: "**HIGH**: blocker A"},
		{Path: "b.go", Line: 2, Body: "**HIGH**: blocker B"},
	}}
	state2 := enforceReconciliationAccounting(review2, 0, "completed", "COMMENT", rc, prevHigh, testLocationPlan(review2.Comments...))
	if state2 == "completed" || allPriorFixed(review2, 2, state2, rc, prevHigh) {
		t.Fatal("blocking still_present failed to veto")
	}

	// Severity-prefix parsing: unknown or missing prefixes fail closed.
	if !priorFindingBlocking(rc, "no prefix here") || !priorFindingBlocking(rc, "**UNKNOWN**: x") {
		t.Fatal("unparseable severity not fail-closed")
	}
	if priorFindingBlocking(rc, "**LOW**: x") || !priorFindingBlocking(rc, "**MEDIUM**: x") {
		t.Fatal("medium policy misclassified")
	}
}
