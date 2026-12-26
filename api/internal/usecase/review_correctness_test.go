package usecase

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// A mixed PR may approve when its only low-severity findings are real review
// findings: generated/metadata files are disclosed and inspectable, not an
// approval veto merely because their initial patch was omitted to save tokens.
func TestMixedGeneratedPRApprovesWithLowFindings(t *testing.T) {
	filesJSON := `[
		{"filename":"routeTree.gen.ts","additions":2000,"patch":"@@ -0,0 +1,2 @@\n+export const a = 1\n+export const b = 2"},
		{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}
	]`
	out := `echo '{"summary":"two low-risk observations","comments":[
		{"path":"b.go","line":1,"severity":"low","body":"package naming could be clearer","code_anchor":"package main"},
		{"path":"b.go","line":3,"severity":"low","body":"handler lacks a doc comment","code_anchor":"func handler() {}"}
	]}'`
	state, body := fixtureReviewRun(t, filesJSON, out, "delivery-generated-mixed")
	if state != "APPROVE" {
		t.Fatalf("mixed generated PR with only low findings did not approve: state=%q body=%s", state, body)
	}
	if !strings.Contains(body, "_Omitted from prompt (generated/ignored): `routeTree.gen.ts`._") {
		t.Fatalf("generated omission not neutrally disclosed: %s", body)
	}
	if strings.Contains(body, "_Uninspected diffs") || strings.Contains(body, "_Skipped diffs") {
		t.Fatalf("metadata-only file joined the approval-veto disclosure: %s", body)
	}
}

// A generated-only PR is no longer inherently unreviewable: the metadata
// file is disclosed, the reviewer decides whether to inspect it, and a clean
// verdict may approve.
func TestGeneratedOnlyPRCanApprove(t *testing.T) {
	out := `echo '{"summary":"looks fine","comments":[]}'`
	state, body := fixtureReviewRun(t,
		`[{"filename":"routeTree.gen.ts","additions":2000,"patch":"@@ -0,0 +1,2 @@\n+export const a = 1\n+export const b = 2"}]`,
		out, "delivery-generated-only")
	if state != "APPROVE" {
		t.Fatalf("generated-only clean PR did not approve: state=%q body=%s", state, body)
	}
	if !strings.Contains(body, "_Omitted from prompt (generated/ignored): `routeTree.gen.ts`._") {
		t.Fatalf("generated-only omission not disclosed: %s", body)
	}
}

// Generated or ignored metadata never excuses binary content: a text patch
// may be omitted to save tokens, but binary bytes remain unreviewable and
// must downgrade an otherwise clean approval.
func TestGeneratedBinaryFilesCannotApprove(t *testing.T) {
	for _, path := range []string{"dist/app.wasm", "generated/logo.png"} {
		t.Run(strings.NewReplacer("/", "_", ".", "_").Replace(path), func(t *testing.T) {
			filesJSON := fmt.Sprintf(`[{"filename":%q,"additions":10,"patch":""}]`, path)
			out := `echo '{"summary":"looks fine","comments":[]}'`
			state, body, _, rows := fixtureReviewRunFull(t, filesJSON, out, "delivery-generated-binary-"+path, nil)
			if state != "COMMENT" {
				t.Fatalf("generated binary did not downgrade approval to comment: state=%q body=%s", state, body)
			}
			if strings.Contains(body, "<!-- elyoraa-verdict -->") {
				t.Fatal("verdict marker emitted for unreviewed generated binary")
			}
			if !strings.Contains(body, path) {
				t.Fatalf("generated binary not disclosed: %s", body)
			}
			if len(rows) == 0 {
				t.Fatal("no journal row recorded")
			}
			if rows[0].EvidenceComplete {
				t.Fatal("generated binary review recorded as evidence-complete")
			}
		})
	}
}

// Extension sniffing is only a fallback: when Git's own numstat says a
// generated file is binary, metadata-only omission cannot make it reviewable.
func TestGitDetectedGeneratedBinaryCannotApprove(t *testing.T) {
	writeBinary := func(root string) {
		if err := os.MkdirAll(filepath.Join(root, "generated"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "generated", "model.bin"), []byte{'m', 'o', 'd', 'e', 'l', 0x00, 0x01, 0x02}, 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", "generated/model.bin")
	}
	out := `echo '{"summary":"looks fine","comments":[]}'`
	state, body, _, rows := fixtureReviewRunFull(t,
		`[{"filename":"generated/model.bin","additions":0,"patch":""}]`,
		out, "delivery-git-detected-generated-binary", nil, writeBinary)
	if state != "COMMENT" {
		t.Fatalf("git-detected generated binary did not downgrade approval to comment: state=%q body=%s", state, body)
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted for git-detected generated binary")
	}
	if !strings.Contains(body, "generated/model.bin") {
		t.Fatalf("git-detected generated binary not disclosed: %s", body)
	}
	if len(rows) == 0 || rows[0].EvidenceComplete {
		t.Fatalf("git-detected generated binary recorded as evidence-complete: %+v", rows)
	}
}

// Round 2 cleanly accounts for round 1: A is verified fixed and B is verified
// still present. That is an ordinary rejection, not degraded history, so it
// must not stamp the walkback marker that would resurrect A on a later round.
func TestRoundTwoStillPresentDoesNotStampHistoryIncomplete(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — fixed blocker A\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nA details\n\n" +
		"**HIGH** — still present blocker B\n\nFile: `b.go` (reported line 3; not inline-anchored)\n\nB details\n"
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"status":"fixed","evidence":"line 1 now validates the error"},{"prior_index":1,"status":"still_present","evidence":"line 3 still ignores the error"}],"additional_comments":[{"prior_index":1,"path":"b.go","line":3,"severity":"high","body":"still present blocker B remains unhandled","code_anchor":"func handler() {}"}]}'
else
  echo '{"summary":"fresh pass is clean","comments":[]}'
fi
`
	state, body, inline := fixtureReviewRunInline(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`,
		out, "delivery-round2-still-present", nil)
	if state != "REQUEST_CHANGES" {
		t.Fatalf("still-present blocker did not reject: state=%q body=%s", state, body)
	}
	if strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatalf("clean still_present reconciliation stamped incomplete history: %s", body)
	}
	if !strings.Contains(body, "1 fixed, 1 still present, 0 unclear") {
		t.Fatalf("reconciliation accounting missing or wrong: %s", body)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "still present blocker B") {
		t.Fatalf("still-present blocker missing from inline evidence: %v", inline)
	}
}

// A format repair may repair the reconcile output envelope, but it must not
// use that opportunity to erase blockers it had already verified as still
// present. If the repaired winner flips them to fixed, reconciliation fails
// closed and an otherwise clean fresh pass can only COMMENT.
func TestReconcileRepairCannotRetractStillPresentBlockers(t *testing.T) {
	indexedInitial := `[{"prior_index":0,"status":"still_present","evidence":"first still broken"},{"prior_index":1,"status":"still_present","evidence":"second still broken"}]`
	indexedRepaired := `[{"prior_index":0,"status":"fixed","evidence":"repair claims first is fixed"},{"prior_index":1,"status":"fixed","evidence":"repair claims second is fixed"}]`
	indexlessInitial := `[{"path":"b.go","line":1,"status":"still_present","evidence":"first still broken"},{"path":"b.go","line":3,"status":"still_present","evidence":"second still broken"}]`
	indexlessRepaired := `[{"path":"b.go","line":1,"status":"fixed","evidence":"repair claims first is fixed"},{"path":"b.go","line":3,"status":"fixed","evidence":"repair claims second is fixed"}]`
	for _, tc := range []struct {
		name     string
		initial  string
		repaired string
	}{
		{"indexed", indexedInitial, indexedRepaired},
		{"indexless positional", indexlessInitial, indexlessRepaired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
				"**HIGH** — first blocker\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nfirst details\n\n" +
				"**HIGH** — second blocker\n\nFile: `b.go` (reported line 3; not inline-anchored)\n\nsecond details\n"
			reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
			}
			fixtureReviewsGET.Store(&reviewsHandler)
			defer fixtureReviewsGET.Store(nil)

			countFile := filepath.Join(t.TempDir(), "n")
			logDir := t.TempDir()
			out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
echo "$@" > "` + logDir + `/args-$n"
if [ "$n" = "1" ]; then
  echo '{"summary":"fresh pass is clean","comments":[]}'
elif [ "$n" = "2" ]; then
  echo '{"prior_findings_status":` + tc.initial + `,"additional_comments":[{"prior_index":0,"path":"b.go","line":1,"severity":"high","body":"first blocker remains unhandled","code_anchor":"package main"},{"prior_index":1,"path":"missing.go","line":1,"severity":"high","body":"second blocker at a hallucinated location","code_anchor":"missing"}]}'
else
  echo '{"prior_findings_status":` + tc.repaired + `,"additional_comments":[]}'
fi
`
			state, body, _, rows := fixtureReviewRunFull(t,
				`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`,
				out, "delivery-reconcile-retraction-"+tc.name, func(cfg *config.Config) { cfg.CrushMaxRetries = 1 })
			if state != "COMMENT" {
				t.Fatalf("retracted reconciliation did not downgrade to comment: state=%q body=%s", state, body)
			}
			if strings.Contains(body, "<!-- elyoraa-verdict -->") {
				t.Fatal("verdict marker emitted after reconciliation retraction")
			}
			if !strings.Contains(body, "Previous findings could not be re-verified") {
				t.Fatalf("reconciliation_unavailable note missing: %s", body)
			}
			if len(rows) == 0 || rows[0].EvidenceComplete {
				t.Fatalf("retracted reconciliation recorded as evidence-complete: %+v", rows)
			}
			count, _ := os.ReadFile(countFile)
			if strings.TrimSpace(string(count)) != "3" {
				t.Fatalf("expected fresh pass, invalid reconcile, and repair attempt; count=%q", count)
			}
			args3, _ := os.ReadFile(filepath.Join(logDir, "args-3"))
			if !strings.Contains(string(args3), "--continue") {
				t.Fatalf("winning repair did not resume with --continue: %q", args3)
			}
		})
	}
}

// A moved line is still the same accounted defect when phase 2 reports the
// current line and the fresh pass already covers it. No duplicate additional
// comment is needed, and this clean accounting must not poison walkback.
func TestMovedLinePhaseOneRediscoveryAccountsForPrior(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — moved blocker\n\nFile: `b.go` (reported line 10; not inline-anchored)\n\nmoved blocker details\n"
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	var patch strings.Builder
	patch.WriteString("@@ -0,0 +1,15 @@\n")
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&patch, "+line %d\n", i)
	}
	filesJSON := fmt.Sprintf(`[{"filename":"b.go","additions":15,"patch":%q}]`, patch.String())
	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"path":"b.go","line":15,"status":"still_present","evidence":"the defect now lives at line 15"}],"additional_comments":[]}'
else
  echo '{"summary":"fresh pass rediscovered the moved defect","comments":[{"path":"b.go","line":15,"severity":"high","body":"moved blocker remains unhandled"}]}'
fi
`
	state, body, _ := fixtureReviewRunInline(t, filesJSON, out, "delivery-moved-line-rediscovery", nil)
	if state != "REQUEST_CHANGES" {
		t.Fatalf("moved blocker did not reject: state=%q body=%s", state, body)
	}
	if strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatalf("moved-line rediscovery stamped incomplete history: %s", body)
	}
	if !strings.Contains(body, "0 fixed, 1 still present, 0 unclear") {
		t.Fatalf("moved-line reconciliation accounting missing or wrong: %s", body)
	}
}

// Once phase 2 says a blocker moved, the old published coordinates are stale:
// an unrelated fresh HIGH at that old line cannot account for the moved
// blocker. Reconciliation must degrade and admit incomplete history.
func TestCurrentCoordinatesSuppressStalePriorFallback(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — moved blocker\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nmoved blocker details\n"
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"path":"b.go","line":3,"status":"still_present","evidence":"the defect moved to line 3"}],"additional_comments":[]}'
else
  echo '{"summary":"fresh pass found a different issue","comments":[{"path":"b.go","line":1,"severity":"high","body":"unrelated blocker at the stale line","code_anchor":"package main"}]}'
fi
`
	state, body, _ := fixtureReviewRunInline(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`,
		out, "delivery-stale-coordinate-fallback", nil)
	if state != "REQUEST_CHANGES" {
		t.Fatalf("unrelated fresh blocker did not reject: state=%q body=%s", state, body)
	}
	if !strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatalf("stale coordinate fallback failed to stamp incomplete history: %s", body)
	}
	if !strings.Contains(body, "Previous findings could not be re-verified") {
		t.Fatalf("reconciliation_unavailable note missing: %s", body)
	}
}

// Location coverage uses the same resolved coordinates that publish. Here
// the fresh model reports line 3, but its unique code anchor verifiably
// relocates the unrelated finding to line 1; that raw line-3 coincidence must
// not account for the prior blocker phase 2 verifies at line 3.
func TestResolvedCoordinatesGovernPhaseTwoCoverage(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — moved blocker\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nmoved blocker details\n"
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"path":"b.go","line":3,"status":"still_present","evidence":"the defect moved to line 3"}],"additional_comments":[]}'
else
  echo '{"summary":"fresh pass found a different issue","comments":[{"path":"b.go","line":3,"severity":"high","body":"unrelated blocker whose anchor is at line 1","code_anchor":"package main"}]}'
fi
`
	state, body, _ := fixtureReviewRunInline(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`,
		out, "delivery-resolved-coordinate-coverage", nil)
	if state != "REQUEST_CHANGES" {
		t.Fatalf("unrelated relocated blocker did not reject: state=%q body=%s", state, body)
	}
	if !strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatalf("raw reported line satisfied resolved coordinate coverage: %s", body)
	}
	if !strings.Contains(body, "Previous findings could not be re-verified") {
		t.Fatalf("reconciliation_unavailable note missing: %s", body)
	}
}

// A LOW note at the prior location is advisory evidence, not a blocking
// rediscovery of a HIGH prior. An unrelated HIGH elsewhere cannot satisfy it
// either, so reconciliation must degrade fail-closed.
func TestLowCommentCannotSatisfyBlockingPrior(t *testing.T) {
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 10, Body: "**HIGH**: prior blocker"}}}
	review := &domain.Output{
		PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 10, Status: "still_present"}},
		Comments: []domain.Comment{
			{Path: "a.go", Line: 10, Severity: "low", Body: "same location but only advisory"},
			{Path: "z.go", Line: 99, Severity: "high", Body: "unrelated blocker"},
		},
	}
	state := enforceReconciliationAccounting(review, 2, "completed", "REQUEST_CHANGES", domain.RepoConfig{}, prev, testLocationPlan(review.Comments...))
	if state != "reconciliation_unavailable" {
		t.Fatalf("low advisory satisfied a blocking prior: %s", state)
	}
	if review.PriorFindings[0].Status != "unclear" {
		t.Fatalf("unaccounted prior not degraded fail-closed: %+v", review.PriorFindings)
	}
}

func TestValidateReconcileOutputRejectsNullAndEmpty(t *testing.T) {
	for _, out := range []string{
		"```json\nnull\n```",
		"```json\n{}\n```",
		`{"additional_comments":[]}`,
	} {
		if err := validateReconcileOutput(out); err == nil {
			t.Fatalf("empty reconcile output accepted: %q", out)
		}
	}
	valid := `{"prior_findings_status":[{"prior_index":0,"status":"fixed","evidence":"now checked"}],"additional_comments":[]}`
	if err := validateReconcileOutput(valid); err != nil {
		t.Fatalf("valid reconcile output rejected: %v", err)
	}
}

// Phase 2 additional comments are validated inside the output validator, so a
// hallucinated location gets the same bounded session-resumed format repair as
// malformed JSON instead of degrading reconciliation immediately.
func TestReconcileInvalidExtraUsesFormatRepair(t *testing.T) {
	worktree := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "n")
	logDir := t.TempDir()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
echo "$@" > "` + logDir + `/args-$n"
cat >/dev/null
if [ "$n" = "1" ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"status":"still_present","evidence":"still broken"}],"additional_comments":[{"prior_index":0,"path":"hallucinated.go","line":1,"severity":"high","body":"bad location"}]}'
else
  echo '{"prior_findings_status":[{"prior_index":0,"status":"still_present","evidence":"still broken"}],"additional_comments":[{"prior_index":0,"path":"store.go","line":9,"severity":"high","body":"prior blocker still present","code_anchor":"commit()"}]}'
fi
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
	var coverage *reconciliationCoverage
	if ok := r.reconcileFindingsWithStatus(context.Background(), j, worktree, pr, prev, domain.RepoConfig{}, review, nil, "", &observation, &coverage); !ok {
		t.Fatal("reconcile did not recover through the format-repair retry")
	}
	count, _ := os.ReadFile(countFile)
	if strings.TrimSpace(string(count)) != "2" {
		t.Fatalf("reconcile attempts = %q, want exactly one repair retry", count)
	}
	args2, _ := os.ReadFile(filepath.Join(logDir, "args-2"))
	if !strings.Contains(string(args2), "--continue") {
		t.Fatalf("format repair did not resume the phase 2 session: %q", args2)
	}
	if len(review.Comments) != 1 || review.Comments[0].Path != "store.go" {
		t.Fatalf("repaired still-present finding not merged: %+v", review.Comments)
	}
}

// Phase 2 compares prior findings against the same resolved public line
// numbers that publish; pre-relocation raw model coordinates must not leak
// into its prompt.
func TestReconcilePromptUsesResolvedFreshCoordinates(t *testing.T) {
	worktree := t.TempDir()
	promptFile := filepath.Join(t.TempDir(), "prompt")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > "` + promptFile + `"
echo '{"prior_findings_status":[{"prior_index":0,"status":"fixed","evidence":"guard now handles it"}],"additional_comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.cfg.PromptsDir = "../../prompts"
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, BaseSHA: strings.Repeat("0", 40), HeadSHA: strings.Repeat("1", 40)}
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()"}}}
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "store.go", Line: 9, Body: "old"}}}
	review := &domain.Output{Comments: []domain.Comment{{Path: "store.go", Line: 3, Severity: "high", Body: "raw coordinate"}}}
	resolved := []domain.Comment{{Path: "store.go", Line: 1, Severity: "high", Body: "raw coordinate"}}
	observation := queue.ReviewAttempt{}
	if ok := r.reconcileFindingsWithStatus(context.Background(), j, worktree, pr, prev, domain.RepoConfig{}, review, resolved, "", &observation); !ok {
		t.Fatal("reconcile failed")
	}
	prompt, _ := os.ReadFile(promptFile)
	if !strings.Contains(string(prompt), "`store.go:1` [high]") {
		t.Fatalf("resolved fresh coordinate missing from phase 2 prompt: %s", prompt)
	}
	if strings.Contains(string(prompt), "`store.go:3` [high]") {
		t.Fatalf("pre-relocation raw coordinate leaked into phase 2 prompt: %s", prompt)
	}
}

func TestMergeRecheckCollisionKeepsHigherSeverity(t *testing.T) {
	idx := 0
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 7, Body: "**HIGH**: same defect"}}}
	review := &domain.Output{Comments: []domain.Comment{{
		Path: "a.go", Line: 7, Severity: "low", Body: "same defect",
	}}}
	rec := &reconcileOutput{
		PriorFindings: []domain.PriorFindingStatus{{PriorIndex: &idx, Status: "still_present", Evidence: "still there"}},
		AdditionalComments: []recheckedComment{{PriorIndex: &idx, Comment: domain.Comment{
			Path: "a.go", Line: 7, Severity: "high", Body: "same defect",
		}}},
	}
	coverage := mergeRecheckWithFiles(prev, review, rec, nil)
	if coverage == nil || !coverage.entries[0].hasComment {
		t.Fatal("colliding phase 2 extra did not cover its prior finding")
	}
	if len(review.Comments) != 1 || review.Comments[0].Severity != "high" {
		t.Fatalf("phase 1 low shadowed phase 2 high: %+v", review.Comments)
	}
}

func TestFollowUpsSectionIsBounded(t *testing.T) {
	followUps := make([]domain.FollowUp, 0, 12)
	for i := range 12 {
		followUps = append(followUps, domain.FollowUp{Title: fmt.Sprintf("follow-up %d", i), Description: strings.Repeat("detail ", 100)})
	}
	rendered := formatFollowUpsSection(followUps)
	if len(rendered) > followUpsSectionMaxBytes {
		t.Fatalf("follow-ups exceed cap: %d > %d", len(rendered), followUpsSectionMaxBytes)
	}
	if !strings.Contains(rendered, "follow-up(s) omitted") {
		t.Fatalf("overflow not disclosed as whole-entry omission: %.200q", rendered)
	}

	huge := formatFollowUpsSection([]domain.FollowUp{{Title: "huge", Description: strings.Repeat("x", followUpsSectionMaxBytes*2)}})
	if len(huge) > followUpsSectionMaxBytes || strings.Contains(huge, strings.Repeat("x", 300)) {
		t.Fatalf("single huge follow-up truncated mid-entry or overflowed: %d bytes", len(huge))
	}
}

func TestStripProtocolMarkersFixedPoint(t *testing.T) {
	nested := "<!-<!-- elyoraa-x -->-elyoraa-verdict -->"
	if got := stripProtocolMarkers(nested); got != "" {
		t.Fatalf("nested marker reassembled after one pass: %q", got)
	}
	ordinary := "use <!-- html comments --> normally"
	if got := stripProtocolMarkers(ordinary); got != ordinary {
		t.Fatalf("ordinary comment stripped: %q", got)
	}
}

func TestHistoryAccountedTreatsCleanStillPresentAsComplete(t *testing.T) {
	review := &domain.Output{PriorFindings: []domain.PriorFindingStatus{
		{Path: "a.go", Line: 1, Status: "fixed", Evidence: "verified"},
		{Path: "b.go", Line: 2, Status: "still_present", Evidence: "verified"},
	}}
	if !historyAccounted(review, 2, "completed") {
		t.Fatal("clean fixed+still_present reconciliation marked history incomplete")
	}
	review.PriorFindings[1].Status = "unclear"
	if historyAccounted(review, 2, "completed") {
		t.Fatal("unclear reconciliation marked history complete")
	}
	if historyAccounted(review, 2, "reconciliation_unavailable") || !historyAccounted(&domain.Output{}, 0, "not_needed") {
		t.Fatal("history accounting state truth table wrong")
	}
}

// Enforcement is independent of the verdict event: an unrelated HIGH fresh
// finding can never stand in for a different still-present prior blocker.
func TestStillPresentRequiresItsOwnSurvivingComment(t *testing.T) {
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 7, Body: "**HIGH**: prior blocker"}}}
	newReview := func(comments ...domain.Comment) *domain.Output {
		return &domain.Output{
			PriorFindings: []domain.PriorFindingStatus{{Path: "a.go", Line: 7, Status: "still_present"}},
			Comments:      comments,
		}
	}
	for _, event := range []string{"REQUEST_CHANGES", "COMMENT", "APPROVE"} {
		review := newReview(domain.Comment{Path: "a.go", Line: 7, Severity: "high", Body: "prior blocker"})
		if state := enforceReconciliationAccounting(review, 0, "completed", event, domain.RepoConfig{}, prev, testLocationPlan(review.Comments...)); state != "completed" {
			t.Fatalf("%s: surviving prior finding degraded reconciliation", event)
		}
	}
	review := newReview(domain.Comment{Path: "z.go", Line: 99, Severity: "high", Body: "unrelated fresh blocker"})
	if state := enforceReconciliationAccounting(review, 1, "completed", "REQUEST_CHANGES", domain.RepoConfig{}, prev, testLocationPlan(review.Comments...)); state != "reconciliation_unavailable" {
		t.Fatalf("unrelated HIGH stood in for the prior blocker: %s", state)
	}
	if review.PriorFindings[0].Status != "unclear" {
		t.Fatalf("unaccounted prior not degraded fail-closed: %+v", review.PriorFindings)
	}
}

func TestHistoryRateCountsGenuineTimeouts(t *testing.T) {
	rows := []queue.ReviewAttempt{
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "timeout", TimeoutCategory: timeoutBudgetExhausted, Effort: 100, ModelMS: 60000, EvidenceComplete: false},
		{Outcome: "timeout", TimeoutCategory: timeoutBudgetExhausted, Effort: 100, ModelMS: 60000, EvidenceComplete: false},
	}
	if got := historyRate(rows, 100); got != 75 {
		t.Fatalf("genuine incomplete timeouts did not add pressure: rate=%d", got)
	}
}

func TestReviewPatchDetailedEnforcesByteLimit(t *testing.T) {
	limit := 48 << 10
	large := strings.Repeat("+x\n", 12000) // 36 KiB per file patch
	pr := &github.PRInfo{
		PatchText: strings.Repeat("x", limit+1000),
		Files: []*github.FileInfo{
			{Path: "a.go", Patch: large},
			{Path: "b.go", Patch: large},
		},
	}
	patch, missing, _ := reviewPatchDetailed(pr, limit)
	if patch == pr.PatchText {
		t.Fatal("oversized uncompact patch bypassed the byte cap")
	}
	if len(patch) > limit {
		t.Fatalf("compact patch exceeds cap: %d > %d", len(patch), limit)
	}
	if len(missing) == 0 {
		t.Fatal("over-budget files were not reported missing")
	}
}

// Rename-and-replace is unambiguous only when the current manifest wins: a
// re-created old.go is itself, while an absent old.go can take one rename hop.
func TestRenameAndReplaceLocationRouting(t *testing.T) {
	newFile := &github.FileInfo{Path: "new.go", PreviousPath: "old.go", Patch: "@@ -0,0 +1 @@\n+package moved"}
	recreatedOld := &github.FileInfo{Path: "old.go", Patch: "@@ -0,0 +1 @@\n+package main"}
	pr := &github.PRInfo{
		Owner: "o", Repo: "r", Number: 7, BaseSHA: "base", HeadSHA: "head",
		Files: []*github.FileInfo{newFile, recreatedOld},
	}
	finding := domain.Comment{Path: "old.go", Line: 1, Severity: "high", Body: "defect", CodeAnchor: "package main"}
	plan := resolveReviewLocations(t.Context(), pr, t.TempDir(), []domain.Comment{finding})
	if len(plan.Inline) != 1 || plan.Inline[0].Path != "old.go" {
		t.Fatalf("re-created old path routed through stale rename: %+v", plan)
	}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, BaseSHA: "base", HeadSHA: "head"}
	if _, err := validateFinalReview(t.Context(), j, pr, &domain.Output{Comments: []domain.Comment{finding}}, domain.RepoConfig{}, plan); err != nil {
		t.Fatalf("final validation re-routed re-created old path: %v", err)
	}

	pr.Files = []*github.FileInfo{newFile}
	moved := domain.Comment{Path: "old.go", Line: 1, Severity: "high", Body: "defect", CodeAnchor: "package moved"}
	plan = resolveReviewLocations(t.Context(), pr, t.TempDir(), []domain.Comment{moved})
	if len(plan.Inline) != 1 || plan.Inline[0].Path != "new.go" {
		t.Fatalf("absent old path did not take the single rename hop: %+v", plan)
	}
}

func TestFormatSummaryFindingsTerminatorProtectsQuotedHeadings(t *testing.T) {
	finding := domain.Comment{
		Path: "a.go", Line: 3, Severity: "high", RootCause: "multi-line\nroot cause",
		Body: "evidence before\n\n### Review convergence advisory\nquoted inside the finding",
	}
	rendered := formatSummaryFindings([]domain.Comment{finding})
	if !strings.Contains(rendered, "\n"+github.SummaryFindingsEndMarker) {
		t.Fatalf("summary findings terminator missing: %q", rendered)
	}
	if !strings.Contains(rendered, "**HIGH** — multi-line root cause\n") {
		t.Fatalf("multi-line title not collapsed into the header: %q", rendered)
	}
	parsed := github.ParseSummaryFindings("review" + rendered + "\n### Review convergence advisory\nreal advisory")
	if len(parsed) != 1 {
		t.Fatalf("terminator-protected finding not parsed: %+v", parsed)
	}
	if !strings.Contains(parsed[0].Body, "quoted inside the finding") {
		t.Fatalf("quoted advisory truncated the finding despite the terminator: %+v", parsed[0])
	}
	legacy := strings.Replace(rendered, "\n"+github.SummaryFindingsEndMarker, "", 1)
	parsed = github.ParseSummaryFindings("review" + legacy + "\n### Review convergence advisory\nreal advisory")
	if len(parsed) != 1 || strings.Contains(parsed[0].Body, "real advisory") {
		t.Fatalf("legacy advisory boundary wrong: %+v", parsed)
	}
}

func TestFitReviewBodyRedactsBeforeCut(t *testing.T) {
	secret := `GITHUB_WEBHOOK_SECRET="deadbeefcafe123456"`
	budget := github.MaxOutboundBodyBytes - 768 // same publication-marker margin as fitReviewBody
	valueAt := strings.Index(secret, "dead")
	prefixLen := budget - valueAt - 4 - 1 // the cut would land inside the credential value
	if prefixLen <= 0 {
		t.Fatalf("bad fixture geometry: %d", prefixLen)
	}
	prose := strings.Repeat("x", prefixLen) + "\n" + secret
	body := fitReviewBody(prose, "", "")
	if strings.Contains(body, "dead") || strings.Contains(body, "GITHUB_WEBHOOK_SECRET") {
		t.Fatalf("secret straddling the body-budget cut survived: %.120q", body)
	}
}

// End-to-end collision handling: phase 1's LOW rediscovery and phase 2's HIGH
// re-verification are the same finding. The published verdict must keep HIGH
// without the parallel location record rejecting the severity update.
func TestPhaseTwoCollisionUpgradesSeverityEndToEnd(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — same defect\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nsame defect details\n"
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"status":"still_present","evidence":"same defect remains"}],"additional_comments":[{"prior_index":0,"path":"b.go","line":1,"severity":"high","body":"same defect","code_anchor":"package main"}]}'
else
  echo '{"summary":"fresh pass rediscovered it as low","comments":[{"path":"b.go","line":1,"severity":"low","body":"same defect","code_anchor":"package main"}]}'
fi
`
	state, _, inline := fixtureReviewRunInline(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`,
		out, "delivery-collision-severity", nil)
	if state != "REQUEST_CHANGES" {
		t.Fatalf("phase 2 HIGH collision did not control the verdict: state=%q inline=%v", state, inline)
	}
	joined := strings.Join(inline, "\n")
	if !strings.Contains(joined, "same defect") {
		t.Fatalf("colliding finding missing from inline evidence: %v", inline)
	}
	if !strings.Contains(joined, "**HIGH**") {
		t.Fatalf("collision severity upgrade did not publish as HIGH: %v", inline)
	}
}
