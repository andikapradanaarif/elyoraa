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
	base, head string
	patches    map[string]string // omitted PR patches, indexed by exact manifest path
	offsets    map[string]int    // bytes served during this attempt, removed at EOF
	mu         sync.Mutex
	paths      map[string]bool
	comments   []domain.Comment
	deadline   time.Time
	calls      int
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
func (p *reviewProgress) reminder() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	left := time.Until(p.deadline)
	if left <= 30*time.Second {
		return "Review time nearly exhausted. Return final JSON now, marked partial if incomplete."
	}
	if p.calls%5 == 0 {
		return fmt.Sprintf("%d seconds left. Checkpoint completed work before continuing.", int(left.Seconds()))
	}
	return ""
}

func (p *reviewProgress) save(raw json.RawMessage) (string, error) {
	var delta domain.Output
	if err := json.Unmarshal(raw, &delta); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Until(p.deadline) <= 0 {
		return "", errors.New("attempt expired")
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
func (r *ReviewUsecase) postPartial(ctx context.Context, j domain.Review, pr *github.PRInfo, out *domain.Output, reason string) error {
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	body := partialBody(pr, out, reason)
	var err error
	if j.PendingCommentID != 0 {
		err = r.gh.EditComment(ctx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
	} else {
		_, err = r.gh.PostPendingComment(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
	}
	if err != nil {
		r.markFailed(ctx, j, "post partial review")
		return fmt.Errorf("post partial review: %w", err)
	}
	r.markFailed(ctx, j, "partial review posted")
	return errors.New("partial review posted without verdict")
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
	b.WriteString("\n\nRe-mention me for a fresh review or split the PR into smaller changes.")
	return b.String()
}
