package usecase

import (
	"fmt"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// checkFindings validates both semantic completeness and exact inline locations.
// Production review execution uses checkFindingSemantics + resolveReviewLocations
// separately so valid findings outside GitHub's hunk context can publish in the
// formal review body instead of forcing a partial review.
func checkFindings(pr *github.PRInfo, review *domain.Output) string {
	if reason := checkFindingSemantics(review); reason != "" {
		return reason
	}
	review.Comments = dedupeExactFindings(review.Comments)
	if !github.ValidReviewLocations(pr.Files, review.Comments) {
		return "A finding could not be tied to the current diff. Check the reported locations."
	}
	return ""
}

// Do not silently discard a saved blocker on a clean final answer or when a
// partial replacement omits an unretracted high/medium checkpoint.
// Keep missing leads for human review, never as an automatic verdict.
func checkSavedFindings(review, saved *domain.Output) string {
	_, reason := applyCheckpointReconciliation(review, checkpointRecordsFromOutput(saved), nil)
	return reason
}

// Keep valid fresh blockers actionable even if the optional pass submits
// malformed evidence. Never publish a clean summary after adding a blocker.
func finishRecheck(review *domain.Output, freshCount int) string {
	if len(review.Comments) > freshCount {
		for _, extra := range review.Comments[freshCount:] {
			if reason := findingSemantics(extra); reason != "" {
				return reason
			}
		}
		if len(review.Comments) > freshCount {
			if len(review.Comments) == 1 {
				review.Summary = "Rechecking earlier feedback identified one blocking issue."
			} else {
				review.Summary = fmt.Sprintf("The combined review identified %d blocking issues, including findings from earlier feedback.", len(review.Comments))
			}
		}

	}
	if len(review.Comments) == 0 {
		for _, pf := range review.PriorFindings {
			if pf.Status == "still_present" {
				return "A previous issue was marked still present without a corresponding current finding."
			}
		}
	}
	return ""
}

// PriorIndex refers to the zero-based position in the supplied list.
// An old path or line may have moved, and two defects may share a line.
type recheckedComment struct {
	domain.Comment
	PriorIndex *int `json:"prior_index"`
}

func mergeRecheck(prev *github.PreviousReview, review *domain.Output, rec *reconcileOutput) {
	mergeRecheckWithFiles(prev, review, rec, nil)
}

func mergeRecheckWithFiles(prev *github.PreviousReview, review *domain.Output, rec *reconcileOutput, files []*github.FileInfo) bool {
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
	freshIDs := make([]DefectIdentity, 0, len(review.Comments))
	for _, c := range review.Comments {
		freshIDs = append(freshIDs, defectIDFromComment("", 0, c))
	}
	used := map[int]bool{}
	for _, extra := range rec.AdditionalComments {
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
		// Deduplicate exact or unique strong matches against fresh findings so
		// reworded or line-shifted equivalents are not reported twice. Ambiguous
		// matches remain separate.
		extraID := defectIDFromComment("", 0, extra.Comment)
		if idx, conf := findBestDefectMatch(extraID, freshIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) &&
			checkpointSeverityRank(extra.Severity) > 0 && checkpointSeverityRank(extra.Severity) <= checkpointSeverityRank(review.Comments[idx].Severity) {
			continue
		}
		review.Comments = append(review.Comments, extra.Comment)
		freshIDs = append(freshIDs, extraID)
	}
	for i, status := range review.PriorFindings {
		if status.Status != "still_present" || used[i] {
			continue
		}
		idx, conf := findBestDefectMatch(defectIDFromPrior("", 0, prev.Findings[i]), freshIDs, renames)
		if idx < 0 || conf != matchExact && conf != matchStrong {
			return false
		}
	}
	return true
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
