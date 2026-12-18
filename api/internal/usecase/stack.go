package usecase

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Look for a parent only when offering a split. Never change the review
// target or expose sibling PRs to discovery. The cache fetches these refs.
// HEAD itself and all commits already reachable from the base are excluded.
func stackCandidate(ctx context.Context, root string, pr *github.PRInfo) (int, string) {
	if root == "" || !reviewSHA.MatchString(pr.BaseSHA) || !reviewSHA.MatchString(pr.HeadSHA) {
		return 0, ""
	}
	repo := crushRepo{root: root}
	log, err := repo.runReadOnlyGit(ctx, []string{"log", "--first-parent", "--max-count=100", "--format=%H %D", "--decorate=full", "--decorate-refs=refs/remotes/origin/pr/*", pr.BaseSHA + ".." + pr.HeadSHA, "--"})
	if err != nil || len(log) >= 128<<10 {
		return 0, ""
	}
	for line := range strings.SplitSeq(log, "\n") {
		sha, refs, _ := strings.Cut(line, " ")
		if sha == pr.HeadSHA || !reviewSHA.MatchString(sha) {
			continue
		}
		for ref := range strings.SplitSeq(refs, ", ") {
			num, ok := strings.CutPrefix(ref, "refs/remotes/origin/pr/")
			if !ok {
				continue
			}
			if n, err := strconv.Atoi(num); err == nil && n > 0 && n != pr.Number {
				return n, sha
			}
		}
	}
	return 0, ""
}

func (r *ReviewUsecase) stackHint(ctx context.Context, root string, j *domain.Review, pr *github.PRInfo) string {
	if pr.ChangedFiles < 2 {
		return ""
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 10*time.Second {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	n, sha := stackCandidate(ctx, root, pr)
	if n == 0 {
		return ""
	}
	// A cached pull ref may be closed or have moved since the fetch.
	parent, err := r.gh.GetPRMetadata(ctx, j.InstallationID, j.Owner, j.Repo, n)
	if err != nil || parent.Closed || parent.Merged || parent.HeadSHA != sha {
		return ""
	}
	repo := crushRepo{root: root}
	paths, err := repo.git(ctx, []string{"diff", "--name-only", sha, pr.HeadSHA, "--"})
	if err != nil || len(paths) >= 128<<10 || !strings.HasSuffix(paths, "\n") {
		return ""
	}
	count := strings.Count(paths, "\n")
	if count >= pr.ChangedFiles {
		return ""
	}
	return fmt.Sprintf("\n\n**Possible stacked PR** — This branch includes the head of #%d. Using that commit as the base would reduce the diff from %d files to %d. If #%d is the intended parent, check the base branch before splitting.", n, pr.ChangedFiles, count, n)
}
