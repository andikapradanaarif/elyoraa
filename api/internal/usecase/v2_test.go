package usecase

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	for i, j := range variants {
		prompt, err := r.renderPrompt(&j, pr, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"alice", "bob", "carol", "9 rejections", "dismissed", "prior finding", "re-review", "elyoraa-verdict"} {
			if strings.Contains(strings.ToLower(prompt), forbidden) {
				t.Fatalf("variant %d leaked %q into discovery prompt", i, forbidden)
			}
		}
		dir := t.TempDir()
		if err := writeCrushConfig(dir, &crushRepo{url: "http://127.0.0.1:0/mcp", token: "FIXED", base: base, head: head}); err != nil {
			t.Fatal(err)
		}
		cfgBytes, err := os.ReadFile(filepath.Join(dir, "crush.json"))
		if err != nil {
			t.Fatal(err)
		}
		// The coder.md prompt override path is per-run scratch, not job
		// metadata: normalize it before comparing across variants.
		cfgBytes = []byte(strings.ReplaceAll(string(cfgBytes), dir, "$DIR"))
		if strings.Contains(string(cfgBytes), "mem0") {
			t.Fatalf("variant %d enabled mem0 for fresh discovery", i)
		}
		if strings.Contains(string(cfgBytes), "mcp__elyoraa__sync") {
			t.Fatalf("variant %d exposed sync in a pinned review session", i)
		}
		if i == 0 {
			refPrompt, refCfg = prompt, string(cfgBytes)
			continue
		}
		if prompt != refPrompt {
			t.Fatalf("variant %d changed discovery prompt", i)
		}
		if string(cfgBytes) != refCfg {
			t.Fatalf("variant %d changed discovery Crush config", i)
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

func TestDiffPageLineBoundaryAndContinuation(t *testing.T) {
	// Lines of exactly 100 bytes including the newline: 327 lines fit in
	// 32 KiB (327*100 = 32700 < 32768), the 328th does not — the page must
	// stop at the line boundary and continuation must point at the exact
	// first unemitted byte, so consecutive pages reassemble the input with
	// zero skipped or duplicated lines.
	var b strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&b, "line-%04d-%s\n", i, strings.Repeat("x", 89))
	}
	patch := b.String()
	page1, err := diffPage(patch, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page1, "line-0001-") || strings.Contains(page1, "line-0328-") {
		t.Fatalf("page1 wrong span: %.100q", page1)
	}
	if !strings.Contains(page1, "line-0327-") {
		t.Fatalf("page1 dropped the last fitting line")
	}
	marker := "[truncated; continue with offset="
	idx := strings.Index(page1, marker)
	if idx < 0 {
		t.Fatalf("no continuation hint: %.100q", page1)
	}
	offStr := page1[idx+len(marker):]
	offStr = offStr[:strings.Index(offStr, "]")]
	off, err := strconv.ParseInt(offStr, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	// The emitted portion is exactly the bytes before the continuation
	// offset — no gap, no overlap.
	if emitted := strings.TrimSuffix(page1[:idx], ""); len(emitted) != int(off) {
		t.Fatalf("emitted %d bytes but continuation at %d — lines skipped or duplicated", len(emitted), off)
	}
	page2, err := diffPage(patch, off)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(page2, "line-0328-") {
		t.Fatalf("page2 does not resume at the first unemitted line: %.60q", page2)
	}

	// Mid-rune offsets are still rejected.
	if _, err := diffPage("éx", 1); err == nil {
		t.Fatal("accepted mid-rune offset")
	}
	// Overlapping reads are fine — coverage is the model's responsibility.
	if _, err := diffPage(patch, 10); err != nil {
		t.Fatalf("valid overlap rejected: %v", err)
	}
	// A patch shorter than one page returns unannotated.
	short, err := diffPage("a\nb\n", 0)
	if err != nil || short != "a\nb\n" {
		t.Fatalf("short patch altered: %q", short)
	}
	// The 1,000-line cap fires before the byte cap on short lines.
	var many strings.Builder
	for i := 0; i < 1200; i++ {
		many.WriteString("ln\n")
	}
	page, err := diffPage(many.String(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(page, "ln\n") != 1000 || !strings.Contains(page, "continue with offset=3000") {
		t.Fatalf("line cap not enforced: count=%d tail=%.40q", strings.Count(page, "ln\n"), page[len(page)-40:])
	}
}

func TestRediscoveredDismissedTransparency(t *testing.T) {
	// A dismissed finding independently rediscovered by the blind fresh pass
	// is preserved and counted for the transparency note — never suppressed.
	prev := &github.PreviousReview{
		Findings:  []github.PriorFinding{{Path: "new/auth.go", Line: 10, Body: "**Cause** — expired key counted by SCARD"}},
		Dismissed: []github.PriorFinding{{Path: "new/auth.go", Line: 42, Body: "Revoking one device clears all QR tokens\n\n**Cause** — single logout clears account-wide QR tokens", DismissedBy: "owner", DismissedAssoc: "OWNER"}},
	}
	files := []*github.FileInfo{{Path: "new/auth.go", PreviousPath: "old/auth.go"}}
	fresh := []domain.Comment{{Path: "old/auth.go", Line: 44, Severity: "medium", RootCause: "single logout clears account-wide QR tokens", Body: "Still clears account tokens"}}
	counts, rediscoveredIdx := classifyLifecycle(files, fresh, prev, []domain.PriorFindingStatus{{Path: "new/auth.go", Line: 10, Status: "fixed"}})
	if len(rediscoveredIdx) != 1 || rediscoveredIdx[0] != 0 || counts[lifecycleDismissed] != 1 || counts[lifecycleFixed] != 1 {
		t.Fatalf("bad lifecycle: counts=%v rediscovered=%v", counts, rediscoveredIdx)
	}
	// Different text or a distant line is NOT a rediscovery — no fuzzy NLP.
	far := []domain.Comment{{Path: "new/auth.go", Line: 100, Severity: "medium", RootCause: "single logout clears account-wide QR tokens", Body: "x"}}
	_, idx := classifyLifecycle(files, far, prev, nil)
	if len(idx) != 0 {
		t.Fatal("distant line falsely matched as rediscovery")
	}
	// Missing history stays newly_reported.
	noHistCounts, _ := classifyLifecycle(files, fresh, nil, nil)
	if noHistCounts[lifecycleNewlyReported] != 1 {
		t.Fatalf("fabricated history without evidence: %v", noHistCounts)
	}
}

func TestBudgetCalibrationAndTimeoutCategories(t *testing.T) {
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
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "approved", Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "timeout", TimeoutCategory: timeoutCancelled, Effort: 100, ModelMS: 60000, EvidenceComplete: true},
		{Outcome: "timeout", TimeoutCategory: timeoutProviderError, Effort: 100, ModelMS: 60000, EvidenceComplete: true},
	}
	if got := historyRate(rows, 150); got != 150 {
		t.Fatalf("non-genuine timeouts depressed calibration rate: %d", got)
	}
	// Effective model lookup finds ResolvedModel even when configured model is empty.
	store := queue.NewJournal(nil)
	for range calibrationMinJobs {
		_ = store.Record(t.Context(), queue.ReviewAttempt{Repo: "o/r", Model: "", ResolvedModel: "provider/v2", Outcome: "approved", Effort: 80, ModelMS: 60000, EvidenceComplete: true})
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

// A final line with no trailing newline that hits the line-count limit was
// silently dropped — the EOF return skipped the continuation note.
func TestReadPageEOFLineEmitsTruncationNote(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 1001; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	// Drop the trailing newline: line 1001 now ends at EOF.
	content := strings.TrimSuffix(b.String(), "\n")
	page, err := readPage(bufio.NewReader(strings.NewReader(content)), 1, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page, "line 1001") {
		t.Fatal("line 1001 should not fit on the first page")
	}
	if !strings.Contains(page, "[truncated; continue with start_line=1001]") {
		t.Fatalf("dropped EOF line without a continuation note: %.80q", page[len(page)-120:])
	}
}

// "a\nb" has no trailing newline but is complete — paging must not invent
// a second page.
func TestDiffPageNoTrailingNewlineComplete(t *testing.T) {
	page, err := diffPage("a\nb", 0)
	if err != nil {
		t.Fatal(err)
	}
	if page != "a\nb" {
		t.Fatalf("complete input falsely truncated: %q", page)
	}
}

// A 40 KiB single line with no trailing newline must disclose the omission
// even though there is no continuation.
func TestDiffPageOversizedLineAtEOFDisclosesOmission(t *testing.T) {
	patch := strings.Repeat("x", 40<<10) // 40 KiB, no newline anywhere
	page, err := diffPage(patch, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) >= len(patch) {
		t.Fatal("oversized line not cut to the page budget")
	}
	if !strings.Contains(page, "[line exceeds page budget; remainder omitted]") {
		t.Fatalf("omission not disclosed: %.80q", page[len(page)-120:])
	}
}

// A 40 KiB minified match must not abort the search or hide later matches.
func TestSearchMinifiedLineDoesNotHideLaterMatches(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("a", 40<<10) + "needle" + strings.Repeat("b", 40<<10) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "minified.js"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "small.go"), []byte("x := needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	out, err := repo.call(context.Background(), "search", json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "small.go:1:") {
		t.Fatalf("later match hidden by minified line: %.200q", out)
	}
	// The minified match itself is present but truncated per-line.
	if !strings.Contains(out, "minified.js:1:") {
		t.Fatalf("minified match missing entirely: %.200q", out)
	}
	idx := strings.Index(out, "minified.js:1:")
	if end := strings.Index(out[idx:], "\n"); end > 1200 {
		t.Fatalf("match line not truncated: %d bytes", end)
	}
	if !strings.Contains(out, "...") {
		t.Fatal("no truncation ellipsis on the minified match")
	}
}

// Non-pinned git output pages through the offset mechanism — deep history
// must never return unbounded output in one shot.
func TestNonPinnedGitPaging(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "user.email", "fixture@example.com")
	runGit(t, dir, "config", "user.name", "fixture")
	// A huge commit message makes even --no-patch log output exceed a page.
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	bigMessage := "subject\n\n" + strings.Repeat("a line of commit message body text here\n", 1200)
	runGit(t, dir, "commit", "-qm", bigMessage)

	r, err := startCrushRepo(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// log -p output for this commit exceeds a page — it must truncate.
	out, err := r.call(context.Background(), "git", json.RawMessage(`{"args":["log","--max-count=1"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[truncated; continue with offset=") {
		t.Fatalf("unpinned git output not paged: %.80q", out[len(out)-120:])
	}
	if len(out) > toolPageBytes+400 {
		t.Fatalf("git page exceeds budget: %d", len(out))
	}
}
