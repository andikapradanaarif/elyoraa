package usecase

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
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
	timeoutEvidenceFailure    = "evidence_failure"
	timeoutManifestTruncation = "manifest_truncation"
	timeoutCancelled          = "cancelled"
	timeoutSuperseded         = "superseded"
	timeoutShutdown           = "shutdown"
	timeoutPublicationFailed  = "publication_failed"
	timeoutMalformedOutput    = "malformed_output"
)

// budgetAllocation expresses soft planning targets across review phases.
// Unused time remains available to necessary work; only FinalizeReserve is
// enforced as a hard deadline margin via modelDeadline.
type budgetAllocation struct {
	Understanding   time.Duration
	Discovery       time.Duration
	Exploration     time.Duration
	Reconciliation  time.Duration
	FinalizeReserve time.Duration
}

// planReviewBudget computes soft phase targets for a review job.
// For a 40m review with reconciliation: 10% understanding, 55% discovery,
// 20% defect-family exploration, 10% reconciliation, 5% finalization reserve.
// Discovery effort never shrinks based on prior round counts.
func planReviewBudget(total time.Duration, needsRecheck bool) budgetAllocation {
	if total <= 0 {
		return budgetAllocation{}
	}
	reserve := min(total/20, time.Minute)
	if reserve < total/10 && total/10 <= time.Minute {
		reserve = total / 10
	}
	recheck := total / 10
	if !needsRecheck {
		recheck = 0
	}
	explore := total / 5
	understand := total / 10
	discovery := max(0, total-reserve-recheck-explore-understand)
	return budgetAllocation{
		Understanding:   understand,
		Discovery:       discovery,
		Exploration:     explore,
		Reconciliation:  recheck,
		FinalizeReserve: reserve,
	}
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

// classifyTimeoutCategory maps a Crush failure reason onto the closed taxonomy.
// Cancellations, supersessions, shutdowns, and provider/network errors MUST NOT
// teach the throughput calibrator that the model is slow. Provider timeouts are
// infrastructure failures even though their text contains the word "timeout";
// only the enclosing attempt/job deadline represents review-time pressure.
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
