package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

type reviewPublication struct {
	id       int64
	outcome  string
	replayed bool
}

type validatedReview struct {
	output         *domain.Output
	locations      locationPlan
	state, outcome string
	target         domain.Review
}

func validateFinalReview(ctx context.Context, j *domain.Review, pr *github.PRInfo, progress *reviewProgress, review *domain.Output, fresh []domain.Comment, policy domain.RepoConfig, locations locationPlan) (validatedReview, error) {
	if ctx.Err() != nil || pr.Owner != j.Owner || pr.Repo != j.Repo || pr.Number != j.PRNumber ||
		pr.HeadSHA != j.HeadSHA || pr.BaseSHA != j.BaseSHA || !sameReviewTarget(pr, pr) ||
		progress.head != j.HeadSHA || progress.base != j.BaseSHA {
		return validatedReview{}, queue.ErrJobCancelled
	}
	out := cloneOutput(review)
	if !progress.sameManifest(pr) || out.Comments == nil || progress.unseen(out) != 0 || !fullCoverage(pr, out) {
		return validatedReview{}, errors.New("final review has incomplete manifest, evidence or coverage")
	}
	if reason := checkFindingSemantics(out); reason != "" {
		return validatedReview{}, errors.New(reason)
	}
	ledger := progress.checkpointLedger()
	if _, reason := applyCheckpointReconciliation(cloneOutput(out), ledger, pr.Files); reason != "" {
		return validatedReview{}, errors.New(reason)
	}
	// Checkpoint reconciliation may enrich a copy; if the actual payload lost
	// severity after adjudication, fail instead of applying a late mutation.
	for _, rec := range ledger {
		if !rec.active() {
			continue
		}
		if !slices.ContainsFunc(out.Comments, func(c domain.Comment) bool {
			return slices.Contains(checkpointRefs(c), rec.ID) && checkpointSeverityRank(c.Severity) >= checkpointSeverityRank(rec.Comment.Severity)
		}) {
			return validatedReview{}, errors.New("final finding lost a checkpoint disposition or severity")
		}
	}
	renames := buildRenameMap(pr.Files)
	used := make([]bool, len(out.Comments))
	for _, finding := range fresh {
		matched := false
		for i, c := range out.Comments {
			a, b := finding, c
			a.Path, b.Path = canonicalPath(a.Path, renames), canonicalPath(b.Path, renames)
			if !used[i] && sameFindingContent(a, b) {
				used[i], matched = true, true
				break
			}
		}
		if !matched {
			return validatedReview{}, errors.New("a fresh finding changed after adjudication")
		}
	}
	if len(locations.Unresolved) != 0 || len(locations.All) != len(out.Comments) {
		return validatedReview{}, errors.New("final review has unresolved finding locations")
	}
	verified := locationPlan{}
	for i, item := range locations.All {
		original := item.Original
		original.Path = canonicalPath(original.Path, renames)
		if !sameComment(item.Original, out.Comments[i]) || !sameFindingContent(original, item.Resolved) ||
			!slices.Equal(checkpointRefs(item.Original), checkpointRefs(item.Resolved)) {
			return validatedReview{}, fmt.Errorf("location record changed finding %d", i+1)
		}
		switch item.Result {
		case locExactInline, locVerifiedRelocatedInline:
			verified.Inline = append(verified.Inline, item.Resolved)
		case locVerifiedSummaryOnly:
			verified.Summary = append(verified.Summary, item.Resolved)
		default:
			return validatedReview{}, fmt.Errorf("location validation incomplete for finding %d", i+1)
		}
	}
	verified.Inline = cloneComments(verified.Inline)
	verified.Summary = cloneComments(verified.Summary)
	out.Comments = verified.verifiedFindings()
	state, outcome := verdict(policy, out.Comments)
	return validatedReview{output: out, locations: verified, state: state, outcome: outcome, target: *j}, nil
}

// Keep the publish entry point tied to a completed validation and use its
// verified findings for inline mapping and confirmed-rejection fallback.
// fitReviewBody composes the published review body so verdict evidence
// survives GitHub's size cap. Free-form model prose is the only section
// shortened — verified findings, follow-ups, advisories, and hidden markers
// keep their full budget. When even the structural sections nearly fill the
// cap the prose is dropped entirely rather than displacing evidence.
func fitReviewBody(prose, prefix, tail string) string {
	// Reserve room for the publication marker appended downstream and the
	// client-side truncation notice should the safety net still engage.
	const margin = 768
	budget := github.MaxOutboundBodyBytes - len(prefix) - len(tail) - margin
	if len(prose) <= budget {
		return prefix + prose + tail
	}
	if budget < 1200 {
		return prefix + tail
	}
	cut := budget
	if cut > len(prose) {
		cut = len(prose)
	}
	for cut > 0 && prose[cut]&0xC0 == 0x80 {
		cut--
	}
	prose = strings.TrimRight(prose[:cut], " \t\r\n") + "\n\n_[review summary truncated to fit GitHub's comment size limit]_"
	return prefix + prose + tail
}

func (r *ReviewUsecase) publishValidatedReview(ctx context.Context, j *domain.Review, pr *github.PRInfo, validated validatedReview, summary, marker, skipLabel string) (reviewPublication, error) {
	if validated.output == nil {
		return reviewPublication{}, errors.New("missing final review validation")
	}
	target := validated.target
	if target.Owner != j.Owner || target.Repo != j.Repo || target.PRNumber != j.PRNumber ||
		target.BaseSHA != j.BaseSHA || target.HeadSHA != j.HeadSHA || target.DeliveryID != j.DeliveryID {
		return reviewPublication{}, queue.ErrJobCancelled
	}
	inline := validated.locations.Inline
	comments := r.gh.MapCommentsToPositions(pr.Files, inline)
	if len(comments) != len(inline) {
		// Keep the entire verified set if an inline transformation failed.
		summary += formatSummaryFindings(inline)
		comments, inline = nil, nil
	}
	return r.publishReviewWithRecovery(ctx, j, pr, strings.ReplaceAll(summary, marker, "")+"\n\n"+marker, comments, inline, validated.state, validated.outcome, marker, skipLabel)
}
