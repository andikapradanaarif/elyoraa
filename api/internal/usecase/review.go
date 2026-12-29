package usecase

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	cfg      *config.Config
	cache    *cache.Cache
	gh       *github.Client
	d        dedup.Interface
	store    repository.WebhookStore
	projects *repository.ProjectStore
	audit    repository.AuditStore
	metrics  *metrics.Registry
	q        *queue.Queue
	tracker  queue.JobTracker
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

// SetProjectStore installs the optional DB-backed project registry. Nil keeps
// disk/REGISTERED_REPOS behavior unchanged.
func (r *ReviewUsecase) SetProjectStore(projects *repository.ProjectStore) {
	r.projects = projects
}

// SetAuditStore installs write-only publication/run audit persistence. The
// store is never read by review discovery or reconciliation.
func (r *ReviewUsecase) SetAuditStore(audit repository.AuditStore) {
	r.audit = audit
}

// projectDropReason evaluates the project switchboard for a job. PR jobs use
// HeadSHA as their subject signal, matching domain.Review.IsPR.
func (r *ReviewUsecase) projectDropReason(ctx context.Context, j *domain.Review) (repository.Project, string, error) {
	var proj repository.Project
	if r.projects == nil {
		return proj, "", nil
	}
	j.Owner, j.Repo = normalizeProjectSlug(j.Owner, j.Repo)
	var err error
	proj, err = r.projects.Get(ctx, j.Owner, j.Repo)
	switch {
	case errors.Is(err, repository.ErrProjectNotFound):
		return proj, "repo not registered", nil
	case err != nil:
		return proj, "", err
	case !proj.Enabled:
		return proj, "project disabled", nil
	case j.IsPR() && !proj.PRReviewEnabled:
		return proj, "pr review disabled", nil
	case !j.IsPR() && !proj.IssueReviewEnabled:
		return proj, "issue review disabled", nil
	}
	return proj, "", nil
}

// enforceProjectPolicy applies the DB project switchboard at worker pickup
// and after repository refreshes. A blocked job uses the same cleanup path as
// .elyoraa.yml enabled:false; a registry failure is fail-closed and becomes a
// job error rather than allowing publication.
func (r *ReviewUsecase) enforceProjectPolicy(ctx context.Context, j *domain.Review) error {
	proj, reason, err := r.projectDropReason(ctx, j)
	if err != nil {
		slog.Error("project registry lookup failed", "job", j.JobKey, "repo", j.Owner+"/"+j.Repo, "error", err)
		r.updatePending(ctx, j, "Review failed: project registry is temporarily unavailable.")
		r.markFailed(ctx, *j, "project registry")
		return fmt.Errorf("project registry: %w", err)
	}
	if reason != "" {
		return r.skipUnavailableRepo(ctx, j, reason)
	}
	if r.projects != nil {
		j.ModelOverride = proj.ModelOverride
		j.ProjectID = &proj.ID
	}
	return nil
}

// skipUnavailableRepo clears a job whose repository disappeared or was
// disabled after enqueue. The queued/in-progress comment is deleted and its
// ID cleared immediately so terminal bookkeeping or retries cannot edit a
// stale status into a final-looking message.
func (r *ReviewUsecase) skipUnavailableRepo(ctx context.Context, j *domain.Review, reason string) error {
	if j.PendingCommentID != 0 {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CommentTimeout)
		_ = r.gh.DeleteComment(delCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID)
		cancel()
		j.PendingCommentID = 0
	}
	if r.store != nil && j.DeliveryID != "" {
		_ = r.store.UpdateStatus(ctx, j.DeliveryID, "skipped", reason)
	}
	slog.Info("skipping job: "+reason, "job", j.JobKey, "repo", j.Owner+"/"+j.Repo)
	return queue.ErrJobCancelled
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
	bound, bindErr := r.d.BindCancel(j, jobCancel)
	if bindErr != nil {
		// The supersession check itself failed — the job is neither confirmed
		// cancelled nor safe to run. Fail loudly instead of silently
		// vanishing the work the human asked for.
		r.updatePending(ctx, &j, "Review failed: could not verify job ownership. Please retry.")
		r.markFailed(ctx, j, "bind cancel")
		return attempts, fmt.Errorf("bind cancel: %w", bindErr)
	}
	if !bound {
		r.markStatus(ctx, j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}

	if err := r.enforceProjectPolicy(ctx, &j); err != nil {
		return attempts, err
	}

	checkCtrl.start(formatRunningCheckSummary(j.HeadSHA, -1, jobBudget(r.cfg, j)))
	ctx, cancel := context.WithTimeout(jobCtx, r.jobTimeout(&j))
	defer cancel()

	// Registration is an intake invariant for every job type. Enabled policy
	// is deliberately checked only after refreshing the default branch below:
	// a stale bare HEAD must not keep a re-enabled repo disabled forever.
	if r.projects == nil && r.cache != nil && !r.cache.Registered(j.Owner, j.Repo) {
		return attempts, r.skipUnavailableRepo(ctx, &j, "repo not registered")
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

	if mentionCommand(j.TriggerComment, r.cfg.BotHandle, r.cfg.MentionBareCommands) == "accept" && !j.SplitCreate && j.Origin == domain.OriginDispatched {
		_, err := r.publishResult(ctx, j, "No issues created. A collaborator can accept an open proposal for the current comparison. Request a new proposal with `@"+r.cfg.BotHandle+" /split`.")
		if err == nil {
			r.markStatus(ctx, j, "completed")
		}
		return 0, err
	}
	if j.IsSplit() && j.SplitCreate {
		if r.cache != nil && r.gh != nil {
			token, tokenErr := r.gh.InstallationToken(ctx, j.InstallationID)
			if tokenErr == nil {
				_ = r.cache.Fetch(ctx, j.Owner, j.Repo, token)
			}
		}
		if err := r.enforceProjectPolicy(ctx, &j); err != nil {
			return attempts, err
		}
		if rc := loadRepoConfig(ctx, r.cache, j.Owner, j.Repo); !repoEnabled(rc) {
			return attempts, r.skipUnavailableRepo(ctx, &j, "repo disabled")
		}
		err := r.acceptProposal(ctx, &j)
		if errors.Is(err, queue.ErrProposalChanged) {
			_, _ = r.publishResult(ctx, j, "The proposal is no longer current. Request a new split before accepting.")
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

	skipUnregistered := func() (int, error) {
		return attempts, r.skipUnavailableRepo(ctx, &j, "repo not registered")
	}
	if r.projects == nil && r.cache != nil && !r.cache.Registered(j.Owner, j.Repo) {
		return skipUnregistered()
	}

	prInfo, err := r.gh.GetPR(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, r.cfg.MaxPatchBytes, manifestLimit(r.cfg.MaxChangedFiles))
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not fetch PR details.")
		r.markFailed(ctx, j, "get pr")
		return attempts, fmt.Errorf("get pr: %w", err)
	}

	// Narrow the fetch to what the job reads: the PR head and its base
	// branch. Issue jobs never reach here — they return into processIssue
	// before the token exchange.
	fetchErr := r.cache.FetchPR(ctx, j.Owner, j.Repo, token, prInfo.BaseRef, prInfo.DefaultBranch, j.PRNumber)
	if fetchErr != nil {
		err = fetchErr
		if errors.Is(err, cache.ErrRepoNotCloned) {
			return skipUnregistered()
		}
		r.updatePending(ctx, &j, "Review failed: could not fetch repository.")
		r.markFailed(ctx, j, "cache fetch")
		return attempts, fmt.Errorf("cache fetch: %w", err)
	}
	if err := r.enforceProjectPolicy(ctx, &j); err != nil {
		return attempts, err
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

	// Resolve the true merge-base for base-side comparisons. The PR's base
	// SHA is the branch tip, which keeps moving after the branch diverged:
	// showing the tip's version of a file to verify a LEFT-side finding
	// compares against code the PR never branched from. Fall back to the
	// tip when the merge-base is unavailable — never block the review.
	if reviewSHA.MatchString(j.BaseSHA) && reviewSHA.MatchString(j.HeadSHA) {
		mbRepo := crushRepo{root: worktree}
		if mb, err := mbRepo.runReadOnlyGit(ctx, []string{"merge-base", j.BaseSHA, j.HeadSHA}); err == nil {
			if sha := strings.TrimSpace(mb); reviewSHA.MatchString(sha) {
				prInfo.MergeBaseSHA = sha
			}
		}
	}

	gitBinary, gitBinaryOK := gitBinaryDiffPaths(ctx, worktree, effectiveBaseSHA(prInfo, &j), j.HeadSHA)
	for _, f := range prInfo.Files {
		if gitBinary[f.Path] || (!gitBinaryOK && f.Patch == "") {
			// When Git itself cannot classify a real worktree, an empty patch is
			// unverified content rather than evidence of a text/binary-free diff.
			f.Binary = true
		}
	}

	rc := loadRepoConfig(ctx, r.cache, j.Owner, j.Repo)
	if !repoEnabled(rc) {
		// Policy disabled the repo after the job enqueued — mirror the
		// unregistered skip and clear the pending note without posting further.
		return attempts, r.skipUnavailableRepo(ctx, &j, "repo disabled")
	}
	gen := reviewExclusions(ctx, r.cache, j.Owner, j.Repo, j.IgnoredPaths)
	prInfo.ExclusionsResolved = true
	for _, file := range prInfo.Files {
		file.MetadataOnly = gen(file.Path)
	}
	size := refinedEstimate(prInfo, &j, r.cfg.PRLinesPerMinute, gen)
	applyFileLimit(prInfo, &size, r.cfg.MaxChangedFiles, sizeGateModeFor(r.cfg, rc) == "deterministic")
	// Metadata-only diffs are omitted from the initial prompt to save tokens,
	// but remain inspectable through the pinned tools: the reviewer decides
	// whether they matter. They are disclosed without joining the approval
	// veto. Protected paths stay fail-closed because Go denies tool access.
	var metadataOmittedDiffs []string
	var withheldDiffs []string
	for _, f := range prInfo.Files {
		switch {
		case protectedPatch(f):
			withheldDiffs = append(withheldDiffs, f.Path)
		case omitFilePatch(prInfo, f) && f.MetadataOnly && !isBinaryFile(f):
			metadataOmittedDiffs = append(metadataOmittedDiffs, f.Path)
		}
	}
	// A worker retry of this same delivery regenerates the same publication
	// marker — and a previous attempt may already have published the review
	// before crashing. The replay check runs BEFORE the split/gate branches:
	// a redelivered gate or split on an already-reviewed PR must never spend
	// model tokens on triage nor post a fresh "Full review paused" comment.
	// Replaying the outcome is free and correct while re-running the model
	// is neither. The check inside publishReviewWithRecovery stays as
	// defense-in-depth for the crash-mid-publish window.
	pubMarker := buildPublicationMarker(j.Owner+"/"+j.Repo, j.PRNumber, j.HeadSHA, j.DeliveryID)
	if found, markerErr := r.findMarkedPublicationOnce(ctx, &j, pubMarker); markerErr == nil && found.ID != 0 {
		slog.Info("review already published for this delivery, replaying outcome",
			"job", j.JobKey, "review_id", found.ID, "type", j.Type)
		replayed := queue.ReviewAttempt{Model: r.jobModel(&j),
			ChangedLines: size.Additions + size.Deletions, Truncated: size.Truncated,
			Repo: j.Owner + "/" + j.Repo, Number: j.PRNumber, Head: j.HeadSHA, Base: j.BaseSHA,
			Delivery: j.DeliveryID, Started: start, Outcome: found.Outcome, Effort: size.Effort,
			Rate: j.SizeRate, BudgetMinutes: jobBudget(r.cfg, j), Files: max(len(prInfo.Files), prInfo.ChangedFiles),
			BinaryFiles: size.BinaryFiles, PredictedMinutes: size.EstMinutes,
			PublicationReplayed: true, ReviewID: found.ID,
		}
		r.recordAttempt(replayed, nil)
		if j.PendingCommentID != 0 {
			delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CommentTimeout)
			_ = r.gh.DeleteComment(delCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID)
			cancel()
		}
		checkCtrl.finish("neutral", "An existing review for this delivery was found on GitHub.")
		r.markStatus(ctx, j, "completed")
		return attempts, nil
	}

	effBudget := effectiveBudgetMinutes(jobBudget(r.cfg, j), r.jobTimeout(&j))
	slog.Info("review sizing", "job", j.JobKey, "delivery", j.DeliveryID,
		"type", j.Type, "origin", j.Origin, "changed_files", prInfo.ChangedFiles,
		"listed_files", len(prInfo.Files), "binary_files", size.BinaryFiles,
		"generated_files", size.GeneratedFiles, "truncated", size.Truncated,
		"effort", size.Effort, "rate", j.SizeRate, "estimated_minutes", size.EstMinutes,
		"budget_minutes", jobBudget(r.cfg, j), "effective_budget_minutes", effBudget,
		"job_timeout", r.jobTimeout(&j))
	// Recheck coarse nominations with the manifest and .gitattributes.
	// A human request for a split is never demoted. In agent mode only the
	// hard ceilings (true truncation, extreme churn) keep a split — raw
	// size alone is exactly what the cohesion gate exists to judge, so
	// everything else routes through it rather than straight to review.
	if j.IsSplit() {
		budget := jobBudget(r.cfg, j)
		agent := sizeGateModeFor(r.cfg, rc) == "agent"
		switch {
		case j.HasExplicitIntent():
			return r.processOversize(ctx, &j, worktree, prInfo, size, nil)
		case agent && (size.Truncated || extremeChurn(size, budget)):
			return r.processOversize(ctx, &j, worktree, prInfo, size, nil)
		case agent:
			slog.Info("split job rerouted to gate: cohesion still unanswered",
				"job", j.JobKey, "files", size.Files, "est_minutes", size.EstMinutes)
			r.transition(ctx, &j, "gate")
			r.updatePending(ctx, &j, pendingText(&j, budget))
		case size.tooBig(budget):
			return r.processOversize(ctx, &j, worktree, prInfo, size, nil)
		default:
			slog.Info("split job demoted to review: refined estimate under budget",
				"job", j.JobKey, "files", size.Files, "est_minutes", size.EstMinutes)
			r.transition(ctx, &j, "review")
			r.updatePending(ctx, &j, "Review in progress…")
		}
	}

	// Gate jobs run their triage pass now: the agent judges review-vs-split
	// and the job transitions inline. A cancelled triage is a cancellation,
	// not a fallback — don't convert it into a split.
	if j.IsGate() {
		verdict, err := r.triageGate(ctx, &j, worktree, prInfo, size)
		if err != nil {
			r.markStatus(ctx, j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		if verdict.Verdict == "split" {
			r.transition(ctx, &j, "split")
			r.updatePending(ctx, &j, pendingText(&j, jobBudget(r.cfg, j)))
			return r.processOversize(ctx, &j, worktree, prInfo, size, &verdict)
		}
		r.transition(ctx, &j, "review")
		r.updatePending(ctx, &j, "Review in progress…")
	}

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
	if raw, e := os.ReadFile(filepath.Join(r.cfg.PromptsDir, "review.md")); e == nil {
		observation.PromptRevision = fingerprint(string(raw))[:16]
	}
	guidelines := reviewGuidelines(ctx, r.cache, &j, rc)
	extraCtx, stopExtra := context.WithTimeout(ctx, 3*time.Second)
	intent := r.gh.IntentContext(extraCtx, &j, r.cfg.CheckRuns)
	stopExtra()
	prompt, err := r.renderPrompt(&j, prInfo, guidelines, intent)
	if err != nil {
		r.updatePending(ctx, &j, "Review failed: could not render prompt.")
		r.markFailed(ctx, j, "render prompt")
		return attempts, fmt.Errorf("render prompt: %w", err)
	}

	// Keep the job context alive for publishing even if Crush exhausts its time.
	// Phase 1 is strictly blind: no GitHub history is fetched, no prior review
	// or discussion exists anywhere in the session, and the pinned git tool
	// cannot reach log/blame/author metadata.
	modelCtx, stopModel := modelDeadline(ctx)
	defer stopModel()
	freshStart := time.Now()
	observation.PrepMS = freshStart.Sub(start).Milliseconds()
	erasure := &erasureGuard{}
	validatePhase1 := phase1Validator(modelCtx, prInfo, worktree, rc, erasure)
	inspected := newInspectionSet()
	out, attempts, _, err := r.runReviewCrushInspected(modelCtx, &j, worktree, prompt, "discovery", validatePhase1, prInfo, &observation, inspected, erasure)
	slog.Info("independent review finished", "job", j.JobKey, "setup_ms", observation.PrepMS, "elapsed_ms", time.Since(freshStart).Milliseconds(), "attempts", attempts, "prompt_bytes", len(prompt), "success", err == nil)
	discoveryMS := observation.ModelMS
	observation.DiscoveryModelMS = &discoveryMS

	if err != nil && crushErrorReason(err) == "malformed output" && out != "" {
		// The repair retry still fails validation when even one finding's
		// location stays unresolvable — but the output may carry verified
		// findings worth publishing. Salvage it when it parses and at least
		// one finding verifies; the partial-resolution filtering downstream
		// drops the unanchored ones and fails closed on approval.
		if validateReviewOutput(out) == nil {
			if parsed, perr := parseReviewOutput(out); perr == nil {
				salvageable := parsed.Comments
				if erasure.repaired {
					// A repair whose own findings are all unresolvable still
					// carries the verified blockers the merge restores below
					// — the salvage decision must see them.
					for _, c := range erasure.verified {
						if !containsComment(salvageable, c) {
							salvageable = append(salvageable, c)
						}
					}
				}
				if lp := resolveReviewLocations(ctx, prInfo, worktree, salvageable); len(lp.verifiedFindings()) > 0 {
					slog.Warn("salvaging verified findings from validation-failed output",
						"job", j.JobKey, "verified", len(lp.verifiedFindings()), "unresolved", len(lp.Unresolved))
					err = nil
				}
			}
		}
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
		extraGuidance := ""
		if isGenuineBudgetFailure(observation.TimeoutCategory) && r.q != nil {
			extraGuidance = repeatedTimeoutGuidance(repeatedBudgetFailures(ctx, r.q.Journal(), observation.Repo, observation.Number, observation.Head)+1, r.cfg.BotHandle)
		}
		message := r.crushFailureStatus(&j, "Review", err, attempts) + extraGuidance
		if isGenuineBudgetFailure(observation.TimeoutCategory) {
			message += r.stackHint(ctx, worktree, &j, prInfo)
		}
		if _, writeErr := r.publishResult(ctx, j, message); writeErr != nil {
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

	review, parseErr := parseReviewOutput(out)
	if parseErr != nil {
		// Should not happen — runCrush validates the output — but never
		// approve on a parse failure.
		observation.TimeoutCategory = timeoutMalformedOutput
		r.updatePending(ctx, &j, "Review failed: could not parse Crush output.")
		r.markFailed(ctx, j, "parse output")
		return attempts, fmt.Errorf("parse output: %w", parseErr)
	}
	// A --continue repair exists to fix formatting, not to re-adjudicate
	// evidence: any blocker individually verified before the repair that the
	// winning output dropped, swapped, or downgraded is restored verbatim.
	// Fresh independent retries never reach this merge — their smaller
	// finding set is legitimate re-inspection, and repaired stays false.
	var restoredComments []domain.Comment
	if erasure.repaired {
		for _, c := range erasure.verified {
			if !containsComment(review.Comments, c) {
				slog.Warn("format repair dropped a verified blocker; restoring it",
					"job", j.JobKey, "path", c.Path, "line", c.Line, "severity", c.Severity)
				review.Comments = append(review.Comments, c)
				restoredComments = append(restoredComments, c)
			}
		}
	}
	observation.OriginalFindings = len(review.Comments)
	review.Comments = dedupeExactFindings(review.Comments)

	// Binary files and omitted-but-uninspected diffs are unseen code and
	// must block approval exactly like policy-withheld diffs. Binary content
	// can never be reviewed as text — it joins the disclosure
	// unconditionally. An omitted text diff the model actually inspected
	// through the repository tools WAS reviewed; one it never touched was
	// not, no matter what the verdict claims.
	_, omittedDiffs, binaryDiffs := reviewPatchDetailed(prInfo, r.cfg.MaxPatchBytes)
	byPath := map[string]*github.FileInfo{}
	for _, f := range prInfo.Files {
		byPath[f.Path] = f
	}
	withheldSet := map[string]bool{}
	for _, w := range withheldDiffs {
		withheldSet[w] = true
	}
	for _, path := range binaryDiffs {
		if f := byPath[path]; f != nil && f.PreviousPath != "" && f.Additions == 0 && f.Deletions == 0 &&
			binaryRenameIdentical(ctx, worktree, effectiveBaseSHA(prInfo, &j), j.HeadSHA, f) {
			continue // byte-identical rename — no content change to review
		}
		if !withheldSet[path] {
			withheldSet[path] = true
			withheldDiffs = append(withheldDiffs, path)
		}
	}
	var uninspectedDiffs []string
	for _, path := range omittedDiffs {
		if inspected.has(path) {
			continue
		}
		if f := byPath[path]; f != nil && f.MetadataOnly {
			continue // generated/ignored files are disclosed, not approval vetoes
		}
		if !withheldSet[path] {
			withheldSet[path] = true
			uninspectedDiffs = append(uninspectedDiffs, path)
		}
	}

	failValidation := func(reason, category string) (int, error) {
		observation.Outcome = "invalid_output"
		if r.metrics != nil {
			r.metrics.IncReviewPartial(category)
		}
		body := "**Review incomplete — no verdict.** " + reason +
			fmt.Sprintf("\n\nRetry with `@%s /review` if this appears transient.", r.cfg.BotHandle)
		return attempts, r.postIncomplete(ctx, j, body, "review validation failed. "+reason)
	}
	if reason := checkFindingSemantics(review); reason != "" {
		return failValidation(reason, "semantic")
	}
	// Deterministic location resolution: exact diff line, conservative
	// code-anchor relocation on the same file, or verified summary-only
	// fallback. Unresolved findings never attach to a guessed line.
	locPlan := resolveReviewLocations(ctx, prInfo, worktree, review.Comments)
	// Resolution can land two entries on the same spot: a pre-resolved
	// restored blocker and the repair's freshly relocated rediscovery of
	// it are the same finding and must publish once. The plan's All list is
	// index-parallel to review.Comments, so both filter together.
	locPlan, review.Comments = dedupeResolvedLocationPlan(locPlan, review.Comments)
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

	// Partial location failure: when some findings verified and some did
	// not, the verified ones still publish — silently dropping verified
	// evidence because a sibling finding hallucinated its line would waste
	// the whole pass. The unanchored findings are disclosed in the body and
	// the verdict fails closed on approval below. Only when NOTHING verified
	// is the review a write-off.
	unresolvedCount := 0
	var unanchored []string
	if len(locPlan.Unresolved) > 0 {
		if len(locPlan.verifiedFindings()) == 0 {
			return failValidation(locPlan.Unresolved[0].ReasonDetail, "location")
		}
		unresolvedCount = len(locPlan.Unresolved)
		var keptAll []resolvedFinding
		var keptComments []domain.Comment
		filtered := locationPlan{}
		for i, item := range locPlan.All {
			if item.Result == locUnresolved || item.Result == locInvalidPath {
				unanchored = append(unanchored, fmt.Sprintf("`%s:%d`", item.Original.Path, item.Original.Line))
				continue
			}
			keptAll = append(keptAll, item)
			keptComments = append(keptComments, review.Comments[i])
			switch item.Result {
			case locExactInline, locVerifiedRelocatedInline:
				filtered.Inline = append(filtered.Inline, item.Resolved)
			case locVerifiedSummaryOnly:
				filtered.Summary = append(filtered.Summary, item.Resolved)
			}
		}
		filtered.All = keptAll
		locPlan = filtered
		review.Comments = keptComments
		slog.Warn("dropping unanchored findings, preserving verified ones",
			"job", j.JobKey, "dropped", unresolvedCount, "kept", len(keptComments))
	}

	// The clean-claim check belongs here, not at merge time: only verified
	// findings survive location filtering, so a repair whose own blocking
	// findings all proved unverifiable must not keep its clean summary —
	// the published evidence is the restored blockers alone. Restored
	// entries pass through the pipeline byte-identically (resolution never
	// mutates review.Comments), so identity comparison is exact.
	if len(restoredComments) > 0 {
		repairVerifiedBlocking := slices.ContainsFunc(review.Comments, func(c domain.Comment) bool {
			return !containsComment(restoredComments, c) && isBlockingSeverity(rc, c.Severity)
		})
		if !repairVerifiedBlocking {
			review.Summary = "The format-repair pass omitted previously verified blocking finding(s); those findings are preserved below."
		}
	}

	freshCount := len(review.Comments)
	freshSnapshot := append([]domain.Comment(nil), review.Comments...)

	// Phase 2 begins only now: previous-review history is fetched strictly
	// after the blind pass completed, and reconciliation runs in a separate
	// isolated Crush session. Phase 1's verified-only comment set is what
	// the reconcile pass sees — unanchored findings are already filtered
	// out, so nothing the model claimed but could not verify leaks into the
	// published verdict through re-verification.
	priorCtx, stopPrior := context.WithTimeout(modelCtx, min(3*time.Minute, r.jobTimeout(&j)/5))
	recheckStart := time.Now()
	var prevReview *github.PreviousReview
	historyOK := false
	if prev, ok := r.fetchPreviousReviewResult(priorCtx, &j); ok {
		prevReview = prev
		historyOK = true
	}
	// prepareRecheck runs BEFORE the recheck state is decided: regression
	// checks promoted from older reviews can turn an otherwise empty prior
	// list into real verification work.
	delta := prepareRecheck(priorCtx, worktree, &j, prInfo, prevReview, r.cfg.MaxPatchBytes)
	recheckState := "history_unavailable"
	if historyOK {
		if prevReview == nil || len(prevReview.Findings) == 0 {
			recheckState = "not_needed"
		} else {
			recheckState = "completed"
		}
	}
	// A CHANGES_REQUESTED review whose findings cannot be read back — or
	// whose own history recovery failed — is unverified history, never a
	// clean slate: "not_needed" here is what used to let round 3 approve
	// over a blocker it simply could not see. The one legitimate exception
	// is a review whose findings were all dismissed by authorized humans.
	if prevReview != nil && prevReview.State == "CHANGES_REQUESTED" {
		unread := prevReview.HistoryIncomplete
		if len(prevReview.Findings) == 0 && !slices.ContainsFunc(prevReview.Dismissed, func(d github.PriorFinding) bool {
			return !d.Historical
		}) {
			unread = true
		}
		if unread {
			recheckState = "history_unavailable"
		}
	}
	// Incomplete history vetoes trust regardless of which state the latest
	// verdict carries: an APPROVED baseline recovered across a pagination gap
	// says nothing about bot rejections that may sit in the skipped pages.
	if prevReview != nil && prevReview.HistoryIncomplete {
		recheckState = "history_unavailable"
	}
	preReconcileCount := len(review.Comments)
	var recheckCoverage *reconciliationCoverage
	recOK := r.reconcileFindingsWithStatus(priorCtx, &j, worktree, prInfo, prevReview, rc, review, locPlan.verifiedFindings(), delta, &observation, &recheckCoverage)
	stopPrior()
	if recheckState == "completed" && !recOK {
		recheckState = "reconciliation_unavailable"
	}
	if ctx.Err() == context.Canceled {
		observation.TimeoutCategory = timeoutCancelled
		return attempts, queue.ErrJobCancelled
	}
	// A phase 2 collision can upgrade the severity of an already-resolved
	// phase 1 finding in place. Keep the parallel location record in sync;
	// resolution itself (path/line/anchor) is unchanged by that collision.
	for i := 0; i < preReconcileCount && i < len(review.Comments) && i < len(locPlan.All); i++ {
		locPlan.All[i].Original.Severity = review.Comments[i].Severity
		locPlan.All[i].Resolved.Severity = review.Comments[i].Severity
	}
	locPlan.Inline, locPlan.Summary = nil, nil
	for _, item := range locPlan.All {
		switch item.Result {
		case locExactInline, locVerifiedRelocatedInline:
			locPlan.Inline = append(locPlan.Inline, item.Resolved)
		case locVerifiedSummaryOnly:
			locPlan.Summary = append(locPlan.Summary, item.Resolved)
		}
	}

	// Phase 2 can contribute additional comments for still-present blockers.
	// Locations were resolved before the reconcile pass, so the extras are
	// resolved here with the same rules — unanchored ones drop out with a
	// warning and block approval, never attach to a guessed line.
	if len(review.Comments) > preReconcileCount {
		extras := review.Comments[preReconcileCount:]
		extraPlan := resolveReviewLocations(ctx, prInfo, worktree, extras)
		var kept []domain.Comment
		for i, item := range extraPlan.All {
			if item.Result == locUnresolved || item.Result == locInvalidPath {
				unanchored = append(unanchored, fmt.Sprintf("`%s:%d`", item.Original.Path, item.Original.Line))
				unresolvedCount++
				continue
			}
			kept = append(kept, extras[i])
			switch item.Result {
			case locExactInline, locVerifiedRelocatedInline:
				locPlan.Inline = append(locPlan.Inline, item.Resolved)
			case locVerifiedSummaryOnly:
				locPlan.Summary = append(locPlan.Summary, item.Resolved)
			}
			locPlan.All = append(locPlan.All, item)
		}
		review.Comments = append(review.Comments[:preReconcileCount], kept...)
		observation.UnresolvedFindings = unresolvedCount
	}

	// Reconciliation accounting runs on the FINAL comment set: the verdict
	// must reflect every still-present blocker, and only the post-filtering
	// verdict proves it does.
	verdictEvent, _ := verdict(rc, review.Comments)
	recheckState = enforceReconciliationAccounting(review, freshCount, recheckState, verdictEvent, rc, prevReview, locPlan, recheckCoverage)
	observation.RecheckState = recheckState
	observation.RecheckMS = time.Since(recheckStart).Milliseconds()
	slog.Info("review reconciliation finished", "job", j.JobKey, "state", recheckState, "elapsed_ms", observation.RecheckMS, "delta_bytes", len(delta), "findings", len(review.PriorFindings))

	// Lifecycle observations are telemetry and transparency notes only.
	lifecycleCounts, rediscovered := classifyLifecycle(prInfo.Files, freshSnapshot, prevReview, review.PriorFindings)
	observation.LifecycleCounts = lifecycleCounts
	observation.DismissedRediscovered = len(rediscovered)
	validated, validationErr := validateFinalReview(ctx, &j, prInfo, review, rc, locPlan)
	if validationErr != nil {
		if errors.Is(validationErr, queue.ErrJobCancelled) {
			return attempts, validationErr
		}
		return failValidation(validationErr.Error(), "semantic")
	}

	// The universal fail-closed invariant: APPROVE asserts every prior
	// finding verified fixed, zero diffs withheld unseen, and zero findings
	// unresolved. Anything less downgrades to a plain comment, and a degraded
	// comment never carries the verdict marker that would clear prior blockers.
	priorCount := 0
	if prevReview != nil {
		priorCount = len(prevReview.Findings)
	}
	safety := approvalSafety{
		priorFixed:       allPriorFixed(review, priorCount, recheckState, rc, prevReview),
		historyAccounted: historyAccounted(review, priorCount, recheckState),
		withheld:         append(append([]string(nil), withheldDiffs...), uninspectedDiffs...),
		allSkipped:       len(prInfo.Files) > 0 && len(withheldDiffs)+len(uninspectedDiffs) >= len(prInfo.Files),
		unresolved:       unresolvedCount,
	}
	if !safety.mayApprove(validated.state) && validated.state == "APPROVE" {
		validated.state, validated.outcome = "COMMENT", "commented"
	}
	review = validated.output
	observation.EvidenceComplete = safety.verifiedClean()
	verifiedAll := review.Comments
	reviewEvidence(&observation, review, freshCount)
	observation.Fresh = observation.OriginalFindings
	observation.Outcome = "publication_failed"
	advice := convergenceAdvice(r.cfg.ReviewConvergenceRounds, prevReview, j.HeadSHA, verifiedAll, validated.state == "REQUEST_CHANGES", r.cfg.BotHandle)

	// The body is assembled as prose + structural tail so verified findings
	// and protocol markers never compete with free-form text for GitHub's
	// size cap: only the model's summary prose is shortened.
	prose := review.Summary
	// notes render before the findings section; tail after it. The findings
	// section itself is composed centrally at publication time so fallback
	// inline findings join the same single section instead of duplicating it.
	var notes strings.Builder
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
		fmt.Fprintf(&notes, "\n_Previous findings re-check: %d fixed, %d still present, %d unclear_", fixed, present, unclear)
	}
	switch recheckState {
	case "history_unavailable":
		notes.WriteString("\n_Previous review history was unavailable; fresh independent review results are preserved._")
	case "reconciliation_unavailable":
		notes.WriteString("\n_Previous findings could not be re-verified; fresh independent review results are preserved._")
	}
	if len(rediscovered) > 0 {
		fmt.Fprintf(&notes, "\n_Note: %d finding(s) matched an earlier dismissal and were independently rediscovered on the current revision; current evidence is preserved without suppression._", len(rediscovered))
	}
	if len(unanchored) > 0 {
		fmt.Fprintf(&notes, "\n_Warning: %d reported finding(s) could not be anchored to verified code and were withheld: %s. Treat the review as incomplete._", len(unanchored), strings.Join(unanchored, ", "))
	}
	if len(metadataOmittedDiffs) > 0 {
		shown := metadataOmittedDiffs
		more := ""
		if len(shown) > 20 {
			more = fmt.Sprintf(" (+%d more)", len(shown)-20)
			shown = shown[:20]
		}
		quoted := make([]string, len(shown))
		for i, w := range shown {
			quoted[i] = "`" + w + "`"
		}
		fmt.Fprintf(&notes, "\n_Omitted from prompt (generated/ignored): %s%s._", strings.Join(quoted, ", "), more)
	}
	if len(withheldDiffs) > 0 {
		shown := withheldDiffs
		more := ""
		if len(shown) > 20 {
			more = fmt.Sprintf(" (+%d more)", len(shown)-20)
			shown = shown[:20]
		}
		quoted := make([]string, len(shown))
		for i, w := range shown {
			quoted[i] = "`" + w + "`"
		}
		fmt.Fprintf(&notes, "\n_Skipped diffs (protected path or binary content): %s%s — these files were not reviewed._", strings.Join(quoted, ", "), more)
	}
	if len(uninspectedDiffs) > 0 {
		shown := uninspectedDiffs
		more := ""
		if len(shown) > 20 {
			more = fmt.Sprintf(" (+%d more)", len(shown)-20)
			shown = shown[:20]
		}
		quoted := make([]string, len(shown))
		for i, w := range shown {
			quoted[i] = "`" + w + "`"
		}
		fmt.Fprintf(&notes, "\n_Uninspected diffs (omitted from the prompt and never examined): %s%s — these files were not reviewed._", strings.Join(quoted, ", "), more)
	}
	if len(withheldDiffs)+len(uninspectedDiffs) > 0 && safety.allSkipped {
		notes.WriteString("\n_All changed files were skipped or left uninspected — no code was reviewed. Manual review is required._")
	}

	var tail strings.Builder
	tail.WriteString(formatFollowUpsSection(review.FollowUps))

	tail.WriteString(advice)
	// Growth is presentation-only. Neither model sees this comparison.
	// Verdict runs across ALL verified findings (both inline and summary-only).
	state := validated.state
	prefix := ""
	// The clean-prefix asserts verified completeness: verified history,
	// nothing unresolved, and no withheld unseen diffs. When any of those
	// fail, the body notes speak for themselves instead.
	if state != "REQUEST_CHANGES" && safety.cleanPrefixHonest() {
		prefix = "**No blocking issues found.**\n\n"
	}
	// The verdict marker makes a COMMENT count as a formal verdict for
	// future prior-finding tracking. A degraded comment — unverified
	// history, unresolved findings, or nothing reviewed at all — must never
	// clear an earlier CHANGES_REQUESTED on retry.
	if state == "COMMENT" && safety.verifiedClean() {
		tail.WriteString("\n\n<!-- elyoraa-verdict -->")
	}
	growth := scopeSummary(modelCtx, worktree, prevReview, prInfo, j.OpeningRevision, state == "REQUEST_CHANGES", gen)
	if r.metrics != nil && strings.Contains(growth, "PR growth advisory") {
		r.metrics.IncGrowthAdvisory()
	}
	tail.WriteString(growth)
	if state == "REQUEST_CHANGES" && !safety.historyAccounted {
		// The round could not fully account for its own prior history —
		// unavailable, degraded, or left unverified. Admit it with the
		// one-line hidden marker so the next round walks further back
		// instead of trusting this review alone. GitHub already stores the
		// findings themselves; no payload rides along.
		tail.WriteString("\n\n" + github.HistoryIncompleteMarker)
	}
	publishStart := time.Now()
	skipLabel := ""
	if j.TriggerAuthor == "" && j.TriggerComment == "" && (j.Origin == "" || j.Origin == domain.OriginAuto) {
		skipLabel = skipLabelFor(r.cfg, rc)
	}
	publication, pubErr := r.publishValidatedReview(ctx, &j, prInfo, validated, prose, prefix, notes.String(), tail.String(), pubMarker, skipLabel, safety.verifiedClean())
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
	if !publication.replayed && publication.id != 0 {
		evidenceComplete := safety.verifiedClean() && len(publication.findings) == len(validated.output.Comments)
		blockingCount := 0
		for _, finding := range publication.findings {
			if isBlockingSeverity(rc, finding.Severity) {
				blockingCount++
			}
		}
		pub := r.newPublication(&j, "review", "pr_review", publication.body, publication.id)
		pub.Verdict = publication.state
		if pub.Verdict == "" {
			pub.Verdict = state
		}
		pub.EvidenceComplete = &evidenceComplete
		pub.RecheckState = recheckState
		pub.Findings = redactPublishedFindings(publication.findings)
		pub.FindingsCount = len(publication.findings)
		pub.BlockingCount = blockingCount
		r.recordPublication(ctx, &j, pub)
	}
	if publication.replayed {
		observation.PublicationReplayed = true
	} else {
		pubNow := time.Now()
		observation.PublishedAt = &pubNow
	}
	observation.ReviewID = publication.id
	outcome := publication.outcome

	if j.PendingCommentID != 0 {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CommentTimeout)
		_ = r.gh.DeleteComment(delCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID)
		cancel()
	}

	if !publication.replayed && discoveryMS > 0 && observation.PredictedMinutes > 0 {
		calErr := float64(observation.PredictedMinutes) - float64(discoveryMS)/60000.0
		observation.CalibrationErrorMin = &calErr
	}
	observation.Outcome = outcome
	checkSummary := fmt.Sprintf("Review completed.\n%d actionable finding(s).", len(verifiedAll))
	if advice != "" {
		checkSummary += " Convergence advisory posted."
	}
	if n := len(validated.locations.Summary); n > 0 {
		checkSummary += fmt.Sprintf(" (%d published in review summary.)", n)
	}
	if publication.replayed {
		checkSummary = "An existing review for this delivery was found on GitHub."
	}
	checkCtrl.finish("neutral", checkSummary)
	r.markStatus(ctx, j, "completed")
	return attempts, nil
}

// followUpsSectionMaxBytes bounds out-of-scope suggestions so they cannot
// consume the body budget needed for verified blocking findings.
const followUpsSectionMaxBytes = 4 << 10

func formatFollowUpsSection(followUps []domain.FollowUp) string {
	if len(followUps) == 0 {
		return ""
	}
	heading := "\n\n### Suggested follow-up issues (out of scope for this PR)\n"
	entries := make([]string, len(followUps))
	for i, f := range followUps {
		entries[i] = fmt.Sprintf("- **%s** — %s\n", stripProtocolMarkers(f.Title), stripProtocolMarkers(f.Description))
	}
	full := heading + strings.Join(entries, "")
	if len(full) <= followUpsSectionMaxBytes {
		return full
	}
	// Reserve for the largest possible omission note, then pack whole entries.
	// A single huge follow-up is omitted rather than truncated mid-sentence.
	worstNote := fmt.Sprintf("\n_%d additional follow-up(s) omitted._\n", len(followUps))
	var b strings.Builder
	b.WriteString(heading)
	included := 0
	for _, entry := range entries {
		if b.Len()+len(entry)+len(worstNote) > followUpsSectionMaxBytes {
			break
		}
		b.WriteString(entry)
		included++
	}
	fmt.Fprintf(&b, "\n_%d additional follow-up(s) omitted._\n", len(followUps)-included)
	return b.String()
}

// protocolMarkerPattern matches every hidden elyoraa-* HTML comment the
// server itself uses for machine-readable state (history admission, verdict
// marker, size metadata, publication reconciliation). Go's
// json.Marshal escapes angle brackets, so a genuine marker never contains
// a raw ">" inside its payload.
var protocolMarkerPattern = regexp.MustCompile(`(?s)<!--\s*elyoraa-[^>]*-->`)

// stripProtocolMarkers removes protocol markers from untrusted model text:
// a summary or finding body quoting <!-- elyoraa-verdict --> or a fake
// history admission must never smuggle machine-readable state into the
// published review.
func stripProtocolMarkers(s string) string {
	for {
		stripped := protocolMarkerPattern.ReplaceAllString(s, "")
		if stripped == s {
			return s
		}
		s = stripped
	}
}

// publishReviewWithRecovery posts the formal review and recovers safely from
// confirmed invalid-location rejections (retrying once as summary-only without
// re-running the model) and uncertain network outcomes (reconciling via the
// hidden publication marker instead of blindly posting a duplicate review).
func (r *ReviewUsecase) publishReviewWithRecovery(
	ctx context.Context,
	j *domain.Review,
	prInfo *github.PRInfo,
	prose, prefix, notes, tail string,
	summaryFindings []domain.Comment,
	fileComments []github.FileComment,
	inlineFindings []domain.Comment,
	state, outcome, marker, skipLabel string,
	verifiedClean bool,
) (reviewPublication, error) {
	// The body is composed as prefix + prose + notes + one findings section +
	// structural tail. It is refit whenever its composition changes (inline
	// findings falling back into the summary join the SAME single section),
	// so verified evidence and the hidden marker always keep their budget
	// and only free-form prose is trimmed. The publication marker appears
	// exactly once at the end even if model prose happens to contain it.
	compose := func(findings []domain.Comment) (string, []domain.Comment) {
		cleaned := make([]domain.Comment, len(findings))
		for i, f := range findings {
			stripCommentProtocolMarkers(&f)
			cleaned[i] = f
		}
		// Blocker-first before anything is rendered or trimmed: the overflow
		// path below drops a suffix of this slice, so ordering here decides
		// which evidence survives. Stable — equal severities keep discovery
		// order, matching formatSummaryFindings.
		slices.SortStableFunc(cleaned, func(a, b domain.Comment) int {
			return severityRank(b.Severity) - severityRank(a.Severity)
		})
		body := fitReviewBody(stripProtocolMarkers(prose), prefix, notes+formatSummaryFindings(cleaned)+tail)
		if marker != "" {
			body = strings.ReplaceAll(body, marker, "")
		}
		full := body + "\n\n" + marker
		if len(full) > github.MaxOutboundBodyBytes && len(cleaned) > 0 {
			// Prose has already yielded to the budget — the overflow lives
			// in the findings themselves. Silent clipping by TruncateGitHubBody
			// would amputate verified evidence mid-finding; instead keep as
			// many leading (blocker-first) findings as fit cleanly, disclose
			// the omission, and admit the truncation to future rounds.
			omitNote := func(n int) string {
				return fmt.Sprintf("\n\n_%d additional verified finding(s) omitted due to GitHub's comment size limit._\n", n)
			}
			extraTail := tail
			if state == "REQUEST_CHANGES" && !strings.Contains(tail, github.FindingsOmittedMarker) {
				// Distinct from the history-incomplete admission: these
				// findings were never published anywhere, so no future
				// walkback can recover them — the stronger poison.
				extraTail += "\n\n" + github.FindingsOmittedMarker
			}
			// Greedy blocker-first packing: findings are already
			// severity-sorted, so each is tentatively included in order and
			// kept when it fits — reserving room for the omission note (sized
			// as if every remaining finding is dropped, so the true final
			// note can only shrink), the tail, and the publication marker. A
			// single oversized finding is skipped rather than clipping the
			// evidence after it: smaller findings behind it still pack.
			render := func(kept []domain.Comment) string {
				candidate := fitReviewBody(stripProtocolMarkers(prose), prefix, notes+formatSummaryFindings(kept)+omitNote(len(cleaned)-len(kept))+extraTail)
				if marker != "" {
					candidate = strings.ReplaceAll(candidate, marker, "")
				}
				return candidate
			}
			var kept []domain.Comment
			for _, f := range cleaned {
				trial := append(append([]domain.Comment(nil), kept...), f)
				// Size against the worst-case note — every not-yet-decided
				// finding counted as omitted — so later acceptances can only
				// shrink the disclosure, never invalidate the fit.
				reserve := omitNote(len(cleaned) - len(trial))
				candidate := fitReviewBody(stripProtocolMarkers(prose), prefix, notes+formatSummaryFindings(trial)+reserve+extraTail)
				if marker != "" {
					candidate = strings.ReplaceAll(candidate, marker, "")
				}
				if len(candidate)+len("\n\n"+marker) <= github.MaxOutboundBodyBytes {
					kept = trial
				}
			}
			body = render(kept)
			cleaned = kept
		}
		return body + "\n\n" + marker, cleaned
	}
	summary, publishedSummaryFindings := compose(summaryFindings)
	publishedFindings := append(append([]domain.Comment(nil), inlineFindings...), publishedSummaryFindings...)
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
		// The malformed-approval fallback republishes as a comment. Only a
		// verified clean review earns the formal-verdict marker — a degraded
		// downgrade must never masquerade as a verdict that clears prior
		// blockers on the next pass.
		if verifiedClean {
			summary = "<!-- elyoraa-verdict -->\n" + summary
		}
		id, err = r.gh.PostReviewWithSides(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, summary, fileComments, j.HeadSHA, state)
	}
	if err == nil {
		return reviewPublication{id: id, outcome: outcome, state: state, body: summary, findings: publishedFindings}, nil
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
		fallbackFindings := append(append([]domain.Comment(nil), summaryFindings...), inlineFindings...)
		fallbackSummary, fallbackPublished := compose(fallbackFindings)
		if r.metrics != nil {
			r.metrics.IncPublicationAttempt("summary_fallback")
		}
		id2, err2 := r.gh.PostReviewWithSides(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, fallbackSummary, nil, j.HeadSHA, state)
		if err2 == nil {
			slog.Info("review published via summary fallback after inline location rejection", "job", j.JobKey, "findings", len(inlineFindings))
			return reviewPublication{id: id2, outcome: outcome, state: state, body: fallbackSummary, findings: fallbackPublished}, nil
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
				return reviewPublication{id: found.ID, outcome: found.Outcome, state: state, body: fallbackSummary, findings: fallbackPublished}, nil
			}
			return reviewPublication{}, fmt.Errorf("uncertain publication outcome after summary fallback: %w", err2)
		}
		return reviewPublication{}, err2

	case github.PubErrUncertain:
		// Never blindly retry a non-idempotent POST after timeout/EOF/5xx.
		// Check whether GitHub already recorded this exact review marker.
		if found := r.reconcileMarkedPublication(ctx, j, marker); found.ID != 0 {
			slog.Info("reconciled uncertain review publication via marker", "job", j.JobKey, "review_id", found.ID)
			return reviewPublication{id: found.ID, outcome: found.Outcome, state: state, body: summary, findings: publishedFindings}, nil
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
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// A push or retarget need not enqueue a new job. Check before publishing
// model output, including partial results and split proposals.
func (r *ReviewUsecase) verifyTarget(ctx context.Context, j *domain.Review, prInfo *github.PRInfo) error {
	return r.verifyTargetWithPolicy(ctx, j, prInfo, "")
}

func (r *ReviewUsecase) verifyTargetWithPolicy(ctx context.Context, j *domain.Review, prInfo *github.PRInfo, skipLabel string) error {
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	if ctx.Err() != nil {
		return ctx.Err()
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
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	if ctx.Err() != nil {
		return ctx.Err()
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

	// Try to refresh the default branch before reading repo policy. The policy
	// check must happen after this fetch attempt: otherwise a stale disabled
	// bare HEAD can permanently hide a repo that has since been re-enabled.
	workdir := ""
	var cleanup func()
	repoAvailable := false
	token, tokenErr := r.gh.InstallationToken(ctx, j.InstallationID)
	var fetchErr error
	if r.cache != nil {
		if tokenErr == nil {
			fetchErr = r.cache.Fetch(ctx, j.Owner, j.Repo, token)
		}
		if err := r.enforceProjectPolicy(ctx, j); err != nil {
			return attempts, err
		}
		if rc := loadRepoConfig(ctx, r.cache, j.Owner, j.Repo); !repoEnabled(rc) {
			return attempts, r.skipUnavailableRepo(ctx, j, "repo disabled")
		}
		if tokenErr == nil && fetchErr == nil {
			// Use the default branch HEAD as the worktree base.
			wt, cl, wtErr := r.cache.AddWorktree(ctx, j.Owner, j.Repo, j.PRNumber, "HEAD")
			if wtErr == nil {
				workdir = wt
				cleanup = cl
				repoAvailable = true
			}
		}
	}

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

	out, attempts, _, err := r.runCrush(ctx, j, workdir, prompt, "issue", nil)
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
	var createdIssues []repository.PublishedIssue
	if ctx.Err() == nil && len(actions.CreateIssues) > 0 {
		var note string
		note, createErr = r.createIssues(ctx, j, actions.CreateIssues, &createdIssues)
		response += note
	}
	commentID, err := r.publishResult(ctx, *j, response)
	if err == nil && commentID != 0 {
		pub := r.newPublication(j, "issue", "issue_comment", response, commentID)
		pub.CreatedIssues = createdIssues
		r.recordPublication(ctx, j, pub)
	}
	if err != nil {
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
		"SyncCmd": "mcp__elyoraa__sync",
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
func (r *ReviewUsecase) processOversize(ctx context.Context, j *domain.Review, worktree string, prInfo *github.PRInfo, size prSize, gate *gateVerdict) (attempts int, err error) {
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
	prompt, err := r.renderSplitPrompt(j, prInfo, size, gate)
	if err != nil {
		r.updatePending(ctx, j, "Review failed: could not render prompt.")
		r.markFailed(ctx, *j, "render split prompt")
		return attempts, fmt.Errorf("render split prompt: %w", err)
	}

	modelCtx, stopModel := modelDeadline(ctx)
	defer stopModel()
	out, attempts, _, err := r.runCrush(modelCtx, j, worktree, prompt, "split", func(out string) error {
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
		if _, writeErr := r.publishResult(ctx, *j, message); writeErr != nil {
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
	// Base is the branch name, not its moving tip SHA: an unrelated merge
	// advancing main must not invalidate the proposal, while retargeting the
	// PR or pushing a new head still must.
	p.Head, p.Base, p.Status = j.HeadSHA, prInfo.BaseRef, "open"
	p.ID = fingerprint(key, j.HeadSHA, prInfo.BaseRef, j.DeliveryID, renderProposal(p))
	response := r.formatSplitProposal(j, prInfo, size, gate, renderProposal(p)+r.stackHint(ctx, worktree, j, prInfo))
	if err := r.verifyTarget(ctx, j, prInfo); err != nil {
		return attempts, err
	}
	staged := p
	staged.Status = "publishing"
	if err := store.ReplaceProposal(ctx, key, previous, staged); err != nil {
		return attempts, err
	}
	commentID, err := r.publishResult(ctx, *j, response)
	if err == nil && commentID != 0 {
		pub := r.newPublication(j, "split", "issue_comment", response, commentID)
		pub.Verdict = "split_suggested"
		r.recordPublication(ctx, j, pub)
	}
	if err != nil {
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
func (r *ReviewUsecase) formatSplitProposal(j *domain.Review, pr *github.PRInfo, size prSize, gate *gateVerdict, proposal string) string {
	budget := jobBudget(r.cfg, *j)
	limit := r.cfg.MaxChangedFiles
	reason := "Here is a proposed split for this PR."
	guidance := fmt.Sprintf("A collaborator can reply `@%s /accept` to create the proposed issues.", r.cfg.BotHandle)
	// A cohesion-gate split is never about lines or minutes: the triage
	// reason explains the actual problem (mixed topics, dense cross-cutting
	// logic) even when the PR is small.
	if gate != nil && gate.Verdict == "split" && strings.TrimSpace(gate.Reason) != "" {
		reason = "Full review paused: " + strings.TrimRight(strings.TrimSpace(gate.Reason), ".") + "."
		if len(gate.Topics) > 0 {
			reason += " Distinct topics: " + strings.Join(gate.Topics, "; ") + "."
		}
		if !size.Truncated {
			guidance += fmt.Sprintf(" Reply `@%s /review` to request a full review instead.", r.cfg.BotHandle)
		}
		return reason + "\n\n" + proposal + "\n\n> " + guidance
	}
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

func (r *ReviewUsecase) renderSplitPrompt(j *domain.Review, prInfo *github.PRInfo, size prSize, gate *gateVerdict) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "split.md"))
	if err != nil {
		return "", err
	}

	patch, _ := reviewPatch(prInfo, r.cfg.MaxPatchBytes)
	var gateReason, gateTopics string
	if gate != nil && gate.Verdict == "split" {
		gateReason = strings.TrimSpace(gate.Reason)
		gateTopics = strings.Join(gate.Topics, "; ")
	}
	data := map[string]any{
		"GateReason":     gateReason,
		"GateTopics":     gateTopics,
		"Owner":          j.Owner,
		"Repo":           j.Repo,
		"RepoKey":        fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"PRNumber":       j.PRNumber,
		"Title":          j.Title,
		"Body":           j.Body,
		"Author":         j.Author,
		"HeadSHA":        j.HeadSHA,
		"BaseSHA":        effectiveBaseSHA(prInfo, j),
		"BotHandle":      r.cfg.BotHandle,
		"TriggerComment": j.TriggerComment,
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

func (r *ReviewUsecase) renderPrompt(j *domain.Review, prInfo *github.PRInfo, guidelines, intent string) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "review.md"))
	if err != nil {
		return "", err
	}

	patch, missing, binary := reviewPatchDetailed(prInfo, r.cfg.MaxPatchBytes)
	data := map[string]any{
		"Owner":       j.Owner,
		"Repo":        j.Repo,
		"PRNumber":    j.PRNumber,
		"Title":       j.Title,
		"Body":        j.Body,
		"HeadSHA":     j.HeadSHA,
		"BaseSHA":     effectiveBaseSHA(prInfo, j),
		"RepoKey":     fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"Guidelines":  guidelines,
		"Intent":      intent,
		"Missing":     missing,
		"Binary":      binary,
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
func (r *ReviewUsecase) runCrush(ctx context.Context, j *domain.Review, worktree, prompt, phase string, validate func(string) error) (string, int, time.Duration, error) {
	return r.runCrushCore(ctx, j, worktree, prompt, phase, validate, nil, nil, false, nil)
}

// effectiveBaseSHA is the revision base-side content must be compared
// against: the true merge-base when resolved, the base branch tip otherwise.
// git diff BASE...HEAD already applies merge-base semantics to the diff
// itself, but show BASE:path reads a literal revision — the branch tip's
// version of a file is NOT the code the PR diverged from.
// dedupeResolvedLocationPlan drops entries resolution landed on the same
// (path, side, line, normalized body) — relocation collisions are the same
// finding seen twice, never two findings. Unresolved entries pass through
// untouched for diagnostics. The returned comments stay index-parallel to
// the plan's All list.
func dedupeResolvedLocationPlan(plan locationPlan, comments []domain.Comment) (locationPlan, []domain.Comment) {
	keyOf := func(c domain.Comment) string {
		return fmt.Sprintf("%s\x00%s\x00%d\x00%s", c.Path, c.Side, c.Line,
			strings.ToLower(strings.Join(strings.Fields(c.Body), " ")))
	}
	seenIdx := map[string]int{}
	var outAll []resolvedFinding
	outComments := make([]domain.Comment, 0, len(comments))
	out := locationPlan{Unresolved: plan.Unresolved}
	for i, item := range plan.All {
		resolved := item.Result != locUnresolved && item.Result != locInvalidPath
		if resolved {
			k := keyOf(item.Resolved)
			if idx, dup := seenIdx[k]; dup {
				// Same finding, two severity claims — the higher one is
				// the honest public verdict. A repair that downgraded a
				// verified HIGH to LOW must never win by sort order.
				if severityRank(item.Resolved.Severity) > severityRank(outAll[idx].Resolved.Severity) {
					outAll[idx] = item
					if i < len(comments) && idx < len(outComments) {
						outComments[idx] = comments[i]
					}
				}
				continue
			}
			seenIdx[k] = len(outAll)
		}
		outAll = append(outAll, item)
		if i < len(comments) {
			outComments = append(outComments, comments[i])
		}
	}
	// Inline/Summary build after the final outAll so a severity-winning
	// replacement is the version that publishes.
	for _, item := range outAll {
		switch item.Result {
		case locExactInline, locVerifiedRelocatedInline:
			out.Inline = append(out.Inline, item.Resolved)
		case locVerifiedSummaryOnly:
			out.Summary = append(out.Summary, item.Resolved)
		}
	}
	out.All = outAll
	return out, outComments
}

// gitBinaryDiffPaths returns the paths Git itself classifies as binary in
// this pinned diff, plus whether classification succeeded. Numstat uses
// "-\t-\t" for binary entries; -z keeps filenames unquoted so tabs and
// newlines cannot misparse. The stream is read entry by entry rather than
// through the review tool's bounded output buffer: a large manifest must not
// hide a binary file after the first 128 KiB. Non-git unit fixtures report
// success with an empty set so their extension-based fallback still applies;
// a git failure in a real worktree reports failure so callers fail closed.
func gitBinaryDiffPaths(ctx context.Context, worktree, baseSHA, headSHA string) (map[string]bool, bool) {
	binary := map[string]bool{}
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err != nil {
		if os.IsNotExist(err) {
			return binary, true
		}
		return binary, false
	}
	if !reviewSHA.MatchString(baseSHA) || !reviewSHA.MatchString(headSHA) {
		return binary, false
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{
		"--no-pager",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "diff.external=",
		"-C", worktree,
		"diff", "--no-ext-diff", "--no-textconv", "--no-renames",
		"--numstat", "-z", baseSHA + "..." + headSHA, "--",
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	isolateChildProcessGroup(cmd)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "GIT_OPTIONAL_LOCKS=0", "GIT_LITERAL_PATHSPECS=1"}
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return binary, false
	}
	if err := cmd.Start(); err != nil {
		return binary, false
	}

	reader := bufio.NewReader(stdout)
	var parseErr error
	for {
		record, readErr := reader.ReadBytes('\x00')
		if len(record) > 0 {
			if record[len(record)-1] != 0 {
				parseErr = errors.New("unterminated git numstat record")
				break
			}
			record = record[:len(record)-1]
			if path, ok := strings.CutPrefix(string(record), "-\t-\t"); ok && path != "" {
				binary[path] = true
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			parseErr = readErr
			break
		}
	}
	if parseErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if parseErr != nil || waitErr != nil {
		return binary, false
	}
	return binary, true
}

// binaryRenameIdentical reports whether a rename's content is provably
// unchanged. The 0/0 line counters GitHub reports for binary files say
// nothing about content — a modified binary re-detected as a rename (R098)
// shows the same zeros — so only identical blob SHAs at the two revisions
// exempt the file from review. Any lookup failure fails closed: the file
// stays in the review.
func binaryRenameIdentical(ctx context.Context, worktree, baseSHA, headSHA string, f *github.FileInfo) bool {
	if f == nil || f.PreviousPath == "" {
		return false
	}
	repo := crushRepo{root: worktree}
	baseBlob, berr := repo.git(ctx, []string{"rev-parse", baseSHA + ":" + f.PreviousPath})
	headBlob, herr := repo.git(ctx, []string{"rev-parse", headSHA + ":" + f.Path})
	return berr == nil && herr == nil && strings.TrimSpace(baseBlob) == strings.TrimSpace(headBlob)
}

func effectiveBaseSHA(prInfo *github.PRInfo, j *domain.Review) string {
	if prInfo != nil && reviewSHA.MatchString(prInfo.MergeBaseSHA) {
		return prInfo.MergeBaseSHA
	}
	return j.BaseSHA
}

// runReviewCrush runs a review-phase Crush session: pinned read-only git
// against the PR's exact base/head revisions and no sync tool. Used by both
// the blind fresh review and the post-discovery reconciliation pass.
func (r *ReviewUsecase) runReviewCrush(ctx context.Context, j *domain.Review, worktree, prompt, phase string, validate func(string) error, prInfo *github.PRInfo, observation *queue.ReviewAttempt) (string, int, time.Duration, error) {
	return r.runReviewCrushInspected(ctx, j, worktree, prompt, phase, validate, prInfo, observation, newInspectionSet())
}

// runReviewCrushInspected is runReviewCrush plus inspection accounting:
// the repo paths the model successfully read or diffed in the winning
// model session are aggregated into inspected so approval gating can tell
// "omitted from the prompt but examined via tools" apart from "never
// seen". Reads from a failed session never carry into a fresh retry's
// credit — only a --continue repair shares its session's ledger.
func (r *ReviewUsecase) runReviewCrushInspected(ctx context.Context, j *domain.Review, worktree, prompt, phase string, validate func(string) error, prInfo *github.PRInfo, observation *queue.ReviewAttempt, inspected *inspectionSet, erasure ...*erasureGuard) (string, int, time.Duration, error) {
	changed := make(map[string]bool, len(prInfo.Files))
	for _, f := range prInfo.Files {
		changed[f.Path] = true
		if f.PreviousPath != "" {
			changed[f.PreviousPath] = true
		}
	}
	pinned := func(attemptCtx context.Context) (*crushRepo, error) {
		return startReviewRepo(attemptCtx, worktree, effectiveBaseSHA(prInfo, j), j.HeadSHA, changed)
	}
	return r.runCrushCore(ctx, j, worktree, prompt, phase, validate, pinned, observation, true, inspected, erasure...)
}

// runCrushCore invokes the Crush CLI, retrying transient failures with
// exponential backoff. For review phases (boundedFormatRetry), malformed
// validated output gets exactly one retry — a simple format-repair attempt —
// and never more; validation failure is fail-closed. Other callers keep the
// historical behavior of malformed output counting as an ordinary transient
// failure across the full retry chain. It returns the combined output, the
// number of attempts used, the final attempt's wall time, and the final
// error (if any).
func (r *ReviewUsecase) runCrushCore(ctx context.Context, j *domain.Review, worktree, prompt, phase string, validate func(string) error, pinnedRepo func(context.Context) (*crushRepo, error), observation *queue.ReviewAttempt, boundedFormatRetry bool, inspectOut *inspectionSet, erasure ...*erasureGuard) (string, int, time.Duration, error) {
	var guard *erasureGuard
	if len(erasure) > 0 {
		guard = erasure[0]
	}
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
	toolPrompt := "Repository access is through the elyoraa MCP tools only: mcp__elyoraa__read_file, mcp__elyoraa__list_files, mcp__elyoraa__search, mcp__elyoraa__git (read-only argv, without a shell)"
	if pinnedRepo == nil {
		toolPrompt += ", and mcp__elyoraa__sync"
	}
	toolPrompt += ". Paths are relative to the repository worktree. Use these tools to inspect code within the advertised scope. Shell execution, edits, and direct network access are unavailable.\n\n"
	prompt = toolPrompt + prompt

	maxRetries := max(r.cfg.CrushMaxRetries, 0)
	malformedRetried := false
	resumeSession := 0 // attempt whose session a validation-repair retry continues
	repairPrompt := ""
	// Inspection credit is scoped to the model session that produced the
	// final output: a fresh (non---continue) attempt starts a new ledger,
	// and a validation-repair retry keeps accumulating into the session it
	// resumes. Reads from a session whose output was discarded never
	// count.
	var sessionInspect *inspectionSet

	for attempt := 1; ; attempt++ {
		if resumeSession == 0 {
			sessionInspect = newInspectionSet()
		}
		attemptInspect := newInspectionSet()
		attemptTimeout := r.attemptTimeout(j)
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		attemptDeadline, attemptHasDeadline := attemptCtx.Deadline()
		parentDeadline, parentHasDeadline := ctx.Deadline()
		deadlineIsJobBudget := attemptHasDeadline && parentHasDeadline && !attemptDeadline.Before(parentDeadline)
		log := r.jobLogger(j, attempt, worktree, args, model)
		attemptStart := time.Now()

		var out string
		var runErr error
		var repoToolCalls int64
		auditRunStarted := attemptStart
		auditRunID := r.createAgentRun(ctx, j, phase, attempt, model, auditRunStarted)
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
			var repo *crushRepo
			if pinnedRepo != nil {
				repo, err = pinnedRepo(attemptCtx)
			} else {
				repo, err = startCrushRepo(attemptCtx, worktree, func(syncCtx context.Context) error {
					if r.gh == nil || r.cache == nil {
						return errors.New("repository sync unavailable")
					}
					token, err := r.gh.InstallationToken(syncCtx, j.InstallationID)
					if err != nil {
						return err
					}
					return r.cache.Fetch(syncCtx, j.Owner, j.Repo, token)
				})
			}
			if err != nil {
				r.finishAgentRun(ctx, auditRunID, repository.AgentRunFinish{
					Status: "failed", Error: err.Error(), Repaired: resumeSession != 0,
					DurationMS: time.Since(auditRunStarted).Milliseconds(), FinishedAt: time.Now(),
				})
				cancel()
				return "", attempt - 1, 0, err
			}

			if err := writeCrushConfig(tmpDir, repo); err != nil {
				repo.Close()
				r.finishAgentRun(ctx, auditRunID, repository.AgentRunFinish{
					Status: "failed", Error: err.Error(), Repaired: resumeSession != 0,
					DurationMS: time.Since(auditRunStarted).Milliseconds(), FinishedAt: time.Now(),
				})
				cancel()
				return "", attempt - 1, 0, err
			}
			log.Info("crush run started")
			input := prompt
			runArgs := args
			sessionAttempt := attempt
			if resumeSession != 0 {
				// A validation failure means the model DID the work but
				// formatted it wrong. Continuing the same session lets it
				// repair the output with full knowledge of what it already
				// inspected, instead of re-running the entire review — and
				// burning the entire token budget — from scratch.
				runArgs = append(append([]string{}, args...), "--continue")
				input = repairPrompt
				sessionAttempt = resumeSession
				log.Info("resuming crush session for validation repair", "session_attempt", resumeSession)
			}
			if guard != nil {
				guard.repaired = resumeSession != 0
			}
			if attemptHasDeadline {
				input = fmt.Sprintf("Time available: %d seconds including final output.\n", int(time.Until(attemptDeadline).Seconds())) + input
			}
			repo.inspect = attemptInspect
			out, runErr = r.execCrush(attemptCtx, tmpDir, runArgs, input, attempt, sessionAttempt, 0)
			repoToolCalls = repo.toolCalls.Load()
			repo.Close()
			switch {
			case runErr != nil:
				transient, reason = classifyCrushError(runErr, attemptCtx, out)
				if reason == "attempt timeout" && deadlineIsJobBudget {
					reason = "job timeout"
				}
			case validate != nil:
				if verr := validate(out); verr != nil {
					// Malformed output is fail-closed: never approve, retry at
					// most once as a session-resumed repair attempt.
					transient = false
					runErr, reason = verr, "malformed output"
					repairPrompt = fmt.Sprintf("Your previous response did not satisfy the required output format. Validation error: %s\n\nEmit the complete corrected output now, exactly in the required format. You have already inspected the repository in this session — do not repeat the analysis, just produce conforming output.", verr.Error())
				}
			}
		}
		attemptCtxErr := attemptCtx.Err()
		jobCtxErr := ctx.Err()
		cancel()
		auditUsage := &queue.ReviewAttempt{}
		readUsage(tmpDir, attempt, auditUsage)
		auditStatus := "completed"
		auditErr := ""
		if runErr != nil {
			auditErr = runErr.Error()
			switch {
			case attemptCtxErr == context.DeadlineExceeded || reason == "attempt timeout" || reason == "job timeout":
				auditStatus = "timeout"
			case attemptCtxErr == context.Canceled || jobCtxErr == context.Canceled || reason == "canceled":
				auditStatus = "cancelled"
			default:
				auditStatus = "failed"
			}
		}
		r.finishAgentRun(ctx, auditRunID, repository.AgentRunFinish{
			Status:           auditStatus,
			Error:            auditErr,
			ToolCalls:        int(repoToolCalls),
			Repaired:         resumeSession != 0,
			InputTokens:      auditUsage.InputTokens,
			OutputTokens:     auditUsage.OutputTokens,
			CachedTokens:     auditUsage.CachedTokens,
			CacheWriteTokens: auditUsage.CacheWriteTokens,
			ResolvedModel:    auditUsage.ResolvedModel,
			DurationMS:       time.Since(auditRunStarted).Milliseconds(),
			FinishedAt:       time.Now(),
		})
		sessionInspect.union(attemptInspect)
		if observation != nil {
			attemptMS := time.Since(attemptStart).Milliseconds()
			observation.Tries += 1
			observation.ModelMS += attemptMS
			observation.ModelTriesMS = append(observation.ModelTriesMS, attemptMS)
			observation.ToolCalls += int(repoToolCalls)
			readUsage(tmpDir, attempt, observation)
		} else {
			// Non-review jobs (gate, respond, issue, split) have no journal
			// observation — but their cost is just as real. Recover the
			// token usage into the metrics registry and the logs so every
			// job type's spend is observable.
			tmp := &queue.ReviewAttempt{}
			readUsage(tmpDir, attempt, tmp)
			if r.metrics != nil {
				r.metrics.IncReviewTokens("input", tmp.InputTokens)
				r.metrics.IncReviewTokens("output", tmp.OutputTokens)
				r.metrics.IncReviewTokens("cached", tmp.CachedTokens)
			}
			slog.Info("crush attempt usage", "job", j.JobKey, "type", j.Type, "attempt", attempt,
				"input_tokens", tmp.InputTokens, "output_tokens", tmp.OutputTokens,
				"cached_tokens", tmp.CachedTokens, "tool_calls", repoToolCalls)
		}

		if runErr == nil {
			if inspectOut != nil {
				inspectOut.union(sessionInspect)
			}
			return out, attempt, time.Since(attemptStart), nil
		}

		// Review output can contain private code and unfiltered findings.
		// Only non-review jobs echo a redacted tail into logs.
		tail := ""
		if !j.IsReview() {
			tail = redactedTailString(out, maxOutputLogBytes)
		}
		wait := r.backoff(attempt)
		malformed := reason == "malformed output"
		retryable := transient && attempt <= maxRetries
		if malformed {
			// The format-repair retry is bounded by the operator's retry
			// budget too: CRUSH_MAX_RETRIES=0 means no retries at all, and
			// mixed transient+malformed attempts never exceed maxRetries+1.
			retryable = attempt <= maxRetries
			if boundedFormatRetry {
				retryable = retryable && !malformedRetried
			}
		}
		if !retryable || ctx.Err() != nil {
			if reason == "canceled" {
				log.Info("crush run canceled", "output", tail)
			} else {
				log.Error("crush run failed", "error", runErr, "transient", transient, "reason", reason, "output", tail)
			}
			return out, attempt, time.Since(attemptStart), &crushRunError{cause: runErr, reason: reason, transient: transient}
		}
		if malformed {
			// A format repair resumes the live session with a one-line
			// prompt — there is no provider outage to back off from, and
			// waiting 30s+ before a cheap repair just burns wall clock.
			wait = 0
			malformedRetried = true
			// Only a cleanly exited attempt leaves a resumable session — and
			// malformed output implies exactly that. Transient crashes and
			// timeouts start fresh attempt dirs without --continue.
			if resumeSession == 0 {
				resumeSession = attempt
			}
		} else {
			resumeSession = 0
		}

		log.Warn("crush attempt failed, will retry", "error", runErr, "reason", reason, "output", tail, "retry_in", wait.String())
		r.updatePending(ctx, j, r.retryStatusText(j, attempt, maxRetries+1, reason, wait))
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

// execCrush sends the prompt on stdin and parses stdout alone: diagnostics on
// stderr must never be mistaken for an agent's JSON review or action block.
func (r *ReviewUsecase) execCrush(ctx context.Context, dir string, args []string, prompt string, attempt, sessionAttempt int, waitDelay time.Duration) (string, error) {
	cmd := r.crushCommand(ctx, dir, args, sessionAttempt)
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
	if j.ModelOverride != "" {
		return j.ModelOverride
	}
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
	body, err := reviewJSON(out)
	if err != nil {
		return nil, err
	}
	last := []byte(body)
	if err := uniqueReviewJSON(last); err != nil {
		return nil, fmt.Errorf("invalid review json: %w", err)
	}
	var output domain.Output
	if err := json.Unmarshal(last, &output); err != nil {
		return nil, fmt.Errorf("invalid review json: %w", err)
	}
	return &output, nil
}

// validateReviewOutput rejects Crush runs that produced unusable review
// output, so the retry loop can try once more instead of approving blindly:
// the JSON must parse and carry the comments array. Severity/body shape is
// enforced per-finding later; the verdict itself is fail-closed on anything
// unknown.
// erasureGuard preserves individually verified blocking evidence across the
// --continue format repair. Every validation pass — even one whose output
// fails overall — independently collects findings that pass findingSemantics,
// carry blocking severity, and resolve cleanly against the diff. When the
// winning output came from a repair continuation, Process merges back any
// verified blocker the repair dropped, swapped, or downgraded. A fresh
// independent retry never triggers the merge: its smaller finding set is
// legitimate re-adjudication, not erasure.
type erasureGuard struct {
	verified []domain.Comment
	repaired bool
}

// phase1Validator validates fresh-review output inside the repair-retry
// loop. Location validation is part of the malformed-output contract: a
// finding pinned to a location that cannot be resolved earns the single
// bounded repair retry instead of failing the finished review outright.
func phase1Validator(ctx context.Context, prInfo *github.PRInfo, worktree string, rc domain.RepoConfig, guard *erasureGuard) func(string) error {
	return func(out string) error {
		// Evidence collection is independent of this output's overall
		// validity: even when a sibling finding has a typo'd severity, a
		// JSON type error, or an unresolvable location, each individually
		// verified blocker is real evidence a later repair must never
		// erase. Elements unmarshal one at a time so a malformed sibling
		// cannot taint a good one; resolution runs once for the whole
		// candidate set; and what is preserved is the RESOLVED finding —
		// canonical path, relocated line — so a faithful repair and the
		// restore converge on the same location.
		if guard != nil {
			if raw, rerr := reviewJSON(out); rerr == nil {
				var envelope struct {
					Comments []json.RawMessage `json:"comments"`
				}
				if json.Unmarshal([]byte(raw), &envelope) == nil && envelope.Comments != nil {
					var candidates []domain.Comment
					for _, rawComment := range envelope.Comments {
						// Key uniqueness is per-element here: one sibling
						// with duplicate keys poisons only itself. Strict
						// validateReviewOutput still enforces whole-object
						// uniqueness for publication.
						if uniqueReviewJSON(rawComment) != nil {
							continue
						}
						var c domain.Comment
						if json.Unmarshal(rawComment, &c) != nil {
							continue
						}
						if findingSemantics(c) != "" || !isBlockingSeverity(rc, c.Severity) {
							continue
						}
						candidates = append(candidates, c)
					}
					if len(candidates) > 0 {
						lp := resolveReviewLocations(ctx, prInfo, worktree, candidates)
						for _, c := range lp.verifiedFindings() {
							if !containsComment(guard.verified, c) {
								guard.verified = append(guard.verified, c)
							}
						}
					}
				}
			}
		}
		if err := validateReviewOutput(out); err != nil {
			return err
		}
		parsed, err := parseReviewOutput(out)
		if err != nil {
			return err
		}
		if lp := resolveReviewLocations(ctx, prInfo, worktree, parsed.Comments); len(lp.Unresolved) > 0 {
			// Every unresolved reason goes into the validation error so the
			// single repair turn can fix all bad locations at once instead
			// of discovering them one retry at a time.
			reasons := make([]string, 0, len(lp.Unresolved))
			for i, u := range lp.Unresolved {
				if i >= 5 {
					reasons = append(reasons, fmt.Sprintf("(%d more)", len(lp.Unresolved)-5))
					break
				}
				reasons = append(reasons, u.ReasonDetail)
			}
			return fmt.Errorf("unresolvable finding location: %s", strings.Join(reasons, "; "))
		}
		return nil
	}
}

func validateReviewOutput(out string) error {
	review, err := parseReviewOutput(out)
	if err != nil {
		return err
	}
	if review.Comments == nil {
		return errors.New("missing comments array")
	}
	// Minimal schema validation is part of the malformed-output contract so
	// a typo'd severity or empty body earns the single repair retry instead
	// of wasting the whole review on a clean failure.
	if reason := checkFindingSemantics(review); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// validateReconcileOutput rejects reconcile runs that produced no parseable
// JSON block, JSON null, or an empty object. When prior findings exist — the
// only case phase 2 runs — silence is not verification and earns the bounded
// format-repair retry rather than degrading reconciliation immediately.
func validateReconcileOutput(out string) error {
	rec, err := parseReconcileOutput(out)
	if err != nil {
		return err
	}
	if len(rec.PriorFindings) == 0 {
		return errors.New("missing prior_findings_status")
	}
	return nil
}

// enforceReconciliationAccounting keeps the published output honest after
// phase 2. Fail closed on an unaccounted still-present blocker: when the
// reconcile pass reports a prior finding as still present but its finding does
// not survive into the output (missing, invalid, unverifiable, or unrelated to
// the fresh findings), reconciliation cannot be trusted — degrade to
// reconciliation_unavailable with every prior finding unclear. The check is
// independent of the verdict event: REQUEST_CHANGES alone does not prove the
// still-present blocker survived into the final evidence. A clean phase 1 summary
// must never contradict the verdict when phase 2 re-adds still-present
// blockers the fresh pass missed.
func enforceReconciliationAccounting(review *domain.Output, freshCount int, recheckState, verdictEvent string, rc domain.RepoConfig, prev *github.PreviousReview, locations locationPlan, coverage ...*reconciliationCoverage) string {
	if recheckState == "completed" {
		unaccounted := false
		for i, pf := range review.PriorFindings {
			if pf.Status != "still_present" {
				continue
			}
			// An advisory finding that stays open is disclosure, not a
			// veto: only blocking priors can contradict the verdict.
			if prev != nil && i < len(prev.Findings) && !priorFindingBlocking(rc, prev.Findings[i].Body) {
				continue
			}
			if !priorFindingCommentSurvives(locations, i, pf, rc, prev, firstReconciliationCoverage(coverage)) {
				unaccounted = true
				break
			}
		}
		if unaccounted {
			for i := range review.PriorFindings {
				review.PriorFindings[i].Status = "unclear"
			}
			recheckState = "reconciliation_unavailable"
		}
	}
	if freshCount == 0 && len(review.Comments) > 0 {
		review.Summary = strings.TrimSpace("The fresh pass found no new defects, but previously reported findings are still present on the current revision." + "\n\n" + review.Summary)
	}
	return recheckState
}

func firstReconciliationCoverage(coverage []*reconciliationCoverage) *reconciliationCoverage {
	if len(coverage) == 0 {
		return nil
	}
	return coverage[0]
}

// priorFindingCommentSurvives reports whether a still-present blocking prior
// is represented by surviving blocking output evidence. Phase 2 coverage first
// proves that a merged extra itself survived post-filter validation; otherwise
// a fresh rediscovery may match the current path/line reported by phase 2, or
// the canonical original prior identity. Only blocking severities count — a
// low advisory cannot speak for a merge-blocking prior.
func priorFindingCommentSurvives(locations locationPlan, index int, pf domain.PriorFindingStatus, rc domain.RepoConfig, prev *github.PreviousReview, coverage *reconciliationCoverage) bool {
	entry, hasEntry := reconciledPriorCoverage{}, false
	if coverage != nil {
		entry, hasEntry = coverage.entries[index]
	}
	expectedSide := normalizedDiffSide(pf.Side)
	if prev != nil && index < len(prev.Findings) {
		expectedSide = normalizedDiffSide(prev.Findings[index].Side)
	}
	if hasEntry && entry.currentSide != "" {
		expectedSide = normalizedDiffSide(entry.currentSide)
	}
	for _, item := range locations.All {
		if item.Result != locExactInline && item.Result != locVerifiedRelocatedInline && item.Result != locVerifiedSummaryOnly {
			continue
		}
		if !isBlockingSeverity(rc, item.Resolved.Severity) {
			continue
		}
		if hasEntry && entry.hasComment && sameComment(item.Original, entry.comment) {
			return true
		}
		if normalizedDiffSide(item.Resolved.Side) != expectedSide {
			continue
		}
		canonPath := coverage.canonical(item.Resolved.Path)
		if hasEntry && entry.currentPath != "" && entry.currentLine > 0 {
			// Phase 2's current coordinates supersede the stale published
			// identity: a fresh comment at the old line can be unrelated and
			// must never satisfy the moved blocker by coincidence.
			if item.Resolved.Line == entry.currentLine && canonPath == coverage.canonical(entry.currentPath) {
				return true
			}
			continue
		}
		if item.Resolved.Line == pf.Line && canonPath == coverage.canonical(pf.Path) {
			return true
		}
		if prev != nil && index < len(prev.Findings) {
			prior := prev.Findings[index]
			if item.Resolved.Line == prior.Line && canonPath == coverage.canonical(prior.Path) {
				return true
			}
		}
	}
	return false
}

// historyAccounted reports whether this round fully accounted for its own
// prior history. A cleanly verified still-present blocker IS accounted — it is
// a normal rejection, not degraded history — while unavailable reconciliation,
// missing entries, and unclear statuses require the walkback marker.
func historyAccounted(review *domain.Output, priorCount int, recheckState string) bool {
	if recheckState == "not_needed" {
		return true
	}
	if recheckState != "completed" || len(review.PriorFindings) != priorCount {
		return false
	}
	for _, pf := range review.PriorFindings {
		if pf.Status != "fixed" && pf.Status != "still_present" {
			return false
		}
	}
	return true
}

// allPriorFixed reports whether every prior finding is verified resolved:
// either there was nothing to re-check, or reconciliation completed and
// accounted for every single finding as fixed. Anything less — unavailable
// history, degraded reconciliation, a still-present or unclear entry — is
// not a verified-clean history and can never ground an approval.
func allPriorFixed(review *domain.Output, priorCount int, recheckState string, rc domain.RepoConfig, prev *github.PreviousReview) bool {
	if recheckState == "not_needed" {
		return true
	}
	if recheckState != "completed" || len(review.PriorFindings) != priorCount {
		return false
	}
	for i, pf := range review.PriorFindings {
		// Advisory findings are disclosed while open but never gate
		// approval — the same severity policy as the fresh verdict.
		if prev != nil && i < len(prev.Findings) && !priorFindingBlocking(rc, prev.Findings[i].Body) {
			continue
		}
		if pf.Status != "fixed" {
			return false
		}
	}
	return true
}

// approvalSafety collects the post-discovery facts that decide whether the
// verdict may approve, whether the clean-prefix assertion is honest, and
// whether the publication counts as a formal verdict for future tracking.
// The universal invariant: APPROVE requires a clean verdict AND verified
// history AND zero withheld unseen diffs AND zero unresolved findings.
type approvalSafety struct {
	priorFixed       bool
	historyAccounted bool
	withheld         []string
	allSkipped       bool
	unresolved       int
}

// mayApprove is the universal fail-closed approval invariant.
func (s approvalSafety) mayApprove(state string) bool {
	return state == "APPROVE" && s.priorFixed && len(s.withheld) == 0 && s.unresolved == 0
}

// verifiedClean reports whether a COMMENT verdict is a fully verified clean
// verdict — safe to mark as a formal verdict that supersedes prior reviews.
// A degraded or incomplete review never clears earlier blockers on retry.
func (s approvalSafety) verifiedClean() bool {
	return s.priorFixed && len(s.withheld) == 0 && s.unresolved == 0
}

// cleanPrefixHonest reports whether "No blocking issues found" tells the
// truth: verified history, nothing unresolved, and nothing withheld unseen.
func (s approvalSafety) cleanPrefixHonest() bool {
	return s.priorFixed && s.unresolved == 0 && len(s.withheld) == 0
}

// validReconcileExtras validates phase 2's candidate additional comments
// BEFORE any merge: schema and location checks identical to phase 1. A
// failure degrades the whole reconciliation — silently dropping a malformed
// extra could lose a still-present blocker, so the failure must be explicit
// and fail-closed instead of invisible.
func validReconcileExtras(ctx context.Context, prInfo *github.PRInfo, worktree string, rec *reconcileOutput) bool {
	if len(rec.AdditionalComments) == 0 {
		return true
	}
	candidates := make([]domain.Comment, 0, len(rec.AdditionalComments))
	for _, extra := range rec.AdditionalComments {
		candidates = append(candidates, extra.Comment)
	}
	for _, c := range candidates {
		if findingSemantics(c) != "" {
			return false
		}
	}
	return len(resolveReviewLocations(ctx, prInfo, worktree, candidates).Unresolved) == 0
}

// reconcileFindingsWithStatus runs a focused second Crush pass that re-verifies
// each finding from the previous bot review against the current code, then merges
// still-present findings the fresh review missed back into the output. It runs
// strictly AFTER the unbiased fresh review in a separate isolated session, so
// prior findings cannot bias discovery.
func (r *ReviewUsecase) reconcileFindingsWithStatus(ctx context.Context, j *domain.Review, worktree string, prInfo *github.PRInfo, prev *github.PreviousReview, rc domain.RepoConfig, review *domain.Output, freshFindings []domain.Comment, delta string, observation *queue.ReviewAttempt, coverageOut ...**reconciliationCoverage) bool {
	if prev == nil || len(prev.Findings) == 0 {
		return true
	}

	markUnclear := func() {
		for _, f := range prev.Findings {
			review.PriorFindings = append(review.PriorFindings, domain.PriorFindingStatus{Path: f.Path, Line: f.Line, Side: f.Side, Status: "unclear"})
		}
	}

	freshForPrompt := *review
	freshForPrompt.Comments = append([]domain.Comment(nil), freshFindings...)
	prompt, err := r.renderReconcilePrompt(j, prInfo, prev, &freshForPrompt, delta)
	if err != nil {
		slog.Warn("reconcile prompt render failed", "job", j.JobKey, "error", err)
		markUnclear()
		return false
	}

	// Phase 2 telemetry is token accounting only: ModelMS/Tries/ModelTriesMS
	// belong to the fresh pass so calibration (Effort / ModelMS) measures
	// discovery, while RecheckMS already tracks phase 2 wall time.
	recheckObs := &queue.ReviewAttempt{}
	out, _, _, err := r.runReviewCrush(ctx, j, worktree, prompt, "reconcile", validateReconcileOutput, prInfo, recheckObs)
	observation.InputTokens += recheckObs.InputTokens
	observation.OutputTokens += recheckObs.OutputTokens
	observation.ToolCalls += recheckObs.ToolCalls
	observation.CachedTokens += recheckObs.CachedTokens
	observation.UsageReports += recheckObs.UsageReports
	if err != nil {
		if ctx.Err() == context.Canceled {
			return false
		}
		slog.Warn("reconcile pass failed", "job", j.JobKey, "error", err)
		markUnclear()
		return false
	}

	rec, err := parseReconcileOutput(out)
	if err != nil {
		slog.Warn("reconcile output parse failed", "job", j.JobKey, "error", err)
		markUnclear()
		return false
	}

	// An empty object or missing prior_findings_status is not verification:
	// with real findings to re-check, the reconcile pass must account for
	// every one of them or the reconciliation degrades instead of silently
	// treating silence as completed work.
	if len(rec.PriorFindings) == 0 {
		slog.Warn("reconcile output omitted all prior findings", "job", j.JobKey)
		markUnclear()
		return false
	}
	// Validate phase 2's candidate comments BEFORE merging: schema and
	// location checks identical to phase 1. A failure degrades the whole
	// reconciliation — silently dropping a malformed extra could lose a
	// still-present blocker, so the failure is explicit and fail-closed
	// instead of invisible.
	if !validReconcileExtras(ctx, prInfo, worktree, rec) {
		slog.Warn("reconcile additional comments failed validation", "job", j.JobKey)
		markUnclear()
		return false
	}

	coverage := mergeRecheckWithFiles(prev, review, rec, prInfo.Files)
	if len(coverageOut) > 0 && coverageOut[0] != nil {
		*coverageOut[0] = coverage
	}
	return true
}

// reconcileOutput is the parsed result of the reconcile pass.
type reconcileOutput struct {
	PriorFindings      []domain.PriorFindingStatus `json:"prior_findings_status"`
	AdditionalComments []recheckedComment          `json:"additional_comments"`
}

func parseReconcileOutput(out string) (*reconcileOutput, error) {
	body, err := reviewJSON(out)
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

func (r *ReviewUsecase) renderReconcilePrompt(j *domain.Review, prInfo *github.PRInfo, prev *github.PreviousReview, review *domain.Output, delta string) (string, error) {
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
		"BaseSHA":       effectiveBaseSHA(prInfo, j),
		"Delta":         delta,
		"FreshComments": review.Comments,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
