package usecase

import (
	"context"
	"errors"
	"log/slog"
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
	a.ElapsedMS = time.Since(a.Started).Milliseconds()
	if r.metrics != nil {
		r.metrics.IncReviewOutcome(a.Outcome)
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
			seen[key] = true
		}
	}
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
		if a.Truncated || a.Effort <= 0 || a.ModelMS <= 0 {
			continue
		}
		switch a.Outcome {
		case "approved", "changes_requested":
			rates = append(rates, int(int64(a.Effort)*60000/a.ModelMS))
		case "timeout":
			pressure++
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
		case "partial":
			report.Partials++
			continue
		case "approved", "changes_requested":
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
