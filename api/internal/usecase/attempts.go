package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func (r *ReviewUsecase) recordAttempt(a queue.ReviewAttempt, err error) {
	if errors.Is(err, queue.ErrJobCancelled) {
		a.Outcome = "cancelled"
	}
	var incomplete *incompleteReviewError
	if errors.As(err, &incomplete) {
		a.PartialCategory = incomplete.partialCategory
	}
	a.ElapsedMS = time.Since(a.Started).Milliseconds()
	if r.metrics != nil {
		r.metrics.IncReviewOutcome(a.Outcome)
		if a.TimeoutCategory != "" && a.TimeoutCategory != timeoutNone {
			r.metrics.IncTimeoutCategory(a.TimeoutCategory)
		}
		for range a.Retractions {
			r.metrics.IncCheckpointRetraction()
		}
		for range a.Fixed {
			r.metrics.IncRecheckStatus(lifecycleFixed)
		}
		for range a.StillPresent {
			r.metrics.IncRecheckStatus(lifecycleStillPresent)
		}
		for range a.Unclear {
			r.metrics.IncRecheckStatus(lifecycleUnclear)
		}
		for state, n := range a.LifecycleCounts {
			for range n {
				r.metrics.IncLifecycleState(state)
			}
		}
		r.metrics.IncReviewTokens("input", a.InputTokens)
		r.metrics.IncReviewTokens("output", a.OutputTokens)
		r.metrics.IncReviewTokens("cached", a.CachedTokens)
	}
	if r.q == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.q.Journal().Record(ctx, a); err != nil {
		slog.Warn("review attempt history unavailable", "delivery", a.Delivery, "error", err)
	}
}

func countReviewed(pr *github.PRInfo, out *domain.Output) int {
	n := 0
	for _, f := range pr.Files {
		if slices.Contains(out.FilesReviewed, f.Path) {
			n++
		}
	}
	return n
}

func reviewEvidence(a *queue.ReviewAttempt, out *domain.Output, freshCount int) {
	a.Fresh = freshCount
	a.Rechecked = max(0, len(out.Comments)-freshCount)
	for _, pf := range out.PriorFindings {
		switch pf.Status {
		case "fixed":
			a.Fixed++
		case "still_present":
			a.StillPresent++
		default:
			a.Unclear++
		}
	}
	seen := map[string]bool{}
	for _, c := range out.Comments {
		key := fingerprint(c.Path, strings.ToLower(strings.Join(strings.Fields(c.RootCause), " ")))
		if !seen[key] {
			a.Causes = append(a.Causes, key)
			a.Severities = append(a.Severities, c.Severity)
			seen[key] = true
		}
	}
}

func calibrationRate(ctx context.Context, store *queue.Journal, repo, model string, fallback int) int {
	if model == "" {
		recent, err := store.Recent(ctx, "", 0, 20)
		if err == nil {
			for _, row := range recent {
				if m := row.EffectiveModel(); m != "" {
					model = m
					break
				}
			}
		}
	}
	local, err := store.ForModel(ctx, repo, model, calibrationWindow*2)
	if err != nil {
		return fallback
	}
	// Estimate the global fallback from completed work alone. Apply time
	// pressure only once, using the target repository's observations.
	eligible := func(a queue.ReviewAttempt) bool {
		return !a.Truncated && !a.PublicationReplayed && a.RecoveryModelCalls == 0 && a.Effort > 0 && a.ModelMS > 0 && (a.Outcome == "approved" || a.Outcome == "commented" || a.Outcome == "changes_requested")
	}
	count := 0
	for _, a := range local {
		if eligible(a) {
			count++
		}
	}
	if count < calibrationMinJobs {
		if global, err := store.ForModel(ctx, "", model, calibrationWindow*2); err == nil {
			global = slices.DeleteFunc(global, func(a queue.ReviewAttempt) bool { return !eligible(a) })
			fallback = historyRate(global, fallback)
		}
	}
	return historyRate(local, fallback)
}

// A timeout censors duration. Never treat the full diff as completed work.
// Use the median completed throughput, discounted only for repeated time
// pressure. Infrastructure failures and unreachable coverage are excluded.
func historyRate(history []queue.ReviewAttempt, baseline int) int {
	var rates []int
	pressure := 0
	for _, a := range history {
		if len(rates)+pressure == calibrationWindow {
			break
		}
		if a.Truncated || a.PublicationReplayed || a.RecoveryModelCalls > 0 || a.Effort <= 0 || a.ModelMS <= 0 {
			continue
		}
		switch a.Outcome {
		case "approved", "commented", "changes_requested":
			rates = append(rates, int(int64(a.Effort)*60000/a.ModelMS))
		case "timeout":
			// Only genuine budget/model timeouts provide valid right-censored
			// duration pressure; cancellations, supersessions, shutdowns, and
			// provider/attempt failures are excluded.
			if a.TimeoutCategory == "" || isGenuineBudgetFailure(a.TimeoutCategory) {
				pressure++
			}
		case "partial":
			if a.BudgetMinutes > 0 && a.ModelMS >= (time.Duration(a.BudgetMinutes)*time.Minute*4/5).Milliseconds() {
				pressure++
			}
		}
	}
	n := len(rates) + pressure
	if n < calibrationMinJobs {
		return baseline
	}
	if len(rates) >= calibrationMinJobs {
		slices.Sort(rates)
		baseline = min(calibrationMaxRate, max(calibrationMinRate, rates[len(rates)/2]))
	}
	if pressure < 2 {
		return baseline
	}
	// Never raise a conservative operator fallback.
	return min(baseline, max(calibrationMinRate, baseline*(100-min(25, 100*pressure/n))/100))
}

type AttemptReport struct {
	Attempts           []queue.ReviewAttempt `json:"attempts"`
	Verdicts           int                   `json:"verdicts"`
	Timeouts           int                   `json:"timeouts"`
	Partials           int                   `json:"partials"`
	DistinctCauses     int                   `json:"distinct_causes"`
	FirstObservedRound int                   `json:"causes_in_first_observed_verdicts"`
	RepeatedCauses     int                   `json:"repeated_occurrences"`
	Fixed              int                   `json:"fixed"`
	StillPresent       int                   `json:"still_present"`
	Unclear            int                   `json:"unclear"`
}

func summarizeAttempts(rows []queue.ReviewAttempt) AttemptReport {
	report := AttemptReport{Attempts: rows}
	type target struct {
		repo   string
		number int
	}
	seen := map[target]map[string]bool{}
	for i := len(rows) - 1; i >= 0; i-- {
		a := rows[i]
		switch a.Outcome {
		case "timeout":
			report.Timeouts++
			continue
		case "partial", "checkpoint_conflict", "missing_evidence":
			report.Partials++
			continue
		case "approved", "commented", "changes_requested":
			report.Verdicts++
		default:
			continue
		}
		report.Fixed += a.Fixed
		report.StillPresent += a.StillPresent
		report.Unclear += a.Unclear
		k := target{a.Repo, a.Number}
		if seen[k] == nil {
			seen[k] = map[string]bool{}
			report.FirstObservedRound += len(a.Causes)
		}
		for _, key := range a.Causes {
			if seen[k][key] {
				report.RepeatedCauses++
			} else {
				seen[k][key] = true
				report.DistinctCauses++
			}
		}
	}
	return report
}

func (u *WebhookUsecase) ReviewAttempts(ctx context.Context, repo string, pr int) (AttemptReport, error) {
	rows, err := u.q.Journal().Recent(ctx, repo, pr, 500)
	return summarizeAttempts(rows), err
}

// The pinned Crush binary emits this sidecar outside the repository.
// Only copy numeric usage and model identity. Never parse model output for billing.
func readUsage(dir string, attempt int, a *queue.ReviewAttempt) {
	file, err := os.Open(filepath.Join(dir, fmt.Sprintf("usage-%d.json", attempt)))
	if err != nil {
		return
	}
	defer file.Close()
	var doc struct {
		Model  string
		Tokens *struct {
			Input, Output int64
			CacheRead     int64 `json:"cache_read"`
		}
	}
	if json.NewDecoder(io.LimitReader(file, 4<<20)).Decode(&doc) != nil {
		return
	}
	if doc.Model != "" && len(doc.Model) < 300 {
		a.ResolvedModel = doc.Model
		if a.Model == "" {
			a.Model = doc.Model
		}
	}
	if t := doc.Tokens; t != nil && t.Input >= 0 && t.Output >= 0 && t.CacheRead >= 0 {
		a.InputTokens += t.Input
		a.OutputTokens += t.Output
		a.CachedTokens += t.CacheRead
		a.UsageReports++
	}
}
