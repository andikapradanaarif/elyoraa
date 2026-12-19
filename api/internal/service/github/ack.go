package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	gh "github.com/google/go-github/v88/github"
)

// ErrReactionUnsupported is returned when a GitHub trigger surface (such as
// a submitted pull_request_review body) has no REST reactions endpoint.
var ErrReactionUnsupported = errors.New("reactions are not supported on this GitHub target")

// validReactionContents enumerates GitHub's supported REST reaction values.
// https://docs.github.com/rest/reactions?apiVersion=2022-11-28
var validReactionContents = map[string]bool{
	"+1": true, "-1": true, "laugh": true, "confused": true,
	"heart": true, "hooray": true, "rocket": true, "eyes": true,
}

// AddReaction adds a GitHub-supported reaction to the exact triggering target.
// HTTP 200 (already reacted) and HTTP 201 (created) both return success.
// Returns ErrReactionUnsupported for pull_request_review bodies.
func (c *Client) AddReaction(ctx context.Context, installationID int64, owner, repo, targetKind string, targetID int64, prNumber int, content string) (int64, error) {
	if !validReactionContents[content] {
		return 0, fmt.Errorf("unsupported reaction content %q", content)
	}
	client := c.installationClient(ctx, installationID)
	var reaction *gh.Reaction
	var err error
	switch targetKind {
	case "issue_comment":
		if targetID <= 0 {
			return 0, errors.New("missing issue comment id")
		}
		reaction, _, err = client.Reactions.CreateIssueCommentReaction(ctx, owner, repo, targetID, content)
	case "pr_review_comment":
		if targetID <= 0 {
			return 0, errors.New("missing review comment id")
		}
		reaction, _, err = client.Reactions.CreatePullRequestCommentReaction(ctx, owner, repo, targetID, content)
	case "issue":
		if prNumber <= 0 {
			return 0, errors.New("missing issue number")
		}
		reaction, _, err = client.Reactions.CreateIssueReaction(ctx, owner, repo, prNumber, content)
	case "pr_review":
		return 0, ErrReactionUnsupported
	default:
		return 0, ErrReactionUnsupported
	}
	if err != nil {
		return 0, fmt.Errorf("create %s reaction: %w", targetKind, err)
	}
	return reaction.GetID(), nil
}

// RemoveReaction removes only a specific bot-owned reaction ID. It never
// enumerates or deletes reactions belonging to other users or apps.
func (c *Client) RemoveReaction(ctx context.Context, installationID int64, owner, repo, targetKind string, targetID int64, prNumber int, reactionID int64) error {
	if reactionID <= 0 {
		return nil
	}
	client := c.installationClient(ctx, installationID)
	var err error
	switch targetKind {
	case "issue_comment":
		if targetID <= 0 {
			return nil
		}
		_, err = client.Reactions.DeleteIssueCommentReaction(ctx, owner, repo, targetID, reactionID)
	case "pr_review_comment":
		if targetID <= 0 {
			return nil
		}
		_, err = client.Reactions.DeletePullRequestCommentReaction(ctx, owner, repo, targetID, reactionID)
	case "issue":
		if prNumber <= 0 {
			return nil
		}
		_, err = client.Reactions.DeleteIssueReaction(ctx, owner, repo, prNumber, reactionID)
	default:
		return nil
	}
	if err != nil {
		var ghErr *gh.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil && ghErr.Response.StatusCode == http.StatusNotFound {
			return nil // already deleted
		}
		return fmt.Errorf("delete %s reaction: %w", targetKind, err)
	}
	return nil
}

// PostFeedbackComment posts a concise operational message on the thread root
// (for inline PR review comments) or as an issue/PR comment. All text passes
// through redactSecrets.
func (c *Client) PostFeedbackComment(ctx context.Context, installationID int64, owner, repo string, number int, replyToID int64, body string) (int64, error) {
	client := c.installationClient(ctx, installationID)
	safe := redactSecrets(body)
	if replyToID > 0 {
		cm, _, err := client.PullRequests.CreateCommentInReplyTo(ctx, owner, repo, number, safe, replyToID)
		if err != nil {
			return 0, fmt.Errorf("reply inline feedback: %w", err)
		}
		return cm.GetID(), nil
	}
	cm, _, err := client.Issues.CreateComment(ctx, owner, repo, number, &gh.IssueComment{Body: gh.Ptr(safe)})
	if err != nil {
		return 0, fmt.Errorf("post feedback comment: %w", err)
	}
	return cm.GetID(), nil
}

// QueueCheckWithURL creates a queued Check Run and returns its ID and HTML URL.
func (c *Client) QueueCheckWithURL(ctx context.Context, j domain.Review) (int64, string, error) {
	opts := gh.CreateCheckRunOptions{
		Name:       "elyoraa",
		HeadSHA:    j.HeadSHA,
		Status:     gh.Ptr("queued"),
		ExternalID: gh.Ptr(j.DeliveryID),
		Output: &gh.CheckRunOutput{
			Title:   gh.Ptr("Elyoraa"),
			Summary: gh.Ptr("Review request accepted. Waiting for an available reviewer."),
		},
	}
	run, _, err := c.installationClient(ctx, j.InstallationID).Checks.CreateCheckRun(ctx, j.Owner, j.Repo, opts)
	if err != nil {
		return 0, "", err
	}
	return run.GetID(), run.GetHTMLURL(), nil
}

// UpdateCheckWithSummary updates a Check Run's status, optional conclusion,
// and summary output. Empty conclusion leaves the check in_progress.
func (c *Client) UpdateCheckWithSummary(ctx context.Context, j domain.Review, conclusion, summary string) error {
	if j.CheckRunID == 0 {
		return nil
	}
	opts := gh.UpdateCheckRunOptions{
		Name:   "elyoraa",
		Status: gh.Ptr("in_progress"),
	}
	if summary != "" {
		opts.Output = &gh.CheckRunOutput{
			Title:   gh.Ptr("Elyoraa"),
			Summary: gh.Ptr(redactSecrets(summary)),
		}
	}
	if conclusion != "" {
		opts.Status = gh.Ptr("completed")
		opts.Conclusion = &conclusion
		opts.CompletedAt = &gh.Timestamp{Time: time.Now()}
		if opts.Output == nil {
			opts.Output = &gh.CheckRunOutput{Title: gh.Ptr("Elyoraa"), Summary: gh.Ptr(redactSecrets(summary))}
		}
	}
	_, _, err := c.installationClient(ctx, j.InstallationID).Checks.UpdateCheckRun(ctx, j.Owner, j.Repo, j.CheckRunID, opts)
	if err != nil {
		slog.Warn("check update failed", "id", j.CheckRunID, "conclusion", conclusion, "error", err)
	}
	return err
}

// FindMarkedReview searches recent bot-authored reviews for an exact hidden
// publication marker so uncertain network outcomes never post a duplicate.
func (c *Client) FindMarkedReview(ctx context.Context, installationID int64, owner, repo string, number int, botHandle, headSHA, marker string) (int64, bool, error) {
	if botHandle == "" || marker == "" {
		return 0, false, nil
	}
	client := c.installationClient(ctx, installationID)
	wantLogin := strings.ToLower(strings.TrimPrefix(botHandle, "@")) + "[bot]"
	// Check last page(s) first since the review was just attempted.
	firstPage, resp, err := client.PullRequests.ListReviews(ctx, owner, repo, number, &gh.ListOptions{Page: 1, PerPage: 100})
	if err != nil {
		return 0, false, fmt.Errorf("list reviews for reconcile: %w", err)
	}
	scan := func(rvs []*gh.PullRequestReview) (int64, bool) {
		for _, rv := range rvs {
			if strings.EqualFold(rv.GetUser().GetLogin(), wantLogin) &&
				(headSHA == "" || rv.GetCommitID() == headSHA) &&
				strings.Contains(rv.GetBody(), marker) {
				return rv.GetID(), true
			}
		}
		return 0, false
	}
	if id, ok := scan(firstPage); ok {
		return id, true, nil
	}
	for page := resp.LastPage; page > 1 && page >= resp.LastPage-2; page-- {
		rvs, _, err := client.PullRequests.ListReviews(ctx, owner, repo, number, &gh.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return 0, false, fmt.Errorf("list reviews page %d for reconcile: %w", page, err)
		}
		if id, ok := scan(rvs); ok {
			return id, true, nil
		}
	}
	return 0, false, nil
}
