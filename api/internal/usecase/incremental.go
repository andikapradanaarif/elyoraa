package usecase

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func sameReviewTarget(before, now *github.PRInfo) bool {
	// Title and body edits never change the code under review: a human
	// fixing a typo or a bot updating a checklist must not waste a finished
	// review. Only the revision identity and target shape matter.
	return before != nil && now != nil && !now.IsDraft && !now.Merged && !now.Closed &&
		now.HeadSHA != "" && now.HeadSHA == before.HeadSHA &&
		now.BaseSHA != "" && now.BaseSHA == before.BaseSHA && now.BaseRef == before.BaseRef &&
		now.Author == before.Author && now.ChangedFiles == before.ChangedFiles
}

func protectedPatch(f *github.FileInfo) bool {
	return crushSensitivePath(f.Path) || crushSensitivePath(f.PreviousPath)
}
func omitPatch(f *github.FileInfo) bool {
	return f.MetadataOnly || isGeneratedPath(f.Path) || protectedPatch(f)
}
func omitFilePatch(pr *github.PRInfo, f *github.FileInfo) bool {
	if pr != nil && pr.ExclusionsResolved {
		return f.MetadataOnly || protectedPatch(f)
	}
	return omitPatch(f)
}
func compactPatch(pr *github.PRInfo) bool {
	return pr.PatchTooBig || slices.ContainsFunc(pr.Files, func(f *github.FileInfo) bool { return omitFilePatch(pr, f) })
}

// Prefer complete per-file hunks over a truncated diff. If the PR is
// oversized, pack small patches first to maximize the number of complete patches.
func reviewPatch(pr *github.PRInfo, limit int) (string, []string) {
	patch, missing, _ := reviewPatchDetailed(pr, limit)
	return patch, missing
}

// reviewPatchDetailed also returns binary/zero-text-patch paths separately so
// discovery isn't instructed to retrieve nonexistent text diffs for images.
func reviewPatchDetailed(pr *github.PRInfo, limit int) (string, []string, []string) {
	var missing, binary []string
	files := pr.Files
	if !compactPatch(pr) && len(pr.PatchText) <= limit {
		for _, f := range files {
			if f.Patch == "" {
				if isBinaryFile(f) {
					binary = append(binary, f.Path)
				} else {
					missing = append(missing, f.Path)
				}
			}
		}
		return pr.PatchText, missing, binary
	}
	// Paths are already in the manifest. Reuse its stable indices instead
	// of charging two more path copies against a nearly full byte budget.
	type candidate struct{ index, size int }
	var choices []candidate
	for i, f := range files {
		if f.Patch == "" || omitFilePatch(pr, f) {
			continue
		}
		choices = append(choices, candidate{i, len(f.Patch) + len(fmt.Sprintf("[%d]\n\n", i))})
	}
	slices.SortStableFunc(choices, func(a, b candidate) int { return a.size - b.size })
	included := make([]bool, len(files))
	for _, c := range choices {
		if c.size > limit {
			break
		}
		included[c.index] = true
		limit -= c.size
	}
	var buf strings.Builder
	for i, f := range files {
		if omitFilePatch(pr, f) {
			if isBinaryFile(f) {
				binary = append(binary, f.Path)
			}
			continue
		}
		if !included[i] {
			if isBinaryFile(f) {
				binary = append(binary, f.Path)
			} else {
				missing = append(missing, f.Path)
			}
			continue
		}
		fmt.Fprintf(&buf, "[%d]\n%s\n", i, f.Patch)
	}
	return buf.String(), missing, binary
}

var reviewSHA = regexp.MustCompile("^[0-9a-f]{40}$")

// Only the recheck consumes history. A missing delta must never shrink the
// fresh review or prevent verification of the latest review's findings.
func prepareRecheck(ctx context.Context, root string, j *domain.Review, pr *github.PRInfo, prev *github.PreviousReview, limit int) string {
	if prev == nil || len(prev.Findings)+len(prev.Older) == 0 || !reviewSHA.MatchString(prev.CommitID) ||
		!reviewSHA.MatchString(j.HeadSHA) || prev.CommitID == j.HeadSHA {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	repo := crushRepo{root: root}
	ancestor, err := repo.git(ctx, []string{"merge-base", prev.CommitID, j.HeadSHA})
	if err != nil || strings.TrimSpace(ancestor) != prev.CommitID {
		return ""
	}
	status, err := repo.git(ctx, []string{"diff", "--name-status", prev.CommitID, j.HeadSHA, "--"})
	if err != nil || len(status) >= 128<<10 {
		return ""
	}
	manifest := map[string]bool{}
	for _, f := range pr.Files {
		manifest[f.Path] = !omitFilePatch(pr, f)
	}
	touched := map[string]bool{}
	safePatch := true
	for row := range strings.SplitSeq(strings.TrimSuffix(status, "\n"), "\n") {
		path, ok := strings.CutPrefix(row, "M\t")
		if !ok || !manifest[path] || crushSensitivePath(path) {
			safePatch = false
			continue
		}
		touched[path] = true
	}
	addRegressionChecks(prev, touched)
	if !safePatch || len(prev.Findings) == 0 || len(touched) == 0 || limit <= 0 {
		return ""
	}
	patch, err := repo.git(ctx, []string{"diff", "--patch", prev.CommitID, j.HeadSHA, "--"})
	if err != nil || len(patch) > min(limit, 32<<10) || !strings.Contains(patch, "\n@@ ") {
		return ""
	}
	return patch
}

// Older claims are regression hypotheses only. Keep the latest findings
// first, with at most one extra example per recently modified path.
func addRegressionChecks(prev *github.PreviousReview, touched map[string]bool) {
	remaining := min(5, priorFindingsCap-len(prev.Findings))
	used := map[string]bool{}
	for _, old := range prev.Older {
		if remaining <= 0 {
			break
		}
		if used[old.Path] || !touched[old.Path] {
			continue
		}
		if slices.ContainsFunc(prev.Findings, func(f github.PriorFinding) bool {
			return f.Path == old.Path && f.Body == old.Body
		}) {
			continue
		}
		used[old.Path] = true
		prev.Findings = append(prev.Findings, old)
		remaining--
	}
}
