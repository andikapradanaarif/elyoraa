package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

const ackFallbackBody = "👀 Review request received. I'll post the result here when it's ready."

// acknowledgeMention immediately acknowledges an accepted explicit human
// mention after durable queue admission. Never requires a model call, never
// fails the job if GitHub reactions fail, and avoids duplicate comments on
// webhook redelivery.
func (u *WebhookUsecase) acknowledgeMention(ctx context.Context, j *domain.Review) {
	if j == nil || j.TriggerKind == "" || u.cfg.MentionAckMode == "disabled" {
		return
	}
	if u.gh == nil {
		return
	}
	start := time.Now()
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(u.cfg.CommentTimeout, 5*time.Second))
	defer cancel()

	// Record check ack cleanly if configured.
	if u.cfg.MentionAckMode == "reaction" {
		reactionID, err := u.gh.AddReaction(ackCtx, j.InstallationID, j.Owner, j.Repo, j.TriggerKind, j.TriggerID, j.PRNumber, "eyes")
		if err == nil {
			j.AckState = "reaction"
			j.AckReactionID = reactionID
			j.AckAt = time.Now()
			if u.metrics != nil {
				u.metrics.IncMentionAck("reaction")
				u.metrics.RecordMentionAckDuration(time.Since(start))
			}
			return
		}
		if u.metrics != nil {
			method := "reaction"
			if errors.Is(err, github.ErrReactionUnsupported) {
				method = "unavailable"
			}
			u.metrics.IncMentionAckFailure(method)
		}
		slog.Warn("mention reaction failed, falling back to comment ack",
			"job", j.JobKey, "trigger_kind", j.TriggerKind, "trigger_id", j.TriggerID, "error", err)
	}

	// Comment fallback (explicit mode=comment or reaction unavailable/failed).
	// Guarded by delivery-keyed deduper so redeliveries never post twice.
	dedupKey := fmt.Sprintf("ack:%s/%s#%d:%s", j.Owner, j.Repo, j.PRNumber, j.DeliveryID)
	if !u.feedback.allow(dedupKey, time.Now()) {
		return
	}
	// If PendingCommentID already holds the queued message, don't post a second one.
	if j.PendingCommentID != 0 {
		j.AckState = "comment"
		j.AckAt = time.Now()
		if u.metrics != nil {
			u.metrics.IncMentionAck("comment")
			u.metrics.RecordMentionAckDuration(time.Since(start))
		}
		return
	}
	body := ackFallbackBody + "\n\n" + inProgressMarker
	if j.DeliveryID != "" {
		body += "\n<!-- elyoraa-ack:" + fingerprint(j.DeliveryID)[:16] + " -->"
	}
	if j.TriggerKind == "pr_review_comment" && j.TriggerThreadRootID != 0 {
		// Inline acknowledgements cannot join the pending-comment lifecycle:
		// the final respond reply is a new threaded comment, so nothing would
		// ever edit or delete the acknowledgement. Posting it before durable
		// queue admission would leave a visible "I'll post the result here"
		// promise even when admission then fails. Defer it until admission
		// succeeds; workers never consume the reply's ID.
		j.AckState = "deferred"
		return
	}
	id, err := u.gh.PostFeedbackComment(ackCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, 0, body)
	if err != nil {
		j.AckState = "unavailable"
		if u.metrics != nil {
			u.metrics.IncMentionAck("unavailable")
			u.metrics.IncMentionAckFailure("comment")
		}
		slog.Warn("mention fallback comment failed", "job", j.JobKey, "error", err)
		return
	}
	j.AckState = "comment"
	j.AckAt = time.Now()
	j.PendingCommentID = id
	if u.metrics != nil {
		u.metrics.IncMentionAck("comment")
		u.metrics.RecordMentionAckDuration(time.Since(start))
	}
}

// postDeferredInlineAck publishes the inline acknowledgement once durable
// queue admission has succeeded — never on a queue-full drop, where the
// queue-full feedback is the single source of truth.
func (u *WebhookUsecase) postDeferredInlineAck(ctx context.Context, j *domain.Review) {
	if j == nil || j.AckState != "deferred" || u.gh == nil {
		return
	}
	start := time.Now()
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(u.cfg.CommentTimeout, 5*time.Second))
	defer cancel()
	body := ackFallbackBody + "\n\n" + inProgressMarker
	if j.DeliveryID != "" {
		body += "\n<!-- elyoraa-ack:" + fingerprint(j.DeliveryID)[:16] + " -->"
	}
	if _, err := u.gh.PostFeedbackComment(ackCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, j.TriggerThreadRootID, body); err != nil {
		j.AckState = "unavailable"
		if u.metrics != nil {
			u.metrics.IncMentionAck("unavailable")
			u.metrics.IncMentionAckFailure("comment")
		}
		slog.Warn("deferred inline ack failed", "job", j.JobKey, "error", err)
		return
	}
	j.AckState = "comment"
	j.AckAt = time.Now()
	if u.metrics != nil {
		u.metrics.IncMentionAck("comment")
		u.metrics.RecordMentionAckDuration(time.Since(start))
	}
}

// syncJobRuntimeFields copies acknowledgement and status-write identifiers
// into the dedup claim after the enqueue-time GitHub writes. TryStart returns
// an independent job copy, so this locked update is what makes the fields
// visible to supersession and (in Postgres mode) persistent for other replicas.
func syncJobRuntimeFields(d dedup.Interface, job *domain.Review) {
	if d == nil || job == nil {
		return
	}
	d.UpdateJob(job.JobKey, func(slot *domain.Review) {
		if slot.DeliveryID != "" && job.DeliveryID != "" && slot.DeliveryID != job.DeliveryID {
			return
		}
		slot.PendingCommentID = job.PendingCommentID
		slot.CheckRunID = job.CheckRunID
		slot.CheckRunURL = job.CheckRunURL
		slot.AckReactionID = job.AckReactionID
		slot.AckState = job.AckState
		slot.AckAt = job.AckAt
	})
}

// rollbackUnqueuedJob undoes best-effort enqueue-time visibility writes when
// durable queue admission fails. It never treats cleanup failures as job
// failures; the user-facing queue-full state is the important final state.
func rollbackUnqueuedJob(gh *github.Client, cfg *config.Config, job *domain.Review) {
	if gh == nil || job == nil {
		return
	}
	gh.UpdateCheck(*job, "cancelled", queueFullBody)
	if job.AckReactionID > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), min(cfg.CommentTimeout, 5*time.Second))
		if err := gh.RemoveReaction(ctx, job.InstallationID, job.Owner, job.Repo, job.TriggerKind, job.TriggerID, job.PRNumber, job.AckReactionID); err != nil {
			slog.Warn("failed to roll back mention ack reaction", "job", job.JobKey, "error", err)
		}
		cancel()
	}
	if job.PendingCommentID != 0 {
		editCtx, cancel := context.WithTimeout(context.Background(), cfg.CommentTimeout)
		_ = gh.EditComment(editCtx, job.InstallationID, job.Owner, job.Repo, job.PendingCommentID, queueFullBody)
		cancel()
	}
}

// emitMentionFeedback posts bounded, deduplicated operational feedback for
// actionable human-triggered outcomes (duplicate, rate limit, daily cap,
// draft, closed, queue full, unauthorized, infra error). Never invokes an LLM.
func (u *WebhookUsecase) emitMentionFeedback(ctx context.Context, j domain.Review, outcome, body string) {
	if u.metrics != nil {
		u.metrics.IncMentionOutcome(outcome)
	}
	if j.TriggerKind == "" || u.gh == nil || body == "" {
		return
	}
	// Never post duplicate feedback for the same PR+outcome inside the window.
	key := fmt.Sprintf("fb:%s/%s#%d:%s:%s:%s", j.Owner, j.Repo, j.PRNumber, outcome, j.HeadSHA, strings.ToLower(j.TriggerAuthor))
	if !u.feedback.allow(key, time.Now()) {
		return
	}
	fbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(u.cfg.CommentTimeout, 5*time.Second))
	defer cancel()
	replyTo := j.TriggerThreadRootID
	if j.TriggerKind != "pr_review_comment" {
		replyTo = 0
	}
	if _, err := u.gh.PostFeedbackComment(fbCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, replyTo, body+"\n\n"+inProgressMarker); err != nil {
		slog.Warn("mention feedback comment failed", "repo", j.Owner+"/"+j.Repo, "pr", j.PRNumber, "outcome", outcome, "error", err)
	}
}

func duplicateFeedbackBody(headSHA, checkURL string) string {
	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	msg := "👀 I'm already reviewing this revision"
	if short != "" {
		msg = fmt.Sprintf("👀 I'm already reviewing commit `%s`", short)
	}
	msg += ". You don't need to request another review."
	if checkURL != "" {
		msg += fmt.Sprintf(" Track progress in the [Check Run](%s).", checkURL)
	}
	return msg
}

func rateLimitFeedbackBody(retryAfter time.Duration) string {
	if retryAfter > 0 {
		mins := max(1, int((retryAfter+time.Minute-1)/time.Minute))
		return fmt.Sprintf("I received your request, but the mention limit has been reached. Please try again in approximately %d minute(s).", mins)
	}
	return "I received your request, but the mention limit has been reached. Please try again shortly."
}

func dailyCapFeedbackBody(now time.Time) string {
	reset := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	return fmt.Sprintf("This repository has reached its daily review limit. Please try again after %s UTC.", reset.Format("2006-01-02 15:04"))
}

// clearAckReaction removes only the bot's own 👀 reaction when a job finishes
// so 👀 consistently denotes active/queued work. Never removes others' reactions
// and never fails the job.
func (r *ReviewUsecase) clearAckReaction(j domain.Review) {
	if j.AckReactionID <= 0 || r.gh == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.gh.RemoveReaction(ctx, j.InstallationID, j.Owner, j.Repo, j.TriggerKind, j.TriggerID, j.PRNumber, j.AckReactionID); err != nil {
		slog.Warn("failed to remove bot ack reaction", "job", j.JobKey, "error", err)
	}
}

// checkController serializes GitHub Check Run updates and guarantees a late
// progress write can never overwrite a completed/cancelled terminal state.
type checkController struct {
	gh       *github.Client
	metrics  *metrics.Registry
	job      domain.Review
	interval time.Duration

	mu       sync.Mutex
	terminal bool
	lastSent time.Time
	lastDone int
}

func newCheckController(gh *github.Client, m *metrics.Registry, job domain.Review, interval time.Duration) *checkController {
	return &checkController{gh: gh, metrics: m, job: job, interval: interval}
}

func (c *checkController) setJob(job domain.Review) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.job = job
	c.mu.Unlock()
}

func (c *checkController) start(summary string) {
	c.startWithContext(context.Background(), summary)
}

func (c *checkController) startWithContext(parent context.Context, summary string) {
	if c == nil || c.gh == nil {
		return
	}
	c.mu.Lock()
	if c.terminal || c.job.CheckRunID == 0 {
		c.mu.Unlock()
		return
	}
	job := c.job
	c.lastSent = time.Now()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	// Keep the controller locked across the write itself. Releasing before the
	// HTTP PATCH would let a terminal update finish first and then be overwritten
	// by this older in-progress request.
	err := c.gh.UpdateCheckWithSummary(ctx, job, "", summary)
	c.mu.Unlock()
	cancel()
	if c.metrics != nil {
		c.metrics.IncCheckUpdate("in_progress")
		if err != nil {
			c.metrics.IncCheckUpdateFailure("in_progress")
		}
	}
}

// progress posts coalesced evidence-delivery milestones without sending an
// API request per MCP tool call.
func (c *checkController) progress(done, total int, elapsed time.Duration) {
	if c == nil || c.gh == nil || c.interval <= 0 || total <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if c.terminal || c.job.CheckRunID == 0 || (now.Sub(c.lastSent) < c.interval && done < total) || (done == c.lastDone && now.Sub(c.lastSent) < c.interval*2) {
		c.mu.Unlock()
		return
	}
	job := c.job
	c.lastSent = now
	c.lastDone = done

	summary := fmt.Sprintf("Review in progress.\nEvidence delivered for %d of %d files.\nElapsed time: %d minute(s).",
		done, total, max(0, int(elapsed.Minutes())))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	// Serialize the PATCH with finish: terminal state is a latch, not merely a
	// boolean checked before an already in-flight write lands.
	err := c.gh.UpdateCheckWithSummary(ctx, job, "", summary)
	c.mu.Unlock()
	cancel()
	if c.metrics != nil {
		c.metrics.IncCheckUpdate("in_progress")
		if err != nil {
			c.metrics.IncCheckUpdateFailure("in_progress")
		}
	}
}

func (c *checkController) finish(conclusion, summary string) {
	if c == nil || c.gh == nil {
		return
	}
	c.mu.Lock()
	if c.terminal || c.job.CheckRunID == 0 {
		c.mu.Unlock()
		return
	}
	job := c.job
	c.terminal = true

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := c.gh.UpdateCheckWithSummary(ctx, job, conclusion, summary)
	c.mu.Unlock()
	cancel()
	if c.metrics != nil {
		c.metrics.IncCheckUpdate(conclusion)
		if err != nil {
			c.metrics.IncCheckUpdateFailure(conclusion)
		}
	}
}

func formatRunningCheckSummary(headSHA string, reviewableFiles, budgetMin int) string {
	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	msg := "Review in progress."
	if short != "" {
		msg = fmt.Sprintf("Reviewing commit `%s`.", short)
	}
	if reviewableFiles >= 0 {
		msg += fmt.Sprintf("\nReviewable files: %d.", reviewableFiles)
	}
	if budgetMin > 0 {
		msg += fmt.Sprintf("\nReview budget: %d minutes.", budgetMin)
	}
	return msg
}

// buildPublicationMarker produces a stable hidden marker for idempotent
// reconciliation when a CreateReview network write ends with an uncertain outcome.
func buildPublicationMarker(repo string, pr int, headSHA, deliveryID string) string {
	return "<!-- elyoraa-pub:" + fingerprint(strings.ToLower(repo), fmt.Sprintf("%d", pr), headSHA, deliveryID)[:20] + " -->"
}
