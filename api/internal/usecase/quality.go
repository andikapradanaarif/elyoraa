package usecase

import (
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// PriorIndex refers to the zero-based position in the supplied list.
// An old path or line may have moved, and two defects may share a line.
type recheckedComment struct {
	domain.Comment
	PriorIndex *int `json:"prior_index"`
}

// reconciliationCoverage carries the phase 2 evidence needed to prove that a
// still-present prior is represented by the FINAL post-filter comment set.
// PriorFindings keeps the original path/line as its public identity; these
// entries separately remember where phase 2 says the defect lives now and
// which merged extra accounted for it.
type reconciliationCoverage struct {
	entries map[int]reconciledPriorCoverage
	byPath  map[string]*github.FileInfo
	renames map[string]string
}

type reconciledPriorCoverage struct {
	currentPath string
	currentLine int
	currentSide string
	comment     domain.Comment
	hasComment  bool
}

func newReconciliationCoverage(files []*github.FileInfo) *reconciliationCoverage {
	byPath := make(map[string]*github.FileInfo, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	return &reconciliationCoverage{
		entries: make(map[int]reconciledPriorCoverage),
		byPath:  byPath,
		renames: buildRenameMap(files),
	}
}

func (c *reconciliationCoverage) canonical(path string) string {
	if c == nil {
		return path
	}
	return canonicalPathForManifest(path, c.byPath, c.renames)
}

func (c *reconciliationCoverage) setCurrent(index int, path string, line int, side string) {
	if c == nil || path == "" || line <= 0 {
		return
	}
	entry := c.entries[index]
	entry.currentPath, entry.currentLine, entry.currentSide = path, line, side
	c.entries[index] = entry
}

func (c *reconciliationCoverage) setComment(index int, comment domain.Comment) {
	if c == nil {
		return
	}
	entry := c.entries[index]
	entry.comment, entry.hasComment = comment, true
	c.entries[index] = entry
}

func normalizedDiffSide(side string) string {
	if strings.EqualFold(strings.TrimSpace(side), "LEFT") {
		return "LEFT"
	}
	return "RIGHT"
}

type resolvedPriorStatus struct {
	Status       string
	Evidence     string
	ReportedPath string
	ReportedLine int
	ReportedSide string
}

// resolvePriorStatuses is the single status-resolution rule for phase 2:
// prior_index is the finding's identity, duplicate or out-of-range indices
// are ignored, and an indexless entry may only fill the same positional
// prior when it agrees on the canonical file. The returned slice is always
// parallel to prev.Findings; unresolved entries stay fail-closed unclear.
func resolvePriorStatuses(prev *github.PreviousReview, rec *reconcileOutput, files []*github.FileInfo) []resolvedPriorStatus {
	count := 0
	if prev != nil {
		count = len(prev.Findings)
	}
	out := make([]resolvedPriorStatus, count)
	for i := range out {
		out[i].Status = "unclear"
	}
	if prev == nil || rec == nil {
		return out
	}
	validStatus := func(s string) bool {
		return s == "fixed" || s == "still_present" || s == "unclear"
	}
	claims := map[int]int{}
	for _, got := range rec.PriorFindings {
		if got.PriorIndex != nil {
			claims[*got.PriorIndex]++
		}
	}
	byIndex := map[int]domain.PriorFindingStatus{}
	for _, got := range rec.PriorFindings {
		if got.PriorIndex == nil || !validStatus(got.Status) {
			continue
		}
		i := *got.PriorIndex
		if i < 0 || i >= len(prev.Findings) || claims[i] != 1 {
			continue
		}
		if _, taken := byIndex[i]; !taken {
			byIndex[i] = got
		}
	}
	renames := buildRenameMap(files)
	byPath := make(map[string]*github.FileInfo, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	for i, f := range prev.Findings {
		var got *domain.PriorFindingStatus
		if indexed, ok := byIndex[i]; ok {
			got = &indexed
		} else if i < len(rec.PriorFindings) && rec.PriorFindings[i].PriorIndex == nil && validStatus(rec.PriorFindings[i].Status) &&
			canonicalPathForManifest(rec.PriorFindings[i].Path, byPath, renames) == canonicalPathForManifest(f.Path, byPath, renames) {
			got = &rec.PriorFindings[i]
		}
		if got == nil {
			continue
		}
		out[i].Status, out[i].Evidence = got.Status, got.Evidence
		out[i].ReportedPath, out[i].ReportedLine, out[i].ReportedSide = got.Path, got.Line, got.Side
		if out[i].Status == "fixed" && strings.TrimSpace(out[i].Evidence) == "" {
			out[i].Status, out[i].Evidence = "unclear", ""
		}
	}
	return out
}

// mergeRecheckWithFiles rebuilds prior-finding statuses in input order and
// merges phase 2's additional comments. Duplicates are exact only — same
// canonical path, side, line, and normalized text — everything semantic is the
// reconcile model's explicit responsibility (it is told what phase 1 found).
func mergeRecheckWithFiles(prev *github.PreviousReview, review *domain.Output, rec *reconcileOutput, files []*github.FileInfo) *reconciliationCoverage {
	coverage := newReconciliationCoverage(files)
	renames, byPath := coverage.renames, coverage.byPath
	resolved := resolvePriorStatuses(prev, rec, files)
	review.PriorFindings = nil
	for i, f := range prev.Findings {
		pf := domain.PriorFindingStatus{Path: f.Path, Line: f.Line, Side: f.Side, Status: resolved[i].Status, Evidence: resolved[i].Evidence}
		coverage.setCurrent(i, resolved[i].ReportedPath, resolved[i].ReportedLine, resolved[i].ReportedSide)
		review.PriorFindings = append(review.PriorFindings, pf)
	}
	used := map[int]bool{}
	for _, extra := range rec.AdditionalComments {
		// Post-run reconcile validation normally rejects invalid extras before
		// this merge. This remains defensive for direct uses of the merge helper.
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
		exact := -1
		for idx, c := range review.Comments {
			if sameComment(c, extra.Comment) {
				exact = idx
				break
			}
		}
		if exact >= 0 {
			coverage.setComment(i, review.Comments[exact])
			continue
		}
		collides := false
		collisionIdx := -1
		for idx, c := range review.Comments {
			if canonicalPathForManifest(c.Path, byPath, renames) != canonicalPathForManifest(extra.Path, byPath, renames) ||
				normalizedDiffSide(c.Side) != normalizedDiffSide(extra.Side) ||
				c.Line != extra.Line || normalizeCause(c.Body) != normalizeCause(extra.Body) {
				continue
			}
			collides = true
			collisionIdx = idx
			// The same finding rediscovered at a lower severity must not
			// shadow phase 2's higher-severity verification.
			if severityRank(extra.Severity) > severityRank(c.Severity) {
				review.Comments[idx].Severity = extra.Severity
			}
			break
		}
		if collides {
			coverage.setComment(i, review.Comments[collisionIdx])
			continue
		}
		review.Comments = append(review.Comments, extra.Comment)
		coverage.setComment(i, extra.Comment)
	}
	return coverage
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

// isBlockingSeverity mirrors verdict's policy for a single severity: which
// findings can request changes under this repo's configuration. Unknown
// severity is blocking — severity confusion never weakens a gate.
func isBlockingSeverity(rc domain.RepoConfig, severity string) bool {
	switch severity {
	case "high":
		return true
	case "medium":
		return rc.BlockOnSeverity != "high"
	case "low":
		return rc.BlockOnSeverity == "low"
	default:
		return true
	}
}

// priorFindingBlocking reports whether a carried prior finding is blocking
// under the repo's current policy, parsed from the published "**SEVERITY**:"
// body prefix. An unreadable prefix is blocking — a finding whose severity
// cannot be determined never earns an approval pass.
func priorFindingBlocking(rc domain.RepoConfig, body string) bool {
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "**") {
		return true
	}
	rest := body[2:]
	end := strings.Index(rest, "**:")
	if end < 0 {
		return true
	}
	return isBlockingSeverity(rc, strings.ToLower(rest[:end]))
}
