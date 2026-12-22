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

// convergenceAdvice is strictly post-discovery presentation: it is computed
// only after the verdict is known and never reaches either model pass. When
// a PR keeps requiring changes across consecutive revisions, the most useful
// feedback is no longer another finding — it is the meta-signal that the
// review loop is not converging. Threshold 0 disables the advisory.
func convergenceAdvice(rounds int, prev *github.PreviousReview, head string, comments []domain.Comment, rejected bool, botHandle string) string {
	if rounds <= 0 || !rejected {
		return ""
	}
	count := rejectionStreak(prev, head, "")
	if count < rounds {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n### Review convergence advisory\n")
	fmt.Fprintf(&b, "This PR has now required changes across %d consecutive revisions. ", count)
	if focus := repeatedPath(prev, head, comments); focus != "" {
		fmt.Fprintf(&b, "Findings touched `%s` on at least %d consecutive rounds. ", strings.ReplaceAll(focus, "`", ""), rejectionStreak(prev, head, focus))
	}
	fmt.Fprintf(&b, "Consider narrowing the PR or splitting unrelated changes (`@%s /split`), and consolidate the fixes behind regression tests rather than continuing long back-and-forth rounds.", botHandle)
	return b.String()
}
