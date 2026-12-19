package usecase

import (
	"fmt"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// These checks establish traceability. Only a reviewer can establish that
// the reported trigger is reachable and the proposed check is meaningful.
func checkFindings(pr *github.PRInfo, review *domain.Output) string {
	if strings.TrimSpace(review.HighSeveritySweep) == "" || strings.TrimSpace(review.Summary) == "" {
		return "The assessment or high-impact check was missing."
	}
	seen := make(map[domain.Comment]bool)
	unique := make([]domain.Comment, 0, len(review.Comments))
	for _, c := range review.Comments {
		if !slices.Contains([]string{"high", "medium", "low"}, c.Severity) || c.Line <= 0 || strings.TrimSpace(c.Body) == "" || strings.TrimSpace(c.Verification) == "" {
			return "A finding lacked a valid location, severity, explanation or regression check."
		}
		if strings.TrimSpace(c.RootCause) == "" || strings.TrimSpace(c.Baseline) == "" {
			return "A finding lacked a root cause or comparison with the base revision."
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		unique = append(unique, c)
	}
	if !github.ValidReviewLocations(pr.Files, unique) {
		return "A finding could not be tied to the current diff. Check the reported locations."
	}
	review.Comments = unique
	return ""
}

// Do not silently discard a saved blocker on a clean final answer.
// Keep it as a lead for human review, never as an automatic verdict.
func checkSavedFindings(review, saved *domain.Output) string {
	if saved != nil && len(saved.Comments) > 0 && len(review.Comments) == 0 {
		review.Comments = saved.Comments
		return "The final answer omitted all checkpointed findings. Treat these leads as unconfirmed."
	}
	return ""
}

// Keep valid fresh blockers actionable even if the optional pass submits
// malformed evidence. Never publish a clean summary after adding a blocker.
func finishRecheck(pr *github.PRInfo, review *domain.Output, freshCount int) string {
	if len(review.Comments) > freshCount {
		// The normal path validates all locations against one diff index.
		// Isolate malformed extras only when that batch failed.
		incomplete := false
		if reason := checkFindings(pr, review); reason != "" {
			valid := review.Comments[:freshCount:freshCount]
			for _, extra := range review.Comments[freshCount:] {
				candidate := *review
				candidate.Comments = []domain.Comment{extra}
				if checkFindings(pr, &candidate) == "" {
					valid = append(valid, extra)
				}
			}
			if len(valid) == 0 {
				return reason
			}
			review.Comments = valid
			incomplete = true
		}
		if len(review.Comments) > freshCount {
			if len(review.Comments) == 1 {
				review.Summary = "Rechecking earlier feedback identified one blocking issue."
			} else {
				review.Summary = fmt.Sprintf("The combined review identified %d blocking issues, including findings from earlier feedback.", len(review.Comments))
			}
		}
		if incomplete {
			review.Summary += "\n\nSome findings from the recheck could not be validated. Only verified findings are shown."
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
	review.PriorFindings = nil
	for i, f := range prev.Findings {
		pf := domain.PriorFindingStatus{Path: f.Path, Line: f.Line, Status: "unclear"}
		if i < len(rec.PriorFindings) {
			got := rec.PriorFindings[i]
			if got.Path == f.Path && got.Line == f.Line && (got.Status == "fixed" || got.Status == "still_present") {
				pf = got
			}
		}
		review.PriorFindings = append(review.PriorFindings, pf)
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
		if !slices.Contains(review.Comments, extra.Comment) {
			review.Comments = append(review.Comments, extra.Comment)
		}
	}
}

// Publication policy is independent of the model's choice of wording.
func verdict(rc domain.RepoConfig, comments []domain.Comment) (event, outcome string) {
	for _, c := range comments {
		if c.Severity == "high" || rc.BlockOnSeverity == "low" || c.Severity == "medium" && rc.BlockOnSeverity != "high" {
			return "REQUEST_CHANGES", "changes_requested"
		}
	}
	if rc.AutoApprove {
		return "APPROVE", "approved"
	}
	return "COMMENT", "commented"
}
