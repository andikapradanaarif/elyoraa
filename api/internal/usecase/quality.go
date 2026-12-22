package usecase

import (
	"slices"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// PriorIndex refers to the zero-based position in the supplied list.
// An old path or line may have moved, and two defects may share a line.
type recheckedComment struct {
	domain.Comment
	PriorIndex *int `json:"prior_index"`
}

// mergeRecheckWithFiles rebuilds prior-finding statuses in input order and
// merges phase 2's additional comments. Duplicates are exact only — same
// canonical path, line, and normalized text — everything semantic is the
// reconcile model's explicit responsibility (it is told what phase 1 found).
func mergeRecheckWithFiles(prev *github.PreviousReview, review *domain.Output, rec *reconcileOutput, files []*github.FileInfo) {
	review.PriorFindings = nil
	for i, f := range prev.Findings {
		pf := domain.PriorFindingStatus{Path: f.Path, Line: f.Line, Status: "unclear"}
		if i < len(rec.PriorFindings) {
			got := rec.PriorFindings[i]
			if got.Path == f.Path && got.Line == f.Line && (got.Status == "fixed" || got.Status == "still_present" || got.Status == "unclear") {
				pf = got
			}
		}
		review.PriorFindings = append(review.PriorFindings, pf)
	}
	renames := buildRenameMap(files)
	used := map[int]bool{}
	for _, extra := range rec.AdditionalComments {
		// Same lightweight schema check as the fresh pass. An invalid extra
		// is dropped rather than failing the whole review: phase 1's verified
		// findings must survive a reconcile-model formatting slip.
		if findingSemantics(extra.Comment) != "" {
			continue
		}
		if extra.PriorIndex == nil {
			continue
		}
		i := *extra.PriorIndex
		if i < 0 || i >= len(review.PriorFindings) || used[i] || review.PriorFindings[i].Status != "still_present" {
			continue
		}
		used[i] = true
		if containsComment(review.Comments, extra.Comment) {
			continue
		}
		if slices.ContainsFunc(review.Comments, func(c domain.Comment) bool {
			return canonicalPath(c.Path, renames) == canonicalPath(extra.Path, renames) &&
				c.Line == extra.Line && normalizeCause(c.Body) == normalizeCause(extra.Body)
		}) {
			continue
		}
		review.Comments = append(review.Comments, extra.Comment)
	}
}

// classifyLifecycle summarizes lifecycle observations strictly post-discovery
// and detects independently rediscovered dismissed findings using only
// exact/small-window matching. Observations feed telemetry and a transparency
// note — fresh evidence is never suppressed.
func classifyLifecycle(files []*github.FileInfo, fresh []domain.Comment, prev *github.PreviousReview, priorStatuses []domain.PriorFindingStatus) (counts map[string]int, rediscoveredDismissed []int) {
	counts = make(map[string]int)
	for _, pf := range priorStatuses {
		switch pf.Status {
		case "fixed":
			counts[lifecycleFixed]++
		case "still_present":
			counts[lifecycleStillPresent]++
		case "dismissed":
			counts[lifecycleDismissed]++
		default:
			counts[lifecycleUnclear]++
		}
	}
	counts[lifecycleNewlyReported] += len(fresh)
	if prev == nil {
		return counts, nil
	}
	renames := buildRenameMap(files)
	for i, c := range fresh {
		for _, d := range prev.Dismissed {
			if rediscovered(c.Path, c.Line, c.RootCause, c.Body, d.Path, d.Line, d.Body, renames) {
				rediscoveredDismissed = append(rediscoveredDismissed, i)
				counts[lifecycleDismissed]++
				break
			}
		}
	}
	return counts, rediscoveredDismissed
}

// Publication policy is independent of the model's choice of wording.
// Fail closed on unknown or malformed severity: never authorize APPROVE.
func verdict(rc domain.RepoConfig, comments []domain.Comment) (event, outcome string) {
	invalidSeverity := false
	for _, c := range comments {
		switch c.Severity {
		case "high":
			return "REQUEST_CHANGES", "changes_requested"
		case "medium":
			if rc.BlockOnSeverity != "high" {
				return "REQUEST_CHANGES", "changes_requested"
			}
		case "low":
			if rc.BlockOnSeverity == "low" {
				return "REQUEST_CHANGES", "changes_requested"
			}
		default:
			invalidSeverity = true
		}
	}
	if invalidSeverity {
		return "COMMENT", "commented"
	}
	if rc.AutoApprove {
		return "APPROVE", "approved"
	}
	return "COMMENT", "commented"
}
