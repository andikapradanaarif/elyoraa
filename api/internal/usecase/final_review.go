package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

type reviewPublication struct {
	id       int64
	outcome  string
	state    string
	replayed bool
	body     string
	findings []domain.Comment
}

type validatedReview struct {
	output         *domain.Output
	locations      locationPlan
	state, outcome string
	target         domain.Review
}

func validateFinalReview(ctx context.Context, j *domain.Review, pr *github.PRInfo, review *domain.Output, policy domain.RepoConfig, locations locationPlan) (validatedReview, error) {
	if ctx.Err() == context.Canceled {
		return validatedReview{}, queue.ErrJobCancelled
	}
	if ctx.Err() != nil {
		// A deadline is an exhausted job budget, not proof of supersession:
		// recording it as cancellation would hide a failure that operators
		// must be able to inspect and retry.
		return validatedReview{}, ctx.Err()
	}
	if pr.Owner != j.Owner || pr.Repo != j.Repo || pr.Number != j.PRNumber ||
		pr.HeadSHA != j.HeadSHA || pr.BaseSHA != j.BaseSHA {
		return validatedReview{}, queue.ErrJobCancelled
	}
	out := cloneOutput(review)
	if out.Comments == nil {
		return validatedReview{}, errors.New("final review is missing its comments array")
	}
	// Every finding must carry a valid severity and a non-empty body, and must
	// have resolved to either an inline or a verified summary-only location.
	for i, c := range out.Comments {
		if severityRank(c.Severity) == 0 {
			return validatedReview{}, fmt.Errorf("finding %d has invalid severity %q", i+1, c.Severity)
		}
		if strings.TrimSpace(c.Body) == "" {
			return validatedReview{}, fmt.Errorf("finding %d has an empty body", i+1)
		}
	}
	if len(locations.Unresolved) != 0 || len(locations.All) != len(out.Comments) {
		return validatedReview{}, errors.New("final review has unresolved finding locations")
	}
	renames := buildRenameMap(pr.Files)
	byPath := make(map[string]*github.FileInfo, len(pr.Files))
	for _, f := range pr.Files {
		byPath[f.Path] = f
	}
	verified := locationPlan{}
	for i, item := range locations.All {
		original := item.Original
		original.Path = canonicalPathForManifest(original.Path, byPath, renames)
		if !sameComment(item.Original, out.Comments[i]) || !sameFindingContent(original, item.Resolved) {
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
	// Redact before any byte-budget cut: a credential straddling the cut must
	// not become unrecognizable to the outbound redactor and leak as a prefix.
	prose = github.RedactSecrets(prose)
	tail = github.RedactSecrets(tail)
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

func stripCommentProtocolMarkers(c *domain.Comment) {
	c.Body = stripProtocolMarkers(c.Body)
	c.RootCause = stripProtocolMarkers(c.RootCause)
	c.Baseline = stripProtocolMarkers(c.Baseline)
	c.Verification = stripProtocolMarkers(c.Verification)
	c.RegressionTest = stripProtocolMarkers(c.RegressionTest)
}

func (r *ReviewUsecase) publishValidatedReview(ctx context.Context, j *domain.Review, pr *github.PRInfo, validated validatedReview, prose, prefix, notes, tail, marker, skipLabel string, verifiedClean bool) (reviewPublication, error) {
	if validated.output == nil {
		return reviewPublication{}, errors.New("missing final review validation")
	}
	target := validated.target
	if target.Owner != j.Owner || target.Repo != j.Repo || target.PRNumber != j.PRNumber ||
		target.BaseSHA != j.BaseSHA || target.HeadSHA != j.HeadSHA || target.DeliveryID != j.DeliveryID {
		return reviewPublication{}, queue.ErrJobCancelled
	}
	summaryFindings := append([]domain.Comment(nil), validated.locations.Summary...)
	inline := append([]domain.Comment(nil), validated.locations.Inline...)
	// Every model-controlled text field is untrusted: a marker quoted into a
	// cause/baseline/verification line smuggles machine-readable state into
	// the published thread exactly like a finding body would. Stripping here
	// covers both the inline rendering and any summary fallback below.
	for i := range summaryFindings {
		stripCommentProtocolMarkers(&summaryFindings[i])
	}
	for i := range inline {
		stripCommentProtocolMarkers(&inline[i])
	}
	comments := r.gh.MapCommentsToPositions(pr.Files, inline)
	if len(comments) != len(inline) {
		// A position-mapping failure demotes every inline finding into the
		// same single summary findings section — never a second appended copy.
		summaryFindings = append(summaryFindings, inline...)
		comments, inline = nil, nil
	}
	return r.publishReviewWithRecovery(ctx, j, pr, prose, prefix, notes, tail, summaryFindings, comments, inline, validated.state, validated.outcome, marker, skipLabel, verifiedClean)
}
