package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// inProgressMarker marks a comment as a transient bot status. Final replies
// must not carry it — thread fetches filter it out, so a marked reply would
// be invisible to later runs.
const inProgressMarker = "<!-- elyoraa-in-progress -->"

// queueFullBody is the terminal message left on a pending comment when a
// job can't be queued at all — marked transient so conversation fetches
// skip it like any other status comment.
const queueFullBody = "Couldn't queue this run — the queue is full. Re-mention me to try again.\n\n" + inProgressMarker

// pendingText returns the running-state status line for a job type.
func pendingText(j *domain.Review, budgetMinutes int) string {
	switch {
	case j.IsRespond():
		return "On it — reading the thread…"
	case j.IsGate():
		return "Sizing up this PR…"
	case j.IsSplit():
		return "Drafting a split proposal…"
	case j.IsIssue():
		return "Analyzing issue…"
	default:
		return "Review in progress…"
	}
}

// pendingBody returns the transient "in progress" comment for a job type.
func pendingBody(j *domain.Review, budgetMinutes int) string {
	return pendingText(j, budgetMinutes) + "\n\n" + inProgressMarker
}

// queuedBody returns the transient comment posted at enqueue. The job is
// accepted but may wait behind running work, so the comment says "queued",
// not "in progress" — Process flips it to pendingText on pickup.
func queuedBody(j *domain.Review, budgetMinutes int) string {
	switch {
	case j.IsRespond():
		return "On it — queued behind other work, I'll read the thread when a worker frees up…\n\n" + inProgressMarker
	case j.IsGate():
		return "Queued — I'll size up this PR when a worker frees up…\n\n" + inProgressMarker
	case j.IsSplit():
		return "Split proposal queued — I’ll start when a worker frees up…\n\n" + inProgressMarker
	case j.IsIssue():
		return "Issue analysis queued — I'll start when a worker frees up…\n\n" + inProgressMarker
	default:
		return "Review queued — I'll start when a worker frees up…\n\n" + inProgressMarker
	}
}

// ReviewUsecase orchestrates a single PR review.
type ReviewUsecase struct {
	cfg     *config.Config
	cache   *cache.Cache
	gh      *github.Client
	d       dedup.Interface
	store   repository.WebhookStore
	metrics *metrics.Registry
	q       *queue.Queue
	tracker queue.JobTracker
}

// NewReviewUsecase creates a ReviewUsecase.
func NewReviewUsecase(cfg *config.Config, c *cache.Cache, g *github.Client, d dedup.Interface, s repository.WebhookStore, m *metrics.Registry) *ReviewUsecase {
	return &ReviewUsecase{cfg: cfg, cache: c, gh: g, d: d, store: s, metrics: m}
}

// SetQueue injects the job queue after construction — the queue needs the
// usecase as its processor, so it can't arrive via NewReviewUsecase. Gives
// respond-job dispatch (q.Submit) and prior-status lookup (q.Tracker).
func (r *ReviewUsecase) SetQueue(q *queue.Queue) {
	r.q = q
	r.tracker = q.Tracker()
}

// Process implements queue.Processor.
func (r *ReviewUsecase) Process(ctx context.Context, j domain.Review) (attempts int, err error) {
	attempts = 1
	if r.store != nil && j.DeliveryID != "" {
		_ = r.store.UpdateStatus(ctx, j.DeliveryID, "processing", "")
	}

	start := time.Now()
	checkCtrl := newCheckController(r.gh, r.metrics, j, r.cfg.CheckProgressInterval)
	defer func() {
		r.clearAckReaction(j)
		switch {
		case errors.Is(err, queue.ErrJobCancelled):
			checkCtrl.finish("cancelled", "This review was superseded or cancelled.")
		case err != nil:
			summary := "Review incomplete. Check the PR conversation for details and retry with `@" + r.cfg.BotHandle + " /review`."
			if strings.Contains(err.Error(), "budget") || strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "incomplete file list") {
				summary = "Review incomplete. Check the PR conversation and retry with `@" + r.cfg.BotHandle + " /review` or request `@" + r.cfg.BotHandle + " /split`."
			}
			checkCtrl.finish("action_required", summary)
		default:
			checkCtrl.finish("neutral", "Processing complete. See the PR conversation for the result.")
		}
	}()
	defer func() {
		r.d.Done(j)
		if r.metrics != nil {
			r.metrics.RecordDuration(time.Since(start))
		}
		if p := recover(); p != nil {
			err = errors.New("worker panic")
			r.updatePending(ctx, &j, "Review failed due to an internal error.")
			if r.store != nil && j.DeliveryID != "" {
				_ = r.store.UpdateStatus(ctx, j.DeliveryID, "failed", fmt.Sprintf("panic: %v", p))
			}
			slog.Error("review panic", "job", j.JobKey, "panic", p)
			panic(p)
		}
	}()

	if r.metrics != nil {
		r.metrics.IncReviewTotal()
	}

	// Bind a cancel func to this job's dedup slot so a newer push for the same
	// PR actually terminates this run (including any backoff sleep).
	jobCtx, jobCancel := context.WithCancel(ctx)
	defer jobCancel()
	if !r.d.BindCancel(j, jobCancel) {
		r.markStatus(ctx, j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}

	checkCtrl.start(formatRunningCheckSummary(j.HeadSHA, -1, jobBudget(r.cfg, j)))
	ctx, cancel := context.WithTimeout(jobCtx, r.jobTimeout(&j))
	defer cancel()

	if r.cache != nil && r.cfg.RegisteredRepos != "" && !r.cache.Registered(j.Owner, j.Repo) {
		return 0, queue.ErrJobCancelled
	}
	if j.IsIssue() {
		return r.processIssue(ctx, &j)
	}
	if j.IsRespond() {
		return r.processRespond(ctx, &j)
	}

	// A worker has the job — flip the enqueue-time "queued" comment to the
	// running state so the PR reflects that work has actually started.
	r.updatePending(ctx, &j, pendingText(&j, jobBudget(r.cfg, j)))

	if mentionCommand(j.TriggerComment) == "accept" && !j.SplitCreate && j.Origin == domain.OriginDispatched {
		err := r.publishResult(ctx, j, "No issues created. A collaborator can accept an open proposal for the current comparison. Request a new proposal with `@"+r.cfg.BotHandle+" /split`.")
		if err == nil {
			r.markStatus(ctx, j, "completed")
		}
		return 0, err
	}
	if j.IsSplit() && j.SplitCreate {
		if !r.cache.Registered(j.Owner, j.Repo) {
			return 0, queue.ErrJobCancelled
		}
		err := r.acceptProposal(ctx, &j)
		if errors.Is(err, queue.ErrProposalChanged) {
			_ = r.publishResult(ctx, j, "The proposal is no longer current. Request a new split before accepting.")
		}
		if err != nil {
			r.markFailed(ctx, j, "accept proposal")
		} else {
			r.markStatus(ctx, j, "completed")
		}
		return 0, err
	}
	token, err := r.gh.InstallationToken(ctx, j.InstallationID)
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not authenticate to GitHub.")
		r.markFailed(ctx, j, "installation token")
		return attempts, fmt.Errorf("installation token: %w", err)
	}

	if err := r.cache.Fetch(ctx, j.Owner, j.Repo, token); err != nil {
		if errors.Is(err, cache.ErrRepoNotCloned) {
			// Repo unregistered after enqueue — audit/log only, nothing
			// posts to GitHub. The pending comment is deleted so no stale
			// "in progress" is left behind.
			if j.PendingCommentID != 0 {
				delCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
				_ = r.gh.DeleteComment(delCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID)
				cancel()
			}
			if r.store != nil && j.DeliveryID != "" {
				_ = r.store.UpdateStatus(ctx, j.DeliveryID, "skipped", "repo not registered")
			}
			slog.Info("skipping job: repo not registered",
				"job", j.JobKey, "repo", j.Owner+"/"+j.Repo)
			return attempts, queue.ErrJobCancelled
		}
		r.updatePending(ctx, &j, "Review failed: could not fetch repository.")
		r.markFailed(ctx, j, "cache fetch")
		return attempts, fmt.Errorf("cache fetch: %w", err)
	}

	prInfo, err := r.gh.GetPR(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, r.cfg.MaxPatchBytes, manifestLimit(r.cfg.MaxChangedFiles))
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not fetch PR details.")
		r.markFailed(ctx, j, "get pr")
		return attempts, fmt.Errorf("get pr: %w", err)
	}

	if prInfo.HeadSHA != "" && j.HeadSHA != prInfo.HeadSHA {
		r.updatePending(ctx, &j, "Review skipped because the PR head changed. Re-mention me to review the current version.")
		r.markStatus(ctx, j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}
	if prInfo.IsDraft || prInfo.Closed || prInfo.Merged {
		r.updatePending(ctx, &j, "Review skipped: PR is draft or closed.")
		r.markStatus(ctx, j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}

	worktree, cleanup, err := r.cache.AddWorktree(ctx, j.Owner, j.Repo, j.PRNumber, j.HeadSHA)
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not prepare worktree.")
		r.markFailed(ctx, j, "add worktree")
		return attempts, fmt.Errorf("add worktree: %w", err)
	}
	defer cleanup()

	j.Title, j.Body, j.BaseSHA = prInfo.Title, prInfo.Body, prInfo.BaseSHA

	gen := reviewExclusions(ctx, r.cache, j.Owner, j.Repo, j.IgnoredPaths)
	prInfo.ExclusionsResolved = true
	for _, file := range prInfo.Files {
		file.MetadataOnly = gen(file.Path)
	}
	size := refinedEstimate(prInfo, &j, r.cfg.PRLinesPerMinute, gen)
	applyFileLimit(prInfo, &size, r.cfg.MaxChangedFiles)
	effBudget := effectiveBudgetMinutes(jobBudget(r.cfg, j), r.jobTimeout(&j))
	planBudget := planReviewBudget(r.jobTimeout(&j), true)
	slog.Info("review sizing", "job", j.JobKey, "delivery", j.DeliveryID,
		"type", j.Type, "origin", j.Origin, "changed_files", prInfo.ChangedFiles,
		"listed_files", len(prInfo.Files), "binary_files", size.BinaryFiles,
		"generated_files", size.GeneratedFiles, "truncated", size.Truncated,
		"effort", size.Effort, "rate", j.SizeRate, "estimated_minutes", size.EstMinutes,
		"budget_minutes", jobBudget(r.cfg, j), "effective_budget_minutes", effBudget,
		"job_timeout", r.jobTimeout(&j), "reserve", planBudget.FinalizeReserve)
	// Gate jobs run their triage pass now: the agent judges review-vs-split
	// and the job transitions inline. A cancelled triage is a cancellation,
	// not a fallback — don't convert it into a split.
	if j.IsGate() {
		verdict, err := r.triageGate(ctx, &j, worktree, prInfo, size)
		if err != nil {
			r.markStatus(ctx, j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		if verdict == "split" {
			r.transition(ctx, &j, "split")
			r.updatePending(ctx, &j, pendingText(&j, jobBudget(r.cfg, j)))
			return r.processOversize(ctx, &j, worktree, prInfo, size)
		}
		r.transition(ctx, &j, "review")
		r.updatePending(ctx, &j, "Review in progress…")
	}

	// Recheck coarse nominations with the manifest and .gitattributes.
	// A human request for a split is never demoted.
	if j.IsSplit() {
		if size.tooBig(jobBudget(r.cfg, j)) || j.HasExplicitIntent() {
			return r.processOversize(ctx, &j, worktree, prInfo, size)
		}
		slog.Info("split job demoted to review: refined estimate under budget",
			"job", j.JobKey, "files", size.Files, "est_minutes", size.EstMinutes)
		r.transition(ctx, &j, "review")
		r.updatePending(ctx, &j, "Review in progress…")
	}

	rc := loadRepoConfig(ctx, r.cache, j.Owner, j.Repo)
	observation := queue.ReviewAttempt{Model: r.jobModel(&j),
		ChangedLines: size.Additions + size.Deletions, Truncated: size.Truncated,
		Repo: j.Owner + "/" + j.Repo, Number: j.PRNumber, Head: j.HeadSHA, Base: j.BaseSHA,
		Delivery: j.DeliveryID, Started: start, Outcome: "failed", Effort: size.Effort,
		Rate: j.SizeRate, BudgetMinutes: jobBudget(r.cfg, j), Files: max(len(prInfo.Files), prInfo.ChangedFiles),
		BinaryFiles: size.BinaryFiles, PredictedMinutes: size.EstMinutes,
	}
	if !j.WebhookReceivedAt.IsZero() {
		ts := j.WebhookReceivedAt
		observation.WebhookReceivedAt = &ts
	}
	if !j.EnqueuedAt.IsZero() {
		ts := j.EnqueuedAt
		observation.QueuedAt = &ts
		observation.QueueMS = max(0, start.Sub(j.EnqueuedAt).Milliseconds())
	}
	if !j.AckAt.IsZero() {
		ts := j.AckAt
		observation.AckedAt = &ts
	}
	checkCtrl.setJob(j)
	checkCtrl.start(formatRunningCheckSummary(j.HeadSHA, max(0, len(prInfo.Files)-size.GeneratedFiles), jobBudget(r.cfg, j)))
	defer func() { r.recordAttempt(observation, err) }()
	// Overrides can bypass estimates, but fullCoverage always rejects a
	// truncated manifest. Offer a split before spending any review tokens.
	if body := r.incompleteManifestBodyWith(prInfo, size.BinaryFiles); body != "" {
		observation.Outcome = "incomplete_manifest"
		observation.TimeoutCategory = timeoutManifestTruncation
		return attempts, r.postIncomplete(ctx, j, body+r.stackHint(ctx, worktree, &j, prInfo), "incomplete file list")
	}

	for _, f := range prInfo.Files {
		if protectedPatch(f) {
			observation.Outcome = "protected_path"
			return attempts, r.postIncomplete(ctx, j, "Review incomplete. A changed file or its previous name matches the protected file policy. Please review it manually.", "protected path")
		}
	}
	coveragePlan := buildCoveragePlan(prInfo)
	observation.HighRiskFiles = countHighRiskFiles(coveragePlan)
	progress := newReviewProgress(prInfo)
	progress.check = checkCtrl
	progress.startedAt = start
	defer func() {
		progress.mu.Lock()
		defer progress.mu.Unlock()
		observation.ToolCalls = progress.totalCalls
		observation.Retractions = progress.retractions
		for _, rec := range progress.checkpoints {
			switch rec.State {
			case checkpointConsolidated:
				observation.CheckpointConsolidated++
				observation.CheckpointResolved++
			case checkpointConfirmed:
				observation.CheckpointResolved++
			case checkpointSaved, checkpointUpdated, checkpointUnresolved:
				observation.CheckpointUnresolved++
			}
		}
	}()
	if raw, e := os.ReadFile(filepath.Join(r.cfg.PromptsDir, "review.md")); e == nil {
		observation.PromptRevision = fingerprint(string(raw))[:16]
	}
	progress.observation = &observation
	recoveryBudget := newRecoveryBudget(r.cfg.ReviewRecoveryAttempts, r.cfg.ReviewRecoveryTimeout)
	progress.guidelines = reviewGuidelines(ctx, r.cache, &j, rc)
	extraCtx, stopExtra := context.WithTimeout(ctx, 3*time.Second)
	progress.intent = r.gh.IntentContext(extraCtx, &j, r.cfg.CheckRuns)
	stopExtra()
	prompt, err := r.renderPrompt(&j, prInfo, progress)
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not render prompt.")
		r.markFailed(ctx, j, "render prompt")
		return attempts, fmt.Errorf("render prompt: %w", err)
	}

	// Keep the job context alive for publishing even if Crush exhausts its time.
	modelCtx, stopModel := modelDeadline(ctx)
	defer stopModel()
	// Only read GitHub in the background. No repository or model session
	// is shared, and the buffered send cannot block on an early return.
	type historyResult struct {
		prev *github.PreviousReview
		ok   bool
	}
	history := make(chan historyResult, 1)
	go func(job domain.Review) {
		prev, ok := r.fetchPreviousReviewResult(modelCtx, &job)
		history <- historyResult{prev: prev, ok: ok}
	}(j)
	freshStart := time.Now()
	observation.PrepMS = freshStart.Sub(start).Milliseconds()
	out, attempts, _, err := r.runCrushWithProgress(modelCtx, &j, worktree, prompt, validateReviewOutput, progress)
	slog.Info("independent review finished", "job", j.JobKey, "setup_ms", observation.PrepMS, "elapsed_ms", time.Since(freshStart).Milliseconds(), "attempts", attempts, "prompt_bytes", len(prompt), "success", err == nil)
	discoveryMS := observation.ModelMS
	observation.DiscoveryModelMS = &discoveryMS
	parsedFresh, parseErr := parseReviewOutput(out)
	var review, failedOutput *domain.Output
	if parseErr == nil {
		observation.OriginalFindings = len(dedupeExactFindings(parsedFresh.Comments))
		failedOutput = parsedFresh
	} else if strings.TrimSpace(out) != "" {
		extracted := salvageReview(out)
		observation.OriginalFindings = len(extracted.Output.Comments)
		failedOutput = &extracted.Output
	}

	if err != nil {
		if ctx.Err() == context.Canceled {
			observation.TimeoutCategory = timeoutCancelled
			r.markStatus(ctx, j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		reason := crushErrorReason(err)
		observation.TimeoutCategory = classifyTimeoutCategory(reason, ctx.Err())
		if isGenuineBudgetFailure(observation.TimeoutCategory) {
			observation.Outcome = "timeout"
		}

		// Recoverable provider/structured-output failures use checkpointed work
		// as evidence continuation. Genuine job-budget exhaustion is not recovered:
		// there is no truthful time left in which to complete missing evidence.
		if !isGenuineBudgetFailure(observation.TimeoutCategory) {
			base := progress.snapshot()
			if base == nil {
				base = &domain.Output{Comments: []domain.Comment{}}
			}
			kind := "provider"
			obj := recoveryObjective{
				Kind:   kind,
				Reason: "The independent run stopped because " + humanCrushReason(reason) + ". Complete only the missing evidence using verified checkpointed work.",
			}
			if reason == "malformed output" || reason == "no output" || strings.TrimSpace(out) != "" {
				if parsedFresh != nil && parsedFresh.Comments != nil {
					// Syntactically valid but validation-incomplete output is evidence
					// continuation, not mere text repair: missing audit fields must be
					// truthfully inspected rather than invented during reformatting.
					base = cloneOutput(parsedFresh)
					progress.unseen(base)
					failedOutput = base
					kind = "coverage"
					obj.Kind = kind
					obj.Reason = "The independent run produced structured output that failed validation. Complete the missing audit evidence truthfully without inventing coverage."
					obj.MissingFiles, obj.MissingPasses = missingCoverage(prInfo, base)
				} else if strings.TrimSpace(out) == "" && len(base.FilesReviewed)+len(base.Comments) > 0 {
					// Empty provider output cannot be structurally repaired, but
					// checkpointed work can bound a continuation.
					obj.MissingFiles, obj.MissingPasses = missingCoverage(prInfo, base)
				} else {
					kind = "structured_output"
					obj.Kind = kind
					obj.Reason = "The independent run produced unusable structured output. Repair the structure without inventing evidence, then preserve validation truthfully."
					obj.MalformedExcerpt = out
				}
			} else if len(base.FilesReviewed)+len(base.Comments) > 0 {
				obj.MissingFiles, obj.MissingPasses = missingCoverage(prInfo, base)
			}
			continuationTooBroad := false
			if kind != "structured_output" {
				obj.SweepNeeded = len(obj.MissingFiles)+len(obj.MissingPasses) > 0 && strings.TrimSpace(base.HighSeveritySweep) == ""
				obj.PendingPatches = intersectStrings(progress.pendingPatchPaths(), obj.MissingFiles)
				// Continuation is a bounded local repair, not a hidden second full
				// review. Broad restarts remain terminal partials/failures.
				if len(obj.MissingFiles) > recoveryMaxMissingFiles || len(obj.MissingFiles)+len(obj.MissingPasses) > recoveryMaxMissingItems {
					continuationTooBroad = true
					obj.MissingFiles, obj.MissingPasses, obj.PendingPatches = nil, nil, nil
				}
			}
			if kind == "structured_output" || len(obj.MissingFiles)+len(obj.MissingPasses) > 0 {
				if candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, base, obj, recoveryBudget, &observation); recErr == nil {
					review = candidate
					slog.Info("review recovered after independent run failure", "job", j.JobKey, "kind", kind)
				} else {
					slog.Warn("review recovery after independent run failure was unsuccessful", "job", j.JobKey, "kind", kind, "error", recErr)
				}
			} else if continuationTooBroad {
				r.recordRecovery(&observation, kind, "skipped", "objective_too_broad", 0)
			}
		}
		if review == nil {
			extraGuidance := ""
			if isGenuineBudgetFailure(observation.TimeoutCategory) && r.q != nil {
				extraGuidance = repeatedTimeoutGuidance(repeatedBudgetFailures(ctx, r.q.Journal(), observation.Repo, observation.Number, observation.Head)+1, r.cfg.BotHandle)
			}
			partCategory := "provider"
			if reason == "malformed output" || reason == "no output" || failedOutput != nil {
				partCategory = "structured_output"
			}
			if isGenuineBudgetFailure(observation.TimeoutCategory) {
				partCategory = "budget"
			}
			if saved := progress.partialSnapshot(failedOutput); saved != nil {
				observation.Reviewed = countReviewed(prInfo, saved)
				return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, saved, "The run stopped before the result could be validated because "+humanCrushReason(reason)+"."+extraGuidance+recoveryTerminalNote(&observation, ""), partCategory, nil)
			}
			message := r.crushFailureStatus(&j, "Review", err, attempts) + extraGuidance
			if isGenuineBudgetFailure(observation.TimeoutCategory) {
				message += r.stackHint(ctx, worktree, &j, prInfo)
			}
			if r.metrics != nil {
				r.metrics.IncReviewPartial(partCategory)
			}
			if writeErr := r.publishResult(ctx, j, message); writeErr != nil {
				if errors.Is(writeErr, queue.ErrJobCancelled) {
					return attempts, writeErr
				}
				observation.TimeoutCategory = timeoutPublicationFailed
				r.markFailed(ctx, j, "post review failure")
				return attempts, fmt.Errorf("post review failure: %w", writeErr)
			}
			r.markFailed(ctx, j, crushFailureMark("run crush", err))
			return attempts, fmt.Errorf("run crush: %w", err)
		}
	} else {
		review = parsedFresh
		if parseErr != nil {
			// Should not happen — runCrush validates the output — but never
			// approve on a parse failure.
			observation.TimeoutCategory = timeoutMalformedOutput
			r.updatePending(ctx, &j, "Review failed: could not parse Crush output.")
			r.markFailed(ctx, j, "parse output")
			return attempts, fmt.Errorf("parse output: %w", parseErr)
		}
	}

	// Second pass: reconcile previous-review findings against the fresh
	// review. Merges still-present findings the fresh review missed and
	// records each prior finding's status.
	observation.Outcome = "invalid_output"
	review.Comments = dedupeExactFindings(review.Comments)
	review.PriorFindings = nil
	checkpointRec, checkpointReason := applyCheckpointReconciliation(review, progress.checkpointLedger(), prInfo.Files)
	progress.noteCheckpointDispositions(checkpointRec.Dispositions)
	if checkpointReason != "" {
		observation.Outcome = "checkpoint_conflict"
		observation.CheckpointConflicts += len(checkpointRec.Unresolved) + len(checkpointRec.Invalid)
		ids := make([]string, 0, len(checkpointRec.Unresolved))
		for _, rec := range checkpointRec.Unresolved {
			ids = append(ids, rec.ID)
		}
		obj := recoveryObjective{
			Kind:            "checkpoint",
			Reason:          checkpointReason,
			CheckpointIDs:   ids,
			ValidationError: strings.Join(checkpointRec.Invalid, "; "),
		}
		if candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, review, obj, recoveryBudget, &observation); recErr == nil {
			review = candidate
			checkpointRec, checkpointReason = applyCheckpointReconciliation(review, progress.checkpointLedger(), prInfo.Files)
			progress.noteCheckpointDispositions(checkpointRec.Dispositions)
		} else {
			slog.Warn("checkpoint recovery unsuccessful", "job", j.JobKey, "error", recErr, "unresolved", len(checkpointRec.Unresolved), "invalid", len(checkpointRec.Invalid))
		}
		if checkpointReason != "" {
			return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), checkpointReason+recoveryTerminalNote(&observation, "checkpoint"), "checkpoint", nil)
		}
	}
	missing := progress.unseen(review)
	observation.Reviewed = countReviewed(prInfo, review)
	for missing > 0 {
		observation.Outcome = "missing_evidence"
		observation.TimeoutCategory = timeoutEvidenceFailure
		pending := progress.pendingPatchPaths()
		if len(pending) > recoveryMaxMissingFiles {
			r.recordRecovery(&observation, "evidence", "skipped", "objective_too_broad", 0)
			break
		}
		obj := recoveryObjective{
			Kind:           "evidence",
			Reason:         fmt.Sprintf("Missing complete diff evidence for %d file(s).", missing),
			MissingFiles:   pending,
			PendingPatches: pending,
		}
		candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, review, obj, recoveryBudget, &observation)
		if recErr != nil {
			slog.Warn("evidence continuation unsuccessful", "job", j.JobKey, "error", recErr, "pending", pending)
			break
		}
		review = candidate
		nextMissing := progress.unseen(review)
		observation.Reviewed = countReviewed(prInfo, review)
		if nextMissing >= missing {
			slog.Warn("evidence continuation made no durable progress", "job", j.JobKey, "before", missing, "after", nextMissing)
			missing = nextMissing
			break
		}
		missing = nextMissing
	}
	if missing > 0 {
		return attempts, r.postPartial(ctx, j, worktree, prInfo, progress.partialSnapshot(review), fmt.Sprintf("Missing diff evidence for %d file(s). See remaining paths below.", missing)+recoveryTerminalNote(&observation, "evidence"))
	}
	coverageDebt := func() int {
		files, passes := missingCoverage(prInfo, review)
		debt := len(files) + len(passes)
		if review.Partial {
			debt++
		}
		if strings.TrimSpace(review.HighSeveritySweep) == "" {
			debt++
		}
		return debt
	}
	for !fullCoverage(prInfo, review) || strings.TrimSpace(review.HighSeveritySweep) == "" {
		observation.Outcome = "partial"
		debtBefore := coverageDebt()
		missingFiles, missingPasses := missingCoverage(prInfo, review)
		obj := recoveryObjective{
			Kind:          "coverage",
			Reason:        "The review ended before all files and validation passes could be truthfully confirmed.",
			MissingFiles:  missingFiles,
			MissingPasses: missingPasses,
			SweepNeeded:   strings.TrimSpace(review.HighSeveritySweep) == "",
		}
		if len(missingFiles) > recoveryMaxMissingFiles || len(missingFiles)+len(missingPasses) > recoveryMaxMissingItems {
			r.recordRecovery(&observation, "coverage", "skipped", "objective_too_broad", 0)
			break
		}
		candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, review, obj, recoveryBudget, &observation)
		if recErr != nil {
			slog.Warn("coverage continuation unsuccessful", "job", j.JobKey, "error", recErr, "missing_files", len(missingFiles), "missing_passes", len(missingPasses))
			break
		}
		review = candidate
		if debtAfter := coverageDebt(); debtAfter >= debtBefore {
			slog.Warn("coverage continuation made no durable progress", "job", j.JobKey, "before", debtBefore, "after", debtAfter)
			break
		}
	}
	if !fullCoverage(prInfo, review) || strings.TrimSpace(review.HighSeveritySweep) == "" {
		return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), "The review ended before all checks could be confirmed."+recoveryTerminalNote(&observation, "coverage"), "coverage", nil)
	}
	if ctx.Err() == context.Canceled {
		observation.TimeoutCategory = timeoutCancelled
		return attempts, queue.ErrJobCancelled
	}
	if reason := checkFindingSemantics(review); reason != "" {
		obj := recoveryObjective{Kind: "semantic", Reason: "A finding failed server-side semantic validation.", ValidationError: reason}
		for i, c := range review.Comments {
			if findingSemantics(c) != "" {
				obj.FindingIndices = append(obj.FindingIndices, i)
			}
		}
		if candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, review, obj, recoveryBudget, &observation); recErr == nil {
			review = candidate
		} else {
			slog.Warn("semantic validation recovery unsuccessful", "job", j.JobKey, "error", recErr, "validation", reason)
		}
		if reason := checkFindingSemantics(review); reason != "" {
			return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), reason+recoveryTerminalNote(&observation, "semantic"), "semantic", nil)
		}
	}
	freshCount := len(review.Comments)
	freshSnapshot := append([]domain.Comment(nil), review.Comments...)
	priorCtx, stopPrior := context.WithTimeout(modelCtx, min(3*time.Minute, r.jobTimeout(&j)/5))
	recheckStart := time.Now()
	var prevReview *github.PreviousReview
	recheckState := "history_unavailable"
	select {
	case hres := <-history:
		if hres.ok {
			prevReview = hres.prev
			if prevReview == nil || len(prevReview.Findings) == 0 {
				recheckState = "not_needed"
			} else {
				recheckState = "completed"
			}
		}
	case <-priorCtx.Done():
		slog.Warn("review history unavailable before recheck deadline", "job", j.JobKey)
	}
	delta := prepareRecheck(priorCtx, worktree, &j, prInfo, prevReview, r.cfg.MaxPatchBytes)
	plan, recOK, unaccountedHistory := r.reconcileFindingsWithStatus(priorCtx, &j, worktree, prInfo.Files, prevReview, review, delta)
	stopPrior()
	if recheckState == "completed" && !recOK {
		recheckState = "reconciliation_unavailable"
	}
	observation.RecheckState = recheckState
	observation.RecheckMS = time.Since(recheckStart).Milliseconds()
	slog.Info("review reconciliation finished", "job", j.JobKey, "state", recheckState, "elapsed_ms", observation.RecheckMS, "delta_bytes", len(delta), "findings", len(review.PriorFindings))
	if ctx.Err() == context.Canceled {
		observation.TimeoutCategory = timeoutCancelled
		return attempts, queue.ErrJobCancelled
	}

	if unaccountedHistory {
		return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), "An earlier finding was marked still present without a corresponding current finding.", "semantic", nil)
	}
	if reason := finishRecheck(review, freshCount); reason != "" {
		return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), reason, "location", nil)
	}
	// Separate semantic validity from inline publishability: recover exact
	// anchors deterministically and publish verified out-of-hunk findings in
	// the formal review body instead of forcing a partial review. If a location
	// remains unsafe, one bounded targeted validation pass may correct the
	// finding; the deterministic resolver is rerun before anything publishes.
	var locPlan locationPlan
	locationFailureFingerprint := ""
	for {
		locPlan = resolveReviewLocations(ctx, prInfo, worktree, review.Comments)
		if len(locPlan.Unresolved) == 0 {
			break
		}
		parts := make([]string, 0, len(locPlan.Unresolved))
		for _, unresolved := range locPlan.Unresolved {
			parts = append(parts, fmt.Sprintf("%s:%d:%s:%s", unresolved.Original.Path, unresolved.Original.Line, unresolved.Result, unresolved.ReasonDetail))
		}
		slices.Sort(parts)
		currentFingerprint := fingerprint(parts...)
		if currentFingerprint == locationFailureFingerprint {
			slog.Warn("location recovery made no durable progress", "job", j.JobKey, "unresolved", len(locPlan.Unresolved))
			break
		}
		locationFailureFingerprint = currentFingerprint
		details := make([]string, 0, min(5, len(locPlan.Unresolved)))
		for _, unresolved := range locPlan.Unresolved {
			if len(details) >= 5 {
				break
			}
			details = append(details, fmt.Sprintf("%s:%d — %s", unresolved.Original.Path, unresolved.Original.Line, unresolved.ReasonDetail))
		}
		obj := recoveryObjective{
			Kind:            "location",
			Reason:          "One or more verified findings could not be tied safely to the current diff. Correct their accurate locations or preserve them; never drop them silently.",
			ValidationError: strings.Join(details, "; "),
		}
		for i, c := range review.Comments {
			if slices.ContainsFunc(locPlan.Unresolved, func(item resolvedFinding) bool { return sameComment(c, item.Original) }) {
				obj.FindingIndices = append(obj.FindingIndices, i)
			}
		}
		candidate, recErr := r.attemptReviewRecovery(modelCtx, &j, worktree, prInfo, progress, review, obj, recoveryBudget, &observation)
		if recErr != nil {
			slog.Warn("location recovery unsuccessful", "job", j.JobKey, "error", recErr, "unresolved", len(locPlan.Unresolved))
			break
		}
		candidate.PriorFindings = slices.Clone(review.PriorFindings)
		review = candidate
	}
	observation.InlineFindings = len(locPlan.Inline)
	observation.SummaryFindings = len(locPlan.Summary)
	observation.UnresolvedFindings = len(locPlan.Unresolved)
	observation.LocationRecovery = locPlan.diagnostics()
	if r.metrics != nil {
		for _, rf := range locPlan.All {
			r.metrics.IncLocationValidation(rf.Diagnostic.Result)
			if rf.Result != locExactInline {
				r.metrics.IncLocationRecovery(rf.Diagnostic.Result)
			}
		}
		for range locPlan.Summary {
			r.metrics.IncSummaryFinding()
		}
	}
	if len(locPlan.Unresolved) > 0 {
		observation.Outcome = "invalid_output"
		return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), locPlan.Unresolved[0].ReasonDetail+recoveryTerminalNote(&observation, "location"), "location", locPlan.Unresolved)
	}

	// Group only validated findings. History can suggest tests, never a verdict.
	lifecycleCounts, rediscovered := classifyLifecycle(observation.Repo, observation.Number, prInfo.Files, freshSnapshot, prevReview, review.PriorFindings)
	observation.LifecycleCounts = lifecycleCounts
	observation.DismissedRediscovered = len(rediscovered)
	validated, validationErr := validateFinalReview(ctx, &j, prInfo, progress, review, freshSnapshot, rc, locPlan)
	if validationErr != nil {
		if errors.Is(validationErr, queue.ErrJobCancelled) {
			return attempts, validationErr
		}
		return attempts, r.postPartialForCategory(ctx, j, worktree, prInfo, progress.partialSnapshot(review), validationErr.Error(), "semantic", nil)
	}
	review = validated.output
	observation.EvidenceComplete = true
	observation.Reviewed = countReviewed(prInfo, review)
	verifiedAll := review.Comments
	reviewEvidence(&observation, review, freshCount)
	observation.Fresh = observation.OriginalFindings
	observation.Outcome = "publication_failed"
	advice := stabilizationAdvice(prevReview, j.HeadSHA, verifiedAll, plan)
	summaryOnly := validated.locations.Summary

	// The body is assembled as prose + structural tail so verified findings
	// and protocol markers never compete with free-form text for GitHub's
	// size cap: only the model's summary prose is shortened.
	prose := review.Summary
	var tail strings.Builder
	if len(review.PassesCompleted) > 0 {
		fmt.Fprintf(&tail, "\n\n_Review passes completed: %s_", strings.Join(review.PassesCompleted, ", "))
	}
	if len(review.FilesReviewed) > 0 {
		fmt.Fprintf(&tail, "\n_Files reviewed: %d_", len(review.FilesReviewed))
	}
	if review.HighSeveritySweep != "" {
		fmt.Fprintf(&tail, "\n_Fresh high-severity sweep: %s_", review.HighSeveritySweep)
	}
	if len(review.PriorFindings) > 0 {
		var fixed, present, unclear int
		for _, pf := range review.PriorFindings {
			switch pf.Status {
			case "fixed":
				fixed++
			case "still_present":
				present++
			default:
				unclear++
			}
		}
		fmt.Fprintf(&tail, "\n_Previous findings re-check: %d fixed, %d still present, %d unclear_", fixed, present, unclear)
	}
	switch recheckState {
	case "history_unavailable":
		tail.WriteString("\n_Previous review history was unavailable; fresh independent review results are preserved._")
	case "reconciliation_unavailable":
		tail.WriteString("\n_Previous findings could not be re-verified; fresh independent review results are preserved._")
	}
	if len(rediscovered) > 0 {
		fmt.Fprintf(&tail, "\n_Note: %d finding(s) matched an earlier dismissal and were independently rediscovered on the current revision; current evidence is preserved without suppression._", len(rediscovered))
	}
	tail.WriteString(formatSummaryFindings(summaryOnly))

	if len(review.FollowUps) > 0 {
		tail.WriteString("\n\n### Suggested follow-up issues (out of scope for this PR)\n")
		for _, f := range review.FollowUps {
			fmt.Fprintf(&tail, "- **%s** — %s\n", f.Title, f.Description)
		}
	}

	tail.WriteString(advice)
	// Growth is presentation-only. Neither model sees this comparison.
	// Verdict runs across ALL verified findings (both inline and summary-only).
	state, outcome := validated.state, validated.outcome
	prefix := ""
	if state != "REQUEST_CHANGES" {
		prefix = "**No blocking issues found.**\n\n"
	}
	if state == "COMMENT" {
		tail.WriteString("\n\n<!-- elyoraa-verdict -->")
	}
	growth := scopeSummary(modelCtx, worktree, prevReview, prInfo, j.OpeningRevision, state == "REQUEST_CHANGES", gen)
	if r.metrics != nil && strings.Contains(growth, "PR growth advisory") {
		r.metrics.IncGrowthAdvisory()
	}
	tail.WriteString(growth)
	summary := fitReviewBody(prose, prefix, tail.String())
	pubMarker := buildPublicationMarker(observation.Repo, observation.Number, j.HeadSHA, j.DeliveryID)

	publishStart := time.Now()
	skipLabel := ""
	if j.TriggerAuthor == "" && j.TriggerComment == "" && (j.Origin == "" || j.Origin == domain.OriginAuto) {
		skipLabel = skipLabelFor(r.cfg, rc)
	}
	publication, pubErr := r.publishValidatedReview(ctx, &j, prInfo, validated, summary, pubMarker, skipLabel)
	observation.PublishMS = time.Since(publishStart).Milliseconds()
	if pubErr != nil {
		if errors.Is(pubErr, queue.ErrJobCancelled) {
			observation.TimeoutCategory = timeoutSuperseded
			return attempts, pubErr
		}
		observation.TimeoutCategory = timeoutPublicationFailed
		status := "Review failed: could not post review comments."
		if strings.Contains(pubErr.Error(), "uncertain publication outcome") {
			status = "Review analysis completed, but GitHub did not confirm whether the review was published. I did not repeat the write because that could duplicate the review. Check whether a review appeared; if none did, ask the bot operator to retry the existing job."
		}
		r.updatePending(ctx, &j, status)
		r.markFailed(ctx, j, "post review")
		return attempts, fmt.Errorf("post review: %w", pubErr)
	}
	if publication.replayed {
		observation.PublicationReplayed = true
	} else {
		pubNow := time.Now()
		observation.PublishedAt = &pubNow
	}
	observation.ReviewID = publication.id
	outcome = publication.outcome

	if j.PendingCommentID != 0 {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CommentTimeout)
		_ = r.gh.DeleteComment(delCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID)
		cancel()
	}

	if !publication.replayed && observation.RecoveryModelCalls == 0 && discoveryMS > 0 && observation.PredictedMinutes > 0 {
		calErr := float64(observation.PredictedMinutes) - float64(discoveryMS)/60000.0
		observation.CalibrationErrorMin = &calErr
	}
	observation.Outcome = outcome
	checkSummary := fmt.Sprintf("Review completed.\n%d of %d listed files covered.\n%d actionable finding(s).",
		observation.Reviewed, len(prInfo.Files), len(verifiedAll))
	if len(summaryOnly) > 0 {
		checkSummary += fmt.Sprintf(" (%d published in review summary.)", len(summaryOnly))
	}
	if publication.replayed {
		checkSummary = "An existing review for this delivery was found on GitHub."
	}
	checkCtrl.finish("neutral", checkSummary)
	r.markStatus(ctx, j, "completed")
	return attempts, nil
}

// publishReviewWithRecovery posts the formal review and recovers safely from
// confirmed invalid-location rejections (retrying once as summary-only without
// re-running the model) and uncertain network outcomes (reconciling via the
// hidden publication marker instead of blindly posting a duplicate review).
func (r *ReviewUsecase) publishReviewWithRecovery(
	ctx context.Context,
	j *domain.Review,
	prInfo *github.PRInfo,
	summary string,
	fileComments []github.FileComment,
	inlineFindings []domain.Comment,
	state, outcome, marker, skipLabel string,
) (reviewPublication, error) {
	// The marker is stable for this logical delivery/head across worker retries.
	// Check it before the first POST as well as after an uncertain POST: a crash
	// or manual retry may otherwise repeat a non-idempotent write that already
	// committed but whose completion state never reached the worker.
	found, markerErr := r.findMarkedPublicationOnce(ctx, j, marker)
	if markerErr != nil {
		// A retry of this logical delivery may already have committed. When even
		// the reconciliation read is unavailable, the safe outcome is an explicit
		// publication failure rather than a blind non-idempotent write.
		if r.metrics != nil {
			r.metrics.IncPublicationFailure(github.PubErrUncertain)
		}
		return reviewPublication{}, fmt.Errorf("uncertain publication outcome: pre-write marker reconciliation failed: %w", markerErr)
	}
	if found.ID != 0 {
		slog.Info("review publication already reconciled via marker", "job", j.JobKey, "review_id", found.ID)
		return reviewPublication{id: found.ID, outcome: found.Outcome, replayed: true}, nil
	}
	// The duplicate-check read can itself take seconds. Revalidate the pinned
	// target after it so no stale formal verdict is published.
	if err := r.verifyPublicationTarget(ctx, j, prInfo, skipLabel); err != nil {
		return reviewPublication{}, err
	}
	if r.metrics != nil {
		r.metrics.IncPublicationAttempt("inline")
	}
	id, err := r.gh.PostReviewWithSides(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, summary, fileComments, j.HeadSHA, state)
	if err != nil && j.IsBot() && state == "APPROVE" && github.ClassifyPublicationError(err) == github.PubErrMalformed {
		if err := r.verifyPublicationTarget(ctx, j, prInfo, skipLabel); err != nil {
			return reviewPublication{}, err
		}
		state = "COMMENT"
		outcome = "commented"
		summary = "<!-- elyoraa-verdict -->\n" + summary
		id, err = r.gh.PostReviewWithSides(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, summary, fileComments, j.HeadSHA, state)
	}
	if err == nil {
		return reviewPublication{id: id, outcome: outcome}, nil
	}
	cat := github.ClassifyPublicationError(err)
	if r.metrics != nil {
		r.metrics.IncPublicationFailure(cat)
	}
	switch cat {
	case github.PubErrStaleRevision:
		r.updatePending(ctx, j, "Review skipped because the PR changed during review. Re-mention me on the current version.")
		r.markStatus(ctx, *j, "cancelled")
		return reviewPublication{}, queue.ErrJobCancelled

	case github.PubErrInvalidLocation:
		if len(fileComments) == 0 {
			return reviewPublication{}, err
		}
		// Confirmed uncreated HTTP 422 due to inline location rejection:
		// re-verify the target revision and retry once with summary-only findings.
		if verr := r.verifyPublicationTarget(ctx, j, prInfo, skipLabel); verr != nil {
			return reviewPublication{}, verr
		}
		fallbackSummary := strings.TrimSpace(strings.TrimSuffix(summary, marker)) + formatSummaryFindings(inlineFindings) + "\n\n" + marker
		if r.metrics != nil {
			r.metrics.IncPublicationAttempt("summary_fallback")
		}
		id2, err2 := r.gh.PostReviewWithSides(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, fallbackSummary, nil, j.HeadSHA, state)
		if err2 == nil {
			slog.Info("review published via summary fallback after inline location rejection", "job", j.JobKey, "findings", len(inlineFindings))
			return reviewPublication{id: id2, outcome: outcome}, nil
		}
		cat2 := github.ClassifyPublicationError(err2)
		if r.metrics != nil {
			r.metrics.IncPublicationFailure(cat2)
		}
		switch cat2 {
		case github.PubErrStaleRevision:
			r.updatePending(ctx, j, "Review skipped because the PR changed during review. Re-mention me on the current version.")
			r.markStatus(ctx, *j, "cancelled")
			return reviewPublication{}, queue.ErrJobCancelled
		case github.PubErrUncertain:
			if found := r.reconcileMarkedPublication(ctx, j, marker); found.ID != 0 {
				slog.Info("reconciled uncertain summary-fallback publication via marker", "job", j.JobKey, "review_id", found.ID)
				return reviewPublication{id: found.ID, outcome: found.Outcome}, nil
			}
			return reviewPublication{}, fmt.Errorf("uncertain publication outcome after summary fallback: %w", err2)
		}
		return reviewPublication{}, err2

	case github.PubErrUncertain:
		// Never blindly retry a non-idempotent POST after timeout/EOF/5xx.
		// Check whether GitHub already recorded this exact review marker.
		if found := r.reconcileMarkedPublication(ctx, j, marker); found.ID != 0 {
			slog.Info("reconciled uncertain review publication via marker", "job", j.JobKey, "review_id", found.ID)
			return reviewPublication{id: found.ID, outcome: found.Outcome}, nil
		}
		return reviewPublication{}, fmt.Errorf("uncertain publication outcome (not retried to avoid duplicate review): %w", err)

	default:
		return reviewPublication{}, err
	}
}

// findMarkedPublicationOnce performs the cheap pre-write duplicate check. It
// deliberately does not use the eventual-consistency read backoff needed after
// an uncertain POST; an ordinary first publication must not pay a latency tax.
func (r *ReviewUsecase) findMarkedPublicationOnce(ctx context.Context, j *domain.Review, marker string) (github.MarkedReview, error) {
	if r.metrics != nil {
		r.metrics.IncPublicationAttempt("prewrite_reconcile")
	}
	readCtx, cancel := context.WithTimeout(ctx, min(r.cfg.CommentTimeout, 10*time.Second))
	defer cancel()
	return r.gh.FindMarkedPublication(readCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, r.cfg.BotHandle, j.HeadSHA, marker)
}

// reconcileMarkedPublication performs the only safe retry after an uncertain
// non-idempotent review POST: a bounded read looking for the hidden marker.
// It deliberately never re-POSTs when the outcome cannot be confirmed.
func (r *ReviewUsecase) reconcileMarkedPublication(ctx context.Context, j *domain.Review, marker string) github.MarkedReview {
	if r.metrics != nil {
		r.metrics.IncPublicationAttempt("reconcile")
	}
	recCtx, cancel := context.WithTimeout(ctx, min(r.cfg.CommentTimeout, 10*time.Second))
	defer cancel()
	// A non-idempotent POST cannot safely be repeated, but the reconciliation
	// read can. GitHub may briefly lag after returning a gateway error for a
	// committed review, so perform a tiny bounded read retry inside the existing
	// publication timeout before declaring an explicit publication failure.
	for attempt := 0; attempt < 3; attempt++ {
		found, err := r.gh.FindMarkedPublication(recCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, r.cfg.BotHandle, j.HeadSHA, marker)
		if err == nil && found.ID != 0 {
			return found
		}
		if attempt == 2 {
			break
		}
		delay := []time.Duration{250 * time.Millisecond, 750 * time.Millisecond}[attempt]
		timer := time.NewTimer(delay)
		select {
		case <-recCtx.Done():
			timer.Stop()
			return github.MarkedReview{}
		case <-timer.C:
		}
	}
	return github.MarkedReview{}
}

func (r *ReviewUsecase) verifyPublicationTarget(ctx context.Context, j *domain.Review, pr *github.PRInfo, skipLabel string) error {
	if err := r.verifyTargetWithPolicy(ctx, j, pr, skipLabel); err != nil {
		return err
	}
	if owner, ok := r.d.(interface {
		OwnsPublication(context.Context, domain.Review) (bool, error)
	}); ok {
		owned, err := owner.OwnsPublication(ctx, *j)
		if err != nil {
			return fmt.Errorf("verify publication ownership: %w", err)
		}
		if !owned {
			return queue.ErrJobCancelled
		}
	}
	if ctx.Err() != nil {
		return queue.ErrJobCancelled
	}
	return nil
}

// A push or retarget need not enqueue a new job. Check before publishing
// model output, including partial results and split proposals.
func (r *ReviewUsecase) verifyTarget(ctx context.Context, j *domain.Review, prInfo *github.PRInfo) error {
	return r.verifyTargetWithPolicy(ctx, j, prInfo, "")
}

func (r *ReviewUsecase) verifyTargetWithPolicy(ctx context.Context, j *domain.Review, prInfo *github.PRInfo, skipLabel string) error {
	if ctx.Err() != nil {
		return queue.ErrJobCancelled
	}
	current, err := r.gh.GetPRMetadata(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber)
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	if err != nil {
		r.updatePending(ctx, j, "Review stopped: could not verify the current PR revision. Re-mention me to retry.")
		r.markFailed(ctx, *j, "verify PR revision")
		return fmt.Errorf("verify PR revision: %w", err)
	}
	if skipLabel != "" && slices.Contains(current.Labels, skipLabel) {
		r.updatePending(ctx, j, "Review skipped because this PR now opts out of automatic review.")
		r.markStatus(ctx, *j, "cancelled")
		return queue.ErrJobCancelled
	}
	if !sameReviewTarget(prInfo, current) {
		r.updatePending(ctx, j, "Review skipped because the PR changed during review. Re-mention me on the current version.")
		r.markStatus(ctx, *j, "cancelled")
		return queue.ErrJobCancelled
	}
	if ctx.Err() != nil {
		return queue.ErrJobCancelled
	}

	return nil
}

func (r *ReviewUsecase) markFailed(ctx context.Context, j domain.Review, msg string) {
	if r.store != nil && j.DeliveryID != "" {
		_ = r.store.UpdateStatus(ctx, j.DeliveryID, "failed", msg)
	}
}

// processIssue handles an issue analysis job: spawn Crush to analyze the issue
// and post the response as a comment. If the repo is cloned on the server,
// Crush gets a worktree so it can search the code. If not, Crush analyzes
// from the issue text alone and mentions that the repo isn't available.
func (r *ReviewUsecase) processIssue(ctx context.Context, j *domain.Review) (attempts int, err error) {
	attempts = 1
	body := pendingBody(j, jobBudget(r.cfg, *j))
	if j.PendingCommentID != 0 {
		editCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
		_ = r.gh.EditComment(editCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
		cancel()
	} else {
		pendingCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
		commentID, err := r.gh.PostPendingComment(pendingCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
		cancel()
		if err != nil {
			slog.Warn("failed to post pending comment", "error", err)
		} else {
			j.PendingCommentID = commentID
		}
	}

	// Try to get a worktree so Crush can search the repo code.
	// If the repo isn't cloned, fall back to a temp dir and tell Crush.
	workdir := ""
	var cleanup func()
	repoAvailable := false

	token, tokenErr := r.gh.InstallationToken(ctx, j.InstallationID)
	if tokenErr == nil {
		if fetchErr := r.cache.Fetch(ctx, j.Owner, j.Repo, token); fetchErr == nil {
			// Use the default branch HEAD as the worktree base.
			wt, cl, wtErr := r.cache.AddWorktree(ctx, j.Owner, j.Repo, j.PRNumber, "HEAD")
			if wtErr == nil {
				workdir = wt
				cleanup = cl
				repoAvailable = true
			}
		}
	}

	if workdir == "" {
		tmpDir, err := os.MkdirTemp("", "elyoraa-issue-*")
		if err != nil {
			r.updatePending(ctx, j, "Issue analysis failed: internal error.")
			r.markFailed(ctx, *j, "mkdir temp")
			return attempts, fmt.Errorf("mkdir temp: %w", err)
		}
		workdir = tmpDir
		cleanup = func() { os.RemoveAll(tmpDir) }
	}
	defer cleanup()

	j.RepoAvailable = repoAvailable

	// Fetch the discussion so the analysis can follow prior discussion:
	// previous bot replies, human acceptance of a proposal, open questions.
	thread := r.fetchConversation(ctx, j)

	prompt, err := r.renderIssuePrompt(j, thread)
	if err != nil {
		r.updatePending(ctx, j, "Issue analysis failed: could not render prompt.")
		r.markFailed(ctx, *j, "render issue prompt")
		return attempts, fmt.Errorf("render issue prompt: %w", err)
	}

	out, attempts, _, err := r.runCrush(ctx, j, workdir, prompt, nil)
	if err != nil {
		if ctx.Err() == context.Canceled {
			r.markStatus(ctx, *j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		r.updatePending(ctx, j, r.crushFailureStatus(j, "Issue analysis", err, attempts))
		r.markFailed(ctx, *j, crushFailureMark("run crush issue", err))
		return attempts, fmt.Errorf("run crush issue: %w", err)
	}

	// Post the analysis as an issue comment. If Crush appended a create_issues
	// action block (i.e. a human accepted a proposed breakdown), create the
	// issues and link them under the reply.
	response := strings.TrimSpace(out)

	actions, response := parseIssueActions(response)
	if response == "" {
		response = "No output from analysis."
	}

	var createErr error
	if ctx.Err() == nil && len(actions.CreateIssues) > 0 {
		var note string
		note, createErr = r.createIssues(ctx, j, actions.CreateIssues)
		response += note
	}
	if err := r.publishResult(ctx, *j, response); err != nil {
		r.markFailed(ctx, *j, "publish issue analysis")
		return attempts, err
	}
	if createErr != nil {
		r.markFailed(ctx, *j, "create issues")
		return attempts, createErr
	}
	r.markStatus(ctx, *j, "completed")
	return attempts, nil
}

func (r *ReviewUsecase) renderIssuePrompt(j *domain.Review, thread []ConversationEntry) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "issue.md"))
	if err != nil {
		return "", err
	}

	data := map[string]any{
		"Owner":          j.Owner,
		"Repo":           j.Repo,
		"IssueNumber":    j.PRNumber,
		"Title":          j.Title,
		"Author":         j.Author,
		"Body":           j.Body,
		"TriggerComment": j.TriggerComment,
		"BotHandle":      r.cfg.BotHandle,
		"RepoAvailable":  j.RepoAvailable, "Thread": thread,
		"SyncCmd": r.syncCmd(),
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// issueActions is the optional JSON action block Crush appends to an issue
// reply when a human has accepted a proposed breakdown.
type issueActions struct {
	CreateIssues []domain.ProposedIssue `json:"create_issues"`
}

// maxCreatedIssues bounds how many issues one job may create.
const maxCreatedIssues = 10

// parseIssueActions extracts a trailing ```json action block from Crush's
// reply, returning the actions and the reply text with the block removed.
// Any well-formed actions block is stripped — even an empty create_issues —
// so protocol JSON never leaks into the posted reply.
func parseIssueActions(out string) (issueActions, string) {
	var acts issueActions
	matches := findFencedBlocks(out, "json")
	if len(matches) == 0 {
		return acts, out
	}
	last := matches[len(matches)-1]
	if err := json.Unmarshal([]byte(last.body), &acts); err != nil {
		return issueActions{}, out
	}
	if acts.CreateIssues == nil {
		// Parsed but not an actions block (illustrative JSON) — leave it.
		return issueActions{}, out
	}
	cleaned := strings.TrimSpace(stripFencedBlocks(out, []fencedBlock{last}))
	return acts, cleaned
}

// Keep routing, retry and calibration consistent without rewriting the
// replacement job if a newer mention superseded this one during triage.
func (r *ReviewUsecase) transition(ctx context.Context, j *domain.Review, typ string) {
	j.Type = typ
	r.d.UpdateJob(j.JobKey, func(slot *domain.Review) {
		if slot.DeliveryID == j.DeliveryID {
			slot.Type = typ
		}
	})
	if r.tracker != nil {
		r.tracker.Annotate(ctx, j.JobKey, queue.JobAnnotation{DeliveryID: j.DeliveryID, Type: typ})
	}
}

// Leave time for the final revision check and GitHub writes.
func modelDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	reserve := min(time.Until(deadline)/10, time.Minute)
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

// processOversize handles a PR that exceeds the review-time budget. Instead
// of a full review it runs a single Crush pass that analyzes the diff and
// proposes how to split the PR into smaller, reviewable pieces — posted as
// a saved proposal. Acceptance runs separately without a model.
func (r *ReviewUsecase) processOversize(ctx context.Context, j *domain.Review, worktree string, prInfo *github.PRInfo, size prSize) (attempts int, err error) {
	attempts = 1
	slog.Info("oversize PR: skipping full review for split proposal",
		"job", j.JobKey, "files", size.Files, "additions", size.Additions,
		"deletions", size.Deletions, "generated_files", size.GeneratedFiles,
		"est_minutes", size.EstMinutes, "budget_minutes", jobBudget(r.cfg, *j),
		"truncated", size.Truncated, "create_mode", j.SplitCreate)

	if r.q == nil {
		r.markFailed(ctx, *j, "missing proposal store")
		return attempts, errors.New("split proposal storage unavailable")
	}
	store := r.q.Journal()
	key := proposalKey(j)
	previous, err := store.Proposal(ctx, key)
	if err != nil {
		return 0, err
	}
	prompt, err := r.renderSplitPrompt(j, prInfo, size)
	if err != nil {
		r.updatePending(ctx, j, "Review failed: could not render prompt.")
		r.markFailed(ctx, *j, "render split prompt")
		return attempts, fmt.Errorf("render split prompt: %w", err)
	}

	modelCtx, stopModel := modelDeadline(ctx)
	defer stopModel()
	out, attempts, _, err := r.runCrush(modelCtx, j, worktree, prompt, func(out string) error {
		_, err := parseProposal(out)
		return err
	})
	if err != nil {
		if ctx.Err() == context.Canceled {
			r.markStatus(ctx, *j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		message := r.crushFailureStatus(j, "Split analysis", err, attempts)
		message += r.stackHint(ctx, worktree, j, prInfo)
		if writeErr := r.publishResult(ctx, *j, message); writeErr != nil {
			r.markFailed(ctx, *j, "post split failure")
			return attempts, fmt.Errorf("post split failure: %w", writeErr)
		}
		r.markFailed(ctx, *j, crushFailureMark("run crush split", err))
		return attempts, fmt.Errorf("run crush split: %w", err)
	}

	p, err := parseProposal(out)
	if err != nil {
		return attempts, err
	}
	p.Head, p.Base, p.Status = j.HeadSHA, j.BaseSHA, "open"
	p.ID = fingerprint(key, j.HeadSHA, j.BaseSHA, j.DeliveryID, renderProposal(p))
	response := r.formatSplitProposal(j, prInfo, size, renderProposal(p)+r.stackHint(ctx, worktree, j, prInfo))
	if err := r.verifyTarget(ctx, j, prInfo); err != nil {
		return attempts, err
	}
	staged := p
	staged.Status = "publishing"
	if err := store.ReplaceProposal(ctx, key, previous, staged); err != nil {
		return attempts, err
	}
	if err := r.publishResult(ctx, *j, response); err != nil {
		if errors.Is(err, queue.ErrJobCancelled) {
			return attempts, err
		}
		r.markFailed(ctx, *j, "post split result")
		return attempts, fmt.Errorf("post split result: %w", err)
	}
	openCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CommentTimeout)
	err = store.ReplaceProposal(openCtx, key, staged, p)
	cancel()
	if err != nil {
		return attempts, err
	}
	if r.metrics != nil {
		r.metrics.IncSplitEvent("recommended")
	}
	r.markStatus(ctx, *j, "split_suggested")
	return attempts, nil
}

// The model proposes the split. Go owns the reason and next steps since
// only the server knows whether the file list was complete.
func (r *ReviewUsecase) formatSplitProposal(j *domain.Review, pr *github.PRInfo, size prSize, proposal string) string {
	budget := jobBudget(r.cfg, *j)
	limit := r.cfg.MaxChangedFiles
	reason := "Here is a proposed split for this PR."
	guidance := fmt.Sprintf("A collaborator can reply `@%s /accept` to create the proposed issues.", r.cfg.BotHandle)
	switch {
	case size.Truncated && limit > 0 && pr.ReviewableFiles > limit:
		binaryNote := ""
		if size.BinaryFiles > 0 {
			binaryNote = fmt.Sprintf(" (%d binary/zero-text-patch assets)", size.BinaryFiles)
		}
		reason = fmt.Sprintf("Full review skipped because this PR changes %d files%s and the configured limit is %d. Generated and ignored paths are excluded.", pr.ReviewableFiles, binaryNote, limit)
		guidance += fmt.Sprintf(" For a full review, split the PR or raise MAX_CHANGED_FILES to at least %d, then request `@%s /review`.", pr.ReviewableFiles, r.cfg.BotHandle)
	case size.Truncated:
		reason = "Full review skipped because the changed-file list was incomplete."
		guidance += " A full review requires the complete file list."
	case !j.HasExplicitIntent() && size.tooBig(budget):
		reason = fmt.Sprintf("Full review skipped because the estimated effort of ~%d min exceeds the %d min review budget.", size.EstMinutes, budget)
	}
	if !size.Truncated {
		guidance += fmt.Sprintf(" Reply `@%s /review` to request a full review instead.", r.cfg.BotHandle)
	}
	return reason + "\n\n" + proposal + "\n\n> " + guidance
}

func (r *ReviewUsecase) renderSplitPrompt(j *domain.Review, prInfo *github.PRInfo, size prSize) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "split.md"))
	if err != nil {
		return "", err
	}

	patch, _ := reviewPatch(prInfo, r.cfg.MaxPatchBytes)
	data := map[string]any{
		"Owner":          j.Owner,
		"Repo":           j.Repo,
		"RepoKey":        fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"PRNumber":       j.PRNumber,
		"Title":          j.Title,
		"Body":           j.Body,
		"Author":         j.Author,
		"HeadSHA":        j.HeadSHA,
		"BaseSHA":        j.BaseSHA,
		"BotHandle":      r.cfg.BotHandle,
		"TriggerComment": j.TriggerComment,
		"SyncCmd":        r.syncCmd(),
		"Size":           size,
		"BudgetMinutes":  jobBudget(r.cfg, *j),

		"PatchText":   patch,
		"PatchTooBig": compactPatch(prInfo),
		"Files":       prInfo.Files,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (r *ReviewUsecase) markStatus(ctx context.Context, j domain.Review, status string) {
	if r.store != nil && j.DeliveryID != "" {
		_ = r.store.UpdateStatus(ctx, j.DeliveryID, status, "")
	}
}

func (r *ReviewUsecase) updatePending(ctx context.Context, j *domain.Review, body string) {
	if j.PendingCommentID == 0 || ctx.Err() == context.Canceled {
		return
	}
	body = body + "\n\n" + inProgressMarker
	if ctx.Err() != nil {
		ctx = context.Background()
	}
	ctx2, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
	defer cancel()
	_ = r.gh.EditComment(ctx2, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
}

// ReconcileStuckJobs runs once at startup: tracker records whose job is
// gone for good — killed mid-flight with no surviving queue row — are
// marked failed (retryable via POST /jobs/retry) and their pending
// comments fixed so the PR doesn't show "in progress" forever.
// StuckProcessing is backend-aware: a record whose queue row survived —
// still queued on disk, reclaimed from in-flight, or owned by a live
// replica — re-runs on its own and is left alone.
func (r *ReviewUsecase) ReconcileStuckJobs(ctx context.Context) {
	if r.q == nil {
		return
	}
	t := r.q.Tracker()
	if t == nil {
		return
	}
	for _, rec := range t.StuckProcessing(ctx) {
		j := rec.Job
		if j.JobKey == "" {
			// Skeleton record (e.g. written by Started on a replica before
			// the Enqueued insert landed) — backfill the identity fields so
			// Failed upserts the real row, not an empty key.
			j.JobKey, j.Owner, j.Repo, j.PRNumber = rec.JobKey, rec.Owner, rec.Repo, rec.PRNumber
		}
		t.Failed(ctx, j, 0, errors.New("interrupted by restart"))
		r.gh.UpdateCheck(j, "cancelled", "Interrupted by restart")
		if j.PendingCommentID != 0 {
			editCtx, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
			err := r.gh.EditComment(editCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID,
				"Interrupted by a restart — re-mention me to retry this job.")
			cancel()
			if err != nil {
				slog.Warn("reconcile: pending comment edit failed",
					"job", rec.JobKey, "comment", j.PendingCommentID, "error", err)
			}
		}
		slog.Info("reconciled stuck job", "job", rec.JobKey, "type", rec.Type)
	}
}

// priorFindingsCap bounds how many previous-review comments are injected
// into the next review prompt.
const priorFindingsCap = 30

// fetchPreviousReviewResult returns the most recent bot review on the PR
// along with whether history retrieval succeeded.
func (r *ReviewUsecase) fetchPreviousReviewResult(ctx context.Context, j *domain.Review) (*github.PreviousReview, bool) {
	cctx, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
	defer cancel()
	prev, err := r.gh.GetPreviousReview(cctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, r.cfg.BotHandle, priorFindingsCap)
	if err != nil {
		slog.Warn("failed to fetch previous review", "job", j.JobKey, "owner", j.Owner, "repo", j.Repo, "pr", j.PRNumber, "error", err)
		return nil, false
	}
	return prev, true
}

func (r *ReviewUsecase) renderPrompt(j *domain.Review, prInfo *github.PRInfo, progress *reviewProgress) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "review.md"))
	if err != nil {
		return "", err
	}

	patch, missing, binary := reviewPatchDetailed(prInfo, r.cfg.MaxPatchBytes)
	progress.requirePatches(prInfo, missing)
	coveragePlan := formatCoveragePlan(buildCoveragePlan(prInfo))
	data := map[string]any{
		"Owner":        j.Owner,
		"Repo":         j.Repo,
		"PRNumber":     j.PRNumber,
		"Title":        j.Title,
		"Body":         j.Body,
		"HeadSHA":      j.HeadSHA,
		"BaseSHA":      j.BaseSHA,
		"RepoKey":      fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"Guidelines":   progress.guidelines,
		"Intent":       progress.intent,
		"CoveragePlan": coveragePlan,
		"Missing":      missing,
		"Binary":       binary,
		"PatchText":    patch,
		"PatchTooBig":  compactPatch(prInfo),
		"Files":        prInfo.Files,
		"SyncCmd":      r.syncCmd(),
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// maxOutputLogBytes caps how much subprocess output is written to logs.
const maxOutputLogBytes = 8192

// crushPreflightTimeout bounds the CLI version check so a hung CLI
// doesn't consume the whole attempt budget.
const crushPreflightTimeout = 60 * time.Second

// runCrush invokes the Crush CLI, retrying transient failures with exponential
// backoff. When validate is non-nil, a zero-exit run whose output fails
// validation never reaches the caller as a success. Fresh reviews with bounded
// recovery enabled return that localized structured-output failure to the
// recovery coordinator; with recovery disabled they preserve the legacy
// whole-run retry behavior.
// It returns the combined output, the number of attempts used, and the final
// error (if any).
// The lastDuration return is the final attempt's wall time (preflight +
// exec), recorded for calibration — pickup→finish includes retry backoffs
// that would otherwise depress the measured lines-per-minute rate.
func (r *ReviewUsecase) runCrush(ctx context.Context, j *domain.Review, worktree, prompt string, validate func(string) error) (string, int, time.Duration, error) {
	return r.runCrushWithProgress(ctx, j, worktree, prompt, validate, nil)
}
func (r *ReviewUsecase) runCrushWithProgress(ctx context.Context, j *domain.Review, worktree, prompt string, validate func(string) error, progress *reviewProgress) (string, int, time.Duration, error) {
	tmpDir, err := os.MkdirTemp("", "elyoraa-review-*")
	if err != nil {
		return "", 0, 0, err
	}
	defer os.RemoveAll(tmpDir)

	model := r.jobModel(j)
	args := []string{"run", "--quiet"}
	if model != "" {
		args = append(args, "--model", model)
	}
	toolPrompt := "Repository access is through the elyoraa MCP tools only: mcp__elyoraa__read_file, mcp__elyoraa__list_files, mcp__elyoraa__search, mcp__elyoraa__git (read-only argv, without a shell), and mcp__elyoraa__sync. Paths are relative to the repository worktree. Use these tools to inspect code within the advertised scope. Shell execution, edits, and direct network access are unavailable.\n\n"
	if progress != nil {
		toolPrompt = "Repository access is through the elyoraa MCP tools only: mcp__elyoraa__read_file, mcp__elyoraa__list_files, mcp__elyoraa__search, and mcp__elyoraa__git (read-only argv, without a shell). Paths are relative to the repository worktree. Use these tools to inspect code within the advertised scope. Shell execution, edits, and direct network access are unavailable.\n\n"
	}
	prompt = toolPrompt + prompt

	maxRetries := r.cfg.CrushMaxRetries
	if progress != nil {
		if _, targeted := progress.recoveryTargetSnapshot(); targeted {
			maxRetries = 0 // one bounded targeted pass; outer validation decides terminal status
		}
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	maxAttempts := maxRetries + 1

	for attempt := 1; ; attempt++ {
		attemptTimeout := r.attemptTimeout(j)
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		attemptDeadline, attemptHasDeadline := attemptCtx.Deadline()
		parentDeadline, parentHasDeadline := ctx.Deadline()
		deadlineIsJobBudget := attemptHasDeadline && parentHasDeadline && !attemptDeadline.Before(parentDeadline)
		log := r.jobLogger(j, attempt, worktree, args, model)
		attemptStart := time.Now()

		var out string
		var runErr error
		transient := true
		reason := "preflight"

		if r.cfg.CrushPreflightCheck {
			if perr := r.crushPreflight(attemptCtx, tmpDir); perr != nil {
				runErr = fmt.Errorf("crush preflight: %w", perr)
				if rsn, det := deterministicCrushReason(runErr, runErr.Error()); det {
					transient, reason = false, rsn
				}
			}
		}
		if runErr == nil {
			// Run from a trusted, per-job directory. Never let Crush load a PR's
			// crush.json/crushrc (which can execute code during configuration).
			repo, err := startReviewRepo(attemptCtx, worktree, func(syncCtx context.Context) error {
				if r.gh == nil || r.cache == nil {
					return errors.New("repository sync unavailable")
				}
				token, err := r.gh.InstallationToken(syncCtx, j.InstallationID)
				if err != nil {
					return err
				}
				return r.cache.Fetch(syncCtx, j.Owner, j.Repo, token)
			}, progress)
			if err != nil {
				cancel()
				return "", attempt - 1, 0, err
			}

			if err := writeCrushConfig(tmpDir, repo); err != nil {
				repo.Close()
				cancel()
				return "", attempt - 1, 0, err
			}
			log.Info("crush run started")
			input := prompt
			if progress != nil {
				if targets, targeted := progress.recoveryTargetSnapshot(); targeted {
					progress.startTargeted(attemptDeadline, targets)
				} else {
					progress.start(attemptDeadline)
				}
				input = fmt.Sprintf("Time available: %d seconds including final output.\n", int(time.Until(attemptDeadline).Seconds())) + prompt
			}
			execCtx := attemptCtx
			targeted := progress != nil && progress.recoveryKind != ""
			if targeted {
				// Reserve the subprocess pipe-drain interval inside the model
				// deadline. A child retaining an output pipe cannot hold up
				// the recovery coordinator for the normal 30-second delay.
				var stopExec context.CancelFunc
				execCtx, stopExec = context.WithDeadline(attemptCtx, attemptDeadline.Add(-recoveryPipeDrain))
				if execCtx.Err() == nil && progress.observation != nil {
					progress.observation.RecoveryModelCalls++
				}
				out, runErr = r.execCrush(execCtx, tmpDir, args, input, attempt, recoveryPipeDrain)
				if execCtx.Err() != nil {
					runErr = execCtx.Err()
				}
				stopExec()
			} else {
				out, runErr = r.execCrush(execCtx, tmpDir, args, input, attempt, 0)
			}
			if progress != nil {
				progress.sealToolSession()
			}
			repo.Close()
			switch {
			case runErr != nil:
				transient, reason = classifyCrushError(runErr, attemptCtx, out)
				if targeted && errors.Is(runErr, context.DeadlineExceeded) {
					reason = "attempt timeout"
				}
				if !targeted && reason == "attempt timeout" && deadlineIsJobBudget {
					reason = "job timeout"
				}
			case validate != nil:
				if verr := validate(out); verr != nil {
					// The coordinator handles malformed review output. Only
					// an empty response can use the no-recovery retry path.
					transient = progress == nil || r.cfg.ReviewRecoveryAttempts == 0 && strings.TrimSpace(out) == ""
					runErr, reason = verr, "malformed output"
				}
			}
		}
		cancel()
		if progress != nil && progress.observation != nil {
			a := progress.observation
			baseTries, baseModelMS := progress.telemetryBase()
			attemptMS := time.Since(attemptStart).Milliseconds()
			a.Tries = baseTries + attempt
			a.ModelMS = baseModelMS + attemptMS
			a.ModelTriesMS = append(a.ModelTriesMS, attemptMS)
			readUsage(tmpDir, attempt, a)
		}

		if runErr == nil {
			return out, attempt, time.Since(attemptStart), nil
		}

		// Review output can contain private code and unfiltered findings.
		// Use the classified failure for operations and keep the response in
		// the coordinator for salvage.
		tail := ""
		if progress == nil && !j.IsReview() {
			tail = redactedTailString(out, maxOutputLogBytes)
		}
		wait := r.backoff(attempt)
		stopEarly := progress != nil && (progress.snapshot() != nil || (parentHasDeadline && time.Until(parentDeadline) <= wait+min(attemptTimeout/4, 30*time.Second)))
		if stopEarly || progress != nil && strings.TrimSpace(out) != "" || !transient || attempt > maxRetries || ctx.Err() != nil {
			if reason == "canceled" {
				log.Info("crush run canceled", "output", tail)
			} else {
				log.Error("crush run failed", "error", runErr, "transient", transient, "reason", reason, "output", tail)
			}
			return out, attempt, time.Since(attemptStart), &crushRunError{cause: runErr, reason: reason, transient: transient}
		}

		log.Warn("crush attempt failed, will retry", "error", runErr, "reason", reason, "output", tail, "retry_in", wait.String())
		r.updatePending(ctx, j, r.retryStatusText(j, attempt, maxAttempts, reason, wait))
		if !sleepCtx(ctx, wait) {
			reason := "canceled"
			if ctx.Err() == context.DeadlineExceeded {
				reason = "job timeout"
			}
			return "", attempt, 0, &crushRunError{cause: ctx.Err(), reason: reason}
		}
	}
}

// crushRunError preserves the machine classification of the final Crush
// failure. The subprocess error alone is usually just "exit status 1" or
// "signal: killed"; the reason is the safe, user-explainable part.
type crushRunError struct {
	cause     error
	reason    string
	transient bool
}

func (e *crushRunError) Error() string {
	if e.cause == nil {
		return e.reason
	}
	if e.reason == "" {
		return e.cause.Error()
	}
	return fmt.Sprintf("%s: %v", e.reason, e.cause)
}

func (e *crushRunError) Unwrap() error { return e.cause }

func crushErrorReason(err error) string {
	var ce *crushRunError
	if errors.As(err, &ce) {
		return ce.reason
	}
	return ""
}

// humanCrushReason renders the internal classification as a safe short
// phrase. It deliberately does not include subprocess stdout/stderr, which
// may contain provider details or repository material.
func humanCrushReason(reason string) string {
	switch reason {
	case "job timeout":
		return "the overall processing budget expired"
	case "attempt timeout":
		return "the per-attempt timeout expired"
	case "malformed output":
		return "the model returned malformed output"
	case "no output":
		return "the model exited without output"
	case "preflight":
		return "the Crush preflight check failed"
	case "binary not found":
		return "the Crush binary is missing"
	case "unrecognized error output":
		return "Crush exited with an unrecognized error"
	case "":
		return "Crush exited before producing a usable result"
	}
	if strings.HasPrefix(reason, "transient: ") {
		return "a transient error (" + strings.TrimPrefix(reason, "transient: ") + ")"
	}
	if strings.HasPrefix(reason, "deterministic: ") {
		return "a non-retriable error (" + strings.TrimPrefix(reason, "deterministic: ") + ")"
	}
	if strings.Contains(reason, "signal") {
		return "the Crush process was killed before finishing"
	}
	return reason
}

func formatBudget(d time.Duration) string {
	if d <= 0 {
		return "unbounded"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return fmt.Sprintf("%dms", d.Round(time.Millisecond).Milliseconds())
}

func (r *ReviewUsecase) maxCrushAttempts() int {
	if r.cfg.CrushMaxRetries < 0 {
		return 1
	}
	return r.cfg.CrushMaxRetries + 1
}

// retryStatusText is the transient status left while a retry is backing off.
// It makes token spend visible as it happens instead of leaving the PR on a
// static "in progress" message for the whole timeout budget.
func (r *ReviewUsecase) retryStatusText(j *domain.Review, failedAttempt, maxAttempts int, reason string, wait time.Duration) string {
	return fmt.Sprintf(
		"%s\n\nLatest status: attempt %d of %d failed — %s. Retrying in %s. The %s overall job budget is still enforced.",
		pendingText(j, jobBudget(r.cfg, *j)), failedAttempt, maxAttempts, humanCrushReason(reason), formatBudget(wait), formatBudget(r.jobTimeout(j)),
	)
}

// crushFailureStatus explains the terminal result without exposing raw agent
// output. Timeout messages also state explicitly that processing stopped, so
// users can tell the token spend was bounded rather than still running.
func (r *ReviewUsecase) crushFailureStatus(j *domain.Review, action string, err error, attempts int) string {
	maxAttempts := r.maxCrushAttempts()
	if attempts < 1 {
		attempts = 1
	}
	if attempts > maxAttempts {
		maxAttempts = attempts
	}
	progress := fmt.Sprintf("attempt %d of %d", attempts, maxAttempts)
	reason := crushErrorReason(err)

	next := "Re-mention me to retry or increase the server timeout."
	if j.IsReview() {
		next = r.splitSuggestion()
	}
	switch reason {
	case "job timeout":
		return fmt.Sprintf(
			"%s timed out: the model ran out of time within the %s processing budget during %s before a usable result was produced. Nothing was posted; the run was stopped instead of consuming more tokens. %s",
			action, formatBudget(r.jobTimeout(j)), progress, next,
		)
	case "attempt timeout":
		return fmt.Sprintf(
			"%s failed: the model hit the %s per-attempt timeout during %s before producing a usable result. Nothing was posted. %s",
			action, formatBudget(r.attemptTimeout(j)), progress, next,
		)
	case "malformed output":
		return fmt.Sprintf(
			"%s failed: the model returned malformed output on %s. Nothing was posted rather than risking an incorrect result. Re-mention me to retry.",
			action, progress,
		)
	default:
		return fmt.Sprintf(
			"%s failed: %s on %s, so no usable result was posted. Re-mention me to retry.",
			action, humanCrushReason(reason), progress,
		)
	}
}

// crushFailureMark is the concise machine/audit version of the same reason.
func crushFailureMark(operation string, err error) string {
	if reason := crushErrorReason(err); reason != "" {
		return operation + ": " + reason
	}
	return operation
}

// crushPreflight checks the installed fork without loading untrusted config.
// Provider/model authentication is validated by the run itself; `crush models`
// also lists unconfigured providers and cannot establish credential validity.
// redactedTailString redacts before truncating so a credential split by the
// tail boundary cannot leak a nearly complete suffix.
func redactedTailString(value string, maxBytes int) string {
	return tailString(github.RedactIssueField(value), maxBytes)
}

func (r *ReviewUsecase) crushPreflight(ctx context.Context, dir string) error {
	pfCtx, cancel := context.WithTimeout(ctx, crushPreflightTimeout)
	defer cancel()
	cmd := r.crushCommand(pfCtx, dir, []string{"--version"}, 0)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("crush --version: %w: %s", err, redactedTailString(string(out), 2048))
	}
	return nil
}

const recoveryPipeDrain = 100 * time.Millisecond

// execCrush sends the prompt on stdin and parses stdout alone: diagnostics on
// stderr must never be mistaken for an agent's JSON review or action block.
func (r *ReviewUsecase) execCrush(ctx context.Context, dir string, args []string, prompt string, attempt int, waitDelay time.Duration) (string, error) {
	cmd := r.crushCommand(ctx, dir, args, attempt)
	if waitDelay > 0 {
		cmd.WaitDelay = waitDelay
	}
	cmd.Env = append(cmd.Env, "CRUSH_EVAL_TELEMETRY="+filepath.Join(dir, fmt.Sprintf("usage-%d.json", attempt)))
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil && stderr.Len() > 0 {
		err = &crushProcessError{error: err, diagnostics: redactedTailString(stderr.String(), maxOutputLogBytes)}
	}
	return stdout.String(), err
}

type crushProcessError struct {
	error
	diagnostics string
}

func (e *crushProcessError) Unwrap() error { return e.error }

var crushEnvExact = map[string]bool{
	"PATH": true, "HOME": true, "LANG": true, "TZ": true, "TERM": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

var crushEnvProviderPrefixes = []string{
	"ANTHROPIC_", "OPENAI_", "GEMINI_", "GOOGLE_", "OPENROUTER_", "VERTEX",
	"AZURE_", "AWS_", "BEDROCK_", "XAI_", "GROQ_", "MISTRAL_", "DEEPSEEK_",
	"COHERE_", "TOGETHER_",
}

func allowedCrushEnvKey(key string) bool {
	if crushEnvExact[key] || strings.HasPrefix(key, "LC_") {
		return true
	}
	for _, prefix := range crushEnvProviderPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func crushChildEnvironment(inherited, controlled []string) []string {
	values := make(map[string]string, len(inherited)+len(controlled))
	for _, entry := range inherited {
		key, value, ok := strings.Cut(entry, "=")
		if ok && allowedCrushEnvKey(key) {
			values[key] = value
		}
	}
	for _, entry := range controlled {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func (r *ReviewUsecase) crushCommand(ctx context.Context, dir string, args []string, attempt int) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.cfg.CrushBin, args...)
	isolateChildProcessGroup(cmd)
	cmd.Dir = dir
	cmd.WaitDelay = 30 * time.Second
	// The model provider may need environment credentials, but the child is not
	// the server: forward only system basics and explicit provider namespaces.
	// Server secrets (database, webhook, GitHub App, queue and admin settings)
	// are never inherited. Repository tools run in Go and never expose this
	// environment or the trusted Crush configuration.
	controlled := []string{
		"CRUSH_GLOBAL_CONFIG=" + r.cfg.CrushConfigDir,
		"CRUSH_GLOBAL_DATA=" + r.cfg.CrushDataDir,
		"CRUSH_DATA_DIR=" + filepath.Join(dir, fmt.Sprintf("attempt-%d", attempt)),
		"CRUSH_CLIENT_SERVER=false",
		"CRUSH_DISABLE_METRICS=1",
		"CRUSH_DISABLE_PROVIDER_AUTO_UPDATE=1",
		"CRUSH_SKILLS_DIR=" + filepath.Join(dir, "skills"),
		"XDG_CACHE_HOME=" + dir,
		"TMPDIR=" + dir,
		"GIT_TERMINAL_PROMPT=0",
	}
	cmd.Env = crushChildEnvironment(os.Environ(), controlled)
	return cmd
}

// jobModel returns the Crush model for this job type: dedicated lighter
// models may handle routing/triage while reviews keep CRUSH_MODEL.
func (r *ReviewUsecase) jobModel(j *domain.Review) string {
	switch {
	case j.IsRespond():
		if r.cfg.RespondModel != "" {
			return r.cfg.RespondModel
		}
	case j.IsGate():
		if r.cfg.GateModel != "" {
			return r.cfg.GateModel
		}
		if r.cfg.RespondModel != "" {
			return r.cfg.RespondModel
		}
	}
	return r.cfg.CrushModel
}

// jobTimeout returns the overall processing budget for this job type.
// Gate jobs get the full review budget — the triage verdict transitions them
// into a review or split, which needs the remaining time. GATE_TIMEOUT bounds
// only the triage pass itself (see triageGate).
func (r *ReviewUsecase) jobTimeout(j *domain.Review) time.Duration {
	if j.IsRespond() {
		return r.cfg.RespondTimeout
	}
	return r.cfg.ReviewTimeout
}

// attemptTimeout returns the per-attempt timeout; defaults to the job's
// overall timeout when CRUSH_ATTEMPT_TIMEOUT is unset.
func (r *ReviewUsecase) attemptTimeout(j *domain.Review) time.Duration {
	if r.cfg.CrushAttemptTimeout > 0 {
		return r.cfg.CrushAttemptTimeout
	}
	return r.jobTimeout(j)
}

// backoff returns the wait before retry attempt n (1-indexed).
func (r *ReviewUsecase) backoff(retry int) time.Duration {
	bs := r.cfg.CrushRetryBackoffs
	if len(bs) == 0 {
		return 30 * time.Second
	}
	if retry-1 >= len(bs) {
		return bs[len(bs)-1]
	}
	return bs[retry-1]
}

// jobLogger returns a logger carrying the full job context.
func (r *ReviewUsecase) jobLogger(j *domain.Review, attempt int, workdir string, args []string, model string) *slog.Logger {
	return slog.With(
		"job", j.JobKey,
		"delivery", j.DeliveryID,
		"owner", j.Owner,
		"repo", j.Repo,
		"pr", j.PRNumber,
		"type", j.Type,
		"attempt", attempt,
		"model", model,
		"workdir", workdir,
		"argv", redactArgs(r.cfg.CrushBin, args),
	)
}

// Error substrings that mark a crush failure as deterministic (not retriable).
var crushDeterministicPatterns = []string{
	"insufficient_quota", "budget exceeded", "context_length_exceeded", "maximum context length",
	"untrusted workspace",
	"workspace trust",
	"unauthorized",
	"authentication failed",
	"invalid api key",
	"invalid token",
	"bad credentials",
	"access denied",
	"permission denied",
}

// Error substrings that mark a crush failure as transient (retriable).
var crushTransientPatterns = []string{
	"unknown model",
	"no models",
	"empty model",
	"model list",
	"connection refused",
	"connection reset",
	"no such host",
	"i/o timeout",
	"timeout",
	"timed out",
	"deadline exceeded",
	"eof",
	"rate limit",
	"too many requests",
	"429",
	"502",
	"503",
	"504",
	"service unavailable",
	"overloaded",
	"temporarily unavailable",
	"tls handshake",
	"network is unreachable",
	"dial tcp",
}

var authStatus = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?|status(?: code)?)[:= ]+40[13]\b|\b403 forbidden\b`)

// deterministicCrushReason reports whether err/text marks a deterministic
// (non-retriable) crush failure, returning a short reason when it does.
func deterministicCrushReason(err error, text string) (string, bool) {
	if errors.Is(err, context.Canceled) {
		return "canceled", true
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
		return "binary not found", true
	}
	if authStatus.MatchString(text) {
		return "authentication status", true
	}
	lower := strings.ToLower(text)
	for _, p := range crushDeterministicPatterns {
		if strings.Contains(lower, p) {
			return "deterministic: " + p, true
		}
	}
	return "", false
}

// classifyCrushError reports whether a crush subprocess failure looks
// transient (worth retrying) or deterministic. attemptCtx must still be live.
func classifyCrushError(err error, attemptCtx context.Context, out string) (bool, string) {
	if attemptCtx.Err() == context.DeadlineExceeded {
		return true, "attempt timeout"
	}
	if attemptCtx.Err() == context.Canceled {
		return false, "canceled"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ProcessState != nil && !exitErr.ProcessState.Exited() {
		// Killed by a signal before it could write a verdict — OOM,
		// container stop, or a crash. Almost always transient; same
		// retry path as malformed output.
		return true, exitErr.ProcessState.String()
	}
	var processErr *crushProcessError
	if errors.As(err, &processErr) {
		out = processErr.diagnostics
	}
	if rsn, det := deterministicCrushReason(err, out); det {
		return false, rsn
	}

	lower := strings.ToLower(out)
	for _, p := range crushTransientPatterns {
		if strings.Contains(lower, p) {
			return true, "transient: " + p
		}
	}
	if strings.TrimSpace(out) == "" {
		return true, "no output"
	}
	return false, "unrecognized error output"
}

// tailString returns the last n bytes of s, trimmed to a line boundary.
func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	t := s[len(s)-n:]
	if i := strings.IndexByte(t, '\n'); i >= 0 && i < len(t)-1 {
		t = t[i+1:]
	}
	return fmt.Sprintf("…[truncated %d bytes]\n%s", len(s)-len(t), t)
}

// sleepCtx sleeps for d or until ctx is done. Returns false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

var secretNameRe = regexp.MustCompile(`(?i)(token|secret|password|api[_-]?key|credential)`)
var secretValueRe = regexp.MustCompile(`(ghp_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|gho_[A-Za-z0-9]{10,}|sk-[A-Za-z0-9]{8,}|xox[baprs]-[A-Za-z0-9-]{5,})`)

// redactArgs renders the command line, masking values of secret-named flags
// and any argument that looks like a credential.
func redactArgs(bin string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, bin)
	for i, a := range args {
		if i > 0 && isSecretFlag(args[i-1]) {
			parts = append(parts, "***")
			continue
		}
		if eq := strings.IndexByte(a, '='); eq > 0 && secretNameRe.MatchString(a[:eq]) {
			parts = append(parts, a[:eq+1]+"***")
			continue
		}
		parts = append(parts, secretValueRe.ReplaceAllString(a, "***"))
	}
	return strings.Join(parts, " ")
}

func isSecretFlag(a string) bool {
	if !strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
		return false
	}
	return secretNameRe.MatchString(a)
}

// parseReviewOutput requires a single unambiguous JSON object. Prose,
// multiple inventories, and malformed JSON cannot supply a verdict.
func parseReviewOutput(out string) (*domain.Output, error) {
	body, err := reviewJSON(out, false)
	if err != nil {
		return nil, err
	}
	last := []byte(body)
	if err := uniqueReviewJSON(last); err != nil {
		return nil, fmt.Errorf("invalid review json: %w", err)
	}
	var wire struct {
		domain.Output
		Partial              *bool           `json:"partial"`
		RemainingFiles       json.RawMessage `json:"remaining_files"`
		MissingFiles         json.RawMessage `json:"missing_files"`
		MissingPasses        json.RawMessage `json:"missing_passes"`
		RemainingPasses      json.RawMessage `json:"remaining_passes"`
		Uncertainties        json.RawMessage `json:"remaining_uncertainties"`
		UnresolvedFragments  json.RawMessage `json:"unresolved_fragments"`
		UnresolvedFindings   json.RawMessage `json:"unresolved_findings"`
		CoverageIncomplete   json.RawMessage `json:"coverage_incomplete"`
		InspectionIncomplete json.RawMessage `json:"inspection_incomplete"`
		CoverageComplete     json.RawMessage `json:"coverage_complete"`
		EvidenceComplete     json.RawMessage `json:"evidence_complete"`
	}
	if err := json.Unmarshal(last, &wire); err != nil {
		return nil, fmt.Errorf("invalid review json: %w", err)
	}
	wire.Output.Partial = wire.Partial == nil || *wire.Partial
	for name, value := range map[string]json.RawMessage{
		"remaining_files": wire.RemainingFiles, "missing_files": wire.MissingFiles, "missing_passes": wire.MissingPasses, "remaining_passes": wire.RemainingPasses,
		"remaining_uncertainties": wire.Uncertainties, "unresolved_fragments": wire.UnresolvedFragments, "unresolved_findings": wire.UnresolvedFindings,
		"coverage_incomplete": wire.CoverageIncomplete, "inspection_incomplete": wire.InspectionIncomplete,
		"coverage_complete": wire.CoverageComplete, "evidence_complete": wire.EvidenceComplete,
	} {
		if value != nil {
			recordOutstandingWork(&wire.Output, name, value)
		}
	}
	wire.Output.Partial = wire.Output.Partial || outstandingReviewWork(&wire.Output)
	return &wire.Output, nil
}

// validateReviewOutput rejects Crush runs that produced unusable review
// output, so the retry loop can try again instead of approving blindly: the
// JSON must parse, and an approval (zero comments) must come with the audit
// trail proving the review actually ran.
func validateReviewOutput(out string) error {
	review, err := parseReviewOutput(out)
	if err != nil {
		return err
	}
	if review.Comments == nil {
		return errors.New("missing comments array")
	}
	if len(review.Comments) == 0 && (len(review.FilesReviewed) == 0 || (!review.Partial && len(review.PassesCompleted) == 0)) {
		return errors.New("review approved without audit fields (passes_completed/files_reviewed empty)")
	}
	return nil
}

// validateReconcileOutput rejects reconcile runs that produced no parseable
// JSON block.
func validateRecoveryOutput(out string) error {
	review, err := parseReviewOutput(out)
	if err != nil {
		return err
	}
	if review.Comments == nil {
		return errors.New("missing comments array")
	}
	return nil
}

func validateReconcileOutput(out string) error {
	_, err := parseReconcileOutput(out)
	return err
}

// reconcileFindingsWithStatus runs a focused second Crush pass that re-verifies
// each finding from the previous bot review against the current code, then merges
// still-present findings the fresh review missed back into the output. It runs
// AFTER the unbiased fresh review so prior findings cannot bias it.
func (r *ReviewUsecase) reconcileFindingsWithStatus(ctx context.Context, j *domain.Review, worktree string, files []*github.FileInfo, prev *github.PreviousReview, review *domain.Output, delta string) (*stabilizationPlan, bool, bool) {
	if prev == nil || len(prev.Findings) == 0 {
		return nil, true, false
	}

	markUnclear := func() {
		for _, f := range prev.Findings {
			review.PriorFindings = append(review.PriorFindings, domain.PriorFindingStatus{Path: f.Path, Line: f.Line, Status: "unclear"})
		}
	}

	prompt, err := r.renderReconcilePrompt(j, prev, review, delta)
	if err != nil {
		slog.Warn("reconcile prompt render failed", "job", j.JobKey, "error", err)
		markUnclear()
		return nil, false, false
	}

	out, _, _, err := r.runCrush(ctx, j, worktree, prompt, validateReconcileOutput)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return nil, false, false
		}
		slog.Warn("reconcile pass failed", "job", j.JobKey, "error", err)
		markUnclear()
		return nil, false, false
	}

	rec, err := parseReconcileOutput(out)
	if err != nil {
		slog.Warn("reconcile output parse failed", "job", j.JobKey, "error", err)
		markUnclear()
		return nil, false, false
	}

	if !mergeRecheckWithFiles(prev, review, rec, files) {
		return nil, false, true
	}
	// An invalid optional suggestion must never invalidate prior statuses.
	var plan stabilizationPlan
	if len(rec.Plan) == 0 || json.Unmarshal(rec.Plan, &plan) != nil {
		return nil, true, false
	}
	return &plan, true, false
}

// reconcileOutput is the parsed result of the reconcile pass.
type reconcileOutput struct {
	Plan               json.RawMessage             `json:"stabilization,omitempty"`
	PriorFindings      []domain.PriorFindingStatus `json:"prior_findings_status"`
	AdditionalComments []recheckedComment          `json:"additional_comments"`
}

func parseReconcileOutput(out string) (*reconcileOutput, error) {
	body, err := reviewJSON(out, false)
	if err != nil {
		return nil, err
	}
	if err := uniqueReviewJSON([]byte(body)); err != nil {
		return nil, err
	}
	var rec reconcileOutput
	if err := json.Unmarshal([]byte(body), &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (r *ReviewUsecase) renderReconcilePrompt(j *domain.Review, prev *github.PreviousReview, review *domain.Output, delta string) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "reconcile.md"))
	if err != nil {
		return "", err
	}

	data := map[string]any{
		"RepoKey":       fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"PRNumber":      j.PRNumber,
		"Title":         j.Title,
		"HeadSHA":       j.HeadSHA,
		"Findings":      prev.Findings,
		"BaseSHA":       j.BaseSHA,
		"Focus":         repeatedPath(prev, j.HeadSHA, review.Comments),
		"Delta":         delta,
		"FreshComments": review.Comments,
		"SyncCmd":       r.syncCmd(),
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// syncCmd names the credential-free repository tool exposed to Crush.
func (r *ReviewUsecase) syncCmd() string { return "mcp__elyoraa__sync" }
