package usecase

import (
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func convergenceFixture() (*github.PreviousReview, []domain.Comment) {
	rejected := func(head, path string) github.ReviewRound {
		return github.ReviewRound{Head: head, ChangesRequested: true, Paths: map[string]bool{path: true}}
	}
	prev := &github.PreviousReview{Rounds: []github.ReviewRound{rejected("d", "a"), rejected("c", "a"), rejected("b", "a"), rejected("a", "a")}}
	return prev, []domain.Comment{{Path: "a"}}
}

func TestConvergenceAdvice(t *testing.T) {
	prev, findings := convergenceFixture()

	// Triggers at the threshold on a rejected verdict: the current head plus
	// four consecutive prior rejections is a streak of five.
	got := convergenceAdvice(3, prev, "e", findings, true, "elyoraa")
	if !strings.Contains(got, "Review convergence advisory") || !strings.Contains(got, "5 consecutive revisions") {
		t.Fatalf("advisory missing or wrong count: %q", got)
	}
	if !strings.Contains(got, "`a`") {
		t.Fatalf("hotspot missing: %q", got)
	}
	if !strings.Contains(got, "@elyoraa /split") {
		t.Fatalf("split suggestion missing: %q", got)
	}

	// Silent below the threshold: a streak of five passes 3–5 but not 6.
	if convergenceAdvice(6, prev, "e", findings, true, "elyoraa") != "" {
		t.Fatal("advisory fired below threshold")
	}
	if convergenceAdvice(5, prev, "e", findings, true, "elyoraa") == "" {
		t.Fatal("advisory silent at exact threshold")
	}

	// Silent on clean verdicts and when disabled — the advisory is strictly
	// post-discovery and never fires without a rejection.
	if convergenceAdvice(3, prev, "e", findings, false, "elyoraa") != "" {
		t.Fatal("advisory fired on clean verdict")
	}
	if convergenceAdvice(0, prev, "e", findings, true, "elyoraa") != "" {
		t.Fatal("advisory fired when disabled")
	}

	// A broken streak (a clean round in between) resets the count.
	broken := *prev
	broken.Rounds = append([]github.ReviewRound{{Head: "c"}}, prev.Rounds[1:]...)
	if convergenceAdvice(3, &broken, "e", findings, true, "elyoraa") != "" {
		t.Fatal("advisory fired on broken streak")
	}

	// No hotspot section when no single file recurs.
	spread := &github.PreviousReview{Rounds: []github.ReviewRound{
		{Head: "d", ChangesRequested: true, Paths: map[string]bool{"x": true}},
		{Head: "c", ChangesRequested: true, Paths: map[string]bool{"y": true}},
		{Head: "b", ChangesRequested: true, Paths: map[string]bool{"z": true}},
	}}
	got = convergenceAdvice(3, spread, "e", findings, true, "elyoraa")
	if !strings.Contains(got, "convergence advisory") || strings.Contains(got, "consecutive rounds") {
		t.Fatalf("spread hotspot wrongly named: %q", got)
	}
}

func TestConvergenceNeverReachesPhase1(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts"}}
	j := &domain.Review{HeadSHA: "c"}
	pr := &github.PRInfo{}
	fresh, err := r.renderPrompt(j, pr, "", "")
	if err != nil {
		t.Fatalf("fresh prompt: %v", err)
	}
	for _, leak := range []string{"stabilization", "convergence", "rejection", "rounds"} {
		if strings.Contains(strings.ToLower(fresh), leak) {
			t.Fatalf("phase 1 prompt leaks %q", leak)
		}
	}
}

func TestReconcilePromptHasNoStabilization(t *testing.T) {
	r := ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts"}}
	j := &domain.Review{HeadSHA: "c"}
	prev := &github.PreviousReview{Findings: []github.PriorFinding{{Path: "x", Line: 1, Body: "b"}}}
	for i, head := range []string{"b", "a"} {
		prev.Rounds = append(prev.Rounds, github.ReviewRound{Head: head, ChangesRequested: true, Paths: map[string]bool{"x": true}})
		_ = i
	}
	review := &domain.Output{Comments: []domain.Comment{{Path: "x"}}}
	prompt, err := r.renderReconcilePrompt(j, nil, prev, review, "")
	if err != nil {
		t.Fatalf("reconcile prompt: %v", err)
	}
	if strings.Contains(prompt, "stabilization") || strings.Contains(prompt, "stabilisation") {
		t.Fatal("reconcile prompt still carries stabilization machinery")
	}
	// The output schema parses without a stabilization key.
	rec, err := parseReconcileOutput("```json\n{\"prior_findings_status\":[{\"path\":\"x\",\"line\":1,\"status\":\"fixed\"}]}\n```")
	if err != nil || len(rec.PriorFindings) != 1 {
		t.Fatal("recheck output broken without stabilization")
	}
}
