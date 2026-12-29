package usecase

// Failure taxonomy and small publication helpers that survive the recovery
// subsystem cleanup. The review pipeline no longer posts partial reviews: a
// run either publishes a verified verdict or fails cleanly with an honest
// user-visible note.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Closed set of timeout/failure categories for calibration filtering and
// bounded Prometheus telemetry.
const (
	timeoutNone               = "none"
	timeoutModel              = "model_timeout"
	timeoutAttempt            = "attempt_timeout"
	timeoutBudgetExhausted    = "budget_exhausted"
	timeoutProviderError      = "provider_error"
	timeoutTool               = "tool_timeout"
	timeoutPrep               = "prep_timeout"
	timeoutManifestTruncation = "manifest_truncation"
	timeoutCancelled          = "cancelled"
	timeoutSuperseded         = "superseded"
	timeoutShutdown           = "shutdown"
	timeoutPublicationFailed  = "publication_failed"
	timeoutMalformedOutput    = "malformed_output"
)

// Lifecycle observation states for journal telemetry. These are observations,
// never verdict inputs.
const (
	lifecycleNewlyReported = "newly_reported"
	lifecycleStillPresent  = "still_present"
	lifecycleFixed         = "fixed"
	lifecycleDismissed     = "dismissed"
	lifecycleUnclear       = "unclear"
)

// classifyTimeoutCategory maps a Crush failure reason onto the closed taxonomy.
// Cancellations, supersessions, shutdowns, and provider/network errors MUST NOT
// teach the throughput calibrator that the model is slow.
func classifyTimeoutCategory(reason string, parentCtxErr error) string {
	switch {
	case parentCtxErr == context.Canceled:
		return timeoutCancelled
	case reason == "job timeout":
		return timeoutBudgetExhausted
	case reason == "attempt timeout":
		return timeoutAttempt
	case reason == "malformed output", reason == "no output":
		return timeoutMalformedOutput
	case reason == "canceled":
		return timeoutCancelled
	case strings.HasPrefix(reason, "deterministic: "), strings.HasPrefix(reason, "transient: "), reason == "authentication status", reason == "preflight", reason == "binary not found", reason == "unrecognized error output":
		return timeoutProviderError
	case strings.Contains(reason, "timeout"), strings.Contains(reason, "deadline"):
		if strings.Contains(reason, "tool") {
			return timeoutTool
		}
		return timeoutModel
	case reason == "":
		return timeoutNone
	default:
		return timeoutProviderError
	}
}

// isGenuineBudgetFailure reports whether a timeout category reflects real
// review-budget pressure rather than cancellation or infrastructure failure.
func isGenuineBudgetFailure(category string) bool {
	return category == timeoutBudgetExhausted || category == timeoutModel
}

// repeatedBudgetFailures counts consecutive genuine timeout/budget failures on
// the same PR head so we recommend splitting instead of retrying blindly.
func repeatedBudgetFailures(ctx context.Context, store *queue.Journal, repo string, pr int, head string) int {
	if store == nil || repo == "" || pr <= 0 || head == "" {
		return 0
	}
	rows, err := store.Recent(ctx, repo, pr, 10)
	if err != nil {
		return 0
	}
	count := 0
	for _, a := range rows {
		if a.Head != head {
			break
		}
		if a.Outcome == "approved" || a.Outcome == "commented" || a.Outcome == "changes_requested" {
			break
		}
		if a.Outcome != "timeout" {
			continue
		}
		if a.TimeoutCategory != "" && !isGenuineBudgetFailure(a.TimeoutCategory) {
			continue
		}
		count++
	}
	return count
}

func repeatedTimeoutGuidance(count int, botHandle string) string {
	if count < 2 {
		return ""
	}
	return fmt.Sprintf("\n\n**Repeated budget exhaustion** — This revision has exhausted its review budget %d times. Avoid retrying the unchanged diff; reply `@%s /split` for a dependency-ordered breakdown, or narrow the PR scope first.", count, botHandle)
}

// effectiveBudgetMinutes returns the usable review budget bounded by both the
// configured PR review budget and the actual worker timeout minus its reserve.
func effectiveBudgetMinutes(configuredBudgetMin int, jobTimeout time.Duration) int {
	if jobTimeout <= 0 {
		return configuredBudgetMin
	}
	reserve := min(jobTimeout/10, time.Minute)
	usableMin := int((jobTimeout - reserve) / time.Minute)
	if usableMin < 0 {
		usableMin = 0
	}
	if configuredBudgetMin <= 0 {
		return usableMin
	}
	return min(configuredBudgetMin, usableMin)
}

func (r *ReviewUsecase) splitSuggestion() string {
	return fmt.Sprintf("Reply `@%s /split` for a proposed breakdown. For a stacked PR, check that the base is the intended parent branch before retrying.", r.cfg.BotHandle)
}

func (r *ReviewUsecase) incompleteManifestBodyWith(pr *github.PRInfo, binaryFiles int) string {
	if !pr.FilesTruncated {
		return ""
	}
	reason := "GitHub returned an incomplete changed-file list."
	// A manifest the API returned in full can only read as truncated because
	// of the deterministic server-side file cap — say so honestly instead of
	// blaming GitHub. In agent mode the cap never truncates, so a truncated
	// manifest there is always a genuinely incomplete API listing.
	if len(pr.Files) >= pr.ChangedFiles && pr.ReviewableFiles > r.cfg.MaxChangedFiles && r.cfg.MaxChangedFiles > 0 {
		binaryNote := ""
		if binaryFiles > 0 {
			binaryNote = fmt.Sprintf(" (%d binary/zero-text-patch assets)", binaryFiles)
		}
		reason = fmt.Sprintf("This PR changes %d files%s. The server limit is %d. A full review requires a smaller diff or MAX_CHANGED_FILES of at least %d.", pr.ReviewableFiles, binaryNote, r.cfg.MaxChangedFiles, pr.ReviewableFiles)
	}
	return "**Review skipped — no verdict.** " + reason + "\n\n" + r.splitSuggestion()
}

func (r *ReviewUsecase) postIncomplete(ctx context.Context, j domain.Review, body, reason string) error {
	_, err := r.publishResult(ctx, j, body)
	if errors.Is(err, queue.ErrJobCancelled) {
		return err
	}
	if err != nil {
		r.markFailed(ctx, j, "post incomplete review")
		return fmt.Errorf("post incomplete review: %w", err)
	}
	r.markFailed(ctx, j, reason)
	return &incompleteReviewError{reason: reason}
}

type incompleteReviewError struct {
	reason          string
	partialCategory string
}

func (e *incompleteReviewError) Error() string { return "no verdict: " + e.reason }

// A proposal becomes actionable only after GitHub acknowledges the write.
func (r *ReviewUsecase) publishResult(ctx context.Context, j domain.Review, body string) (int64, error) {
	if ctx.Err() == context.Canceled {
		return 0, queue.ErrJobCancelled
	}
	parent := ctx
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// A model-deadline expiry must not also erase the final user-visible
		// write. Give only the bounded GitHub publication a fresh timeout; an
		// actual cancellation (supersession/shutdown) still stops the write.
		parent = context.WithoutCancel(ctx)
	}
	writeCtx, cancel := context.WithTimeout(parent, r.cfg.CommentTimeout)
	defer cancel()
	if j.TriggerCommentID != 0 && j.IsRespond() {
		return r.gh.ReplyInline(writeCtx, j, body)
	}
	if j.PendingCommentID != 0 {
		if err := r.gh.EditComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body); err != nil {
			return 0, err
		}
		return j.PendingCommentID, nil
	}
	return r.gh.PostPendingComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
}

// severityRank orders severities for deterministic comparisons.
func severityRank(s string) int {
	switch s {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

// sameFindingContent compares everything except location metadata.
func sameFindingContent(a, b domain.Comment) bool {
	a.Line, b.Line = 0, 0
	a.Side, b.Side = "", ""
	a.StartLine, b.StartLine = 0, 0
	a.EndLine, b.EndLine = 0, 0
	a.CodeAnchor, b.CodeAnchor = "", ""
	return sameComment(a, b)
}

func normalizeFindingText(s string) string {
	return normalizeCause(s)
}

// rediscovered reports whether a fresh finding plausibly matches a prior or
// dismissed one. Deliberately conservative — exact canonical path, nearby
// line, and identical normalized root cause (or body when no root cause).
// This powers only the transparency note; fresh findings are never
// suppressed by it.
func rediscovered(freshPath string, freshLine int, freshRootCause, freshBody, priorPath string, priorLine int, priorBody string, renames map[string]string) bool {
	if canonicalPath(freshPath, renames) != canonicalPath(priorPath, renames) {
		return false
	}
	if freshLine == 0 || priorLine == 0 {
		return false
	}
	if d := freshLine - priorLine; d < -5 || d > 5 {
		return false
	}
	// Prior bodies are the published markdown rendering, so exact equality
	// never fires; normalized containment of a substantial root cause or the
	// finding body is still a simple exact substring check — no tokenization,
	// no scoring.
	prior := normalizeFindingText(priorBody)
	if rc := normalizeFindingText(freshRootCause); len(rc) >= 24 && strings.Contains(prior, rc) {
		return true
	}
	if body := normalizeFindingText(freshBody); len(body) >= 24 && strings.Contains(prior, body) {
		return true
	}
	return false
}
