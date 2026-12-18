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
		{"later hunk", func(c *domain.Comment) { c.Line = 50 }, true},
		{"context near deletion", func(c *domain.Comment) { c.Line = 8 }, true},
		{"omitted patch", func(c *domain.Comment) { c.Path = "large.go" }, true},
		{"outside hunks", func(c *domain.Comment) { c.Line = 10 }, false},
		{"unknown path", func(c *domain.Comment) { c.Path = "other.go" }, false},
		{"missing baseline", func(c *domain.Comment) { c.Baseline = " " }, false},
		{"missing cause", func(c *domain.Comment) { c.RootCause = "" }, false},
		{"missing regression check", func(c *domain.Comment) { c.Verification = " " }, false},
		{"invalid severity", func(c *domain.Comment) { c.Severity = "maybe" }, false},
		{"empty explanation", func(c *domain.Comment) { c.Body = "" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := good
			tc.change(&c)
			out := &domain.Output{Summary: "Failed transaction", HighSeveritySweep: "Checked transaction rollback", Comments: []domain.Comment{c, c}}
			reason := checkFindings(pr, out)
			if (reason == "") != tc.valid {
				t.Fatalf("valid=%t reason=%q", tc.valid, reason)
			}
			if tc.valid && len(out.Comments) != 1 {
				t.Fatal("duplicate finding")
			}
		})
	}
	mapped := new(github.Client).MapCommentsToPositions(pr.Files, []domain.Comment{good})
	if len(mapped) != 1 || !strings.Contains(mapped[0].Body, good.Verification) {
		t.Fatalf("missing verification: %+v", mapped)
	}
	if checkFindings(pr, &domain.Output{Summary: "Clean"}) == "" {
		t.Fatal("missing sweep passed")
	}
}

func TestCheckpointConflictsWithApproval(t *testing.T) {
	final := &domain.Output{Summary: "Clean"}
	saved := &domain.Output{Comments: []domain.Comment{{Body: "lost update"}}}
	if checkSavedFindings(final, saved) == "" || len(final.Comments) != 1 {
		t.Fatal("checkpoint was silently dropped")
	}
	if checkSavedFindings(final, nil) != "" {
		t.Fatal("missing checkpoint should not block review")
	}
}

func TestRecheckKeepsIndependentFindings(t *testing.T) {
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "a.go", Line: 1}, {Path: "b.go", Line: 2}, {Path: "c.go", Line: 3}, {Path: "d.go", Line: 4}}}
	fresh := domain.Comment{Path: "a.go", Line: 20, Body: "new failure"}
	review := &domain.Output{Comments: []domain.Comment{fresh}}
	rec, err := parseReconcileOutput("```json\n" + `{
 "prior_findings_status":[{"path":"a.go","line":1,"status":"still_present"},{"path":"b.go","line":2,"status":"fixed"},{"path":"wrong.go","line":3,"status":"fixed"}],
 "additional_comments":[
 {"prior_index":0,"path":"a.go","line":20,"body":"unrelated old defect on same line"},
 {"prior_index":0,"body":"duplicate"},
 {"prior_index":1,"body":"stale"},
 {"prior_index":2,"body":"wrong location"},
 {"prior_index":99,"body":"unknown"},
 {"body":"missing index"}]
 }` + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	mergeRecheck(prev, review, rec)
	if len(review.Comments) != 2 || review.Comments[0] != fresh || review.Comments[1].Body != "unrelated old defect on same line" {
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

func TestRecheckVerdict(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}}}
	blocker := domain.Comment{RootCause: "stale update", Baseline: "Previously serialized.", Path: "a.go", Line: 1, Severity: "high", Body: "Lost update", Verification: "Retry the same update twice and check the balance."}
	out := &domain.Output{Summary: "Clean", HighSeveritySweep: "Checked writes", PriorFindings: []domain.PriorFindingStatus{{Status: "still_present"}}}
	if finishRecheck(pr, out, 0) == "" {
		t.Fatal("approved an unresolved blocker")
	}
	out.Comments = []domain.Comment{blocker}
	if reason := finishRecheck(pr, out, 0); reason != "" || strings.Contains(out.Summary, "Clean") {
		t.Fatalf("contradictory summary %q, reason %q", out.Summary, reason)
	}
	out.Comments = append(out.Comments, domain.Comment{Path: "unknown"})
	if reason := finishRecheck(pr, out, 1); reason != "" || len(out.Comments) != 1 || out.Comments[0] != blocker {
		t.Fatalf("lost fresh finding: %+v, %s", out, reason)
	}

	out.Comments = []domain.Comment{{Path: "unknown"}, blocker}
	if reason := finishRecheck(pr, out, 0); reason != "" || len(out.Comments) != 1 || out.Comments[0] != blocker || !strings.Contains(out.Summary, "could not be validated") {
		t.Fatalf("lost valid recheck: %+v %s", out, reason)
	}
}
