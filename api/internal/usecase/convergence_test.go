package usecase

import (
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestAdvisoryCountsDistinctRejections(t *testing.T) {
	rejected := func(head, path string) github.ReviewRound {
		return github.ReviewRound{Head: head, ChangesRequested: true, Paths: map[string]bool{path: true}}
	}
	prev := &github.PreviousReview{Rounds: []github.ReviewRound{rejected("e", "a"), rejected("d", "a"), rejected("d", "a"), rejected("c", "a"), rejected("b", "b"), rejected("a", "a")}}
	findings := []domain.Comment{{Path: "b"}, {Path: "a"}}
	plan := &stabilizationPlan{Path: "a", Invariant: "preserve order", Check: "lift first sibling"}
	got := stabilizationAdvice(prev, "e", findings, plan)
	for _, want := range []string{"3 consecutive", "5 consecutive", plan.Invariant, plan.Check} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if stabilizationAdvice(prev, "e", nil, plan) != "" {
		t.Fatal("clean revision received advice")
	}
	if got := stabilizationAdvice(prev, "e", findings[:1], plan); !strings.Contains(got, "5 consecutive") || strings.Contains(got, plan.Check) {
		t.Fatal(got)
	}
	plan.Path = "b"
	if got := stabilizationAdvice(prev, "e", findings, plan); strings.Contains(got, plan.Check) || !strings.Contains(got, "parameterized") {
		t.Fatal(got)
	}
	prev.Rounds[3] = rejected("c", "b")
	if got := stabilizationAdvice(prev, "e", findings, nil); !strings.Contains(got, "5 consecutive") || strings.Contains(got, "parameterized") {
		t.Fatal(got)
	}
	for _, stop := range []github.ReviewRound{{Head: "c"}, rejected("", "a")} {
		prev.Rounds[3] = stop
		if got := stabilizationAdvice(prev, "e", findings, nil); got != "" {
			t.Fatal(got)
		}
	}
}

func TestRecurringFileOnlyInRecheck(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts"}}
	j := &domain.Review{HeadSHA: "c"}
	pr := &github.PRInfo{}
	fresh, err := r.renderPrompt(j, pr, newReviewProgress(pr))
	if err != nil || strings.Contains(fresh, "stabilization") {
		t.Fatalf("fresh prompt: %v", err)
	}
	prev := &github.PreviousReview{}
	review := &domain.Output{Comments: []domain.Comment{{Path: "x"}}}
	for i, head := range []string{"b", "a"} {
		prev.Rounds = append(prev.Rounds, github.ReviewRound{Head: head, ChangesRequested: true, Paths: map[string]bool{"x": true}})
		prompt, err := r.renderReconcilePrompt(j, prev, review, "")
		if err != nil || strings.Contains(prompt, "stabilization") != (i == 1) {
			t.Fatalf("recheck at %d: %v", i, err)
		}
	}
	rec, err := parseReconcileOutput("```json\n{\"stabilization\":false,\"prior_findings_status\":[{\"status\":\"fixed\"}]}\n```")
	if err != nil || len(rec.PriorFindings) != 1 {
		t.Fatal("optional advice broke recheck")
	}
}

func TestGroupFindingsPreservesEvidence(t *testing.T) {
	c := domain.Comment{Path: "a", Line: 2, Severity: "low", RootCause: "lost index", Body: "first", Verification: "check A", Baseline: "old A"}
	d := domain.Comment{Path: "a", Line: 5, Severity: "high", RootCause: c.RootCause, Body: "second", Verification: "check B", Baseline: "old B"}
	otherPath, otherCause := c, c
	otherPath.Path = "b"
	otherCause.RootCause = "stale data"
	got := groupFindings([]domain.Comment{c, otherPath, d, otherCause})
	if len(got) != 3 || got[0].Severity != "high" || !sameComment(got[1], otherPath) || !sameComment(got[2], otherCause) {
		t.Fatalf("%+v", got)
	}
	for _, want := range []string{c.RootCause, c.Body, d.Body, "line 5", c.Verification, d.Verification, c.Baseline, d.Baseline} {
		if !strings.Contains(got[0].Markdown(), want) {
			t.Errorf("lost %q", want)
		}
	}
}
