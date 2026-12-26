package usecase

import (
	"fmt"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"

	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestEstimatePRSize(t *testing.T) {
	info := &github.PRInfo{
		Files: []*github.FileInfo{
			{Path: "a.go", Additions: 100, Deletions: 50},
			{Path: "b.go", Additions: 200, Deletions: 0},
		},
	}
	s := estimatePRSize(info, 100)
	if s.Files != 2 || s.Additions != 300 || s.Deletions != 50 {
		t.Fatalf("bad totals: %+v", s)
	}
	// 350 lines / 100 lpm = 3.5 -> 4 min (ceiling)
	if s.EstMinutes != 4 {
		t.Fatalf("EstMinutes = %d, want 4", s.EstMinutes)
	}
}

func TestEstimatePRSizeExcludesGenerated(t *testing.T) {
	info := &github.PRInfo{
		Files: []*github.FileInfo{
			{Path: "main.go", Additions: 10, Deletions: 5},
			{Path: "go.sum", Additions: 9000, Deletions: 9000},
			{Path: "api.pb.go", Additions: 4000, Deletions: 0},
			{Path: "vendor/foo/bar.go", Additions: 5000, Deletions: 0},
		},
	}
	s := estimatePRSize(info, 100)
	if s.GeneratedFiles != 3 {
		t.Fatalf("GeneratedFiles = %d, want 3", s.GeneratedFiles)
	}
	if s.Additions != 10 || s.Deletions != 5 {
		t.Fatalf("generated lines leaked into estimate: %+v", s)
	}
	if s.EstMinutes != 1 {
		t.Fatalf("EstMinutes = %d, want 1", s.EstMinutes)
	}
}

func TestEstimateFromCounts(t *testing.T) {
	// Webhook-payload counters: no per-file data, generated files included.
	s := estimateFromCounts(1200, 400, 12, 100, 50)
	if s.Files != 12 || s.EstMinutes != 16 {
		t.Fatalf("bad estimate: %+v", s)
	}
	if !s.tooBig(15) {
		t.Fatal("1600 lines should exceed 15min budget")
	}

	// File count over the fetch cap counts as truncated even with few lines.
	s = estimateFromCounts(200, 100, 60, 100, 50)
	if !s.Truncated || !s.tooBig(15) {
		t.Fatalf("60 files > 50 cap should be too big: %+v", s)
	}
}

func TestPRSizeTooBig(t *testing.T) {
	s := prSize{EstMinutes: 20}
	if !s.tooBig(15) {
		t.Fatal("20min > 15min budget should be too big")
	}
	s.EstMinutes = 15
	if s.tooBig(15) {
		t.Fatal("15min == 15min budget should not be too big")
	}
	s.EstMinutes = 3
	s.Truncated = true
	if !s.tooBig(15) {
		t.Fatal("truncated file list should always be too big")
	}
	s.Truncated = true
	if s.tooBig(0) {
		t.Fatal("zero budget disables the gate")
	}
}

func TestClassifyOversize(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
		want    oversizeAction
	}{
		{"empty (auto-review)", "", oversizePropose},
		{"plain mention", "@elyoraa what do you think?", oversizePropose},
		{"create issues", "@elyoraa create the issues", oversizeCreate},
		{"break it down", "yes, break it down please", oversizeCreate},
		{"go ahead", "go ahead", oversizeCreate},
		{"review anyway", "@elyoraa review anyway", oversizeReview},
		{"rereview", "@elyoraa rereview", oversizeReview},
		{"re-review", "@elyoraa re-review", oversizeReview},
		{"full review", "please do a full review", oversizeReview},
		{"review wins over create", "don't split it, just review anyway", oversizeReview},
		{"bare breakdown is not acceptance", "breakdown", oversizePropose},
		{"negated split", "don't split", oversizePropose},
		{"negated create issues", "do not create issues", oversizePropose},
		{"negated breakdown", "don't like this breakdown", oversizePropose},
		{"affirmative breakdown", "yes, use this breakdown", oversizeCreate},
		{"negation bounded to prior sentence", "It's not too big.\n@elyoraa go ahead and split it", oversizeCreate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyOversize(tc.trigger); got != tc.want {
				t.Fatalf("classifyOversize(%q) = %v, want %v", tc.trigger, got, tc.want)
			}
		})
	}
}

func TestRefinedEstimate(t *testing.T) {
	// Enqueue estimate came from raw webhook counters (generated included);
	// per-file data refines it by the same ratio.
	j := &domain.Review{SizeEstMinutes: 20, SizeLines: 2000}
	info := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "a.go", Additions: 100, Deletions: 100}, // real: 200 lines
		{Path: "go.sum", Additions: 900, Deletions: 900},
	}}
	s := refinedEstimate(info, j, 100, nil)
	// 20min * 200/2000 = 2min — generated lines dominated the raw count.
	if s.EstMinutes != 2 {
		t.Fatalf("refined EstMinutes = %d, want 2", s.EstMinutes)
	}
	if s.tooBig(15) {
		t.Fatal("should demote: refined estimate under budget")
	}

	// No enqueue stats → keep the fallback-rate estimate.
	j2 := &domain.Review{}
	s = refinedEstimate(info, j2, 100, nil)
	if s.EstMinutes != 2 {
		t.Fatalf("fallback EstMinutes = %d, want 2", s.EstMinutes)
	}
}

// The repo's .gitattributes linguist marks join the path heuristics when the
// worktree is readable — generated files the markers miss are still excluded.
func TestGitattributesGenerated(t *testing.T) {
	attrs := `
# comment
*.pb.go linguist-generated
contract/openapi.yaml linguist-generated=true
web/dist/** linguist-vendored
**/fixtures/** linguist-generated
docs/* linguist-documentation
`
	m := gitattrMatcher([]byte(attrs))
	if m == nil {
		t.Fatal("expected a matcher")
	}
	for _, p := range []string{
		"api.pb.go",
		"pkg/api.pb.go",
		"contract/openapi.yaml",
		"web/dist/app.js",
		"web/dist/sub/app.js",
		"test/fixtures/big.json",
		"a/b/fixtures/deep/x.json",
	} {
		if !m(p) {
			t.Fatalf("%q should match linguist patterns", p)
		}
	}
	for _, p := range []string{"main.go", "docs/guide.md", "web/src/app.js", "contract/api.yaml"} {
		if m(p) {
			t.Fatalf("%q must not match", p)
		}
	}

	// The matcher combines with the built-in heuristics in estimation.
	info := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "main.go", Additions: 100, Deletions: 0},
		{Path: "contract/openapi.yaml", Additions: 5000, Deletions: 0},
	}}
	s := estimatePRSizeWith(info, 100, m)
	if s.GeneratedFiles != 1 || s.Additions != 100 {
		t.Fatalf("gitattributes-marked file not excluded: %+v", s)
	}

	if gitattrMatcher([]byte("*.go\n")) != nil {
		t.Fatal("no linguist marks → nil matcher")
	}
}

func TestIsGeneratedPath(t *testing.T) {
	for _, p := range []string{
		"vendor/github.com/x/y.go",
		"go.sum",
		"pkg/api.pb.go",
		"web/app.min.js",
		"sub/PACKAGE-LOCK.JSON",
		"ui/node_modules/lib/index.js",
		// nexus#553: a lockfile-heavy PR must not be measured by raw lines.
		"bun.lock",
		"packages/api/bun.lockb",
		"uv.lock",
		".terraform.lock.hcl",
		"backoffice/src/routeTree.gen.ts",
		"proto/gen/api.pb.cc",
		"src/generated/client.go",
		"app/__generated__/Query.graphql.ts",
		"Package.resolved",
	} {
		if !isGeneratedPath(p) {
			t.Fatalf("%q should be generated", p)
		}
	}
	for _, p := range []string{
		"main.go",
		"internal/usecase/review.go",
		"README.md",
		"go.mod",
		"file.lock.go", "pkg/go.sum.go", "ungenerated/bar.go", "redistribution/foo.go",
		"docs/deadlock.md",  // "lock" alone is not a lockfile
		"src/blocklist.go",  // idem
		"scripts/gen.ts",    // *.gen.* needs a leading dot segment
		"docs/generated.md", // a file named generated*, not a generated/ dir
	} {
		if isGeneratedPath(p) {
			t.Fatalf("%q should not be generated", p)
		}
	}
}

func TestRenderSplitPrompt(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{
		PromptsDir:            "../../prompts",
		BotHandle:             "elyoraa",
		PRReviewBudgetMinutes: 15,
	}}
	j := &domain.Review{
		Owner:    "o",
		Repo:     "r",
		PRNumber: 12,
		Title:    "Huge refactor",
		Author:   "alice",
		Body:     "moves everything",
		HeadSHA:  "abc123",
		BaseSHA:  "def456",
	}
	prInfo := &github.PRInfo{
		Files: []*github.FileInfo{
			{Path: "a.go", Additions: 800, Deletions: 900, Status: "modified"},
		},
		PatchTooBig: true,
	}
	size := prSize{Files: 42, Additions: 800, Deletions: 900, EstMinutes: 17, Truncated: true}

	out, err := r.renderSplitPrompt(j, prInfo, size, nil)
	if err != nil {
		t.Fatalf("renderSplitPrompt: %v", err)
	}
	for _, want := range []string{
		"Huge refactor", "15 min", "42", "a.go",
		`"diff","def456...abc123","--","<file>"`, "truncated",
		"File and line counts above are partial",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("split prompt missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "<no value>") {
		t.Fatalf("prompt has unresolved template keys:\n%s", out)
	}
	// Propose mode must not instruct issue creation.
	if strings.Contains(out, "create_issues") {
		t.Fatal("propose mode should not mention create_issues block")
	}

	if !strings.Contains(out, "proposal_markdown") {
		t.Fatal("missing proposal schema")
	}
}

func TestSplitProposalReason(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", MaxChangedFiles: 50, PRReviewBudgetMinutes: 40}}
	j := domain.Review{Type: "split"}
	pr := github.PRInfo{ChangedFiles: 68, ReviewableFiles: 68}
	size := prSize{Files: 50, EstMinutes: 13, Truncated: true}
	if !size.tooBig(40) {
		t.Fatal("incomplete manifest should still trigger the gate")
	}
	body := r.formatSplitProposal(&j, &pr, size, nil, "proposal")
	if !strings.Contains(body, "68 files") || !strings.Contains(body, "limit is 50") || strings.Contains(body, "13 min") || strings.Contains(body, "exceeds") || !strings.Contains(body, "MAX_CHANGED_FILES") {
		t.Fatal(body)
	}
	pr.ChangedFiles = 0
	pr.ReviewableFiles = 0
	if body := r.formatSplitProposal(&j, &pr, size, nil, "proposal"); !strings.Contains(body, "incomplete") || strings.Contains(body, "/review") {
		t.Fatal(body)
	}
	size.Truncated = false
	size.EstMinutes = 41
	if body := r.formatSplitProposal(&j, &pr, size, nil, "proposal"); !strings.Contains(body, "41 min exceeds the 40 min") || !strings.Contains(body, "/review") {
		t.Fatal(body)
	}
	j.Origin = domain.OriginDispatched
	if body := r.formatSplitProposal(&j, &pr, size, nil, "proposal"); strings.Contains(body, "exceeds") {
		t.Fatal(body)
	}
}

func TestReviewOverrideRequiresCompleteManifest(t *testing.T) {
	cfg := &config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 40, PRLinesPerMinute: 100, MaxChangedFiles: 50, BotHandle: "reviewbot"}
	u := testWebhookUsecase(cfg)
	r := ReviewUsecase{cfg: cfg}
	for _, trigger := range []string{"@reviewbot /review", "@reviewbot please re-review"} {
		j := domain.Review{TriggerComment: trigger}
		pr := &github.PRInfo{ChangedFiles: 59, ReviewableFiles: 59, FilesTruncated: true}
		for i := range 59 {
			pr.Files = append(pr.Files, &github.FileInfo{Path: fmt.Sprintf("f%d.go", i), Additions: 1})
		}
		u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, pr, sizeStats{})
		if !j.IsReview() {
			t.Fatalf("expected explicit review for %s", trigger)
		}
		body := r.incompleteManifestBodyWith(pr, 0)
		for _, want := range []string{"no verdict", "59 files", "limit is 50", "@reviewbot /split", "parent branch"} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %s in %s", want, body)
			}
		}
		pr.ChangedFiles = 50
		pr.ReviewableFiles = 50
		if got := r.incompleteManifestBodyWith(pr, 0); !strings.Contains(got, "incomplete") || strings.Contains(got, "MAX_CHANGED_FILES") {
			t.Fatal(got)
		}
		pr.FilesTruncated = false
		if got := r.incompleteManifestBodyWith(pr, 0); got != "" {
			t.Fatal(got)
		}
	}
}
