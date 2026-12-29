package github

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	gh "github.com/google/go-github/v88/github"
)

var closesIssue = regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|close[sd]?|resolve[sd]?)\s+#([1-9][0-9]{0,8})\b`)

// Never follow arbitrary URLs, cross-repository references, review comments,
// check logs or PRs masquerading as issues. Failure to fetch is optional.
func (c *Client) IntentContext(ctx context.Context, j *domain.Review, checks bool) string {
	client := c.installationClient(ctx, j.InstallationID)
	var out strings.Builder
	seen := map[int]bool{}
	for _, match := range closesIssue.FindAllStringSubmatch(j.Body, 6) {
		n, _ := strconv.Atoi(match[1])
		if seen[n] || len(seen) >= 2 || ctx.Err() != nil {
			continue
		}
		seen[n] = true
		issue, _, err := client.Issues.Get(ctx, j.Owner, j.Repo, n)
		if err != nil || issue.IsPullRequest() {
			continue
		}
		fmt.Fprintf(&out, "Issue #%d %s\n%s\n", n, boundedFeedback(redactSecrets(issue.GetTitle()), 200), boundedFeedback(redactSecrets(issue.GetBody()), 2000))
	}
	if checks && ctx.Err() == nil {
		runs, _, err := client.Checks.ListCheckRunsForRef(ctx, j.Owner, j.Repo, j.HeadSHA, &gh.ListCheckRunsOptions{ListOptions: gh.ListOptions{PerPage: 30}})
		if err == nil {
			for _, run := range runs.CheckRuns {
				if run.GetHeadSHA() != j.HeadSHA || run.GetName() == "elyoraa" || run.GetConclusion() != "failure" {
					continue
				}
				fmt.Fprintf(&out, "Failed CI check: %s\n", boundedFeedback(redactSecrets(run.GetName()), 120))
			}
		}
	}
	return out.String()
}

func (c *Client) ReplyInline(ctx context.Context, j domain.Review, body string) (int64, error) {
	comment, _, err := c.installationClient(ctx, j.InstallationID).PullRequests.CreateCommentInReplyTo(ctx, j.Owner, j.Repo, j.PRNumber, TruncateGitHubBody(redactSecrets(body)), j.TriggerCommentID)
	if err != nil {
		return 0, err
	}
	return comment.GetID(), nil
}

func (c *Client) QueueCheck(ctx context.Context, j domain.Review) (int64, error) {
	run, _, err := c.installationClient(ctx, j.InstallationID).Checks.CreateCheckRun(ctx, j.Owner, j.Repo, gh.CreateCheckRunOptions{Name: "elyoraa", HeadSHA: j.HeadSHA, Status: gh.Ptr("queued"), ExternalID: gh.Ptr(j.DeliveryID)})
	if err != nil {
		return 0, err
	}
	return run.GetID(), nil
}

func (c *Client) UpdateCheck(j domain.Review, conclusion, summary string) {
	if j.CheckRunID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := gh.UpdateCheckRunOptions{Name: "elyoraa", Status: gh.Ptr("in_progress")}
	if conclusion != "" {
		opts.Status = gh.Ptr("completed")
		opts.Conclusion = &conclusion
		opts.CompletedAt = &gh.Timestamp{Time: time.Now()}
		opts.Output = &gh.CheckRunOutput{Title: gh.Ptr("Elyoraa"), Summary: gh.Ptr(redactSecrets(summary))}
	}
	_, _, err := c.installationClient(ctx, j.InstallationID).Checks.UpdateCheckRun(ctx, j.Owner, j.Repo, j.CheckRunID, opts)
	if err != nil {
		slog.Warn("check update failed", "id", j.CheckRunID, "error", err)
	}
}

// DefaultPolicy bootstraps policy on replicas without a local clone.
func (c *Client) DefaultPolicy(ctx context.Context, id int64, owner, repo string) ([]byte, error) {
	file, _, resp, err := c.installationClient(ctx, id).Repositories.GetContents(ctx, owner, repo, ".elyoraa.yml", nil)
	if err != nil {
		if resp != nil && resp.StatusCode == 404 {
			return nil, nil
		}
		return nil, err
	}
	if file == nil || file.GetType() != "file" {
		return nil, fmt.Errorf("invalid repository policy")
	}
	s, err := file.GetContent()
	return []byte(s), err
}
