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
 "prior_findings_status":[{"path":"a.go","line":1,"status":"still_present"},{"path":"b.go","line":2,"status":"fixed"},{"path":"wrong.go","line":3,"status":"fixed"}],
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
	for i, want := range []string{"still_present", "fixed", "unclear", "unclear"} {
		if review.PriorFindings[i].Status != want {
			t.Fatal(review.PriorFindings)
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
