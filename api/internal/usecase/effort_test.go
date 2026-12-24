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

func TestEarlyEffortGate(t *testing.T) {
	spread := &github.PRInfo{}
	repeated := &github.PRInfo{}
	for i := range 40 {
		name := fmt.Sprintf("pkg%d/main.go", i)
		spread.Files = append(spread.Files, &github.FileInfo{Path: name, Additions: 1, Deletions: 1, Patch: fmt.Sprintf("@@ -1 +1 @@\n-x\n+y%d", i)})
		repeated.Files = append(repeated.Files, &github.FileInfo{Path: name, Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-x\n+y"})
	}
	single := func(name string, n int, patch string) *github.PRInfo {
		return &github.PRInfo{Files: []*github.FileInfo{{Path: name, Additions: n, Patch: patch}}}
	}
	for _, tc := range []struct {
		name               string
		pr                 *github.PRInfo
		mode, trigger, typ string
		minutes, fetches   int
	}{
		{"compact", single("main.go", 80, ""), "deterministic", "", "", 1, 0},
		{"spread", spread, "deterministic", "", "split", 16, 1},
		{"spread triage", spread, "agent", "", "gate", 16, 1},
		{"forced", spread, "agent", "@elyoraa /review", "", 1, 0},
		{"repeated", repeated, "deterministic", "", "", 9, 1},
		{"prose", single("guide.md", 1800, "@@ -0,0 +1,1800 @@\n"+strings.Repeat("+text\n", 1800)), "deterministic", "", "", 6, 1},
		{"missing patch", single("guide.md", 1800, ""), "deterministic", "", "split", 18, 1},
		{"code example", single("guide.md", 1800, "+```go"), "deterministic", "", "split", 18, 1},
		{"fragmented", single("a.go", 1480, strings.Repeat("@@ -1 +1 @@\n+line\n", 4)), "agent", "", "gate", 16, 1},
		// Small multi-topic candidate: 1 file, 100 lines is NOT trivial
		// (>50 lines), so agent mode must route it through the gate even
		// though it is far under budget.
		{"small nontrivial", single("mixed.go", 100, "@@ -1 +1 @@\n+x"), "agent", "", "gate", 1, 0},
		// Trivial fast path: 1 file, 20 lines skips the gate entirely in
		// agent mode — zero extra model cost.
		{"trivial", single("typo.go", 20, "@@ -1 +1 @@\n+x"), "agent", "", "", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: tc.mode, MaxChangedFiles: 50})
			calls := 0
			u.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
				calls++
				return tc.pr, nil
			}
			st := sizeStats{changedFiles: len(tc.pr.Files)}
			for _, f := range tc.pr.Files {
				st.additions += f.Additions
				st.deletions += f.Deletions
			}
			j := domain.Review{TriggerComment: tc.trigger}
			u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, st)
			if j.Type != tc.typ || calls != tc.fetches || j.SizeEstMinutes != tc.minutes || j.SizeLines != st.additions+st.deletions {
				t.Fatalf("job %+v, lookups %d", j, calls)
			}
			if tc.trigger == "" {
				worker := refinedEstimate(tc.pr, &j, 20, nil)
				if worker.EstMinutes != tc.minutes {
					t.Fatalf("worker got %+v", worker)
				}
			}
		})
	}
}

func TestEffortCalibration(t *testing.T) {
	store := queue.NewJournal(nil)
	for _, sample := range []struct {
		repo, model string
		rate        int
	}{{"a", "fast", 120}, {"b", "slow", 45}, {"b", "fast", 200}} {
		for range calibrationMinJobs {
			if err := store.Record(t.Context(), queue.ReviewAttempt{Repo: sample.repo, Model: sample.model, Outcome: "commented", Effort: sample.rate, ModelMS: 60000, EvidenceComplete: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		repo, model string
		want        int
	}{{"a", "fast", 120}, {"a", "slow", 45}, {"a", "new", 100}, {"b", "fast", 200}} {
		if got := calibrationRate(t.Context(), store, tc.repo, tc.model, 100); got != tc.want {
			t.Fatalf("%v: %d", tc, got)
		}
	}
}

func TestTriageGateZeroCostDecisions(t *testing.T) {
	// No crush binary: any attempt to reach the model fails, so a verdict
	// with a reason proves the decision was made locally.
	r := &ReviewUsecase{cfg: &config.Config{}}
	j := &domain.Review{BudgetMinutes: 15}
	prInfo := &github.PRInfo{}

	// Trivially small: review without a model call, and the reason says why.
	got, err := r.triageGate(context.Background(), j, "", prInfo, prSize{Files: 1, Additions: 20, EstMinutes: 1})
	if err != nil || got.Verdict != "review" || !strings.Contains(got.Reason, "trivial") {
		t.Fatalf("trivial: %+v %v", got, err)
	}

	// True manifest truncation: split without a model call.
	got, err = r.triageGate(context.Background(), j, "", prInfo, prSize{Files: 10, Additions: 200, Truncated: true, EstMinutes: 3})
	if err != nil || got.Verdict != "split" {
		t.Fatalf("truncated: %+v %v", got, err)
	}

	// Extreme churn with no mechanical excuse: split without a model call.
	got, err = r.triageGate(context.Background(), j, "", prInfo, prSize{Files: 30, Additions: 9000, EstMinutes: 80})
	if err != nil || got.Verdict != "split" {
		t.Fatalf("extreme: %+v %v", got, err)
	}
}

func TestTriageGateFallbackIsBudgetAware(t *testing.T) {
	// A non-trivial, non-extreme PR whose model pass cannot even start
	// (no crush binary) falls back by budget: under budget reviews, over
	// budget splits. Neither outcome may be mistaken for an agent verdict.
	r := &ReviewUsecase{cfg: &config.Config{
		CrushMaxRetries:    0,
		CrushRetryBackoffs: nil,
		GateTimeout:        2 * time.Second,
	}}
	j := &domain.Review{BudgetMinutes: 15, Owner: "o", Repo: "r", PRNumber: 1}
	prInfo := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go", Additions: 60, Patch: "@@ -1 +1 @@\n+x"}}}
	worktree := t.TempDir()

	// Under budget (effort ~100 lines-ish, est 1 min): fall back to review.
	under := prSize{Files: 3, Additions: 60, Effort: 100, EstMinutes: 1}
	got, err := r.triageGate(context.Background(), j, worktree, prInfo, under)
	if err != nil || got.Verdict != "review" || got.Reason != "" {
		t.Fatalf("under-budget fallback: %+v %v", got, err)
	}

	// Over budget but not extreme (est 20 min vs budget 15, 5x ceiling 75):
	// fall back to split.
	over := prSize{Files: 3, Additions: 1900, Effort: 2000, EstMinutes: 20}
	got, err = r.triageGate(context.Background(), j, worktree, prInfo, over)
	if err != nil || got.Verdict != "split" {
		t.Fatalf("over-budget fallback: %+v %v", got, err)
	}
}

func TestTriageGateAgentVerdictEndToEnd(t *testing.T) {
	// The triage pass runs through the pinned read-only review boundary:
	// a fake crush emitting a verdict block is parsed with its reason and
	// topics, and the prompt it reads carries the compact diff but never
	// the sync tool.
	worktree := t.TempDir()
	promptCapture := filepath.Join(worktree, "prompt.txt")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > "` + promptCapture + `"
printf '\140\140\140json\n{"verdict": "split", "topics": ["auth refactor", "billing bugfix"], "reason": "two unrelated topics bundled in one small PR"}\n\140\140\140\n'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	r.cfg.PromptsDir = "../../prompts"
	r.cfg.GateTimeout = 5 * time.Second
	j := &domain.Review{BudgetMinutes: 15, Owner: "o", Repo: "r", PRNumber: 7, Title: "misc fixes"}
	prInfo := &github.PRInfo{
		PatchText: "diff --git a/auth.go b/auth.go\n@@ -1 +1 @@\n+auth\ndiff --git a/billing.go b/billing.go\n@@ -1 +1 @@\n+billing\n",
		Files: []*github.FileInfo{
			{Path: "auth.go", Additions: 60, Patch: "@@ -1 +1 @@\n+auth"},
			{Path: "billing.go", Additions: 60, Patch: "@@ -1 +1 @@\n+billing"},
		},
	}
	size := prSize{Files: 2, Additions: 120, Effort: 200, EstMinutes: 2}
	got, err := r.triageGate(context.Background(), j, worktree, prInfo, size)
	if err != nil {
		t.Fatalf("triage: %v", err)
	}
	if got.Verdict != "split" || len(got.Topics) != 2 || !strings.Contains(got.Reason, "unrelated") {
		t.Fatalf("verdict: %+v", got)
	}
	prompt, readErr := os.ReadFile(promptCapture)
	if readErr != nil || len(prompt) == 0 {
		t.Fatalf("prompt not captured: %v", readErr)
	}
	if !strings.Contains(string(prompt), "+billing") {
		t.Fatal("compact diff missing from gate prompt")
	}
	if strings.Contains(string(prompt), "mcp__elyoraa__sync") {
		t.Fatal("gate prompt references the sync tool")
	}
}

func TestAgentModeFileCountRouting(t *testing.T) {
	// An 80-file mechanical PR with a complete manifest: deterministic mode
	// splits at the MAX_CHANGED_FILES=50 cap, agent mode sends it to the
	// cohesion gate instead — the file count alone is not evidence of
	// mixed topics.
	mechanical := &github.PRInfo{ChangedFiles: 80}
	for i := range 80 {
		mechanical.Files = append(mechanical.Files, &github.FileInfo{
			Path: fmt.Sprintf("gen/%d.go", i), Additions: 3, Patch: "@@ -1 +1 @@\n+x",
		})
	}
	st := sizeStats{changedFiles: 80, additions: 240}

	agentU := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "agent", MaxChangedFiles: 50})
	agentU.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
		return mechanical, nil
	}
	j := domain.Review{}
	agentU.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, st)
	if j.Type != "gate" {
		t.Fatalf("80-file complete manifest in agent mode: type %q, want gate", j.Type)
	}

	detU := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "deterministic", MaxChangedFiles: 50})
	detU.getPRStats = agentU.getPRStats
	j = domain.Review{}
	detU.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, st)
	if j.Type != "split" {
		t.Fatalf("80 files over deterministic cap: type %q, want split", j.Type)
	}

	// True GitHub API truncation — more raw files than the manifest cap —
	// skips the gate straight to split in agent mode: no verdict is honest
	// without the complete file list.
	j = domain.Review{}
	agentU.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, sizeStats{changedFiles: 350, additions: 700})
	if j.Type != "split" {
		t.Fatalf("api-truncated manifest in agent mode: type %q, want split", j.Type)
	}
}

func TestAgentModeCompleteManifestNotAborted(t *testing.T) {
	// Process-side half of the 80-file contract: applyFileLimit in agent
	// mode must not conflate the configurable cap with API truncation, so
	// incompleteManifestBodyWith stays silent and the review proceeds.
	pr := &github.PRInfo{ChangedFiles: 80}
	for i := range 80 {
		pr.Files = append(pr.Files, &github.FileInfo{Path: fmt.Sprintf("gen/%d.go", i), Additions: 3})
	}
	size := estimatePRSizeWith(pr, 100, nil)
	applyFileLimit(pr, &size, 50, false) // agent mode
	if pr.FilesTruncated {
		t.Fatal("agent mode truncated a complete manifest at the configurable cap")
	}
	r := &ReviewUsecase{cfg: &config.Config{MaxChangedFiles: 50, BotHandle: "elyoraa"}}
	if body := r.incompleteManifestBodyWith(pr, 0); body != "" {
		t.Fatalf("complete-manifest review aborted: %s", body)
	}

	// Deterministic mode is unchanged: the cap still truncates.
	pr2 := &github.PRInfo{ChangedFiles: 80}
	for i := range 80 {
		pr2.Files = append(pr2.Files, &github.FileInfo{Path: fmt.Sprintf("gen/%d.go", i), Additions: 3})
	}
	size2 := estimatePRSizeWith(pr2, 100, nil)
	applyFileLimit(pr2, &size2, 50, true)
	if !pr2.FilesTruncated {
		t.Fatal("deterministic mode ignored the file cap")
	}
	body := r.incompleteManifestBodyWith(pr2, 0)
	if body == "" || !strings.Contains(body, "server limit") {
		t.Fatalf("deterministic cap message wrong: %q", body)
	}

	// True API truncation in agent mode still aborts with the honest reason.
	pr3 := &github.PRInfo{ChangedFiles: 350, FilesTruncated: true}
	for i := range 300 {
		pr3.Files = append(pr3.Files, &github.FileInfo{Path: fmt.Sprintf("f/%d.go", i), Additions: 1})
	}
	body = r.incompleteManifestBodyWith(pr3, 0)
	if body == "" || !strings.Contains(body, "incomplete changed-file list") {
		t.Fatalf("api truncation message wrong: %q", body)
	}
}

func TestSplitPromptRendersGateReason(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{
		PromptsDir:            "../../prompts",
		BotHandle:             "elyoraa",
		PRReviewBudgetMinutes: 15,
	}}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 12, Title: "misc", HeadSHA: "abc123", BaseSHA: "def456"}
	prInfo := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "auth.go", Additions: 50, Patch: "@@ -1 +1 @@\n+a"},
		{Path: "billing.go", Additions: 50, Patch: "@@ -1 +1 @@\n+b"},
	}}
	size := prSize{Files: 2, Additions: 100, Effort: 120, EstMinutes: 2}
	verdict := &gateVerdict{Verdict: "split", Reason: "two unrelated topics bundled", Topics: []string{"auth refactor", "billing bugfix"}}

	out, err := r.renderSplitPrompt(j, prInfo, size, verdict)
	if err != nil {
		t.Fatalf("renderSplitPrompt: %v", err)
	}
	if !strings.Contains(out, "two unrelated topics bundled") {
		t.Fatal("gate reason missing from split prompt")
	}
	if !strings.Contains(out, "auth refactor") || !strings.Contains(out, "billing bugfix") {
		t.Fatal("gate topics missing from split prompt")
	}
	if strings.Contains(out, "mcp__elyoraa__sync") || strings.Contains(out, "git log") {
		t.Fatal("split prompt still instructs sync or git log")
	}

	// Without a verdict the size framing stands alone.
	out, err = r.renderSplitPrompt(j, prInfo, size, nil)
	if err != nil {
		t.Fatalf("renderSplitPrompt: %v", err)
	}
	if strings.Contains(out, "cohesion triage") {
		t.Fatal("gate section rendered without a verdict")
	}
}

func TestFormatSplitProposalGateReason(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", MaxChangedFiles: 50, PRReviewBudgetMinutes: 40}}
	j := domain.Review{Type: "split"}
	pr := github.PRInfo{ChangedFiles: 2}
	size := prSize{Files: 2, EstMinutes: 2}
	verdict := &gateVerdict{Verdict: "split", Reason: "bundles an auth refactor with an unrelated billing fix", Topics: []string{"auth", "billing"}}
	body := r.formatSplitProposal(&j, &pr, size, verdict, "proposal")
	if !strings.Contains(body, "bundles an auth refactor") || !strings.Contains(body, "auth; billing") {
		t.Fatalf("gate reason missing: %s", body)
	}
	// A small mixed-topic PR must not be misframed as a size problem.
	if strings.Contains(body, "exceeds") || strings.Contains(body, "min review budget") {
		t.Fatalf("small mixed-topic split misframed as oversize: %s", body)
	}
}

func TestCounterlessFailedFetchNeverTrivial(t *testing.T) {
	// A counterless webhook (e.g. pull_request_review_comment) whose manifest
	// fetch fails leaves a zero-value size — which must NOT read as a trivial
	// PR. The job still goes to the gate: Process re-measures exactly before
	// any model run.
	u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "agent", MaxChangedFiles: 50})
	u.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
		return nil, fmt.Errorf("api down")
	}
	j := domain.Review{}
	u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, sizeStats{})
	if j.Type != "gate" {
		t.Fatalf("counterless webhook with failed fetch: type %q, want gate", j.Type)
	}
}

func TestFetchedTruncatedManifestRoutesToSplit(t *testing.T) {
	// The truncation signal must come from the fetched manifest even when the
	// webhook carried no counters: gatePRInfo reporting an incomplete file
	// list routes straight to split.
	u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "agent", MaxChangedFiles: 50})
	u.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
		pr := &github.PRInfo{ChangedFiles: 350, FilesTruncated: true}
		for i := range 300 {
			pr.Files = append(pr.Files, &github.FileInfo{Path: fmt.Sprintf("f/%d.go", i), Additions: 2})
		}
		return pr, nil
	}
	j := domain.Review{}
	u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, sizeStats{})
	if j.Type != "split" {
		t.Fatalf("truncated fetched manifest: type %q, want split", j.Type)
	}
}

func TestExtremeCounterChurnFetchesOnce(t *testing.T) {
	// A counter-based estimate past the extreme-churn ceiling already
	// triggers the exact-measurement fetch via mayExceedBudget — a failed
	// fetch must not be retried a second time in the same pass.
	u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "agent", MaxChangedFiles: 50})
	calls := 0
	u.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
		calls++
		return nil, fmt.Errorf("api down")
	}
	j := domain.Review{}
	// 8000 raw lines > 5 x 15 min x 100 lpm = 7500.
	u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, sizeStats{changedFiles: 10, additions: 8000})
	if calls != 1 {
		t.Fatalf("getPRStats called %d times, want exactly 1", calls)
	}
	if j.Type != "gate" {
		t.Fatalf("failed-fetch extreme counters: type %q, want gate (Process re-measures)", j.Type)
	}
}
