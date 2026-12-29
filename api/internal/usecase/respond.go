package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

// conversationMax* bound how much of a PR/issue discussion is injected into
// the respond prompt. The merged conversation drops the oldest entries first.
const (
	conversationMaxComments = 80
	conversationMaxBytes    = 64 * 1024
)

// ConversationEntry is one item in a PR/issue discussion, merged from the
// three GitHub discussion streams (issue comments, reviews, inline review
// comments) so the respond agent sees one chronology.
type ConversationEntry struct {
	Association string
	Author      string
	IsBot       bool
	Kind        string // "comment" | "review" | "inline"
	Path        string // inline only
	Line        int    // inline only
	State       string // review only (APPROVED, CHANGES_REQUESTED, …)
	InReplyTo   int64  // inline only — parent comment ID when a reply
	Body        string
	CreatedAt   time.Time
}

// fetchConversation merges the three GitHub discussion streams into one
// chronological, bounded thread. Failures per-stream are non-fatal — a
// partial thread is better than none.
func (r *ReviewUsecase) fetchConversation(ctx context.Context, j *domain.Review) []ConversationEntry {
	cctx, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
	defer cancel()

	var out []ConversationEntry
	skip := func(body string) bool { return strings.Contains(body, inProgressMarker) }

	comments, err := r.gh.ListIssueComments(cctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, 200, 256*1024)
	if err != nil {
		slog.Warn("conversation: list issue comments failed", "job", j.JobKey, "error", err)
	}
	for _, c := range comments {
		if skip(c.Body) {
			continue
		}
		out = append(out, ConversationEntry{Association: c.Association, Author: c.Author, IsBot: c.IsBot, Kind: "comment", Body: c.Body, CreatedAt: c.CreatedAt})
	}

	if j.IsPR() {
		if reviews, err := r.gh.ListReviewSummaries(cctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber); err != nil {
			slog.Warn("conversation: list reviews failed", "job", j.JobKey, "error", err)
		} else {
			for _, rv := range reviews {
				if skip(rv.Body) {
					continue
				}
				out = append(out, ConversationEntry{Association: rv.Association, Author: rv.Author, IsBot: rv.IsBot, Kind: "review", State: rv.State, Body: rv.Body, CreatedAt: rv.SubmittedAt})
			}
		}
		if inline, err := r.gh.ListPullReviewComments(cctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber); err != nil {
			slog.Warn("conversation: list review comments failed", "job", j.JobKey, "error", err)
		} else {
			for _, cm := range inline {
				if skip(cm.Body) {
					continue
				}
				out = append(out, ConversationEntry{Association: cm.Association, Author: cm.Author, IsBot: cm.IsBot, Kind: "inline", Path: cm.Path, Line: cm.Line, InReplyTo: cm.InReplyTo, Body: cm.Body, CreatedAt: cm.CreatedAt})
			}
		}
	}

	sort.SliceStable(out, func(i, k int) bool { return out[i].CreatedAt.Before(out[k].CreatedAt) })

	// Bound: drop the oldest entries first — the trigger is always the latest.
	for len(out) > conversationMaxComments {
		out = out[1:]
	}
	for conversationBytes(out) > conversationMaxBytes && len(out) > 1 {
		out = out[1:]
	}
	return out
}

func conversationBytes(entries []ConversationEntry) int {
	n := 0
	for _, e := range entries {
		n += len(e.Body)
	}
	return n
}

// respondAction is one declared action in a respond job's actions block.
type respondAction struct {
	Type   string                 `json:"type"`
	Create bool                   `json:"create,omitempty"`
	Issues []domain.ProposedIssue `json:"issues,omitempty"`
}

// respondActions is the trailing actions block of a respond reply.
type respondActions struct {
	Actions []respondAction `json:"actions"`
}

// parseRespondActions extracts the protocol block from a respond reply. The
// dedicated ```elyoraa-actions fence is the ONLY protocol — a present but
// unparseable one is an error (the run is retried). Ordinary ```json blocks
// are illustrative text and are never parsed, stripped, or executed — an
// example payload that happens to contain an "actions" key can never fire.
func parseRespondActions(out string) (respondActions, string, error) {
	var acts respondActions
	matches := findFencedBlocks(out, "elyoraa-actions")
	if countOpeningFences(out, "elyoraa-actions") > len(matches) {
		return respondActions{}, out, fmt.Errorf("unclosed elyoraa-actions fence")
	}
	if len(matches) == 0 {
		return acts, out, nil
	}
	last := matches[len(matches)-1]
	if err := json.Unmarshal([]byte(last.body), &acts); err != nil {
		return respondActions{}, out, fmt.Errorf("unparseable actions block: %w", err)
	}
	return acts, strings.TrimSpace(stripFencedBlocks(out, []fencedBlock{last})), nil
}

// validateRespondOutput rejects runs whose declared action block can't be
// parsed — a malformed block probably truncated a real action — and runs
// with no visible reply text at all.
func validateRespondOutput(out string) error {
	acts, text, err := parseRespondActions(out)
	if err != nil {
		return err
	}
	analysis, create := false, false
	for _, a := range acts.Actions {
		analysis = analysis || a.Type == "request_issue_analysis"
		create = create || a.Type == "create_issues"
	}
	if analysis && create {
		return fmt.Errorf("request_issue_analysis and create_issues are mutually exclusive")
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("empty reply text")
	}
	return nil
}

// respondSize is the size-estimate context shown to the respond agent.
type respondSize struct {
	EstMinutes int
	Lines      int
	Budget     int
	Oversize   bool
}

func (r *ReviewUsecase) respondSize(j *domain.Review) respondSize {
	budget := jobBudget(r.cfg, *j)
	return respondSize{
		EstMinutes: j.SizeEstMinutes,
		Lines:      j.SizeLines,
		Budget:     budget,
		// Recorded at enqueue: covers the truncated/MAX_CHANGED_FILES case
		// tooBig knows about, not just the minute estimate.
		Oversize: j.SizeOversize || (budget > 0 && j.SizeEstMinutes > budget),
	}
}

// priorJobStatus returns the most recent non-respond job record for this
// PR/issue, so the respond agent knows e.g. a split proposal is outstanding.
// Records are most-recently-updated first.
func (r *ReviewUsecase) priorJobStatus(ctx context.Context, j *domain.Review) *queue.JobRecord {
	if r.tracker == nil {
		return nil
	}
	for _, rec := range queue.ThreadRecords(ctx, r.tracker, j.Owner, j.Repo, j.PRNumber) {
		if rec.Owner == j.Owner && rec.Repo == j.Repo && rec.PRNumber == j.PRNumber &&
			rec.Type != "respond" && rec.JobKey != j.JobKey {
			return &rec
		}
	}
	return nil
}

func (r *ReviewUsecase) renderRespondPrompt(j *domain.Review, convo []ConversationEntry, prior *queue.JobRecord) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "respond.md"))
	if err != nil {
		return "", err
	}

	data := map[string]any{
		"Owner":          j.Owner,
		"Repo":           j.Repo,
		"RepoKey":        fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"PRNumber":       j.PRNumber,
		"IsPR":           j.IsPR(),
		"Title":          j.Title,
		"Body":           j.Body,
		"Author":         j.Author,
		"HeadSHA":        j.HeadSHA,
		"BaseSHA":        j.BaseSHA,
		"BotHandle":      r.cfg.BotHandle,
		"TriggerComment": j.TriggerComment,
		"Conversation":   convo,
		"RepoAvailable":  j.RepoAvailable,
		"SyncCmd":        "mcp__elyoraa__sync",
		"Size":           r.respondSize(j),
		"PriorJob":       prior,
		"MaxIssues":      maxCreatedIssues,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// processRespond handles a mention-routing job: read the discussion, let
// Crush decide what the human wants, post the reply, then execute the
// declared actions. Actions run after the reply posts so the human sees a
// fast answer first.
func (r *ReviewUsecase) processRespond(ctx context.Context, j *domain.Review) (attempts int, err error) {
	attempts = 1

	// Optional worktree: PRs check out the head commit, issues use HEAD —
	// same shape as processIssue. Refresh before reading enabled policy so a
	// re-enabled repo is not stuck behind its stale bare HEAD.
	workdir := ""
	var cleanup func()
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
			ref := j.HeadSHA
			if ref == "" {
				ref = "HEAD"
			}
			wt, cl, wtErr := r.cache.AddWorktree(ctx, j.Owner, j.Repo, j.PRNumber, ref)
			if wtErr == nil {
				workdir, cleanup = wt, cl
				j.RepoAvailable = true
			}
		}
	}

	if j.PendingCommentID != 0 {
		// Flip the enqueue-time "queued" comment to the running state.
		r.updatePending(ctx, j, pendingText(j, jobBudget(r.cfg, *j)))
	} else if j.CheckRunID == 0 && j.TriggerCommentID == 0 {
		pendingCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
		id, perr := r.gh.PostPendingComment(pendingCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber,
			pendingBody(j, jobBudget(r.cfg, *j)))
		cancel()
		if perr == nil {
			j.PendingCommentID = id
		}
	}
	if workdir == "" {
		tmpDir, err := os.MkdirTemp("", "elyoraa-respond-*")
		if err != nil {
			if _, writeErr := r.postRespondReply(ctx, j, "I couldn't process that — internal error."); writeErr != nil {
				slog.Warn("respond error reply failed", "job", j.JobKey, "error", writeErr)
			}
			r.markFailed(ctx, *j, "mkdir temp")
			return attempts, fmt.Errorf("mkdir temp: %w", err)
		}
		workdir = tmpDir
		cleanup = func() { os.RemoveAll(tmpDir) }
	}
	defer cleanup()

	convo := r.fetchConversation(ctx, j)
	prior := r.priorJobStatus(ctx, j)

	prompt, err := r.renderRespondPrompt(j, convo, prior)
	if err != nil {
		if _, writeErr := r.postRespondReply(ctx, j, "I couldn't process that — internal error."); writeErr != nil {
			slog.Warn("respond error reply failed", "job", j.JobKey, "error", writeErr)
		}
		r.markFailed(ctx, *j, "render respond prompt")
		return attempts, fmt.Errorf("render respond prompt: %w", err)
	}

	out, attempts, _, err := r.runCrush(ctx, j, workdir, prompt, "respond", validateRespondOutput)
	if err != nil {
		if ctx.Err() == context.Canceled {
			r.markStatus(ctx, *j, "cancelled")
			return attempts, queue.ErrJobCancelled
		}
		if _, writeErr := r.postRespondReply(ctx, j, r.crushFailureStatus(j, "Mention processing", err, attempts)); writeErr != nil {
			slog.Warn("respond failure reply failed", "job", j.JobKey, "error", writeErr)
		}
		r.markFailed(ctx, *j, crushFailureMark("run crush respond", err))
		return attempts, fmt.Errorf("run crush respond: %w", err)
	}

	// A run superseded after runCrush returned must not post or act — the
	// newer mention owns the conversation now.
	if ctx.Err() != nil {
		r.markStatus(ctx, *j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}

	acts, reply, perr := parseRespondActions(out)
	if perr != nil || strings.TrimSpace(reply) == "" {
		// validateRespondOutput already passed, so this shouldn't happen —
		// degrade to a safe visible reply rather than posting nothing.
		reply = "I couldn't process that — try `/review`, `/split`, or `/accept`."
	}

	initialReplyID := int64(0)
	if j.TriggerCommentID == 0 {
		var writeErr error
		initialReplyID, writeErr = r.postRespondReply(ctx, j, reply)
		if writeErr != nil {
			r.markFailed(ctx, *j, "post respond reply")
			return attempts, fmt.Errorf("post respond reply: %w", writeErr)
		}
	}

	if ctx.Err() != nil {
		r.markStatus(ctx, *j, "cancelled")
		return attempts, queue.ErrJobCancelled
	}
	pubID, pubBody, createdIssues, err := r.executeRespondActions(ctx, j, acts, reply)
	if pubID == 0 && initialReplyID != 0 {
		pubID, pubBody = initialReplyID, reply
	}
	if pubID != 0 {
		kind := "issue_comment"
		if j.TriggerCommentID != 0 {
			kind = "review_comment"
		}
		pub := r.newPublication(j, "respond", kind, pubBody, pubID)
		pub.CreatedIssues = createdIssues
		r.recordPublication(ctx, j, pub)
	}
	if err != nil {
		r.markFailed(ctx, *j, "respond action")
		return attempts, err
	}

	r.markStatus(ctx, *j, "completed")
	return attempts, nil
}

// postRespondReply publishes the final reply — no in-progress marker, so the
// reply stays visible to later conversation fetches.
func (r *ReviewUsecase) postRespondReply(ctx context.Context, j *domain.Review, body string) (int64, error) {
	if j.TriggerCommentID != 0 {
		return r.publishResult(ctx, *j, body)
	}
	if j.PendingCommentID != 0 {
		editCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
		err := r.gh.EditComment(editCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
		cancel()
		if err != nil {
			return 0, err
		}
		return j.PendingCommentID, nil
	}
	postCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
	id, err := r.gh.PostPendingComment(postCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
	cancel()
	if err == nil {
		j.PendingCommentID = id
	}
	return id, err
}

// executeRespondActions runs the declared actions against the fixed dispatch
// table. Dispatch results and created-issue links are appended to the reply;
// the chosen action types are annotated onto the job record for audit.
func (r *ReviewUsecase) executeRespondActions(ctx context.Context, j *domain.Review, acts respondActions, reply string) (int64, string, []repository.PublishedIssue, error) {
	if len(acts.Actions) == 0 {
		if j.TriggerCommentID != 0 {
			id, err := r.publishResult(ctx, *j, reply)
			return id, reply, nil, err
		}
		return 0, "", nil, nil
	}
	if len(acts.Actions) > r.cfg.RespondMaxActions {
		slog.Warn("respond: too many declared actions, truncating", "job", j.JobKey, "count", len(acts.Actions))
		acts.Actions = acts.Actions[:r.cfg.RespondMaxActions]
	}

	var names, notes []string
	var proposed []domain.ProposedIssue
	dispatched := false        // request_review/request_split are mutually exclusive
	issueAnalysisSent := false // duplicate analysis actions are idempotent, not parallel jobs
	analysisDeclared := false
	for _, a := range acts.Actions {
		analysisDeclared = analysisDeclared || a.Type == "request_issue_analysis"
	}

	for _, a := range acts.Actions {
		if r.metrics != nil {
			r.metrics.IncRespondAction(a.Type)
		}
		switch a.Type {
		case "request_review", "request_split":
			if !j.IsPR() {
				notes = append(notes, fmt.Sprintf("\n- `%s` skipped — that only applies to pull requests.", a.Type))
				continue
			}
			if !mayDispatch(j) {
				notes = append(notes, fmt.Sprintf("\n- `%s` skipped — only repository collaborators or the PR author can request work.", a.Type))
				continue
			}
			// A model cannot authorize PR writes. Only the explicit acceptance path can.
			if a.Create {
				notes = append(notes, "\n- Use `@"+r.cfg.BotHandle+" /accept` to accept the saved split.")
				continue
			}
			if dispatched {
				slog.Info("respond: dropping extra dispatch action", "job", j.JobKey, "type", a.Type)
				continue
			}
			dispatched = true
			names = append(names, a.Type)
			if note := r.dispatchJob(ctx, j, a); note != "" {
				notes = append(notes, note)
			}
		case "request_issue_analysis":
			if j.IsPR() {
				notes = append(notes, "\n- `request_issue_analysis` skipped — that only applies to issues.")
				continue
			}
			if !mayDispatch(j) {
				notes = append(notes, "\n- `request_issue_analysis` skipped — only repository collaborators or the issue author can request work.")
				continue
			}
			if issueAnalysisSent {
				slog.Info("respond: dropping duplicate issue analysis action", "job", j.JobKey)
				continue
			}
			issueAnalysisSent = true
			names = append(names, a.Type)
			if note := r.dispatchJob(ctx, j, a); note != "" {
				notes = append(notes, note)
			}
		case "create_issues":
			if analysisDeclared {
				notes = append(notes, "\n- `create_issues` skipped — it cannot be combined with `request_issue_analysis`.")
				continue
			}
			if len(a.Issues) == 0 {
				slog.Warn("respond: create_issues with empty issues list", "job", j.JobKey)
				continue
			}
			if !mayCreateIssues(j.TriggerAssociation) {
				notes = append(notes, "\n- `create_issues` skipped — only repository collaborators can create issues.")
				continue
			}
			if j.IsPR() {
				notes = append(notes, "\n- Use `@"+r.cfg.BotHandle+" /accept` to create the saved issues.")
				continue
			} else if !priorBotReply(r.tracker, ctx, j) {
				notes = append(notes, "\n- `create_issues` skipped — there's no earlier proposal from me on this issue.")
				continue
			}
			names = append(names, a.Type)
			proposed = append(proposed, a.Issues...)
		default:
			slog.Warn("respond: ignoring unknown action", "job", j.JobKey, "type", a.Type)
		}
	}

	var createErr error
	var createdIssues []repository.PublishedIssue
	if len(proposed) > 0 {
		var note string
		note, createErr = r.createIssues(ctx, j, proposed, &createdIssues)
		notes = append(notes, note)
	}
	if len(notes) > 0 || j.TriggerCommentID != 0 {
		finalBody := reply + strings.Join(notes, "")
		id, err := r.publishResult(ctx, *j, finalBody)
		if err != nil {
			return id, finalBody, createdIssues, err
		}
		if len(names) > 0 {
			if r.tracker != nil {
				r.tracker.Annotate(ctx, j.JobKey, queue.JobAnnotation{DeliveryID: j.DeliveryID, Actions: names})
			}
			slog.Info("respond: actions executed", "job", j.JobKey, "actions", names)
		}
		return id, finalBody, createdIssues, createErr
	}
	if len(names) > 0 {
		if r.tracker != nil {
			r.tracker.Annotate(ctx, j.JobKey, queue.JobAnnotation{DeliveryID: j.DeliveryID, Actions: names})
		}
		slog.Info("respond: actions executed", "job", j.JobKey, "actions", names)
	}
	return 0, "", createdIssues, createErr
}

// dispatchJob enqueues a follow-up job declared by the respond agent. The new
// job uses the normal job keyspace — it dedups/supersedes exactly like a
// webhook-enqueued job — with a synthetic delivery ID so it doesn't clobber
// the respond job's webhook record or confuse the BindCancel takeover check
// (which needs both IDs non-empty). Returns a user-facing note on skip.
func (r *ReviewUsecase) dispatchJob(ctx context.Context, parent *domain.Review, a respondAction) string {
	if r.q == nil {
		return fmt.Sprintf("\n- `%s` skipped — dispatch is not available on this server.", a.Type)
	}

	job := domain.Review{
		Owner:               parent.Owner,
		Repo:                parent.Repo,
		PRNumber:            parent.PRNumber,
		InstallationID:      parent.InstallationID,
		Author:              parent.Author,
		Title:               parent.Title,
		Body:                parent.Body,
		HeadSHA:             parent.HeadSHA,
		BaseSHA:             parent.BaseSHA,
		TriggerKind:         parent.TriggerKind,
		TriggerID:           parent.TriggerID,
		TriggerReviewID:     parent.TriggerReviewID,
		TriggerThreadRootID: parent.TriggerThreadRootID,
		TriggerCommentID:    parent.TriggerCommentID,
		TriggerComment:      parent.TriggerComment,
		TriggerAuthor:       parent.TriggerAuthor,
		TriggerAssociation:  parent.TriggerAssociation,
		TriggerCreatedAt:    parent.TriggerCreatedAt,
		TriggerEditedAt:     parent.TriggerEditedAt,
		WebhookReceivedAt:   parent.WebhookReceivedAt,
		Origin:              domain.OriginDispatched,
		SizeEstMinutes:      parent.SizeEstMinutes,
		SizeLines:           parent.SizeLines,
		SizeRate:            parent.SizeRate,
		BudgetMinutes:       parent.BudgetMinutes,
		IgnoredPaths:        parent.IgnoredPaths,
		EnqueuedAt:          time.Now(),
	}
	switch a.Type {
	case "request_review":
		job.Type = "review"
	case "request_split":
		job.Type = "split"
		if a.Create {
			return "\n- A collaborator can use `@" + r.cfg.BotHandle + " /accept` to create saved issues."
		}
	case "request_issue_analysis":
		job.Type = "issue"
		job.PriorBotReply = priorBotReply(r.tracker, ctx, parent)
		job.HeadSHA, job.BaseSHA = "", ""
	default:
		return ""
	}
	job.DeliveryID = parent.DeliveryID + ":dispatch:" + a.Type
	job.ParentKey = parent.JobKey
	job.JobKey = dedup.JobKey(job.Owner, job.Repo, job.PRNumber, job.HeadSHA)

	// Refresh PR state: review the current head, and don't enqueue for a PR
	// that went draft/merged/closed since the mention.
	if job.Type != "issue" {
		pctx, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
		info, err := r.gh.GetPRMetadata(pctx, parent.InstallationID, parent.Owner, parent.Repo, parent.PRNumber)
		cancel()
		if err == nil {
			if info.Merged || info.Closed {
				return fmt.Sprintf("\n- `%s` skipped — the PR is now closed/merged.", a.Type)
			}
			if info.IsDraft {
				return fmt.Sprintf("\n- `%s` skipped — the PR is currently a draft.", a.Type)
			}
			job.HeadSHA, job.BaseSHA = info.HeadSHA, info.BaseSHA
			job.Title, job.Body, job.Author = info.Title, info.Body, info.Author
			job.JobKey = dedup.JobKey(job.Owner, job.Repo, job.PRNumber, job.HeadSHA)
		} else {
			slog.Warn("respond: PR refresh failed, dispatching with stale SHA", "job", parent.JobKey, "error", err)
		}
	}

	ctx2, started, ok := r.d.TryStart(ctx, job)
	if !ok {
		return fmt.Sprintf("\n- a `%s` job is already in flight for this %s.", a.Type, prOrIssue(job.IsPR()))
	}

	hasCheck := queueStatus(ctx2, r.gh, r.cfg, started)
	if !hasCheck && started.PendingCommentID == 0 {
		pendingCtx, cancel := context.WithTimeout(context.Background(), r.cfg.CommentTimeout)
		id, err := r.gh.PostPendingComment(pendingCtx, job.InstallationID, job.Owner, job.Repo, job.PRNumber,
			queuedBody(started, jobBudget(r.cfg, *started)))
		cancel()
		if err == nil {
			started.PendingCommentID = id
		}
	}
	syncJobRuntimeFields(r.d, started)

	if !r.q.Submit(ctx2, *started) {
		rollbackUnqueuedJob(r.gh, r.cfg, started)
		r.d.Done(*started)
		return fmt.Sprintf("\n- `%s` couldn't be queued — try again in a bit.", a.Type)
	}

	slog.Info("respond: dispatched job", "parent", parent.JobKey, "job", job.JobKey, "type", job.Type,
		"split_create", job.SplitCreate, "sha", job.HeadSHA)
	return ""
}

func prOrIssue(isPR bool) string {
	if isPR {
		return "PR"
	}
	return "issue"
}
