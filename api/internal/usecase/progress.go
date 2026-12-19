package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// One fresh review only. Never feed checkpoints into another model session.
type reviewProgress struct {
	intent                  string
	guidelines              string
	totalCalls, retractions int
	cachedPath, cachedDiff  string
	observation             *queue.ReviewAttempt // written by the runner only
	check                   *checkController     // coalesced in-progress Check Run updates
	startedAt               time.Time
	base, head              string
	patches                 map[string]string // omitted PR patches, indexed by exact manifest path
	offsets                 map[string]int    // bytes served during this attempt, removed at EOF
	mu                      sync.Mutex
	paths                   map[string]bool
	comments                []domain.Comment
	deadline                time.Time
	calls                   int
}

func newReviewProgress(pr *github.PRInfo) *reviewProgress {
	p := &reviewProgress{paths: map[string]bool{}, base: pr.BaseSHA, head: pr.HeadSHA}
	for _, f := range pr.Files {
		p.paths[f.Path] = false
	}
	return p
}

func (p *reviewProgress) start(deadline time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offsets = make(map[string]int, len(p.patches))
	for path := range p.patches {
		p.offsets[path] = 0
	}
	p.deadline = deadline
	p.calls = 0
}

// Keep the clock separate from repository content in the MCP response.
// Reports current-run evidence progress only — never prior rounds or judgments.
func (p *reviewProgress) reminder() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++

	left := time.Until(p.deadline)
	totalFiles := len(p.paths)
	checkpointed := 0
	for _, done := range p.paths {
		if done {
			checkpointed++
		}
	}
	awaiting := len(p.offsets)
	remBytes := 0
	for path, next := range p.offsets {
		if patch := p.patches[path]; len(patch) > next {
			remBytes += len(patch) - next
		}
	}
	if left <= 30*time.Second {
		if awaiting > 0 {
			return fmt.Sprintf("Review time nearly exhausted (%d/%d files checkpointed, %d still awaiting patch delivery). Return final JSON now, marked partial if incomplete.", checkpointed, totalFiles, awaiting)
		}
		return "Review time nearly exhausted. Return final JSON now, marked partial if incomplete."
	}
	if p.calls%5 == 0 {
		if awaiting > 0 {
			return fmt.Sprintf("%d seconds left before finalization. %d/%d files checkpointed; %d awaiting patch delivery (%d KiB known remaining). Checkpoint completed work and prioritize unseen files before continuing.", int(left.Seconds()), checkpointed, totalFiles, awaiting, (remBytes+1023)/1024)
		}
		return fmt.Sprintf("%d seconds left. %d/%d files checkpointed. Checkpoint completed work before continuing.", int(left.Seconds()), checkpointed, totalFiles)
	}
	return ""
}

func (p *reviewProgress) save(raw json.RawMessage) (string, error) {
	var delta struct {
		domain.Output
		Retract *struct {
			Path      string
			Line      int
			Body      string
			Rationale string
		} `json:"retract"`
	}
	if err := json.Unmarshal(raw, &delta); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Until(p.deadline) <= 0 {
		return "", errors.New("attempt expired")
	}
	if x := delta.Retract; x != nil {
		reason := strings.TrimSpace(x.Rationale)
		if len(reason) < 20 || len(reason) > 1200 || len(delta.FilesReviewed)+len(delta.Comments) != 0 {
			return "", errors.New("send one retraction with a specific disproof rationale (20–1200 bytes)")
		}
		match := -1
		for i, c := range p.comments {
			if c.Path == x.Path && c.Line == x.Line && c.Body == x.Body {
				if match >= 0 {
					return "", errors.New("ambiguous checkpoint")
				}
				match = i
			}
		}
		if match < 0 {
			return "", errors.New("no matching saved finding")
		}
		p.comments = slices.Delete(p.comments, match, match+1)
		p.retractions++
		return "Retracted the disproven finding. Continue the independent review.", nil
	}
	if len(delta.FilesReviewed)+len(delta.Comments) == 0 {
		return "", errors.New("empty checkpoint")
	}
	for _, path := range delta.FilesReviewed {
		if _, ok := p.paths[path]; !ok {
			return "", errors.New("unknown changed file")
		}
		if _, pending := p.offsets[path]; pending {
			return "", errors.New("retrieve the complete scoped diff before checkpointing this path")
		}
	}
	if len(p.comments)+len(delta.Comments) > 30 {
		return "", errors.New("checkpoint limit reached")
	}
	for _, c := range delta.Comments {
		if _, ok := p.paths[c.Path]; !ok || c.Line < 1 || strings.TrimSpace(c.Body) == "" || len(c.Body)+len(c.Verification)+len(c.RootCause)+len(c.Baseline) > 1200 || !slices.Contains([]string{"high", "medium", "low"}, c.Severity) {
			return "", errors.New("invalid checkpoint comment")
		}
	}
	for _, path := range delta.FilesReviewed {
		p.paths[path] = true
	}
	for _, c := range delta.Comments {
		if !slices.Contains(p.comments, c) {
			p.comments = append(p.comments, c)
		}
	}
	p.calls = 0
	done := 0
	for _, ok := range p.paths {
		if ok {
			done++
		}
	}
	total := len(p.paths)
	check := p.check
	started := p.startedAt
	p.mu.Unlock()
	if check != nil && !started.IsZero() {
		check.progress(done, total, time.Since(started))
	}
	p.mu.Lock()
	return fmt.Sprintf("Saved. %d seconds left. Finish now if close to the limit.", int(time.Until(p.deadline).Seconds())), nil
}

func (p *reviewProgress) snapshot() *domain.Output {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := &domain.Output{Comments: slices.Clone(p.comments)}
	for path, done := range p.paths {
		if done {
			out.FilesReviewed = append(out.FilesReviewed, path)
		}
	}
	if len(out.FilesReviewed)+len(out.Comments) == 0 {
		return nil
	}
	return out
}

func fullCoverage(pr *github.PRInfo, review *domain.Output) bool {
	if pr.FilesTruncated || len(pr.Files) == 0 || review.Partial {
		return false
	}
	for _, f := range pr.Files {
		if !slices.Contains(review.FilesReviewed, f.Path) {
			return false
		}
	}
	for _, pass := range []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"} {
		if !slices.Contains(review.PassesCompleted, pass) {
			return false
		}
	}
	return true
}

// Keep partial results outside the GitHub review history so they cannot
// displace the last complete review or change its verdict.
func (r *ReviewUsecase) postPartial(ctx context.Context, j domain.Review, worktree string, pr *github.PRInfo, out *domain.Output, reason string) error {
	return r.postPartialForCategory(ctx, j, worktree, pr, out, reason, "evidence", nil)
}

func (r *ReviewUsecase) postPartialForCategory(ctx context.Context, j domain.Review, worktree string, pr *github.PRInfo, out *domain.Output, reason, category string, unresolved []resolvedFinding) error {
	if r.metrics != nil {
		r.metrics.IncReviewPartial(category)
	}
	var body string
	switch category {
	case "location":
		body = locationPartialBody(pr, out, unresolved, reason)
	case "provider":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nRetry with `@%s /review` once the model provider is available.", r.cfg.BotHandle)
	case "budget":
		body = partialBody(pr, out, reason) + "\n\n" + r.splitSuggestion() + r.stackHint(ctx, worktree, &j, pr)
	default:
		body = partialBody(pr, out, reason) + "\n\n" + r.splitSuggestion() + r.stackHint(ctx, worktree, &j, pr)
	}
	if err := r.verifyTarget(ctx, &j, pr); err != nil {
		return err
	}
	return r.postIncomplete(ctx, j, body, "partial review posted. "+reason)
}

func locationPartialBody(pr *github.PRInfo, out *domain.Output, unresolved []resolvedFinding, reason string) string {
	var b strings.Builder
	done := 0
	for _, f := range pr.Files {
		if slices.Contains(out.FilesReviewed, f.Path) {
			done++
		}
	}
	fmt.Fprintf(&b, "### Review completed with a publication limitation\n\nI examined %d of %d listed files, but could not verify a valid location for every finding: %s\n", done, len(pr.Files), reason)
	if len(unresolved) > 0 {
		b.WriteString("\n**Unresolved finding locations**\n")
		for _, u := range unresolved {
			fmt.Fprintf(&b, "- **%s** `%s:%d` — %s\n", strings.ToUpper(u.Original.Severity), u.Original.Path, u.Original.Line, u.ReasonDetail)
		}
	}
	for _, c := range out.Comments {
		if b.Len()+len(c.Markdown())+len(c.Path) > 55000 {
			b.WriteString("\n\nAdditional findings omitted for length.")
			break
		}
		fmt.Fprintf(&b, "\n\n- **%s** `%s`", strings.ToUpper(c.Severity), c.Path)
		if c.Line > 0 {
			fmt.Fprintf(&b, ":%d", c.Line)
		}
		fmt.Fprintf(&b, " — %s", c.Markdown())
	}
	b.WriteString("\n\nNo approval was submitted because one or more finding locations could not be verified.")
	return b.String()
}

func (r *ReviewUsecase) splitSuggestion() string {
	return fmt.Sprintf("Reply `@%s /split` for a proposed breakdown. For a stacked PR, check that the base is the intended parent branch before retrying.", r.cfg.BotHandle)
}

func (r *ReviewUsecase) incompleteManifestBody(pr *github.PRInfo) string {
	return r.incompleteManifestBodyWith(pr, 0)
}

func (r *ReviewUsecase) incompleteManifestBodyWith(pr *github.PRInfo, binaryFiles int) string {
	if !pr.FilesTruncated {
		return ""
	}
	reason := "GitHub returned an incomplete changed-file list."
	if pr.ReviewableFiles > r.cfg.MaxChangedFiles && r.cfg.MaxChangedFiles > 0 {
		binaryNote := ""
		if binaryFiles > 0 {
			binaryNote = fmt.Sprintf(" (%d binary/zero-text-patch assets)", binaryFiles)
		}
		reason = fmt.Sprintf("This PR changes %d files%s. The server limit is %d. A full review requires a smaller diff or MAX_CHANGED_FILES of at least %d.", pr.ReviewableFiles, binaryNote, r.cfg.MaxChangedFiles, pr.ReviewableFiles)
	}
	return "**Review skipped — no verdict.** " + reason + "\n\n" + r.splitSuggestion()
}

func (r *ReviewUsecase) postIncomplete(ctx context.Context, j domain.Review, body, reason string) error {
	err := r.publishResult(ctx, j, body)
	if errors.Is(err, queue.ErrJobCancelled) {
		return err
	}
	if err != nil {
		r.markFailed(ctx, j, "post incomplete review")
		return fmt.Errorf("post incomplete review: %w", err)
	}
	r.markFailed(ctx, j, reason)
	return errors.New("no verdict: " + reason)
}

// A proposal becomes actionable only after GitHub acknowledges the write.
func (r *ReviewUsecase) publishResult(ctx context.Context, j domain.Review, body string) error {
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	writeCtx, cancel := context.WithTimeout(ctx, r.cfg.CommentTimeout)
	defer cancel()
	if j.TriggerCommentID != 0 && j.IsRespond() {
		return r.gh.ReplyInline(writeCtx, j, body)
	}
	if j.PendingCommentID != 0 {
		return r.gh.EditComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
	}
	_, err := r.gh.PostPendingComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
	return err
}

func partialBody(pr *github.PRInfo, out *domain.Output, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Partial review — no verdict.** %s\n", reason)
	var done, left []string
	for _, f := range pr.Files {
		if slices.Contains(out.FilesReviewed, f.Path) {
			done = append(done, f.Path)
		} else {
			left = append(left, f.Path)
		}
	}
	fmt.Fprintf(&b, "\nReviewed %d of %d listed files.", len(done), len(pr.Files))
	if pr.FilesTruncated {
		b.WriteString(" The file list was truncated.")
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"Reviewed", done}, {"Remaining", left}} {
		if len(group.paths) > 0 {
			fmt.Fprintf(&b, "\n%s (up to 10 shown): %q", group.name, group.paths[:min(10, len(group.paths))])
		}
	}
	for _, c := range out.Comments {
		if b.Len()+len(c.Markdown())+len(c.Path) > 55000 {
			b.WriteString("\n\nAdditional findings omitted for length.")
			break
		}
		fmt.Fprintf(&b, "\n\n- **%s** `%s:%d` — %s", c.Severity, c.Path, c.Line, c.Markdown())
	}
	return b.String()
}
