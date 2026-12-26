package usecase

import (
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestFindingQuality(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{
		{Path: "store.go", Patch: "@@ -8,2 +8,2 @@\n old\n-rollback()\n+commit()\n@@ -50 +50 @@\n-old\n+new"},
		{Path: "large.go"},
	}}
	good := domain.Comment{RootCause: "commit after error", Baseline: "The failed write previously rolled back.", Path: "store.go", Line: 9, Severity: "high", Body: "A failed write commits a partial record. Roll it back.", Verification: "Fail the second insert. Expect zero rows, currently one persists."}
	for _, tc := range []struct {
		name   string
		change func(*domain.Comment)
		valid  bool
	}{
		{"added", func(c *domain.Comment) {}, true},
		{"invalid severity", func(c *domain.Comment) { c.Severity = "maybe" }, false},
		{"empty explanation", func(c *domain.Comment) { c.Body = "" }, false},
		{"missing path", func(c *domain.Comment) { c.Path = "" }, false},
		{"zero line", func(c *domain.Comment) { c.Line = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := good
			tc.change(&c)
			out := &domain.Output{Summary: "Failed transaction", Comments: []domain.Comment{c, c}}
			reason := checkFindingSemantics(out)
			if (reason == "") != tc.valid {
				t.Fatalf("valid=%t reason=%q", tc.valid, reason)
			}
		})
	}
	// Exact duplicates collapse; location resolution is separate from semantics.
	out := &domain.Output{Comments: []domain.Comment{good, good}}
	out.Comments = dedupeExactFindings(out.Comments)
	if len(out.Comments) != 1 {
		t.Fatal("duplicate finding")
	}
	mapped := new(github.Client).MapCommentsToPositions(pr.Files, []domain.Comment{good})
	if len(mapped) != 1 || !strings.Contains(mapped[0].Body, good.Verification) {
		t.Fatalf("missing verification: %+v", mapped)
	}
	// Exact inline lines resolve; lines outside the diff hunks do not.
	plan := resolveReviewLocations(t.Context(), pr, t.TempDir(), []domain.Comment{good})
	if len(plan.Inline) != 1 {
		t.Fatalf("exact inline not resolved: %+v", plan)
	}
	outside := good
	outside.Line = 10
	plan = resolveReviewLocations(t.Context(), pr, t.TempDir(), []domain.Comment{outside})
	if len(plan.Inline) != 0 {
		t.Fatal("out-of-hunk line resolved inline")
	}
	unknown := good
	unknown.Path = "other.go"
	plan = resolveReviewLocations(t.Context(), pr, t.TempDir(), []domain.Comment{unknown})
	if len(plan.Unresolved) != 1 {
		t.Fatalf("unknown path not unresolved: %+v", plan)
	}
}

func TestRecheckKeepsIndependentFindings(t *testing.T) {
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 1}, {Path: "b.go", Line: 2}, {Path: "c.go", Line: 3}, {Path: "d.go", Line: 4}}}
	fresh := domain.Comment{Path: "a.go", Line: 20, Body: "new failure"}
	review := &domain.Output{Comments: []domain.Comment{fresh}}
	rec, err := parseReconcileOutput("```json\n" + `{
 "prior_findings_status":[{"path":"a.go","line":1,"status":"still_present"},{"path":"b.go","line":2,"status":"fixed","evidence":"now checks err before commit"},{"path":"wrong.go","line":3,"status":"fixed"}],
 "additional_comments":[
 {"prior_index":0,"path":"a.go","line":20,"severity":"high","body":"unrelated old defect on same line"},
 {"prior_index":0,"path":"a.go","line":20,"severity":"high","body":"duplicate"},
 {"prior_index":1,"path":"b.go","line":2,"severity":"high","body":"stale"},
 {"prior_index":2,"path":"c.go","line":3,"severity":"high","body":"wrong location"},
 {"prior_index":99,"path":"a.go","line":1,"severity":"high","body":"unknown"},
 {"path":"a.go","line":1,"severity":"high","body":"missing index"},
 {"prior_index":0,"path":"","line":0,"severity":"","body":""}]
 }` + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	mergeRecheckWithFiles(prev, review, rec, nil)
	if len(review.Comments) != 2 || !sameComment(review.Comments[0], fresh) || review.Comments[1].Body != "unrelated old defect on same line" {
		t.Fatalf("bad merge %+v", review.Comments)
	}
	if len(review.PriorFindings) != 4 {
		t.Fatal(review.PriorFindings)
	}
	// Positional fallback (entries without prior_index) matches by position
	// only when the entry agrees on the file: entry 3 reports wrong.go for
	// the c.go finding, so its "fixed" can never be evidence about c.go —
	// it stays fail-closed unclear. Finding 4 has no entry at all: unclear.
	for i, want := range []string{"still_present", "fixed", "unclear", "unclear"} {
		if review.PriorFindings[i].Status != want {
			t.Fatalf("position %d: got %+v", i, review.PriorFindings)
		}
	}
	// Canonical identity is always the original finding's path/line.
	for i, pf := range review.PriorFindings {
		if pf.Path != prev.Findings[i].Path || pf.Line != prev.Findings[i].Line {
			t.Fatalf("canonical identity rewritten: %+v", pf)
		}
	}
}

func TestRecheckMatchesByPriorIndex(t *testing.T) {
	ptr := func(i int) *int { return &i }
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 10, Side: "RIGHT"}, {Path: "b.go", Line: 20}}}
	review := &domain.Output{}

	// The defect moved from line 10 to line 42: the model reports the NEW
	// line. With prior_index the status still lands on the right finding —
	// a moved line never invalidates verification.
	rec := &reconcileOutput{PriorFindings: []domain.PriorFindingStatus{
		{PriorIndex: ptr(1), Path: "b.go", Line: 77, Status: "fixed", Evidence: "guard added"},
		{PriorIndex: ptr(0), Path: "a.go", Line: 42, Side: "LEFT", Status: "still_present", Evidence: "unchecked err"},
	}}
	coverage := mergeRecheckWithFiles(prev, review, rec, nil)
	if len(review.PriorFindings) != 2 {
		t.Fatal(review.PriorFindings)
	}
	if review.PriorFindings[0].Status != "still_present" || review.PriorFindings[0].Line != 10 || review.PriorFindings[0].Path != "a.go" {
		t.Fatalf("moved-line status lost or identity rewritten: %+v", review.PriorFindings[0])
	}
	if review.PriorFindings[0].Evidence != "unchecked err" {
		t.Fatalf("evidence dropped: %+v", review.PriorFindings[0])
	}
	if review.PriorFindings[0].Side != "RIGHT" {
		t.Fatalf("original public side rewritten: %+v", review.PriorFindings[0])
	}
	if coverage.entries[0].currentSide != "LEFT" {
		t.Fatalf("reported current side not carried: %+v", coverage.entries[0])
	}
	if review.PriorFindings[1].Status != "fixed" || review.PriorFindings[1].Line != 20 {
		t.Fatalf("second finding mismatched: %+v", review.PriorFindings[1])
	}

	// Out-of-range and duplicate indices are rejected — the affected
	// findings stay fail-closed unclear rather than trusting confusion.
	review = &domain.Output{}
	rec = &reconcileOutput{PriorFindings: []domain.PriorFindingStatus{
		{PriorIndex: ptr(0), Path: "a.go", Line: 10, Status: "fixed"},
		{PriorIndex: ptr(0), Path: "a.go", Line: 10, Status: "still_present"},
		{PriorIndex: ptr(5), Path: "b.go", Line: 20, Status: "fixed"},
		{PriorIndex: ptr(-1), Path: "b.go", Line: 20, Status: "fixed"},
	}}
	mergeRecheckWithFiles(prev, review, rec, nil)
	for _, pf := range review.PriorFindings {
		if pf.Status != "unclear" {
			t.Fatalf("duplicate/out-of-range index trusted: %+v", pf)
		}
	}

	// Invalid status strings never survive regardless of indexing.
	review = &domain.Output{}
	rec = &reconcileOutput{PriorFindings: []domain.PriorFindingStatus{
		{PriorIndex: ptr(0), Path: "a.go", Line: 10, Status: "dismissed"},
		{PriorIndex: ptr(1), Path: "b.go", Line: 20, Status: "gone"},
	}}
	mergeRecheckWithFiles(prev, review, rec, nil)
	for _, pf := range review.PriorFindings {
		if pf.Status != "unclear" {
			t.Fatalf("invalid status accepted: %+v", pf)
		}
	}
}

func TestVerdictFailsClosed(t *testing.T) {
	rc := domain.RepoConfig{AutoApprove: true}
	// Unknown severity never approves — the verdict is fail-closed.
	for _, severity := range []string{"", "maybe", "HIGH", "critical"} {
		state, _ := verdict(rc, []domain.Comment{{Path: "a", Line: 1, Severity: severity, Body: "x"}})
		if state == "APPROVE" {
			t.Fatalf("approved unknown severity %q", severity)
		}
	}
	if state, outcome := verdict(rc, []domain.Comment{{Path: "a", Line: 1, Severity: "high", Body: "x"}}); state != "REQUEST_CHANGES" || outcome != "changes_requested" {
		t.Fatal("high severity did not block")
	}
	if state, _ := verdict(rc, nil); state != "APPROVE" {
		t.Fatal("clean review did not approve under auto_approve")
	}
	if state, _ := verdict(domain.RepoConfig{}, nil); state != "COMMENT" {
		t.Fatal("clean review without auto_approve did not comment")
	}
}

// A bare "fixed" claim without disproving evidence restores approval for
// free — it must degrade to unclear and veto allPriorFixed.
func TestFixedRequiresEvidence(t *testing.T) {
	ptr := func(i int) *int { return &i }
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 1}}}
	review := &domain.Output{}
	rec, err := parseReconcileOutput("```json\n" + `{
 "prior_findings_status":[{"prior_index":0,"path":"a.go","line":1,"status":"fixed"}],
 "additional_comments":[]
 }` + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	rec.PriorFindings[0].PriorIndex = ptr(0)
	mergeRecheckWithFiles(prev, review, rec, nil)
	if len(review.PriorFindings) != 1 || review.PriorFindings[0].Status != "unclear" {
		t.Fatalf("empty-evidence fixed not degraded: %+v", review.PriorFindings)
	}

	// The same entry WITH concrete evidence stays fixed.
	review = &domain.Output{}
	rec.PriorFindings[0].Evidence = "parse now rejects empty input at line 12"
	mergeRecheckWithFiles(prev, review, rec, nil)
	if review.PriorFindings[0].Status != "fixed" {
		t.Fatalf("evidenced fixed degraded: %+v", review.PriorFindings)
	}
}
