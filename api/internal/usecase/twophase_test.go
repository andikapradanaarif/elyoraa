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
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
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
	out, attempts, _, err = r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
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
	// A still-present prior finding with no surviving output finding is an
	// unaccounted blocker: reconciliation degrades and every prior finding
	// becomes unclear.
	review := &domain.Output{
		PriorFindings: []domain.PriorFindingStatus{
			{Path: "a.go", Line: 1, Status: "still_present"},
			{Path: "b.go", Line: 2, Status: "fixed"},
		},
	}
	state := enforceReconciliationAccounting(review, 0, "completed")
	if state != "reconciliation_unavailable" {
		t.Fatalf("unaccounted still_present did not degrade reconciliation: %s", state)
	}
	for _, pf := range review.PriorFindings {
		if pf.Status != "unclear" {
			t.Fatalf("prior finding not unclear after degrade: %+v", pf)
		}
	}
	// And the verdict is fail-closed: no auto-approve without verification.
	if s, _ := failClosedVerdict("APPROVE", "approved", state); s != "COMMENT" {
		t.Fatalf("approve not downgraded under %s: %s", state, s)
	}
	if s, _ := failClosedVerdict("APPROVE", "approved", "history_unavailable"); s != "COMMENT" {
		t.Fatal("approve not downgraded under history_unavailable")
	}
	for _, ok := range []string{"completed", "not_needed"} {
		if s, o := failClosedVerdict("APPROVE", "approved", ok); s != "APPROVE" || o != "approved" {
			t.Fatalf("approve wrongly downgraded under %s", ok)
		}
	}

	// When findings DO survive into the output, the blocker is accounted and
	// reconciliation stands.
	accounted := &domain.Output{
		Comments:      []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", Body: "b"}},
		PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 1, Status: "still_present"}},
	}
	if state := enforceReconciliationAccounting(accounted, 1, "completed"); state != "completed" {
		t.Fatalf("accounted still_present wrongly degraded: %s", state)
	}
}

func TestPhase2BlockerReplacesCleanSummary(t *testing.T) {
	review := &domain.Output{
		Summary:  "Looks clean, no issues found.",
		Comments: []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", Body: "b"}},
	}
	enforceReconciliationAccounting(review, 0, "completed")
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
	enforceReconciliationAccounting(fresh, 1, "completed")
	if fresh.Summary != "Looks clean, no issues found." {
		t.Fatalf("fresh-defect summary rewritten: %q", fresh.Summary)
	}
}

// --- Bug 2: location validation inside phase 1 retry / before phase 2 merge ---

func TestPhase1ValidatorRejectsUnresolvableLocation(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"},
	}}
	validate := phase1Validator(t.Context(), pr, t.TempDir())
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
	validate := phase1Validator(context.Background(), pr, worktree)
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validate, nil, nil, true)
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

	_, ok := r.reconcileFindingsWithStatus(context.Background(), j, worktree, pr, prev, review, "", &observation)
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
	_, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
	if err == nil || attempts != 1 {
		t.Fatalf("maxRetries=0 still retried malformed output: attempts=%d err=%v", attempts, err)
	}

	// The default budget still gets exactly one repair retry.
	r = testCrushUsecase(bin, dir)
	_, attempts, _, err = r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
	if err == nil || attempts != 2 {
		t.Fatalf("malformed output not bounded to one repair retry: attempts=%d err=%v", attempts, err)
	}
}
