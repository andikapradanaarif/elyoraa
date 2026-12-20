package usecase

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestDiscoveryIndependenceMetamorphic(t *testing.T) {
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	pr := &github.PRInfo{
		BaseSHA: base, HeadSHA: head,
		Title: "Update token cleanup",
		Body:  "Removes stale QR tokens on logout.",
		Files: []*github.FileInfo{
			{Path: "auth/logout.go", Additions: 20, Deletions: 5, Status: "modified", Patch: "@@ -1,3 +1,5 @@\n func logout() {\n+clearTokens()\n }"},
			{Path: "auth/logout_test.go", Additions: 15, Deletions: 0, Status: "modified", Patch: "@@ -1,2 +1,4 @@\n func TestLogout() {}"},
		},
	}
	r := &ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts", MaxPatchBytes: 100_000, BotHandle: "elyoraa"}}

	// Vary irrelevant historical job metadata — discovery prompt, MCP config,
	// and required coverage must stay byte-for-byte identical.
	variants := []domain.Review{
		{Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: head, BaseSHA: base, Title: pr.Title, Body: pr.Body, Author: "alice", Origin: domain.OriginAuto},
		{Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: head, BaseSHA: base, Title: pr.Title, Body: pr.Body, Author: "bob", TriggerComment: "@elyoraa please re-review after 9 rejections", TriggerAuthor: "lead", TriggerAssociation: "OWNER", Origin: domain.OriginMentionKeyword, PriorBotReply: true},
		{Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: head, BaseSHA: base, Title: pr.Title, Body: pr.Body, Author: "carol", TriggerComment: "@elyoraa /review (prior finding dismissed as low severity)", TriggerAuthor: "reviewer", Origin: domain.OriginDispatched},
	}

	var refPrompt, refCfg string
	var refOffsets []string
	for i, j := range variants {
		p := newReviewProgress(pr)
		prompt, err := r.renderPrompt(&j, pr, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"alice", "bob", "carol", "9 rejections", "dismissed", "prior finding", "re-review", "elyoraa-verdict"} {
			if strings.Contains(strings.ToLower(prompt), forbidden) {
				t.Fatalf("variant %d leaked %q into discovery prompt", i, forbidden)
			}
		}
		dir := t.TempDir()
		if err := writeCrushConfig(dir, &crushRepo{url: "http://127.0.0.1:0/mcp", token: "FIXED", progress: p}, false); err != nil {
			t.Fatal(err)
		}
		cfgBytes, err := os.ReadFile(filepath.Join(dir, "crush.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(cfgBytes), "mem0") {
			t.Fatalf("variant %d enabled mem0 for fresh discovery", i)
		}
		p.start(time.Now().Add(time.Minute))
		offsets := make([]string, 0, len(p.offsets))
		for k := range p.offsets {
			offsets = append(offsets, k)
		}
		slices.Sort(offsets)
		if i == 0 {
			refPrompt, refCfg, refOffsets = prompt, string(cfgBytes), offsets
			continue
		}
		if prompt != refPrompt {
			t.Fatalf("variant %d changed discovery prompt", i)
		}
		if string(cfgBytes) != refCfg {
			t.Fatalf("variant %d changed discovery Crush config", i)
		}
		if !slices.Equal(offsets, refOffsets) {
			t.Fatalf("variant %d changed coverage offsets: %v vs %v", i, offsets, refOffsets)
		}
	}
}

func TestGitattrNegationAndBinaryFiles(t *testing.T) {
	decide := gitattrDecision([]byte("*.gen.go linguist-generated=true\ngenerated/hand.go -linguist-generated\n*.pb.go linguist-generated=false\n"))
	for _, tc := range []struct {
		path     string
		excluded bool
		explicit bool
	}{
		{"api/foo.gen.go", true, true},
		{"generated/hand.go", false, true},
		{"proto/msg.pb.go", false, true},
		{"pkg/main.go", false, false},
	} {
		ex, exp := decide(tc.path)
		if ex != tc.excluded || exp != tc.explicit {
			t.Errorf("%s: got (%t,%t) want (%t,%t)", tc.path, ex, exp, tc.excluded, tc.explicit)
		}
	}

	excl := func(p string) bool {
		if ex, exp := decide(p); exp {
			return ex
		}
		return isGeneratedPath(p)
	}
	pr := &github.PRInfo{
		ExclusionsResolved: true,
		Files: []*github.FileInfo{
			{Path: "generated/hand.go", Additions: 100, Patch: "@@ -1 +1 @@\n+hand()", MetadataOnly: excl("generated/hand.go")},
			{Path: "api/foo.gen.go", Additions: 500, MetadataOnly: excl("api/foo.gen.go")},
			{Path: "assets/logo.png", Additions: 0, Deletions: 0, Status: "modified", MetadataOnly: excl("assets/logo.png")},
		},
	}
	size := estimatePRSizeWith(pr, 100, excl)
	if size.GeneratedFiles != 1 || size.BinaryFiles != 1 || size.Additions != 100 {
		t.Fatalf("unexpected size: %+v", size)
	}
	patch, missing, binary := reviewPatchDetailed(pr, 10_000)
	if !strings.Contains(patch, "+hand()") || len(missing) != 0 || !slices.Equal(binary, []string{"assets/logo.png"}) {
		t.Fatalf("patch=%q missing=%v binary=%v", patch, missing, binary)
	}
}

func TestDiffPageUTF8AndOverlapGuard(t *testing.T) {
	// Multi-byte UTF-8 rune right around 64 KiB boundary, long enough that
	// overlapping read at offset 10 still stops well before EOF.
	prefix := strings.Repeat("a", diffPageBytes-1)
	tail := strings.Repeat("t", 100)
	patch := prefix + "é" + tail
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "utf8.txt", Patch: patch, Additions: 1}}}
	p := newReviewProgress(pr)
	p.requirePatches(pr, []string{"utf8.txt"})
	p.start(time.Now().Add(time.Minute))

	// Mid-rune offset rejected cleanly.
	if _, err := p.diffPage("utf8.txt", patch, diffPageBytes); err == nil {
		t.Fatal("accepted mid-rune UTF-8 offset")
	}
	page1, err := p.diffPage("utf8.txt", patch, 0)
	if err != nil || !strings.Contains(page1, "offset=65535") {
		t.Fatalf("bad page1 split: %v", err)
	}
	// Re-reading an overlapping earlier page cannot complete the file.
	if _, err := p.diffPage("utf8.txt", patch, 10); err != nil {
		t.Fatalf("valid overlap rejected: %v", err)
	}
	if _, pending := p.offsets["utf8.txt"]; !pending {
		t.Fatal("overlapping page falsely completed evidence")
	}
	page2, err := p.diffPage("utf8.txt", patch, diffPageBytes-1)
	if err != nil || page2 != "é"+tail {
		t.Fatalf("bad page2: %q err=%v", page2, err)
	}
	if _, pending := p.offsets["utf8.txt"]; pending {
		t.Fatal("missing EOF completion")
	}
}

func TestCoveragePlanOrderingAndCompleteness(t *testing.T) {
	pr := &github.PRInfo{
		Files: []*github.FileInfo{
			{Path: "README.md", Additions: 20},
			{Path: "auth/token_store.go", Additions: 40, Patch: "@@ -1 +1 @@\n+tx.Begin()"},
			{Path: "assets/icon.webp"},
			{Path: "service/worker_test.go", Additions: 100},
			{Path: "pkg/math.go", Additions: 10},
		},
	}
	items := buildCoveragePlan(pr)
	if len(items) != len(pr.Files) {
		t.Fatalf("coverage plan dropped files: %d vs %d", len(items), len(pr.Files))
	}
	if items[0].Path != "auth/token_store.go" || items[0].Tier != "high" {
		t.Fatalf("expected auth/token_store.go ranked high first, got %+v", items)
	}
	formatted := formatCoveragePlan(items)
	if !strings.Contains(formatted, "auth/token_store.go") {
		t.Fatalf("missing high-risk file in formatted plan: %s", formatted)
	}
}

func TestDefectIdentityAndLifecycle(t *testing.T) {
	renames := map[string]string{"old/auth.go": "new/auth.go"}
	a := defectIDFromComment("o/r", 1, domain.Comment{Path: "new/auth.go", Line: 42, Symbol: "Logout", RootCause: "single logout clears account-wide QR tokens", Body: "Revoking one device clears all QR tokens"})
	b := defectIDFromComment("o/r", 1, domain.Comment{Path: "old/auth.go", Line: 108, Symbol: "Logout", RootCause: "single logout clears account-wide QR tokens", Body: "Moved after rename"})
	if conf := matchDefects(a, b, renames); conf != matchExact {
		t.Fatalf("rename exact match failed: %s", conf)
	}
	reworded := defectIDFromComment("o/r", 1, domain.Comment{Path: "new/auth.go", Line: 55, Symbol: "Logout", RootCause: "logout clears all account QR tokens unconditionally", Body: "Device logout clears account-wide QR tokens"})
	if conf := matchDefects(a, reworded, renames); conf != matchStrong {
		t.Fatalf("reworded strong match failed: %s", conf)
	}
	unrelated := defectIDFromComment("o/r", 1, domain.Comment{Path: "new/auth.go", Line: 42, Symbol: "Login", RootCause: "missing rate limit on login", Body: "Allows brute force"})
	if conf := matchDefects(a, unrelated, renames); conf == matchExact || conf == matchStrong {
		t.Fatalf("unrelated defect on same line merged: %s", conf)
	}
	// Tied strong candidates must downgrade to ambiguous.
	if idx, conf := findBestDefectMatch(a, []DefectIdentity{reworded, reworded}, renames); idx != -1 || conf != matchAmbiguous {
		t.Fatalf("tie did not downgrade to ambiguous: idx=%d conf=%s", idx, conf)
	}

	// Dismissed finding independently rediscovered must be preserved, not suppressed.
	prev := &github.PreviousReview{
		Findings:  []github.PriorFinding{{Path: "new/auth.go", Line: 10, Body: "**Cause** — expired key counted by SCARD"}},
		Dismissed: []github.PriorFinding{{Path: "new/auth.go", Line: 42, Body: "**Cause** — single logout clears account-wide QR tokens", DismissedBy: "owner", DismissedAssoc: "OWNER"}},
	}
	fresh := []domain.Comment{{Path: "new/auth.go", Line: 42, Severity: "medium", RootCause: "single logout clears account-wide QR tokens", Body: "Still clears account tokens"}}
	counts, rediscovered := classifyLifecycle("o/r", 1, nil, fresh, prev, []domain.PriorFindingStatus{{Path: "new/auth.go", Line: 10, Status: "fixed"}})
	if len(rediscovered) != 1 || rediscovered[0] != 0 || counts[lifecycleDismissed] != 1 || counts[lifecycleFixed] != 1 {
		t.Fatalf("bad lifecycle: counts=%v rediscovered=%v", counts, rediscovered)
	}
	// Missing history stays newly_reported (never fabricated previously_missed).
	noHistCounts, _ := classifyLifecycle("o/r", 1, nil, fresh, nil, nil)
	if noHistCounts[lifecycleNewlyReported] != 1 || noHistCounts[lifecyclePreviouslyMissed] != 0 {
		t.Fatalf("fabricated history without evidence: %v", noHistCounts)
	}
}

func TestCheckpointPartialOmissionAndVerdictFailClosed(t *testing.T) {
	blocker := domain.Comment{Path: "a.go", Line: 10, Severity: "high", RootCause: "race on shared map", Body: "Concurrent write panic"}
	other := domain.Comment{Path: "b.go", Line: 2, Severity: "low", RootCause: "unused flag", Body: "Minor issue"}
	final := &domain.Output{Comments: []domain.Comment{other}}
	saved := &domain.Output{Comments: []domain.Comment{blocker}}
	if reason := checkSavedFindings(final, saved); reason == "" || len(final.Comments) != 2 {
		t.Fatalf("dropped unretracted blocking checkpoint when another comment existed: %q %+v", reason, final.Comments)
	}
	// Reworded equivalent satisfies checkpoint without false conflict.
	reworded := domain.Comment{Path: "a.go", Line: 15, Severity: "high", RootCause: "race on shared map", Body: "Concurrent write panic on map"}
	final2 := &domain.Output{Comments: []domain.Comment{reworded}}
	if reason := checkSavedFindings(final2, saved); reason != "" {
		t.Fatalf("false conflict on reworded checkpoint: %q", reason)
	}
	// Unknown/malformed severity must never authorize APPROVE.
	if ev, _ := verdict(domain.RepoConfig{AutoApprove: true, BlockOnSeverity: "medium"}, []domain.Comment{{Severity: "critical"}}); ev == "APPROVE" {
		t.Fatalf("malformed severity authorized approval: %s", ev)
	}
	if ev, _ := verdict(domain.RepoConfig{AutoApprove: true, BlockOnSeverity: "medium"}, []domain.Comment{{Severity: ""}}); ev == "APPROVE" {
		t.Fatalf("empty severity authorized approval: %s", ev)
	}
}

func TestBudgetCalibrationAndTimeoutCategories(t *testing.T) {
	alloc := planReviewBudget(40*time.Minute, true)
	if alloc.Understanding != 4*time.Minute || alloc.Exploration != 8*time.Minute || alloc.Reconciliation != 4*time.Minute || alloc.FinalizeReserve != time.Minute {
		t.Fatalf("unexpected allocation: %+v", alloc)
	}
	if got := effectiveBudgetMinutes(40, 30*time.Minute); got != 29 {
		t.Fatalf("effectiveBudgetMinutes failed to cap below timeout: got %d want 29", got)
	}
	if cat := classifyTimeoutCategory("job timeout", nil); cat != timeoutBudgetExhausted || !isGenuineBudgetFailure(cat) {
		t.Fatalf("unexpected job timeout category: %s", cat)
	}
	for _, nonBudget := range []string{"canceled", "deterministic: insufficient_quota", "transient: 503", "transient: i/o timeout", "attempt timeout"} {
		if cat := classifyTimeoutCategory(nonBudget, nil); isGenuineBudgetFailure(cat) {
			t.Fatalf("%q misclassified as genuine budget failure: %s", nonBudget, cat)
		}
	}
	// Non-genuine timeouts must not depress calibration rate.
	rows := []queue.ReviewAttempt{
		{Outcome: "approved", Effort: 100, ModelMS: 60000},
		{Outcome: "approved", Effort: 100, ModelMS: 60000},
		{Outcome: "approved", Effort: 100, ModelMS: 60000},
		{Outcome: "timeout", TimeoutCategory: timeoutCancelled, Effort: 100, ModelMS: 60000},
		{Outcome: "timeout", TimeoutCategory: timeoutProviderError, Effort: 100, ModelMS: 60000},
	}
	if got := historyRate(rows, 150); got != 150 {
		t.Fatalf("non-genuine timeouts depressed calibration rate: %d", got)
	}
	// Effective model lookup finds ResolvedModel even when configured model is empty.
	store := queue.NewJournal(nil)
	for range calibrationMinJobs {
		_ = store.Record(t.Context(), queue.ReviewAttempt{Repo: "o/r", Model: "", ResolvedModel: "provider/v2", Outcome: "approved", Effort: 80, ModelMS: 60000})
	}
	_ = store.Record(t.Context(), queue.ReviewAttempt{Repo: "o/r", Outcome: "cancelled"})
	if got := calibrationRate(t.Context(), store, "o/r", "", 150); got != 80 {
		t.Fatalf("expected resolved-model calibration 80, got %d", got)
	}
	// Repeated genuine timeouts count skips cancelled/provider failures.
	_ = store.Record(context.Background(), queue.ReviewAttempt{Repo: "o/r", Number: 9, Head: "h1", Outcome: "timeout", TimeoutCategory: timeoutBudgetExhausted})
	_ = store.Record(context.Background(), queue.ReviewAttempt{Repo: "o/r", Number: 9, Head: "h1", Outcome: "timeout", TimeoutCategory: timeoutCancelled})
	_ = store.Record(context.Background(), queue.ReviewAttempt{Repo: "o/r", Number: 9, Head: "h1", Outcome: "timeout", TimeoutCategory: timeoutBudgetExhausted})
	if n := repeatedBudgetFailures(t.Context(), store, "o/r", 9, "h1"); n != 2 {
		t.Fatalf("expected 2 genuine timeouts, got %d", n)
	}

	// Verify bounded labels on new metrics.
	reg := metrics.New()
	reg.IncTimeoutCategory("arbitrary-user-input")
	reg.IncLifecycleState("arbitrary-state")
	reg.IncRecheckStatus("weird")
	reg.IncSplitEvent("unknown_event")
	reg.IncReviewTokens("input", 500)
	reg.IncGrowthAdvisory()
	reg.IncCheckpointRetraction()
	rw := httptest.NewRecorder()
	reg.Handler(rw, nil)
	out := rw.Body.String()
	for _, want := range []string{`category="other"`, `state="unclear"`, `status="unclear"`, `event="other"`, `kind="input"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing bounded metric %s in:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{"arbitrary-user-input", "arbitrary-state", "unknown_event"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("unbounded label leaked: %s", forbidden)
		}
	}
}

func TestDismissCommandAndGrowthBreakdown(t *testing.T) {
	if !isDismissMention("@elyoraa /dismiss", "elyoraa") {
		t.Fatal("exact dismiss failed")
	}
	if !isDismissMention("@Elyoraa /dismiss intentional contract", "elyoraa") {
		t.Fatal("reasoned dismiss failed")
	}
	if isDismissMention("please review @elyoraa /dismiss", "elyoraa") {
		t.Fatal("non-leading dismiss matched")
	}

	// Verify docs/prod/test breakdown in growth advisory.
	info := &github.PRInfo{
		BaseRef: "main", HeadSHA: "h2",
		Files: []*github.FileInfo{
			{Path: "editor.ts", Additions: 220},
			{Path: "editor.test.ts", Additions: 180},
			{Path: "docs/guide.md", Additions: 40},
		},
	}
	prev := &github.PreviousReview{
		FirstHead: "h1",
		FirstBody: (reviewScope{total: 150, outsideTests: 100}).footer(true, "main"),
		Rounds:    []github.ReviewRound{{Head: "h1", ChangesRequested: true}},
	}
	got := scopeSummary(t.Context(), "", prev, info, false, true, nil)
	for _, want := range []string{"production/other: 220", "tests: 180", "docs: 40"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}
