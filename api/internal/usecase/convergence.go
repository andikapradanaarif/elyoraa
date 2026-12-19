package usecase

import (
	"fmt"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Count distinct reviewed revisions including the current rejected revision.
// A retry on the same SHA is not another failed fix. A clean verdict resets
// the sequence. A path streak is evidence of churn, not of a repeated bug.
func rejectionStreak(prev *github.PreviousReview, head, path string) int {
	if prev == nil {
		return 1
	}
	seen := map[string]bool{head: true}
	for _, round := range prev.Rounds {
		if !round.ChangesRequested || round.Head == "" {
			break
		}
		if seen[round.Head] {
			continue
		}
		if path != "" && !round.Paths[path] {
			break
		}
		seen[round.Head] = true
	}
	return len(seen)
}

// Ask about one hotspot only, in the existing recheck time budget.
func repeatedPath(prev *github.PreviousReview, head string, comments []domain.Comment) string {
	best, n := "", 2
	for _, c := range comments {
		if count := rejectionStreak(prev, head, c.Path); count > n {
			best, n = c.Path, count
		}
	}
	return best
}

type stabilizationPlan struct {
	Path      string `json:"path"`
	Invariant string `json:"invariant"`
	Check     string `json:"check"`
}

func stabilizationAdvice(prev *github.PreviousReview, head string, comments []domain.Comment, plan *stabilizationPlan) string {
	if len(comments) == 0 {
		return ""
	}
	focus := repeatedPath(prev, head, comments)
	count := rejectionStreak(prev, head, "")
	if focus == "" && count < 5 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n### Before the next revision (advisory)\n")
	if focus != "" {
		fmt.Fprintf(&b, "Findings touched `%s` on at least %d consecutive revisions. ", strings.ReplaceAll(focus, "`", ""), rejectionStreak(prev, head, focus))
		if plan != nil && plan.Path == focus && strings.TrimSpace(plan.Invariant) != "" && strings.TrimSpace(plan.Check) != "" && len(plan.Invariant)+len(plan.Check) <= 600 {
			fmt.Fprintf(&b, "\n\n**Behavior to preserve** — %s\n\n**Regression test** — %s", plan.Invariant, plan.Check)
		} else {
			b.WriteString("Combine the reported cases into a parameterized regression test and check adjacent inputs against the same contract.")
		}
	}
	if count >= 5 {
		if focus != "" {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Elyoraa requested changes on at least %d consecutive revisions. Revisit the design before adding another special case. Keep the fix scoped to the original feature and move independent work to a separate PR.", count)
	}
	return b.String()
}

// Group only explicit matches within a file. Never lose a distinct trigger,
// regression check or higher severity when combining related manifestations.
func groupFindings(comments []domain.Comment) []domain.Comment {
	type key struct{ path, cause string }
	index := map[key]int{}
	severity := map[string]int{"low": 1, "medium": 2, "high": 3}
	out := make([]domain.Comment, 0, len(comments))
	for _, c := range comments {
		k := key{c.Path, normalizeCause(c.RootCause)}
		i, ok := index[k]
		if !ok || k.cause == "" {
			index[k] = len(out)
			out = append(out, c)
			continue
		}
		group := &out[i]
		if severity[c.Severity] > severity[group.Severity] {
			group.Severity = c.Severity
		}
		group.Body += fmt.Sprintf("\n\n**Also at line %d** — %s", c.Line, c.Body)
		if group.Baseline != c.Baseline {
			group.Baseline += fmt.Sprintf("\n- Line %d — %s", c.Line, c.Baseline)
		}
		if group.Verification != c.Verification {
			group.Verification += fmt.Sprintf("\n- Line %d — %s", c.Line, c.Verification)
		}
		if c.RegressionTest != "" && group.RegressionTest != c.RegressionTest {
			if group.RegressionTest == "" {
				group.RegressionTest = c.RegressionTest
			} else {
				group.RegressionTest += "\n- " + c.RegressionTest
			}
		}
	}
	return out
}
