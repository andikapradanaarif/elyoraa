package usecase

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
	go_github "github.com/google/go-github/v88/github"
)

// ErrQueueFull is returned when the queue is at capacity.
var ErrQueueFull = errors.New("queue full")

// ErrDuplicate is returned when the same review is already in flight.
var ErrDuplicate = errors.New("duplicate review in flight")

// ErrRateLimited is returned when an author exceeds the mention rate limit.
var ErrRateLimited = errors.New("mention rate limited")

// ErrCapped is returned when the repo exceeds the daily job cap.
var ErrCapped = errors.New("daily job cap reached")

// ErrNotForUs is returned when the webhook is not an event the bot handles.
var ErrNotForUs = errors.New("event not handled")

// ErrUnauthorized is returned when a mention tries to dispatch work without
// collaborator/author authority. It is an intake rejection, not a server error.
var ErrUnauthorized = errors.New("mention is not authorized to dispatch work")

type contextKey string

const (
	eventTypeKey  contextKey = "event_type"
	deliveryIDKey contextKey = "delivery_id"
)

// WithEventType returns a context carrying the GitHub webhook event type.
func WithEventType(ctx context.Context, eventType string) context.Context {
	return context.WithValue(ctx, eventTypeKey, eventType)
}

// WithDeliveryID returns a context carrying the GitHub webhook delivery ID.
func WithDeliveryID(ctx context.Context, deliveryID string) context.Context {
	return context.WithValue(ctx, deliveryIDKey, deliveryID)
}

// getPRFunc fetches per-file PR data for the size gate — github.Client.GetPR
// in production, a stub in tests.
type getPRFunc func(ctx context.Context, installationID int64, owner, repo string, number, maxPatchBytes, maxFiles int) (*github.PRInfo, error)

// WebhookUsecase validates and routes incoming GitHub webhooks.
type WebhookUsecase struct {
	cfg        *config.Config
	gh         *github.Client
	getPRStats getPRFunc
	d          dedup.Interface
	q          *queue.Queue
	store      repository.WebhookStore
	limiter    *rateLimiter
	feedback   *feedbackDeduper
	cache      *cache.Cache
	projects   *repository.ProjectStore
	metrics    *metrics.Registry
	policyMu   sync.Mutex
	policyTTL  map[string]remotePolicyCacheEntry
	// afterPendingPost, when set, runs between the pending-comment write
	// and the mid-admission cancellation check. It exists so tests can
	// land a CancelPR inside that microscopic window deterministically.
	afterPendingPost func()
}

// NewWebhookUsecase creates a WebhookUsecase.
func NewWebhookUsecase(cfg *config.Config, client *github.Client, d dedup.Interface, q *queue.Queue, store repository.WebhookStore, c *cache.Cache, m *metrics.Registry) *WebhookUsecase {
	return &WebhookUsecase{
		cfg:        cfg,
		gh:         client,
		getPRStats: client.GetPR,
		d:          d,
		q:          q,
		store:      store,
		limiter:    newRateLimiter(cfg.MentionRateLimit, cfg.MentionRateWindow),
		feedback:   newFeedbackDeduper(5*time.Minute, 2000),
		cache:      c,
		metrics:    m,
		policyTTL:  map[string]remotePolicyCacheEntry{},
	}
}

// SetProjectStore installs the optional DB-backed project registry. Nil keeps
// disk/REGISTERED_REPOS eligibility behavior unchanged.
func (u *WebhookUsecase) SetProjectStore(projects *repository.ProjectStore) {
	u.projects = projects
}

// Handle validates a webhook, records the event, and submits a review job to the queue.
// The GitHub event type and delivery ID are read from the supplied context (see WithEventType / WithDeliveryID).
func (u *WebhookUsecase) Handle(ctx context.Context, body []byte, signature string) (domain.Review, error) {
	deliveryID := u.deliveryID(ctx)

	if err := u.gh.VerifyWebhookSignature(body, signature, u.cfg.GitHubWebhookSecret); err != nil {
		return domain.Review{}, fmt.Errorf("signature: %w", err)
	}

	// The signature is verified — the webhook is authentic work and the
	// HTTP request lifecycle must no longer decide whether it survives.
	// GitHub closes its socket after its own timeout, and a request-scoped
	// context would silently lose a mention mid-GetPR. WithoutCancel keeps
	// the request values (delivery ID, event type) while dropping only the
	// cancellation; the timeout keeps a wedged downstream call bounded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(2*u.cfg.CommentTimeout, 60*time.Second))
	defer cancel()

	eventType, _ := ctx.Value(eventTypeKey).(string)

	// Ping and the global pause are authenticated webhook handling too: an
	// unsigned or wrongly-signed request must never learn which mode the
	// server is in, much less be acknowledged as a valid ping.
	if eventType == "ping" {
		slog.Info("webhook ping received", "delivery", deliveryID)
		return domain.Review{}, nil
	}
	if u.cfg.Paused {
		slog.Info("webhook dropped: paused", "event", eventType, "delivery", deliveryID)
		return domain.Review{}, nil
	}

	switch eventType {
	case "pull_request":
		return u.handlePullRequest(ctx, deliveryID, body)
	case "issue_comment":
		return u.handleIssueComment(ctx, deliveryID, body)
	case "pull_request_review":
		return u.handlePullRequestReview(ctx, deliveryID, body)
	case "pull_request_review_comment":
		return u.handlePullRequestReviewComment(ctx, deliveryID, body)
	case "issues":
		return u.handleIssues(ctx, deliveryID, body)
	default:
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID,
			EventType:  eventType,
			Status:     "ignored",
			ReceivedAt: time.Now(),
		})
		return domain.Review{}, ErrNotForUs
	}
}

func (u *WebhookUsecase) handlePullRequest(ctx context.Context, deliveryID string, body []byte) (domain.Review, error) {
	event, err := go_github.ParseWebHook("pull_request", body)
	if err != nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID,
			EventType:  "pull_request",
			Status:     "failed",
			Error:      fmt.Sprintf("parse: %v", err),
			ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("parse: %w", err)
	}

	prEvent, ok := event.(*go_github.PullRequestEvent)
	if !ok {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID,
			EventType:  "pull_request",
			Status:     "ignored",
			ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	action := prEvent.GetAction()
	// Only review when a PR is opened, reopened, or marked ready for review.
	// synchronize (new pushes) never enqueues — but it DOES obsolete every
	// in-flight review of the pre-push head: those tokens burn for a verdict
	// nobody can use anymore. Cancel them; mentions stay untouched.
	if action == "synchronize" {
		pr := prEvent.GetPullRequest()
		// Cancel only the exact pre-push head: events can arrive out of
		// order, and a late synchronize for commit B must never kill the
		// in-flight review of newer commit C. An empty before or a
		// before == after event carries no cancellation information.
		beforeSHA, headSHA := prEvent.GetBefore(), pr.GetHead().GetSHA()
		if beforeSHA != "" && beforeSHA != headSHA {
			if repo := prEvent.GetRepo(); repo != nil {
				if ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2); len(ownerRepo) == 2 {
					syncOwner, syncRepo := u.intakeSlug(ownerRepo[0], ownerRepo[1])
					if rc, err := u.intakePolicy(ctx, prEvent.GetInstallation().GetID(), syncOwner, syncRepo); err == nil {
						dropReason, dropErr := u.repoDropReason(ctx, syncOwner, syncRepo, rc, true)
						if dropErr == nil && dropReason == "" {
							for _, commentID := range u.d.CancelPR(ctx, syncOwner, syncRepo, pr.GetNumber(), beforeSHA) {
								if commentID == 0 {
									continue
								}
								// No replacement job takes over the cancelled
								// review's pending comment — edit it here or the
								// "in progress" note stays on the PR forever.
								editCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), u.cfg.CommentTimeout)
								_ = u.gh.EditComment(editCtx, prEvent.GetInstallation().GetID(), syncOwner, syncRepo, commentID,
									"Review skipped because new commits were pushed. Re-mention me to review the current version.")
								cancel()
							}
						}
					}
				}
			}
		}
		_ = u.store.Record(ctx, u.prWebhookEvent(deliveryID, prEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}
	if action != "opened" && action != "reopened" && action != "ready_for_review" {
		_ = u.store.Record(ctx, u.prWebhookEvent(deliveryID, prEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	pr := prEvent.GetPullRequest()

	repo := prEvent.GetRepo()
	if repo == nil || repo.GetFullName() == "" {
		_ = u.store.Record(ctx, u.prWebhookEvent(deliveryID, prEvent, body, "failed", "missing repository"))
		return domain.Review{}, fmt.Errorf("missing repository")
	}

	ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2)
	if len(ownerRepo) != 2 {
		_ = u.store.Record(ctx, u.prWebhookEvent(deliveryID, prEvent, body, "failed", "invalid repository"))
		return domain.Review{}, fmt.Errorf("invalid repository")
	}
	owner, repoName := u.intakeSlug(ownerRepo[0], ownerRepo[1])
	rc, err := u.intakePolicy(ctx, prEvent.GetInstallation().GetID(), owner, repoName)
	if err != nil {
		return domain.Review{}, err
	}

	review := domain.Review{
		DeliveryID:        deliveryID,
		Owner:             owner,
		Repo:              repoName,
		PRNumber:          pr.GetNumber(),
		HeadSHA:           pr.GetHead().GetSHA(),
		OpeningRevision:   action == "opened",
		BaseSHA:           pr.GetBase().GetSHA(),
		InstallationID:    prEvent.GetInstallation().GetID(),
		Author:            pr.GetUser().GetLogin(),
		Title:             pr.GetTitle(),
		Body:              pr.GetBody(),
		PRLabels:          labelNames(pr.Labels),
		WebhookReceivedAt: time.Now(),
		EnqueuedAt:        time.Now(),
	}

	// Drafts are skipped, but the skip is told apart from a silent drop: the
	// notice only posts for repos we actually serve, so an unregistered or
	// disabled repo never promises a review that can't happen.
	if pr.GetDraft() {
		_ = u.store.Record(ctx, u.prWebhookEvent(deliveryID, prEvent, body, "ignored", ""))
		if dropReason, dropErr := u.repoDropReason(ctx, owner, repoName, rc, true); dropErr == nil && dropReason == "" {
			u.postAutoSkipNotice(review, "This PR is a draft — skipping automated review. I'll pick it up when it's marked ready for review.")
		}
		return domain.Review{}, nil
	}

	// The pull_request payload already carries the size counters — the gate
	// is free until the raw count nominates oversize, which pays one GetPR
	// to exclude generated files before the job is typed.
	u.applySizeGate(ctx, &review, rc, nil, sizeStats{
		additions:    pr.GetAdditions(),
		deletions:    pr.GetDeletions(),
		changedFiles: pr.GetChangedFiles(),
	})

	return u.enqueueReview(ctx, review, u.prWebhookEvent(deliveryID, prEvent, body, "received", ""), rc)
}

// labelNames flattens the webhook payload's label objects to names.
func labelNames(labels []*go_github.Label) []string {
	if len(labels) == 0 {
		return nil
	}
	names := make([]string, 0, len(labels))
	for _, l := range labels {
		if n := l.GetName(); n != "" {
			names = append(names, n)
		}
	}
	return names
}

func (u *WebhookUsecase) handleIssueComment(ctx context.Context, deliveryID string, body []byte) (domain.Review, error) {
	event, err := go_github.ParseWebHook("issue_comment", body)
	if err != nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID,
			EventType:  "issue_comment",
			Status:     "failed",
			Error:      fmt.Sprintf("parse: %v", err),
			ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("parse: %w", err)
	}

	cmEvent, ok := event.(*go_github.IssueCommentEvent)
	if !ok {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID,
			EventType:  "issue_comment",
			Status:     "ignored",
			ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	action := cmEvent.GetAction()
	if action != "created" && action != "edited" {
		slog.Info("issue_comment ignored", "action", action, "delivery", deliveryID)
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	issue := cmEvent.GetIssue()
	if issue == nil {
		slog.Info("issue_comment ignored: no issue", "delivery", deliveryID)
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	comment := cmEvent.GetComment()
	if comment == nil {
		slog.Info("issue_comment ignored: no comment", "delivery", deliveryID)
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	// Ignore comments from bots (including ourselves) to prevent feedback loops.
	commentAuthor := strings.ToLower(comment.GetUser().GetLogin())
	if strings.HasSuffix(commentAuthor, "[bot]") || strings.Contains(commentAuthor, "github-actions") {
		slog.Info("issue_comment ignored: bot author", "delivery", deliveryID, "author", commentAuthor)
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	if !u.isBotMentioned(comment.GetBody()) {
		slog.Info("issue_comment ignored: bot not mentioned", "delivery", deliveryID, "handle", u.cfg.BotHandle)
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
		return domain.Review{}, nil
	}

	slog.Info("issue_comment: bot mentioned", "delivery", deliveryID, "is_pr", issue.IsPullRequest(), "issue_number", issue.GetNumber())

	repo := cmEvent.GetRepo()
	if repo == nil || repo.GetFullName() == "" {
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "failed", "missing repository"))
		return domain.Review{}, fmt.Errorf("missing repository")
	}

	ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2)
	if len(ownerRepo) != 2 {
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "failed", "invalid repository"))
		return domain.Review{}, fmt.Errorf("invalid repository")
	}
	owner, repoName := u.intakeSlug(ownerRepo[0], ownerRepo[1])

	issueNumber := issue.GetNumber()
	instID := cmEvent.GetInstallation().GetID()
	rc, err := u.intakePolicy(ctx, instID, owner, repoName)
	if err != nil {
		return domain.Review{}, err
	}
	labels := labelNames(issue.Labels)

	reason, dropErr := u.repoDropReason(ctx, owner, repoName, rc, issue.IsPullRequest())
	if dropErr != nil {
		return domain.Review{}, dropErr
	}
	if reason != "" {
		_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "dropped", reason))
		return domain.Review{}, nil
	}
	// If the comment is on a PR, trigger a rereview.
	if issue.IsPullRequest() {
		prCtx, cancel := context.WithTimeout(ctx, u.cfg.CommentTimeout)
		prInfo, err := u.gh.GetPR(prCtx, instID, owner, repoName, issueNumber, 0, manifestLimit(u.cfg.MaxChangedFiles))
		cancel()
		if err != nil {
			_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "failed", fmt.Sprintf("get pr: %v", err)))
			return domain.Review{}, fmt.Errorf("get pr: %w", err)
		}

		if prInfo.IsDraft {
			_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
			u.emitMentionFeedback(ctx, domain.Review{
				Owner: owner, Repo: repoName, PRNumber: issueNumber, InstallationID: instID,
				HeadSHA: prInfo.HeadSHA, TriggerKind: "issue_comment", TriggerID: comment.GetID(),
			}, "draft", "This PR is still a draft. Mark it ready for review and mention me again.")
			return domain.Review{}, nil
		}
		if prInfo.Closed || prInfo.Merged {
			_ = u.store.Record(ctx, u.commentWebhookEvent(deliveryID, cmEvent, body, "ignored", ""))
			u.emitMentionFeedback(ctx, domain.Review{
				Owner: owner, Repo: repoName, PRNumber: issueNumber, InstallationID: instID,
				HeadSHA: prInfo.HeadSHA, TriggerKind: "issue_comment", TriggerID: comment.GetID(),
			}, "closed", "This PR is already closed, so I haven't started a new review.")
			return domain.Review{}, nil
		}

		review := domain.Review{
			DeliveryID:         deliveryID,
			Owner:              owner,
			Repo:               repoName,
			PRNumber:           issueNumber,
			HeadSHA:            prInfo.HeadSHA,
			BaseSHA:            prInfo.BaseSHA,
			InstallationID:     instID,
			Author:             prInfo.Author,
			Title:              prInfo.Title,
			Body:               prInfo.Body,
			TriggerKind:        "issue_comment",
			TriggerID:          comment.GetID(),
			TriggerComment:     comment.GetBody(),
			TriggerAuthor:      comment.GetUser().GetLogin(),
			TriggerAssociation: comment.GetAuthorAssociation(),
			TriggerCreatedAt:   comment.GetCreatedAt().Time,
			TriggerEditedAt:    comment.GetUpdatedAt().Time,
			Origin:             domain.OriginMentionKeyword,
			PRLabels:           labels,
			WebhookReceivedAt:  time.Now(),
			EnqueuedAt:         time.Now(),
		}
		if mentionRouterFor(u.cfg, rc) == "agent" && mentionCommand(comment.GetBody(), u.cfg.BotHandle, u.cfg.MentionBareCommands) == "" {
			review.Type = "respond"
			review.JobKey = dedup.RespondKey(owner, repoName, issueNumber, comment.GetID())
		}

		// The fetch above already produced per-file stats — the gate is exact.
		u.applySizeGate(ctx, &review, rc, prInfo, sizeStats{})

		return u.enqueueReview(ctx, review, u.commentWebhookEvent(deliveryID, cmEvent, body, "received", ""), rc)
	}

	// Non-PR issue: trigger issue analysis (or the respond agent).
	review := domain.Review{
		DeliveryID:         deliveryID,
		Owner:              owner,
		Repo:               repoName,
		PRNumber:           issueNumber,
		InstallationID:     instID,
		Author:             issue.GetUser().GetLogin(),
		Title:              issue.GetTitle(),
		Body:               issue.GetBody(),
		Type:               "issue",
		TriggerKind:        "issue_comment",
		TriggerID:          comment.GetID(),
		TriggerComment:     comment.GetBody(),
		TriggerAuthor:      comment.GetUser().GetLogin(),
		TriggerAssociation: comment.GetAuthorAssociation(),
		TriggerCreatedAt:   comment.GetCreatedAt().Time,
		TriggerEditedAt:    comment.GetUpdatedAt().Time,
		Origin:             domain.OriginMentionKeyword,
		PRLabels:           labels,
		WebhookReceivedAt:  time.Now(),
		EnqueuedAt:         time.Now(),
	}
	if mentionRouterFor(u.cfg, rc) == "agent" {
		review.Type = "respond"
		review.JobKey = dedup.RespondKey(owner, repoName, issueNumber, comment.GetID())
	}

	return u.enqueueReview(ctx, review, u.commentWebhookEvent(deliveryID, cmEvent, body, "received", ""), rc)
}

// isDismissMention matches "@bot /dismiss" (optionally followed by a short
// rationale) consistently with github.Client.GetPreviousReview.
func isDismissMention(body, botHandle string) bool {
	handle := strings.ToLower(strings.TrimPrefix(botHandle, "@"))
	if handle == "" {
		return false
	}
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(stripNonActionableMarkdown(body))))
	return len(fields) >= 2 && fields[0] == "@"+handle && fields[1] == "/dismiss"
}

// isBotMentioned reports whether a comment body mentions the bot handle.
// Explicit @handle mentions always use strict boundaries; optional bare-handle
// commands require MENTION_BARE_COMMANDS=true.
func (u *WebhookUsecase) isBotMentioned(body string) bool {
	return detectMention(body, u.cfg.BotHandle, u.cfg.MentionBareCommands)
}

// mentionCommand parses exact slash commands that bypass both the keyword
// router and the respond agent. The command token must be the first token
// after the bot mention (whitespace or punctuation such as "@bot: /accept"
// is fine), or — when bare commands are explicitly enabled — the first token
// of an actionable line. Prose before the slash token never counts, so a
// negation or an example like "explain the /review handler" cannot fire work.
func mentionCommand(body, botHandle string, allowBare bool) string {
	handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(botHandle), "@"))
	if handle == "" {
		return ""
	}
	for line := range strings.SplitSeq(stripNonActionableMarkdown(body), "\n") {
		lower := strings.ToLower(strings.TrimSpace(line))
		if cmd := commandAfterMention(lower, "@"+handle, false); cmd != "" {
			return cmd
		}
		if allowBare {
			// Bare-command mode accepts either an exact slash command opening
			// its own line (for example `@bot` on one line, `/review` on the
			// next) or the historical bare-handle form (`elyoraa /review`).
			if cmd := slashCommandToken(lower); cmd != "" {
				return cmd
			}
			if strings.HasPrefix(lower, handle) {
				if cmd := commandAfterMention(lower, handle, true); cmd != "" {
					return cmd
				}
			}
		}
	}
	return ""
}

func slashCommandToken(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	switch fields[0] {
	case "/review", "/rereview":
		return "review"
	case "/split":
		return "split"
	case "/accept":
		return "accept"
	}
	return ""
}

// commandAfterMention finds a mention with strict token boundaries and
// parses a slash command only when it is the first token after that mention.
// atLineStart additionally requires the mention itself to open the line;
// it is used for the opt-in bare-handle form.
func commandAfterMention(line, mention string, atLineStart bool) string {
	offset := 0
	for {
		idx := strings.Index(line[offset:], mention)
		if idx < 0 {
			return ""
		}
		pos := offset + idx
		end := pos + len(mention)
		offset = pos + 1
		if atLineStart && pos != 0 {
			continue
		}
		if !mentionBoundaries(line, pos, end) {
			continue
		}
		rest := strings.TrimLeft(line[end:], " 	")
		rest = strings.TrimLeft(rest, ",:;.!?")
		rest = strings.TrimLeft(rest, " 	")
		if cmd := slashCommandToken(rest); cmd != "" {
			return cmd
		}
	}
}

func mentionBoundaries(text string, pos, end int) bool {
	if pos > 0 {
		switch text[pos-1] {
		case ' ', '	', '(', '[', ',', ';':
		default:
			return false
		}
	}
	if end < len(text) {
		switch text[end] {
		case ' ', '	', ')', ']', ',', '!', '?', ':', ';':
		case '.':
			if end+1 < len(text) {
				after := text[end+1]
				if (after >= 'a' && after <= 'z') || (after >= '0' && after <= '9') {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// mayCreateIssues reports whether the trigger's author_association permits
// issue-creating actions. Anything outside collaborator-level trust fails
// closed — on a public repo a stranger's "create the issues" must not conjure
// issues.
func mayCreateIssues(association string) bool {
	switch strings.ToUpper(association) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// mayDispatchReports whether the trigger may request work: repository
// collaborators, or the PR/issue author asking about their own change.
func mayDispatch(j *domain.Review) bool {
	if mayCreateIssues(j.TriggerAssociation) {
		return true
	}
	return j.TriggerAuthor != "" && j.Author != "" &&
		strings.EqualFold(j.TriggerAuthor, j.Author)
}

// priorBotReply reports whether a conversational bot job (issue analysis or
// respond) previously completed on this issue — the "proposal" for an issue
// thread is a breakdown inside that reply, so a completed conversational job
// is the existence check for `create_issues`. This blocks the zero-history
// case where a mention conjures issues the bot never proposed.
func priorBotReply(t queue.JobTracker, ctx context.Context, j *domain.Review) bool {
	if t == nil {
		return false
	}
	for _, rec := range queue.ThreadRecords(ctx, t, j.Owner, j.Repo, j.PRNumber) {
		if rec.Owner == j.Owner && rec.Repo == j.Repo && rec.PRNumber == j.PRNumber &&
			rec.Status == queue.JobStatusCompleted && (rec.JobKey != j.JobKey || j.IsIssue()) &&
			(j.DeliveryID == "" || rec.DeliveryID != j.DeliveryID) &&
			(rec.Type == "issue" || rec.Type == "respond") {
			return true
		}
	}
	return false
}

// sizeStats carries the PR size counters GitHub embeds in webhook event
// payloads — no API call needed.
type sizeStats struct {
	additions    int
	deletions    int
	changedFiles int
}

// applySizeGate converts an oversize review job into a split-proposal job (or
// a gate triage job when SIZE_GATE_MODE=agent) at enqueue time, so the verdict
// isn't delayed by queue wait. Intent is checked before measurement: explicit
// human commands are honored even when a fresh estimate no longer says the PR
// is too big — acceptance keywords ("create the issues") must work on a PR
// that re-measures under budget. An empty payload without prInfo falls back
// to one GetPR call; a fetch failure leaves the job as-is. Payload counters
// count generated files (bun.lock, *.pb.*), so an oversize nomination from
// counters is re-measured with per-file data before the job is typed.
func (u *WebhookUsecase) applySizeGate(ctx context.Context, r *domain.Review, rc domain.RepoConfig, prInfo *github.PRInfo, st sizeStats) {
	if r.IsIssue() {
		return
	}
	reason, dropErr := u.repoDropReason(ctx, r.Owner, r.Repo, rc, r.IsPR())
	if dropErr != nil || reason != "" {
		return
	}

	// The rate is calibrated from recently completed reviews so the budget
	// tracks real execution time; it falls back to config until then. A
	// repo-level lines_per_minute overrides the config fallback.
	lpm := linesPerMinuteFor(u.cfg, rc)
	if lpm <= 0 {
		lpm = 100
	}
	// The journal is optional evidence. Do not block webhook intake on a
	// slow history lookup or mutate the policy used by an in-flight review.
	if r.Owner != "" && r.Repo != "" {
		lookup, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		lpm = calibrationRate(lookup, u.q.Journal(), r.Owner+"/"+r.Repo, u.cfg.CrushModel, lpm)
		cancel()
	}
	r.SizeRate = lpm
	budget := budgetMinutesFor(u.cfg, rc)

	mode := sizeGateModeFor(u.cfg, rc)
	// Only read attributes when a manifest actually needs measuring.
	measure := func(info *github.PRInfo) prSize {
		excl := reviewExclusions(ctx, u.cache, r.Owner, r.Repo, rc.IgnoredPaths)
		info.ExclusionsResolved = true
		for _, f := range info.Files {
			f.MetadataOnly = excl(f.Path)
		}
		s := estimatePRSizeWith(info, lpm, excl)
		applyFileLimit(info, &s, u.cfg.MaxChangedFiles, mode == "deterministic")
		return s
	}
	// The deterministic file cap must not mark counter estimates truncated in
	// agent mode — there only the true GitHub manifest ceiling truncates.
	countLimit := u.cfg.MaxChangedFiles
	if mode == "agent" {
		countLimit = manifestLimit(countLimit)
	}
	var size prSize
	var counterBased, haveSize bool
	// fetchedInfo tracks the most recent exact manifest wherever it came
	// from — the caller or any successful gatePRInfo — so truncation checks
	// never fall back to absent webhook counters.
	fetchedInfo := prInfo
	switch {
	case prInfo != nil:
		size = measure(prInfo)
		haveSize = true
	case st.additions+st.deletions+st.changedFiles > 0:
		size = estimateFromCounts(st.additions, st.deletions, st.changedFiles, lpm, countLimit)
		counterBased = true
		haveSize = true
	default:
		// A stats failure must not swallow exact slash intent. Review comments
		// often reach this path without embedded counters; `/split`, `/review`
		// and `/accept` are still meaningful even when the manifest fetch fails.
		if info := u.gatePRInfo(ctx, r); info != nil {
			size = measure(info)
			haveSize = true
			fetchedInfo = info
		}
	}

	// The estimate is recorded on every non-issue job when available — respond
	// jobs consume it as prompt context, completed reviews feed calibration.
	if haveSize {
		r.SizeEstMinutes = size.EstMinutes
		r.SizeLines = size.Additions + size.Deletions
		r.SizeOversize = size.tooBig(budget)
	}
	r.BudgetMinutes = budget
	r.IgnoredPaths = rc.IgnoredPaths

	// Respond jobs are never gated — the agent decides from these stats.
	if r.IsRespond() {
		return
	}

	// Slash commands are exact user intent — they bypass the gate entirely.
	// `/accept` still requires an outstanding proposal and collaborator
	// permissions. Otherwise normal budget routing applies.
	switch mentionCommand(r.TriggerComment, u.cfg.BotHandle, u.cfg.MentionBareCommands) {
	case "review":
		r.Origin = domain.OriginDispatched
		return
	case "split":
		r.Type = "split"
		r.Origin = domain.OriginDispatched
		return
	case "accept":
		if mayCreateIssues(r.TriggerAssociation) && bindProposal(u.q.Journal(), ctx, r) {
			r.Type = "split"
			r.SplitCreate = true
			r.Origin = domain.OriginAccepted
			return
		}
		// A rejected acceptance is a complete outcome, not an implicit request
		// to measure or review the PR. Process publishes the explanation.
		r.Origin = domain.OriginDispatched
		return
	}

	if !u.cfg.PRSizeGate {
		return
	}

	// Intent before measurement: explicit human commands are honored even
	// when the fresh estimate no longer says the PR is too big. Acceptance
	// additionally requires an outstanding proposal on record — the
	// acceptance keywords are everyday phrases ("go ahead", "breakdown")
	// that must not conjure issue creation on a PR that was never offered
	// one — and collaborator permissions, since these keywords create issues.
	switch classifyOversize(r.TriggerComment) {
	case oversizeReview:
		r.Origin = domain.OriginMentionKeyword
		return
	case oversizeCreate:
		if mayCreateIssues(r.TriggerAssociation) && bindProposal(u.q.Journal(), ctx, r) {
			r.Type = "split"
			r.SplitCreate = true
			r.Origin = domain.OriginAccepted
			return
		}
	}

	// Fetch once only if the maximum per-file overhead could cross the
	// budget. If the lookup fails near the boundary, nominate using the
	// upper bound. The worker rechecks the actual files before using Crush.
	if counterBased && st.changedFiles <= manifestLimit(u.cfg.MaxChangedFiles) && size.mayExceedBudget(lpm, budget) {
		if info := u.gatePRInfo(ctx, r); info != nil {
			size = measure(info)
			counterBased = false
			fetchedInfo = info
		} else if !r.SizeOversize {
			size.Effort += size.Files * maxFileOverhead
			size.EstMinutes = (size.Effort + lpm - 1) / lpm
		}
		r.SizeEstMinutes = size.EstMinutes
		r.SizeLines = size.Additions + size.Deletions
		r.SizeOversize = size.tooBig(budget)
	}

	if mode == "agent" {
		// Topic cohesion matters more than raw size: every non-trivial PR is
		// judged by the fast semantic gate, whether it is a small multi-topic
		// change or a large-but-mechanical one. Only three outcomes bypass
		// the gate at enqueue: trivially small (zero-cost fast path), truly
		// unfetchable, or extreme effort with no mechanical excuse.
		if haveSize && trivialPR(size) {
			return
		}
		// True GitHub manifest truncation means the PR cannot be fetched
		// completely — no verdict is honest without the full file list.
		// Counter-based truncation above the deterministic threshold is NOT
		// evidence of API truncation, so use the raw count from the exact
		// manifest whenever one was fetched. An exactly measured truncated
		// size is genuine API truncation in agent mode — the deterministic
		// file cap never sets it here.
		rawFiles := st.changedFiles
		if fetchedInfo != nil {
			rawFiles = fetchedInfo.ChangedFiles
		}
		apiTruncated := rawFiles > manifestLimit(u.cfg.MaxChangedFiles)
		if !counterBased && size.Truncated {
			apiTruncated = true
		}
		if apiTruncated {
			r.Type = "split"
			return
		}
		// Extreme churn: the exact-measurement fetch above already fired for
		// any counter estimate this large, so a still-counter-based estimate
		// here means the fetch failed — Process re-measures before the model.
		if !counterBased && extremeChurn(size, budget) {
			r.Type = "split"
			return
		}
		r.Type = "gate"
		return
	}

	if !r.SizeOversize {
		return
	}
	slog.Info("oversize PR at enqueue",
		"effort", size.Effort, "rate", lpm,
		"owner", r.Owner, "repo", r.Repo, "pr", r.PRNumber,
		"files", size.Files, "additions", size.Additions, "deletions", size.Deletions,
		"est_minutes", size.EstMinutes, "budget_minutes", budget,
		"truncated", size.Truncated)
	r.Type = "split"
}

// gatePRInfo fetches per-file PR data for the size gate. A missing fetcher
// or a failed fetch returns nil — callers keep the coarser verdict they
// already have.
func (u *WebhookUsecase) gatePRInfo(ctx context.Context, r *domain.Review) *github.PRInfo {
	if u.getPRStats == nil {
		return nil
	}
	gctx, cancel := context.WithTimeout(ctx, u.cfg.CommentTimeout)
	defer cancel()
	info, err := u.getPRStats(gctx, r.InstallationID, r.Owner, r.Repo, r.PRNumber, 0, manifestLimit(u.cfg.MaxChangedFiles))
	if err != nil {
		slog.Warn("size gate: could not fetch PR stats",
			"owner", r.Owner, "repo", r.Repo, "pr", r.PRNumber, "error", err)
		return nil
	}
	return info
}

// postAutoSkipNotice leaves a one-off thread comment explaining why an
// automatic review didn't happen, so authors can tell a skip apart from a
// review in progress. Gated on REVIEW_THREAD_ACK — forks that prefer silent
// automation can turn the whole thread-ack surface off. The comment carries
// the in-progress marker so discussion merges filter it out of agent context;
// no job tracks it, so it is never edited or deleted.
func (u *WebhookUsecase) postAutoSkipNotice(review domain.Review, body string) {
	if !u.cfg.ReviewThreadAck || !review.IsPR() {
		return
	}
	postCtx, cancel := context.WithTimeout(context.Background(), u.cfg.CommentTimeout)
	defer cancel()
	if _, err := u.gh.PostPendingComment(postCtx, review.InstallationID, review.Owner, review.Repo, review.PRNumber,
		body+"\n\n"+inProgressMarker); err != nil {
		slog.Warn("failed to post skip notice", "error", err, "repo", review.Owner+"/"+review.Repo, "pr", review.PRNumber)
	}
}

func (u *WebhookUsecase) intakeSlug(owner, repo string) (string, string) {
	if u.projects == nil {
		return owner, repo
	}
	return normalizeProjectSlug(owner, repo)
}

func (u *WebhookUsecase) repoDropReason(ctx context.Context, owner, repo string, rc domain.RepoConfig, pr bool) (string, error) {
	// In DB mode the projects table is authoritative. Check it before the
	// cache predicate so a disabled project is reported as disabled rather
	// than as an unregistered clone, and so registry errors fail closed.
	if u.projects != nil {
		proj, err := u.projects.Get(ctx, owner, repo)
		switch {
		case errors.Is(err, repository.ErrProjectNotFound):
			return "repo not registered", nil
		case err != nil:
			slog.Error("project registry lookup failed", "repo", owner+"/"+repo, "error", err)
			return "", fmt.Errorf("project registry: %w", err)
		case !proj.Enabled:
			return "project disabled", nil
		case pr && !proj.PRReviewEnabled:
			return "pr review disabled", nil
		case !pr && !proj.IssueReviewEnabled:
			return "issue review disabled", nil
		}
	} else if u.cache != nil && !u.cache.Registered(owner, repo) {
		return "repo not registered", nil
	}
	if !repoEnabled(rc) {
		return "repo disabled in " + repoConfigFile, nil
	}
	return "", nil
}

func (u *WebhookUsecase) allowMention(ctx context.Context, review domain.Review) (bool, time.Duration, error) {
	if review.TriggerAuthor == "" || u.limiter == nil || u.limiter.limit <= 0 {
		return true, 0, nil
	}
	key := strings.ToLower(review.TriggerAuthor + "@" + review.Owner + "/" + review.Repo)
	if shared := u.q.MentionLimiter(); shared != nil {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		ok, err := shared.AllowMention(bounded, key, u.limiter.limit, u.limiter.window)
		return ok, 0, err
	}
	ok, retryAfter := u.limiter.allowWithRetryAfter(key, time.Now())
	return ok, retryAfter, nil
}

// requiresDispatchAuthorization identifies mention intake that directly
// starts work. Keywords mode has no read-only intermediate agent — every
// mention is a review/issue job — so every mention needs authority. Agent
// mode still allows read-only questions from outsiders, but exact slash
// commands bypass that agent and therefore always need authority here.
func (u *WebhookUsecase) requiresDispatchAuthorization(j domain.Review, rc domain.RepoConfig) bool {
	if j.TriggerKind == "" {
		return false
	}
	if mentionCommand(j.TriggerComment, u.cfg.BotHandle, u.cfg.MentionBareCommands) != "" {
		return true
	}
	return mentionRouterFor(u.cfg, rc) != "agent"
}

func (u *WebhookUsecase) enqueueReview(ctx context.Context, review domain.Review, evt *domain.WebhookEvent, rc domain.RepoConfig) (domain.Review, error) {
	if u.projects != nil {
		review.Owner, review.Repo = normalizeProjectSlug(review.Owner, review.Repo)
	}
	// Pre-admission intake checks (tracker reads, rate limiting, the daily
	// cap, audit writes) are detached from the webhook HTTP request: GitHub
	// may already have hung up, and a dead socket must never break admission
	// of a job the human just asked for. Bounded so a stuck database cannot
	// hang the intake goroutine forever either.
	ctx, stopIntake := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stopIntake()

	// Registration is an intake invariant. In DB mode the projects table is
	// authoritative; otherwise the disk/REGISTERED_REPOS registry decides.
	// Anything else is acknowledged and dropped silently — no pending
	// comment, no queue slot.
	reason, dropErr := u.repoDropReason(ctx, review.Owner, review.Repo, rc, review.IsPR())
	if dropErr != nil {
		return domain.Review{}, dropErr
	}
	if reason != "" {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", reason)
		slog.Info("dropping job", "reason", reason, "repo", review.Owner+"/"+review.Repo)
		return domain.Review{}, nil
	}

	if u.requiresDispatchAuthorization(review, rc) && !mayDispatch(&review) {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "unauthorized mention")
		slog.Info("dropping unauthorized mention", "author", review.TriggerAuthor, "association", review.TriggerAssociation, "repo", review.Owner+"/"+review.Repo, "pr", review.PRNumber)
		u.emitMentionFeedback(ctx, review, "unauthorized", "I can't start repository work from that mention. The PR/issue author or a repository collaborator needs to make the request.")
		return domain.Review{}, ErrUnauthorized
	}

	// Skip bot-authored PRs for auto-reviews, but allow explicit mentions
	// (rereview/issue analysis) to proceed even if the PR was bot-authored.
	if review.IsBot() && review.TriggerComment == "" {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		slog.Info("skipping bot-authored PR (auto-review)", "author", review.Author)
		return domain.Review{}, nil
	}

	// The opt-out label suppresses automation, not humans: only jobs with no
	// trigger author (pure auto-review) are skipped; an explicit mention
	// overrides the label.
	if review.TriggerAuthor == "" {
		if lbl := skipLabelFor(u.cfg, rc); lbl != "" && slices.Contains(review.PRLabels, lbl) {
			if evt != nil {
				_ = u.store.Record(ctx, evt)
			}
			_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "skip label "+lbl)
			slog.Info("dropping job: skip label", "repo", review.Owner+"/"+review.Repo, "pr", review.PRNumber, "label", lbl)
			u.postAutoSkipNotice(review, "Skipping automated review — this PR is labeled `"+lbl+"`. Remove the label or mention me to review it anyway.")
			return domain.Review{}, nil
		}
	}

	// A rejected /accept is deterministic intake feedback, not work. It must
	// never claim a review slot: as a same-PR job of a different type it
	// would otherwise cancel the in-flight split whose proposal the human is
	// trying to accept, and it must not consume mention quota either.
	if mentionCommand(review.TriggerComment, u.cfg.BotHandle, u.cfg.MentionBareCommands) == "accept" && !review.SplitCreate && review.Origin == domain.OriginDispatched {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "completed", "")
		u.emitMentionFeedback(ctx, review, "accept_rejected", "No issues created. A collaborator can accept an open proposal for the current comparison. Request a new proposal with `@"+u.cfg.BotHandle+" /split`.")
		return domain.Review{}, nil
	}

	// Persist the effective repo config on the job so Process doesn't have
	// to re-read it — the file could change between enqueue and execution.
	review.BudgetMinutes = budgetMinutesFor(u.cfg, rc)
	review.IgnoredPaths = rc.IgnoredPaths

	// Assign the canonical job key before checking redelivery so a GitHub
	// webhook redelivery (or an edit to an already-completed respond trigger)
	// never burns rate-limit quota or triggers feedback.
	if review.JobKey == "" {
		review.JobKey = dedup.JobKey(review.Owner, review.Repo, review.PRNumber, review.HeadSHA)
	}
	if t := u.q.Tracker(); t != nil {
		if rec, ok := t.Get(ctx, review.JobKey); ok {
			// A respond job whose trigger already ran to completion must not re-run:
			// `edited` events re-deliver the same trigger ID forever, and a typo fix
			// on "@elyoraa create the issues" must not create the issues twice.
			if review.IsRespond() && rec.Status == queue.JobStatusCompleted {
				if evt != nil {
					_ = u.store.Record(ctx, evt)
				}
				_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "trigger already handled")
				slog.Info("dropping redelivered/edited mention with completed job", "job", review.JobKey)
				return domain.Review{}, nil
			}
			if review.DeliveryID != "" && rec.DeliveryID == review.DeliveryID &&
				(rec.Status == queue.JobStatusQueued || rec.Status == queue.JobStatusProcessing) {
				if evt != nil {
					_ = u.store.Record(ctx, evt)
				}
				_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "duplicate delivery")
				slog.Info("dropping webhook redelivery", "job", review.JobKey, "delivery", review.DeliveryID)
				return domain.Review{}, ErrDuplicate
			}
		}
	}

	// Mention-triggered jobs are rate-limited per author per repo — every
	// mention costs a Crush run. Auto-reviews carry no TriggerAuthor.
	allowed, retryAfter, err := u.allowMention(ctx, review)
	if err != nil {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "failed", "mention limiter unavailable")
		u.emitMentionFeedback(ctx, review, "failed", "I received your request but couldn't start the review because of a temporary service problem. Please retry with `@"+u.cfg.BotHandle+" /review`.")
		return domain.Review{}, fmt.Errorf("mention limiter: %w", err)
	}
	if !allowed {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "mention rate limit")
		slog.Info("dropping mention: rate limited", "author", review.TriggerAuthor, "repo", review.Owner+"/"+review.Repo)
		u.emitMentionFeedback(ctx, review, "rate_limited", rateLimitFeedbackBody(retryAfter))
		return domain.Review{}, ErrRateLimited
	}

	// A daily per-repo job cap bounds spend even for authorized triggers
	// (webhook storms, mention loops). Dispatched jobs bypass this path and
	// are bounded by RESPOND_MAX_ACTIONS instead.
	if u.cfg.DailyJobCapPerRepo > 0 && u.jobsToday(ctx, review.Owner, review.Repo) >= u.cfg.DailyJobCapPerRepo {
		if evt != nil {
			_ = u.store.Record(ctx, evt)
		}
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "daily job cap")
		slog.Info("dropping job: daily repo cap", "repo", review.Owner+"/"+review.Repo)
		u.emitMentionFeedback(ctx, review, "capped", dailyCapFeedbackBody(time.Now()))
		return domain.Review{}, ErrCapped
	}

	// Issue analyses share one tracker key. Snapshot before enqueue replaces
	// the earlier completed reply, and persist this decision through retries.
	if review.IsIssue() {
		review.PriorBotReply = priorBotReply(u.q.Tracker(), ctx, &review)
	}

	if evt != nil {
		_ = u.store.Record(ctx, evt)
	}

	// Admission must outlive the webhook HTTP request: GitHub closes the
	// connection after its own timeout, and a request-scoped parent would
	// cancel the durable queue Put or the visibility writes mid-flight —
	// dropping a job the human just asked for, or worse, falsely reporting
	// "queue full". The job context's cancellation channel is supersession
	// (explicit cancel), never the HTTP lifecycle.
	jobCtx, job, ok := u.d.TryStart(context.Background(), review)
	if !ok {
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "duplicate review in flight")
		slog.Info("skipping duplicate review", "job", review.JobKey)
		// Distinguish same-delivery webhook redelivery (stay silent) from a
		// new human comment asking for an already-running revision.
		if review.TriggerKind != "" {
			isRedelivery := false
			existingURL := ""
			if t := u.q.Tracker(); t != nil {
				if rec, found := t.Get(ctx, review.JobKey); found {
					if rec.DeliveryID != "" && review.DeliveryID != "" && rec.DeliveryID == review.DeliveryID {
						isRedelivery = true
					}
					existingURL = rec.Job.CheckRunURL
				}
			}
			if !isRedelivery {
				u.emitMentionFeedback(ctx, review, "duplicate", duplicateFeedbackBody(review.HeadSHA, existingURL))
			}
		}
		return domain.Review{}, ErrDuplicate
	}
	ctx = jobCtx

	// Post-admission writes run on a detached bounded context: they must
	// finish even when the webhook caller is already gone, but never hang
	// the intake goroutine forever.
	enqueueCtx, stopEnqueue := context.WithTimeout(ctx, 15*time.Second)
	defer stopEnqueue()

	// Complete all enqueue-time visibility writes before durable queue
	// admission. The queued payload must already carry the ack reaction,
	// fallback pending comment, and Check Run identifiers; workers must never
	// receive zero values merely because they picked the job up quickly.
	hasCheck := queueStatus(enqueueCtx, u.gh, u.cfg, job)
	if job.TriggerKind != "" {
		u.acknowledgeMention(enqueueCtx, job)
	}
	// createdPending tracks whether THIS admission posted the pending
	// comment. An ID inherited from TryStart may already belong to a
	// replacement job — only a brand-new orphan is ours to clean up.
	createdPending := false
	if job.PendingCommentID == 0 && wantQueuedComment(u.cfg, job, hasCheck) {
		pendingCtx, cancel := context.WithTimeout(ctx, u.cfg.CommentTimeout)
		id, err := u.gh.PostPendingComment(pendingCtx, job.InstallationID, job.Owner, job.Repo, job.PRNumber,
			queuedBody(job, jobBudget(u.cfg, *job)))
		cancel()
		if err != nil {
			slog.Warn("failed to post pending comment", "error", err)
		} else {
			job.PendingCommentID = id
			createdPending = true
		}
	}
	if u.afterPendingPost != nil {
		u.afterPendingPost()
	}
	if jobCtx.Err() != nil {
		// CancelPR landed mid-admission: no worker will ever own this job,
		// so nothing else can clean up a just-posted status comment. Only a
		// comment this admission created is fair game — an inherited ID is
		// owned by the replacement job and editing it would corrupt its
		// status display. The detached context is safe because a brand-new
		// ID was never inherited by anyone.
		if createdPending {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), u.cfg.CommentTimeout)
			if err := u.gh.EditComment(cleanupCtx, job.InstallationID, job.Owner, job.Repo, job.PendingCommentID,
				"Review skipped because new commits were pushed. Re-mention me to review the current version."); err != nil {
				slog.Warn("failed to clean up orphaned pending comment", "job", job.JobKey, "error", err)
			}
			cancel()
		}
		u.d.Done(*job)
		_ = u.store.UpdateStatus(context.Background(), review.DeliveryID, "dropped", "cancelled during admission")
		return *job, ErrDuplicate
	}
	syncJobRuntimeFields(u.d, job)

	submitCtx, stopSubmit := context.WithTimeout(context.Background(), 15*time.Second)
	submitted := u.q.Submit(submitCtx, *job)
	stopSubmit()
	if !submitted {
		slog.Warn("queue full, dropping job", "job", job.JobKey)
		rollbackUnqueuedJob(u.gh, u.cfg, job)
		if job.PendingCommentID == 0 && job.TriggerKind != "" {
			u.emitMentionFeedback(ctx, *job, "queue_full", "The review queue is currently full. Your request wasn't queued. Please try again shortly.")
		}
		u.d.Done(*job)
		_ = u.store.UpdateStatus(ctx, review.DeliveryID, "dropped", "queue full")
		return *job, ErrQueueFull
	}

	if job.TriggerKind != "" {
		if job.AckState == "deferred" {
			u.postDeferredInlineAck(enqueueCtx, job)
			syncJobRuntimeFields(u.d, job)
		}
		if u.metrics != nil {
			u.metrics.IncMentionOutcome("accepted")
		}
	} else if hasCheck && u.metrics != nil {
		u.metrics.IncMentionAck("check")
	}

	if u.projects != nil {
		if err := u.projects.TouchActivity(enqueueCtx, job.Owner, job.Repo, time.Now()); err != nil {
			slog.Warn("project activity update failed", "repo", job.Owner+"/"+job.Repo, "error", err)
		}
	}
	_ = u.store.UpdateStatus(enqueueCtx, review.DeliveryID, "queued", "")
	return *job, nil
}

func (u *WebhookUsecase) jobsToday(ctx context.Context, owner, repo string) int {
	n, err := queue.CountStartedSince(ctx, u.q.Tracker(), owner, repo, time.Now().UTC().Truncate(24*time.Hour))
	if err != nil {
		slog.Warn("daily count unavailable", "error", err)
		return u.cfg.DailyJobCapPerRepo
	}
	return n
}

func (u *WebhookUsecase) deliveryID(ctx context.Context) string {
	if id, ok := ctx.Value(deliveryIDKey).(string); ok && id != "" {
		return id
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("elyoraa-%d", time.Now().UnixNano())
	}
	return "elyoraa-" + hex.EncodeToString(b)
}

func (u *WebhookUsecase) prWebhookEvent(deliveryID string, prEvent *go_github.PullRequestEvent, body []byte, status, errMsg string) *domain.WebhookEvent {
	evt := &domain.WebhookEvent{
		DeliveryID: deliveryID,
		EventType:  "pull_request",
		Action:     prEvent.GetAction(),
		Payload:    body,
		Status:     status,
		ReceivedAt: time.Now(),
		Error:      errMsg,
	}
	if repo := prEvent.GetRepo(); repo != nil {
		evt.Owner = repo.GetOwner().GetLogin()
		evt.Repo = repo.GetName()
	}
	if pr := prEvent.GetPullRequest(); pr != nil {
		evt.PRNumber = pr.GetNumber()
	}
	return evt
}

func (u *WebhookUsecase) commentWebhookEvent(deliveryID string, cmEvent *go_github.IssueCommentEvent, body []byte, status, errMsg string) *domain.WebhookEvent {
	evt := &domain.WebhookEvent{
		DeliveryID: deliveryID,
		EventType:  "issue_comment",
		Action:     cmEvent.GetAction(),
		Payload:    body,
		Status:     status,
		ReceivedAt: time.Now(),
		Error:      errMsg,
	}
	if repo := cmEvent.GetRepo(); repo != nil {
		evt.Owner = repo.GetOwner().GetLogin()
		evt.Repo = repo.GetName()
	}
	if issue := cmEvent.GetIssue(); issue != nil {
		evt.PRNumber = issue.GetNumber()
	}
	return evt
}

func (u *WebhookUsecase) handlePullRequestReview(ctx context.Context, deliveryID string, body []byte) (domain.Review, error) {
	event, err := go_github.ParseWebHook("pull_request_review", body)
	if err != nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Status: "failed", Error: fmt.Sprintf("parse: %v", err), ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("parse: %w", err)
	}

	rvEvent, ok := event.(*go_github.PullRequestReviewEvent)
	if !ok {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Status: "ignored", ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	action := rvEvent.GetAction()
	if action != "submitted" && action != "edited" {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	review := rvEvent.GetReview()
	if review == nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	reviewAuthor := strings.ToLower(review.GetUser().GetLogin())
	if strings.HasSuffix(reviewAuthor, "[bot]") || strings.Contains(reviewAuthor, "github-actions") {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	if !u.isBotMentioned(review.GetBody()) {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	pr := rvEvent.GetPullRequest()
	repo := rvEvent.GetRepo()
	if pr == nil || repo == nil || repo.GetFullName() == "" {
		return domain.Review{}, fmt.Errorf("missing pr or repo")
	}

	ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2)
	if len(ownerRepo) != 2 {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Status: "failed", Error: "invalid repository", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("invalid repository")
	}
	owner, repoName := u.intakeSlug(ownerRepo[0], ownerRepo[1])
	instID := rvEvent.GetInstallation().GetID()
	rc, err := u.intakePolicy(ctx, instID, owner, repoName)
	if err != nil {
		return domain.Review{}, err
	}

	reason, dropErr := u.repoDropReason(ctx, owner, repoName, rc, true)
	if dropErr != nil {
		return domain.Review{}, dropErr
	}
	if reason != "" {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "dropped", Error: reason, Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	if pr.GetDraft() {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		u.emitMentionFeedback(ctx, domain.Review{
			Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(), InstallationID: instID,
			HeadSHA: pr.GetHead().GetSHA(), TriggerKind: "pr_review", TriggerID: review.GetID(),
		}, "draft", "This PR is still a draft. Mark it ready for review and mention me again.")
		return domain.Review{}, nil
	}
	if pr.GetState() == "closed" || pr.GetMerged() {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		u.emitMentionFeedback(ctx, domain.Review{
			Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(), InstallationID: instID,
			HeadSHA: pr.GetHead().GetSHA(), TriggerKind: "pr_review", TriggerID: review.GetID(),
		}, "closed", "This PR is already closed, so I haven't started a new review.")
		return domain.Review{}, nil
	}

	r := domain.Review{
		DeliveryID:         deliveryID,
		Owner:              owner,
		Repo:               repoName,
		PRNumber:           pr.GetNumber(),
		HeadSHA:            pr.GetHead().GetSHA(),
		BaseSHA:            pr.GetBase().GetSHA(),
		InstallationID:     instID,
		Author:             pr.GetUser().GetLogin(),
		Title:              pr.GetTitle(),
		Body:               pr.GetBody(),
		TriggerKind:        "pr_review",
		TriggerID:          review.GetID(),
		TriggerReviewID:    review.GetID(),
		TriggerComment:     review.GetBody(),
		TriggerAuthor:      review.GetUser().GetLogin(),
		TriggerAssociation: review.GetAuthorAssociation(),
		TriggerCreatedAt:   review.GetSubmittedAt().Time,
		Origin:             domain.OriginMentionKeyword,
		PRLabels:           labelNames(pr.Labels),
		WebhookReceivedAt:  time.Now(),
		EnqueuedAt:         time.Now(),
	}
	if mentionRouterFor(u.cfg, rc) == "agent" && mentionCommand(review.GetBody(), u.cfg.BotHandle, u.cfg.MentionBareCommands) == "" {
		r.Type = "respond"
		r.JobKey = dedup.RespondKey(owner, repoName, pr.GetNumber(), review.GetID())
	}

	u.applySizeGate(ctx, &r, rc, nil, sizeStats{
		additions:    pr.GetAdditions(),
		deletions:    pr.GetDeletions(),
		changedFiles: pr.GetChangedFiles(),
	})

	return u.enqueueReview(ctx, r, &domain.WebhookEvent{
		DeliveryID: deliveryID, EventType: "pull_request_review",
		Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
		Status: "received", Payload: body, ReceivedAt: time.Now(),
	}, rc)
}

func (u *WebhookUsecase) handlePullRequestReviewComment(ctx context.Context, deliveryID string, body []byte) (domain.Review, error) {
	event, err := go_github.ParseWebHook("pull_request_review_comment", body)
	if err != nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Status: "failed", Error: fmt.Sprintf("parse: %v", err), ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("parse: %w", err)
	}

	rcEvent, ok := event.(*go_github.PullRequestReviewCommentEvent)
	if !ok {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Status: "ignored", ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	action := rcEvent.GetAction()
	if action != "created" && action != "edited" {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	comment := rcEvent.GetComment()
	if comment == nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	commentAuthor := strings.ToLower(comment.GetUser().GetLogin())
	if strings.HasSuffix(commentAuthor, "[bot]") || strings.Contains(commentAuthor, "github-actions") {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	if !u.isBotMentioned(comment.GetBody()) {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	if isDismissMention(comment.GetBody(), u.cfg.BotHandle) {
		return domain.Review{}, nil
	}
	pr := rcEvent.GetPullRequest()
	repo := rcEvent.GetRepo()
	if pr == nil || repo == nil || repo.GetFullName() == "" {
		return domain.Review{}, fmt.Errorf("missing pr or repo")
	}

	ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2)
	if len(ownerRepo) != 2 {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Status: "failed", Error: "invalid repository", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("invalid repository")
	}
	owner, repoName := u.intakeSlug(ownerRepo[0], ownerRepo[1])
	instID := rcEvent.GetInstallation().GetID()
	rc, err := u.intakePolicy(ctx, instID, owner, repoName)
	if err != nil {
		return domain.Review{}, err
	}

	threadRoot := comment.GetInReplyTo()
	if threadRoot == 0 {
		threadRoot = comment.GetID()
	}
	reason, dropErr := u.repoDropReason(ctx, owner, repoName, rc, true)
	if dropErr != nil {
		return domain.Review{}, dropErr
	}
	if reason != "" {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "dropped", Error: reason, Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}
	if pr.GetDraft() {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		u.emitMentionFeedback(ctx, domain.Review{
			Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(), InstallationID: instID,
			HeadSHA: pr.GetHead().GetSHA(), TriggerKind: "pr_review_comment", TriggerID: comment.GetID(), TriggerThreadRootID: threadRoot,
		}, "draft", "This PR is still a draft. Mark it ready for review and mention me again.")
		return domain.Review{}, nil
	}
	if pr.GetState() == "closed" || pr.GetMerged() {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "pull_request_review_comment",
			Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
			Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		u.emitMentionFeedback(ctx, domain.Review{
			Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(), InstallationID: instID,
			HeadSHA: pr.GetHead().GetSHA(), TriggerKind: "pr_review_comment", TriggerID: comment.GetID(), TriggerThreadRootID: threadRoot,
		}, "closed", "This PR is already closed, so I haven't started a new review.")
		return domain.Review{}, nil
	}

	r := domain.Review{
		DeliveryID:          deliveryID,
		Owner:               owner,
		Repo:                repoName,
		PRNumber:            pr.GetNumber(),
		HeadSHA:             pr.GetHead().GetSHA(),
		BaseSHA:             pr.GetBase().GetSHA(),
		InstallationID:      instID,
		Author:              pr.GetUser().GetLogin(),
		Title:               pr.GetTitle(),
		Body:                pr.GetBody(),
		TriggerKind:         "pr_review_comment",
		TriggerID:           comment.GetID(),
		TriggerThreadRootID: threadRoot,
		TriggerCommentID:    threadRoot,
		TriggerComment:      comment.GetBody(),
		TriggerAuthor:       comment.GetUser().GetLogin(),
		TriggerAssociation:  comment.GetAuthorAssociation(),
		TriggerCreatedAt:    comment.GetCreatedAt().Time,
		TriggerEditedAt:     comment.GetUpdatedAt().Time,
		Origin:              domain.OriginMentionKeyword,
		PRLabels:            labelNames(pr.Labels),
		WebhookReceivedAt:   time.Now(),
		EnqueuedAt:          time.Now(),
	}
	if mentionRouterFor(u.cfg, rc) == "agent" && mentionCommand(comment.GetBody(), u.cfg.BotHandle, u.cfg.MentionBareCommands) == "" {
		r.Type = "respond"
		r.JobKey = dedup.RespondKey(owner, repoName, pr.GetNumber(), comment.GetID())
	}

	u.applySizeGate(ctx, &r, rc, nil, sizeStats{
		additions:    pr.GetAdditions(),
		deletions:    pr.GetDeletions(),
		changedFiles: pr.GetChangedFiles(),
	})

	return u.enqueueReview(ctx, r, &domain.WebhookEvent{
		DeliveryID: deliveryID, EventType: "pull_request_review_comment",
		Action: action, Owner: owner, Repo: repoName, PRNumber: pr.GetNumber(),
		Status: "received", Payload: body, ReceivedAt: time.Now(),
	}, rc)
}

func (u *WebhookUsecase) handleIssues(ctx context.Context, deliveryID string, body []byte) (domain.Review, error) {
	event, err := go_github.ParseWebHook("issues", body)
	if err != nil {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "issues",
			Status: "failed", Error: fmt.Sprintf("parse: %v", err), ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("parse: %w", err)
	}

	isEvent, ok := event.(*go_github.IssuesEvent)
	if !ok {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "issues",
			Status: "ignored", ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	action := isEvent.GetAction()
	if action != "opened" && action != "edited" && action != "reopened" {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "issues",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	issue := isEvent.GetIssue()
	sender := strings.ToLower(isEvent.GetSender().GetLogin())
	if issue == nil || issue.GetState() == "closed" || strings.HasSuffix(sender, "[bot]") || strings.Contains(sender, "github-actions") || !u.isBotMentioned(issue.GetBody()) {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "issues",
			Action: action, Status: "ignored", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, nil
	}

	repo := isEvent.GetRepo()
	if repo == nil || repo.GetFullName() == "" {
		return domain.Review{}, fmt.Errorf("missing repository")
	}

	ownerRepo := strings.SplitN(repo.GetFullName(), "/", 2)
	if len(ownerRepo) != 2 {
		_ = u.store.Record(ctx, &domain.WebhookEvent{
			DeliveryID: deliveryID, EventType: "issues",
			Action: action, Status: "failed", Error: "invalid repository", Payload: body, ReceivedAt: time.Now(),
		})
		return domain.Review{}, fmt.Errorf("invalid repository")
	}
	owner, repoName := u.intakeSlug(ownerRepo[0], ownerRepo[1])
	instID := isEvent.GetInstallation().GetID()
	rc, err := u.intakePolicy(ctx, instID, owner, repoName)
	if err != nil {
		return domain.Review{}, err
	}

	r := domain.Review{
		DeliveryID:         deliveryID,
		Owner:              owner,
		Repo:               repoName,
		PRNumber:           issue.GetNumber(),
		InstallationID:     instID,
		Author:             issue.GetUser().GetLogin(),
		Title:              issue.GetTitle(),
		Body:               issue.GetBody(),
		Type:               "issue",
		TriggerKind:        "issue",
		TriggerID:          issue.GetID(),
		TriggerAuthor:      issue.GetUser().GetLogin(),
		TriggerAssociation: issue.GetAuthorAssociation(),
		TriggerCreatedAt:   issue.GetCreatedAt().Time,
		TriggerEditedAt:    issue.GetUpdatedAt().Time,
		Origin:             domain.OriginMentionKeyword,
		PRLabels:           labelNames(issue.Labels),
		WebhookReceivedAt:  time.Now(),
		EnqueuedAt:         time.Now(),
	}
	if mentionRouterFor(u.cfg, rc) == "agent" {
		r.Type = "respond"
		r.JobKey = dedup.RespondKey(owner, repoName, issue.GetNumber(), issue.GetID())
		// TriggerComment stays empty so enqueueReview's bot-authored-issue
		// guard (IsBot && TriggerComment == "") keeps applying.
	}

	return u.enqueueReview(ctx, r, &domain.WebhookEvent{
		DeliveryID: deliveryID, EventType: "issues",
		Action: action, Owner: owner, Repo: repoName, PRNumber: issue.GetNumber(),
		Status: "received", Payload: body, ReceivedAt: time.Now(),
	}, rc)
}

// ErrJobNotFound is returned when a job key has no tracked record.
var ErrJobNotFound = errors.New("job not found")

// ListJobs returns all tracked job outcomes, most recently updated first.
func (u *WebhookUsecase) ListJobs(ctx context.Context) []queue.JobRecord {
	return u.ListJobsFiltered(ctx, queue.JobFilter{})
}

// ListJobsFiltered returns tracked outcomes matching the filter. Postgres
// trackers push the filter into SQL so the row cap can't hide older matches.
func (u *WebhookUsecase) ListJobsFiltered(ctx context.Context, f queue.JobFilter) []queue.JobRecord {
	t := u.q.Tracker()
	if t == nil {
		return nil
	}
	return t.ListFiltered(ctx, f)
}

// GetJob returns a single tracked job record by key.
func (u *WebhookUsecase) GetJob(ctx context.Context, key string) (queue.JobRecord, bool) {
	t := u.q.Tracker()
	if t == nil {
		return queue.JobRecord{}, false
	}
	return t.Get(ctx, key)
}

// RetryJob re-enqueues a previously tracked job (e.g. a failed review) so it
// can be retriggered without waiting for a new GitHub webhook delivery.
func (u *WebhookUsecase) RetryJob(ctx context.Context, key string) (domain.Review, error) {
	rec, ok := u.GetJob(ctx, key)
	if !ok || rec.Job.JobKey == "" {
		return domain.Review{}, ErrJobNotFound
	}

	job := rec.Job
	job.CheckRunID = 0
	job.CheckRunURL = ""
	job.AckReactionID = 0
	job.AckState = ""
	if job.IsSplit() && !job.SplitCreate {
		job.PendingCommentID = 0
	}
	job.EnqueuedAt = time.Now()

	newCtx, newJob, ok := u.d.TryStart(ctx, job)
	if !ok {
		return domain.Review{}, ErrDuplicate
	}

	// Make the retry visible: a failed job's pending comment is still
	// around (flip it back to queued); a completed job's was deleted —
	// post a fresh one. Best-effort, the run proceeds either way.
	if newJob.PendingCommentID != 0 {
		editCtx, cancel := context.WithTimeout(context.Background(), u.cfg.CommentTimeout)
		err := u.gh.EditComment(editCtx, newJob.InstallationID, newJob.Owner, newJob.Repo, newJob.PendingCommentID,
			queuedBody(newJob, jobBudget(u.cfg, *newJob)))
		cancel()
		if err != nil {
			newJob.PendingCommentID = 0
		}
	}
	if !queueStatus(newCtx, u.gh, u.cfg, newJob) && newJob.PendingCommentID == 0 {
		pendingCtx, cancel := context.WithTimeout(context.Background(), u.cfg.CommentTimeout)
		id, err := u.gh.PostPendingComment(pendingCtx, newJob.InstallationID, newJob.Owner, newJob.Repo, newJob.PRNumber,
			queuedBody(newJob, jobBudget(u.cfg, *newJob)))
		cancel()
		if err == nil {
			newJob.PendingCommentID = id
		}
	}

	if !u.q.Submit(newCtx, *newJob) {
		u.gh.UpdateCheck(*newJob, "cancelled", queueFullBody)
		u.d.Done(*newJob)
		if newJob.PendingCommentID != 0 {
			editCtx, cancel := context.WithTimeout(context.Background(), u.cfg.CommentTimeout)
			_ = u.gh.EditComment(editCtx, newJob.InstallationID, newJob.Owner, newJob.Repo, newJob.PendingCommentID, queueFullBody)
			cancel()
		}
		return domain.Review{}, ErrQueueFull
	}
	slog.Info("job retried",
		"job", job.JobKey,
		"delivery", job.DeliveryID,
		"owner", job.Owner,
		"repo", job.Repo,
		"pr", job.PRNumber,
	)
	return *newJob, nil
}

// wantQueuedComment decides whether the transient "queued" comment is posted
// at enqueue. Automatic jobs (no mention trigger) get one whenever thread ack
// is enabled, or as a fallback when no Check Run was created. Mention-triggered
// jobs are already acknowledged via the mention ack, so they only fall back to
// the comment when that ack is disabled and no Check Run exists.
func wantQueuedComment(cfg *config.Config, j *domain.Review, hasCheck bool) bool {
	if j.TriggerKind == "" {
		return cfg.ReviewThreadAck || !hasCheck
	}
	return !hasCheck && cfg.MentionAckMode == "disabled"
}

func queueStatus(ctx context.Context, gh *github.Client, cfg *config.Config, j *domain.Review) bool {
	if j.IsRespond() && j.TriggerCommentID != 0 {
		return true
	}
	if !cfg.CheckRuns || !j.IsPR() || j.PendingCommentID != 0 {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id, htmlURL, err := gh.QueueCheckWithURL(bounded, *j)
	if err != nil {
		slog.Warn("check creation failed, using comment", "error", err)
		return false
	}
	j.CheckRunID = id
	j.CheckRunURL = htmlURL
	return id != 0
}
