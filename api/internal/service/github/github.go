package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	ghinst "github.com/bradleyfalzon/ghinstallation/v2"
	go_github "github.com/google/go-github/v88/github"
)

// Client wraps GitHub App auth and common PR operations.
type Client struct {
	installations sync.Map // installation ID -> *ghinst.Transport
	apps          *ghinst.AppsTransport
	baseURL       string
}

// PRInfo holds pull request metadata and patch data.
type PRInfo struct {
	Owner   string
	Repo    string
	Number  int
	Title   string
	Body    string
	Author  string
	BaseSHA string
	// MergeBaseSHA is the true merge-base of base and head — the point the
	// branch actually diverged at. BaseSHA is the base branch tip, which may
	// have moved since; all base-side content comparisons must use this.
	MergeBaseSHA string
	BaseRef      string
	// DefaultBranch is the repository's default branch reported by the API
	// on the PR payload itself — zero extra calls. It authoritatively
	// overrides a stale bare-clone HEAD symref after a branch rename.
	DefaultBranch string
	HeadSHA       string
	IsDraft       bool
	Merged        bool
	Closed        bool
	Labels        []string
	Files         []*FileInfo
	PatchText     string
	PatchTooBig   bool
	// FilesTruncated is true when the changed-file list hit the maxFiles cap,
	// so the real PR size is larger than what Files describes.
	ReviewableFiles    int
	FilesTruncated     bool
	ChangedFiles       int
	ExclusionsResolved bool // true once default-branch exclusion policy (incl. .gitattributes negation) populated MetadataOnly
}

// FileInfo holds per-file diff data.
type FileInfo struct {
	MetadataOnly bool
	PreviousPath string
	Path         string
	Patch        string
	Status       string
	Additions    int
	Deletions    int
}

// NewClient creates a GitHub App client from a private key file.
func NewClient(appID int64, privateKeyPath string) (*Client, error) {
	apps, err := ghinst.NewAppsTransportKeyFromFile(http.DefaultTransport, appID, privateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("github app transport: %w", err)
	}
	return &Client{apps: apps}, nil
}

// NewEnterpriseClient is like NewClient but for a GitHub Enterprise instance.
func NewEnterpriseClient(appID int64, privateKeyPath, baseURL string) (*Client, error) {
	c, err := NewClient(appID, privateKeyPath)
	if err != nil {
		return nil, err
	}
	if baseURL != "" {
		c.baseURL = strings.TrimSuffix(baseURL, "/")
		c.apps.BaseURL = c.baseURL
	}
	return c, nil
}

func (c *Client) installationTransport(installationID int64) *ghinst.Transport {
	if tr, ok := c.installations.Load(installationID); ok {
		return tr.(*ghinst.Transport)
	}
	// Token refresh writes BaseURL and Client on the wrapped app transport.
	apps := *c.apps
	tr, _ := c.installations.LoadOrStore(installationID, ghinst.NewFromAppsTransport(&apps, installationID))
	return tr.(*ghinst.Transport)
}

func (c *Client) installationClient(ctx context.Context, installationID int64) *go_github.Client {
	tr := c.installationTransport(installationID)
	httpClient := &http.Client{Transport: tr, Timeout: 30 * time.Second}

	opts := []go_github.ClientOptionsFunc{go_github.WithHTTPClient(httpClient)}
	if c.baseURL != "" {
		opts = append(opts, go_github.WithEnterpriseURLs(c.baseURL, c.baseURL+"/uploads"))
	}

	client, err := go_github.NewClient(opts...)
	if err != nil {
		// Should not happen with valid URL; fall back to a default client.
		slog.Error("github client", "error", err)
		client, _ = go_github.NewClient()
	}
	return client
}

// VerifyWebhookSignature validates the HMAC-SHA256 signature of a webhook payload.
func (c *Client) VerifyWebhookSignature(payload []byte, signature string, secret string) error {
	if !strings.HasPrefix(signature, "sha256=") {
		return fmt.Errorf("missing sha256= prefix")
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), sig) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

// InstallationToken returns a short-lived access token for git operations.
func (c *Client) InstallationToken(ctx context.Context, installationID int64) (string, error) {
	tr := c.installationTransport(installationID)
	tok, err := tr.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	return tok, nil
}

// FindInstallationID resolves the App's installation on a repository, using
// the App-level (JWT) transport — the console needs this before the first
// clone, when no per-repo installation ID is known yet.
func (c *Client) FindInstallationID(ctx context.Context, owner, repo string) (int64, error) {
	httpClient := &http.Client{Transport: c.apps, Timeout: 30 * time.Second}
	opts := []go_github.ClientOptionsFunc{go_github.WithHTTPClient(httpClient)}
	if c.baseURL != "" {
		opts = append(opts, go_github.WithEnterpriseURLs(c.baseURL, c.baseURL+"/uploads"))
	}
	client, err := go_github.NewClient(opts...)
	if err != nil {
		return 0, err
	}
	inst, resp, err := client.Apps.GetRepositoryInstallation(ctx, owner, repo)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return 0, fmt.Errorf("the GitHub App is not installed on %s/%s", owner, repo)
		}
		return 0, fmt.Errorf("find installation: %w", err)
	}
	return inst.GetID(), nil
}

// GetPRMetadata checks the current revision without downloading patches.
func (c *Client) GetPRMetadata(ctx context.Context, installationID int64, owner, repo string, number int) (*PRInfo, error) {
	client := c.installationClient(ctx, installationID)
	pr, _, err := client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get pr: %w", err)
	}

	info := &PRInfo{
		Owner:         owner,
		Repo:          repo,
		Number:        number,
		Title:         pr.GetTitle(),
		Body:          pr.GetBody(),
		Author:        pr.GetUser().GetLogin(),
		BaseSHA:       pr.GetBase().GetSHA(),
		BaseRef:       pr.GetBase().GetRef(),
		DefaultBranch: pr.GetBase().GetRepo().GetDefaultBranch(),
		HeadSHA:       pr.GetHead().GetSHA(),
		IsDraft:       pr.GetDraft(),
		ChangedFiles:  pr.GetChangedFiles(),
		Merged:        pr.GetMerged(),
		Closed:        pr.GetState() == "closed",
	}

	for _, label := range pr.Labels {
		info.Labels = append(info.Labels, label.GetName())
	}

	return info, nil
}

// GetPR fetches PR metadata and changed files with pagination.
func (c *Client) GetPR(ctx context.Context, installationID int64, owner, repo string, number int, maxPatchBytes, maxFiles int) (*PRInfo, error) {
	client := c.installationClient(ctx, installationID)

	info, err := c.GetPRMetadata(ctx, installationID, owner, repo, number)
	if err != nil {
		return nil, err
	}
	var files []*go_github.CommitFile
	page := 1
	for {
		pageFiles, resp, err := client.PullRequests.ListFiles(ctx, owner, repo, number, &go_github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, fmt.Errorf("list files: %w", err)
		}
		files = append(files, pageFiles...)
		if resp.NextPage == 0 {
			break
		}
		if len(files) >= maxFiles {
			info.FilesTruncated = true
			break
		}
		page = resp.NextPage
	}

	if len(files) > maxFiles {
		files = files[:maxFiles]
		info.PatchTooBig = true
		info.FilesTruncated = true
	}

	// GitHub may stop paginating at its own limit, even when our
	// configured manifest limit is larger.
	if info.ChangedFiles > 0 && len(files) != info.ChangedFiles {
		info.FilesTruncated = true
	}

	var patchBuilder strings.Builder
	for _, f := range files {
		fi := &FileInfo{
			Path:         f.GetFilename(),
			PreviousPath: f.GetPreviousFilename(),
			Patch:        f.GetPatch(),
			Status:       f.GetStatus(),
			Additions:    f.GetAdditions(),
			Deletions:    f.GetDeletions(),
		}
		// A nonempty API patch can still omit changed lines. Route it to
		// the pinned local Git diff instead of treating it as delivered.
		if f.Additions != nil && f.Deletions != nil && !completeChangedLines(fi) {
			fi.Patch = ""
		}
		info.Files = append(info.Files, fi)

		if fi.Patch == "" {
			continue
		}
		if info.PatchTooBig || patchBuilder.Len()+len(fi.Patch) > maxPatchBytes {
			info.PatchTooBig = true
			continue // keep the full manifest even when the prompt omits the patch
		}
		patchBuilder.WriteString(fmt.Sprintf("--- a/%s\n+++ b/%s\n", fi.Path, fi.Path))
		patchBuilder.WriteString(fi.Patch)
		patchBuilder.WriteString("\n")
	}

	info.PatchText = patchBuilder.String()
	if patchBuilder.Len() > maxPatchBytes {
		info.PatchTooBig = true
	}

	return info, nil
}

func completeChangedLines(file *FileInfo) bool {
	if file.Additions+file.Deletions == 0 || file.Patch == "" {
		return true
	}
	adds, removes := 0, 0
	hunk := false
	for line := range strings.SplitSeq(file.Patch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			hunk = true
			continue
		}
		if !hunk || line == "" {
			continue
		}
		switch line[0] {
		case '+':
			adds++
		case '-':
			removes++
		}
	}
	return hunk && adds == file.Additions && removes == file.Deletions
}

// PostReview posts a summary review with inline positional comments.
// state is one of "APPROVE", "REQUEST_CHANGES", or "COMMENT".
func (c *Client) PostReview(ctx context.Context, installationID int64, owner, repo string, number int, summary string, comments []FileComment, headSHA, state string) (int64, error) {
	client := c.installationClient(ctx, installationID)

	draftComments := make([]*go_github.DraftReviewComment, 0, len(comments))
	for _, cm := range comments {
		if cm.Line < 1 {
			continue
		}
		draftComments = append(draftComments, &go_github.DraftReviewComment{
			Path: go_github.Ptr(cm.Path),
			Line: go_github.Ptr(cm.Line),
			Side: go_github.Ptr("RIGHT"),
			Body: go_github.Ptr(TruncateGitHubBody(redactSecrets(cm.Body))),
		})
	}

	posted, _, err := client.PullRequests.CreateReview(ctx, owner, repo, number, &go_github.PullRequestReviewRequest{
		Body:     go_github.Ptr(TruncateGitHubBody(redactSecrets(summary))),
		Event:    go_github.Ptr(state),
		Comments: draftComments,
		CommitID: go_github.Ptr(headSHA),
	})
	if err != nil {
		return 0, fmt.Errorf("create review: %w", err)
	}
	return posted.GetID(), nil
}

// FileComment is a comment mapped to a diff line.
type FileComment struct {
	Path      string
	Side      string // "RIGHT" (default) or "LEFT"
	StartLine int    // optional multi-line start
	Line      int
	Body      string
}

// IssueComment is a single comment on an issue (or PR conversation).
type IssueComment struct {
	Association string
	ID          int64
	Author      string
	Body        string
	CreatedAt   time.Time
	IsBot       bool
}

// ReviewSummary is a submitted PR review (approval, changes-requested, or
// plain comment) — the review-level body, not its inline comments.
type ReviewSummary struct {
	Association string
	ID          int64
	Author      string
	IsBot       bool
	State       string // APPROVED, CHANGES_REQUESTED, COMMENTED, …
	Body        string
	SubmittedAt time.Time
}

// ListReviewSummaries returns submitted PR reviews, oldest first, capped at
// the newest 200 entries. GitHub paginates reviews oldest-first, so inspect the
// first response's LastPage and then walk backward; otherwise long-lived PRs
// silently lose the reviews and triggers that matter most.
func (c *Client) ListReviewSummaries(ctx context.Context, installationID int64, owner, repo string, number int) ([]ReviewSummary, error) {
	client := c.installationClient(ctx, installationID)

	first, resp, err := client.PullRequests.ListReviews(ctx, owner, repo, number, &go_github.ListOptions{Page: 1, PerPage: 100})
	if err != nil {
		return nil, fmt.Errorf("list reviews: %w", err)
	}
	lastPage := resp.LastPage
	if lastPage == 0 {
		lastPage = 1
	}
	pages := make([][]*go_github.PullRequestReview, 0, lastPage)
	for page := lastPage; page >= 1; page-- {
		var reviews []*go_github.PullRequestReview
		if page == 1 {
			reviews = first
		} else {
			var pageResp *go_github.Response
			reviews, pageResp, err = client.PullRequests.ListReviews(ctx, owner, repo, number, &go_github.ListOptions{Page: page, PerPage: 100})
			if err != nil {
				return nil, fmt.Errorf("list reviews page %d: %w", page, err)
			}
			_ = pageResp
		}
		pages = append(pages, reviews)
		count := 0
		for _, pg := range pages {
			count += len(pg)
		}
		if count >= 200 {
			break
		}
	}
	var out []ReviewSummary
	for i := len(pages) - 1; i >= 0; i-- {
		for _, rv := range pages[i] {
			author := rv.GetUser().GetLogin()
			out = append(out, ReviewSummary{
				ID:     rv.GetID(),
				Author: author, Association: rv.GetAuthorAssociation(),
				IsBot:       strings.HasSuffix(strings.ToLower(author), "[bot]"),
				State:       rv.GetState(),
				Body:        rv.GetBody(),
				SubmittedAt: rv.GetSubmittedAt().Time,
			})
		}
	}
	if len(out) > 200 {
		out = out[len(out)-200:]
	}
	return out, nil
}

// PullReviewComment is an inline comment left on a PR diff.
type PullReviewComment struct {
	Association string
	ID          int64
	Author      string
	IsBot       bool
	Path        string
	Line        int
	Body        string
	InReplyTo   int64 // parent comment ID when this is a reply in a thread
	CreatedAt   time.Time
}

// ListPullReviewComments returns inline PR review comments, oldest first,
// capped at the newest 300 entries. Pages are collected backward from LastPage
// for the same reason as review summaries.
func (c *Client) ListPullReviewComments(ctx context.Context, installationID int64, owner, repo string, number int) ([]PullReviewComment, error) {
	client := c.installationClient(ctx, installationID)

	first, resp, err := client.PullRequests.ListComments(ctx, owner, repo, number, &go_github.PullRequestListCommentsOptions{
		ListOptions: go_github.ListOptions{Page: 1, PerPage: 100},
	})
	if err != nil {
		return nil, fmt.Errorf("list review comments: %w", err)
	}
	lastPage := resp.LastPage
	if lastPage == 0 {
		lastPage = 1
	}
	pages := make([][]*go_github.PullRequestComment, 0, lastPage)
	for page := lastPage; page >= 1; page-- {
		var comments []*go_github.PullRequestComment
		if page == 1 {
			comments = first
		} else {
			comments, _, err = client.PullRequests.ListComments(ctx, owner, repo, number, &go_github.PullRequestListCommentsOptions{
				ListOptions: go_github.ListOptions{Page: page, PerPage: 100},
			})
			if err != nil {
				return nil, fmt.Errorf("list review comments page %d: %w", page, err)
			}
		}
		pages = append(pages, comments)
		count := 0
		for _, pg := range pages {
			count += len(pg)
		}
		if count >= 300 {
			break
		}
	}
	var out []PullReviewComment
	for i := len(pages) - 1; i >= 0; i-- {
		for _, cm := range pages[i] {
			author := cm.GetUser().GetLogin()
			// Outdated comments report Line==0 — OriginalLine keeps their
			// anchor instead of rendering `path:0`.
			line := cm.GetLine()
			if line == 0 {
				line = cm.GetOriginalLine()
			}
			out = append(out, PullReviewComment{
				ID:     cm.GetID(),
				Author: author, Association: cm.GetAuthorAssociation(),
				IsBot:     strings.HasSuffix(strings.ToLower(author), "[bot]"),
				Path:      cm.GetPath(),
				Line:      line,
				Body:      cm.GetBody(),
				InReplyTo: cm.GetInReplyTo(),
				CreatedAt: cm.GetCreatedAt().Time,
			})
		}
	}
	if len(out) > 300 {
		out = out[len(out)-300:]
	}
	return out, nil
}

// ListIssueComments returns the comment thread for an issue, oldest first
// among the newest bounded window. GitHub is queried newest-first so a thread
// with hundreds of comments does not drop recent replies, proposals, or
// trigger comments behind the historical cap.
func (c *Client) ListIssueComments(ctx context.Context, installationID int64, owner, repo string, number, maxComments, maxBytes int) ([]IssueComment, error) {
	client := c.installationClient(ctx, installationID)

	var newestFirst []IssueComment
	totalBytes := 0
	page := 1
	for len(newestFirst) < maxComments && totalBytes < maxBytes {
		comments, resp, err := client.Issues.ListComments(ctx, owner, repo, number, &go_github.IssueListCommentsOptions{
			Sort:        go_github.Ptr("created"),
			Direction:   go_github.Ptr("desc"),
			ListOptions: go_github.ListOptions{Page: page, PerPage: 100},
		})
		if err != nil {
			return nil, fmt.Errorf("list issue comments: %w", err)
		}
		for _, cm := range comments {
			if len(newestFirst) >= maxComments || totalBytes >= maxBytes {
				break
			}
			body := cm.GetBody()
			totalBytes += len(body)
			author := cm.GetUser().GetLogin()
			newestFirst = append(newestFirst, IssueComment{
				ID:     cm.GetID(),
				Author: author, Association: cm.GetAuthorAssociation(),
				Body:      body,
				CreatedAt: cm.GetCreatedAt().Time,
				IsBot:     strings.HasSuffix(strings.ToLower(author), "[bot]"),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		page = resp.NextPage
	}
	out := make([]IssueComment, 0, len(newestFirst))
	for i := len(newestFirst) - 1; i >= 0; i-- {
		out = append(out, newestFirst[i])
	}
	return out, nil
}

// CreatedIssue is a GitHub issue created by the bot.
type CreatedIssue struct {
	Number int
	URL    string
	Title  string
}

// CreateIssue creates a GitHub issue with the given title, body, and labels.
func (c *Client) CreateIssue(ctx context.Context, installationID int64, owner, repo, title, body string, labels []string) (*CreatedIssue, error) {
	client := c.installationClient(ctx, installationID)

	req := &go_github.IssueRequest{
		Title: go_github.Ptr(redactSecrets(title)),
		Body:  go_github.Ptr(TruncateGitHubBody(redactSecrets(body))),
	}
	if len(labels) > 0 {
		redactedLabels := make([]string, len(labels))
		for i, label := range labels {
			redactedLabels[i] = redactSecrets(label)
		}
		req.Labels = &redactedLabels
	}
	issue, _, err := client.Issues.Create(ctx, owner, repo, req)
	if err != nil {
		return nil, fmt.Errorf("create issue: %w", err)
	}
	return &CreatedIssue{Number: issue.GetNumber(), URL: issue.GetHTMLURL(), Title: issue.GetTitle()}, nil
}

// IsConfirmedIssueNotCreated reports whether GitHub returned a definitive
// client-side rejection for an issue-create request. Unlike a timeout or 5xx,
// such a response means the non-idempotent write was not accepted.
func IsConfirmedIssueNotCreated(err error) bool {
	var ghErr *go_github.ErrorResponse
	if !errors.As(err, &ghErr) || ghErr.Response == nil {
		return false
	}
	code := ghErr.Response.StatusCode
	return code >= 400 && code < 500 && code != http.StatusTooManyRequests
}

// ListLabels returns the names of all labels in the repository.
func (c *Client) ListLabels(ctx context.Context, installationID int64, owner, repo string) ([]string, error) {
	client := c.installationClient(ctx, installationID)

	var names []string
	page := 1
	for {
		labels, resp, err := client.Issues.ListLabels(ctx, owner, repo, &go_github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, fmt.Errorf("list labels: %w", err)
		}
		for _, l := range labels {
			names = append(names, l.GetName())
		}
		if resp.NextPage == 0 || page >= 10 {
			return names, nil
		}
		page = resp.NextPage
	}
}

// CreateLabel creates a label. No error is returned if it already exists.
func (c *Client) CreateLabel(ctx context.Context, installationID int64, owner, repo, name, color, description string) error {
	client := c.installationClient(ctx, installationID)
	_, _, err := client.Issues.CreateLabel(ctx, owner, repo, &go_github.Label{
		Name:        go_github.Ptr(name),
		Color:       go_github.Ptr(color),
		Description: go_github.Ptr(description),
	})
	if err != nil {
		var ghErr *go_github.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil && ghErr.Response.StatusCode == http.StatusUnprocessableEntity {
			return nil // already exists
		}
		return fmt.Errorf("create label %q: %w", name, err)
	}
	return nil
}

// labelAutoCreate is the vocabulary of labels the bot may create when missing,
// mapped to their GitHub default colors. Anything else is only applied when it
// already exists in the repository.
var labelAutoCreate = map[string]string{
	"elyoraa":          "ededed",
	"bug":              "d73a4a",
	"documentation":    "0075ca",
	"enhancement":      "a2eeef",
	"good first issue": "7057ff",
	"help wanted":      "008672",
	"question":         "d876e3",
	"refactor":         "1f6feb",
	"chore":            "ededed",
	"testing":          "bfdadc",
	"performance":      "f9d0c4",
	"security":         "e99695",
	"tech-debt":        "f9d0c4",
	"dependencies":     "0366d6",
	"ci":               "bfd4f2",
	"epic":             "3e4b9e",
}

// ResolveLabels maps suggested label names to labels that exist (or are
// safely auto-created) in the repo. Names that can't be matched or created are
// dropped. always contains labels that must be present (e.g. the bot tag).
// Returns nil on API failure so issue creation can proceed unlabeled.
func (c *Client) ResolveLabels(ctx context.Context, installationID int64, owner, repo string, always, suggested []string) map[string]string {
	existing, err := c.ListLabels(ctx, installationID, owner, repo)
	if err != nil {
		slog.Warn("could not list repo labels; creating issues unlabeled", "owner", owner, "repo", repo, "error", err)
		return nil
	}

	byLower := make(map[string]string, len(existing))
	for _, n := range existing {
		byLower[strings.ToLower(n)] = n
	}

	out := make(map[string]string)
	for i, name := range append(append([]string{}, always...), suggested...) {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		mandatory := i < len(always)
		lower := strings.ToLower(name)
		if actual, ok := byLower[lower]; ok {
			out[lower] = actual
			continue
		}
		color, ok := labelAutoCreate[lower]
		if !ok {
			if !mandatory {
				continue
			}
			color = "ededed"
		}
		if err := c.CreateLabel(ctx, installationID, owner, repo, name, color, "created by elyoraa"); err != nil {
			slog.Warn("could not create label", "owner", owner, "repo", repo, "label", name, "error", err)
			continue
		}
		byLower[lower] = name
		out[lower] = name
	}
	return out
}

// PriorReply is a threaded reply on a previous review finding.
type PriorReply struct {
	Author string
	Body   string
	IsBot  bool
}

// PriorFinding is one inline comment left by a previous bot review.
// OpenFinding is one still-open blocker carried inside the hidden
// machine-readable marker of a CHANGES_REQUESTED review. The marker makes
// the full open-finding set survive rounds even when a later review can no
// longer re-verify (or even re-read) an earlier finding.
type OpenFinding struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Body      string `json:"body"`
	CommentID int64  `json:"comment_id,omitempty"`
}

// OpenFindings is the hidden carry-over payload. IncompleteHistory records
// that the review could not recover its own prior history, so the next
// round must reach one review further back instead of trusting this set.
type OpenFindings struct {
	Findings          []OpenFinding `json:"findings"`
	IncompleteHistory bool          `json:"incomplete_history,omitempty"`
	// Truncated records that still-open findings were dropped by the
	// carry-over cap at publication time — the next round must fail closed
	// because it cannot know what it never received.
	Truncated bool `json:"truncated,omitempty"`
}

// openFindingsMarkerPrefix starts the hidden carry-over block. The payload
// is JSON produced by encoding/json, which escapes '<' and '>' — so "-->"
// can never occur inside it and the comment terminator is unambiguous.
const openFindingsMarkerPrefix = "<!-- elyoraa-open-v1 "

// RenderOpenFindingsMarker serializes the carry-over block for publication.
func RenderOpenFindingsMarker(o OpenFindings) string {
	raw, err := json.Marshal(o)
	if err != nil {
		return ""
	}
	return openFindingsMarkerPrefix + string(raw) + " -->"
}

// CompactOpenFindings re-renders the carry-over marker inside body with
// every finding body clipped to maxBody bytes (UTF-8-safe). It is the
// last-resort budget lever when a review full of verified findings nears
// GitHub's size cap: the carried metadata is redundancy for future rounds,
// while the visible findings are evidence that must never be clipped.
func CompactOpenFindings(body string, maxBody int) string {
	i := strings.LastIndex(body, openFindingsMarkerPrefix)
	if i < 0 {
		return body
	}
	rest := body[i+len(openFindingsMarkerPrefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		return body
	}
	payload, ok := ParseOpenFindings(body)
	if !ok {
		return body
	}
	changed := false
	for k := range payload.Findings {
		b := payload.Findings[k].Body
		if len(b) > maxBody {
			cut := maxBody
			for cut > 0 && !utf8.RuneStart(b[cut]) {
				cut--
			}
			payload.Findings[k].Body = b[:cut]
			changed = true
		}
	}
	if !changed {
		return body
	}
	return body[:i] + RenderOpenFindingsMarker(payload) + body[i+len(openFindingsMarkerPrefix)+end+len(" -->"):]
}

// ParseOpenFindings extracts the carry-over block from a review body.
func ParseOpenFindings(body string) (OpenFindings, bool) {
	var out OpenFindings
	// Only the FINAL marker is trusted: the server appends exactly one at
	// the end of the body, while anything earlier can be model prose or
	// quoted PR text spoofing the protocol.
	i := strings.LastIndex(body, openFindingsMarkerPrefix)
	if i < 0 {
		return out, false
	}
	rest := body[i+len(openFindingsMarkerPrefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		return out, false
	}
	if err := json.Unmarshal([]byte(rest[:end]), &out); err != nil {
		return out, false
	}
	return out, true
}

type PriorFinding struct {
	CommentID      int64
	ReviewID       int64
	Historical     bool
	Path           string
	Line           int
	Body           string
	Outdated       bool // the diff moved since the comment was posted
	Replies        []PriorReply
	DismissedBy    string
	DismissedAssoc string
	DismissedAt    time.Time
	DismissedRev   string
}

// ReviewRound records just the facts needed to detect repeated feedback.
type ReviewRound struct {
	Head             string
	ChangesRequested bool
	Paths            map[string]bool
}

// PreviousReview is the most recent bot-authored review on a PR, with its
// inline findings and any replies from the discussion.
type PreviousReview struct {
	// Newest first. A missing comment page can only shorten a path streak.
	Rounds      []ReviewRound
	FirstHead   string // earliest bot verdict, independent of the ten-round window
	FirstBody   string
	CommitID    string
	State       string
	Body        string
	SubmittedAt time.Time
	Findings    []PriorFinding
	Older       []PriorFinding
	Dismissed   []PriorFinding // kept strictly for post-discovery transparency; never sent to discovery
	// HistoryIncomplete is set when the latest review declares it could not
	// recover its own prior history AND the preceding review's open findings
	// could not be recovered either — the open-finding set is unknowable.
	HistoryIncomplete bool
}

// GetPreviousReview returns the most recent bot-authored review on the PR
// (matched by the bot handle when set), including the inline findings that
// belong to that review and their reply threads. Returns nil, nil when no
// prior bot review exists. Fetches at most maxFindings findings.
func (c *Client) GetPreviousReview(ctx context.Context, installationID int64, owner, repo string, number int, botHandle string, maxFindings int) (*PreviousReview, error) {
	client := c.installationClient(ctx, installationID)

	return previousReview(ctx, client, owner, repo, number, botHandle, maxFindings)
}

func previousReview(ctx context.Context, client *go_github.Client, owner, repo string, number int, botHandle string, maxFindings int) (*PreviousReview, error) {
	if botHandle == "" {
		return nil, nil
	}
	isOurBot := func(login string) bool { return strings.EqualFold(login, botHandle+"[bot]") }
	// GitHub lists reviews oldest first. Jump to the last page and walk
	// backwards, retaining only a bounded history of submitted verdicts.
	var reviews []*go_github.PullRequestReview
	var firstPageMatches []*go_github.PullRequestReview
	var first *go_github.PullRequestReview
	gap := false
	for page, requests := 1, 0; requests < 4; requests++ {
		rv, resp, err := client.PullRequests.ListReviews(ctx, owner, repo, number, &go_github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		var matches []*go_github.PullRequestReview
		for _, v := range rv {
			if isOurBot(v.GetUser().GetLogin()) && (v.GetState() == "CHANGES_REQUESTED" || v.GetState() == "APPROVED" || v.GetState() == "COMMENTED" && strings.Contains(v.GetBody(), "<!-- elyoraa-verdict -->")) {
				matches = append(matches, v)
			}
		}
		if page == 1 {
			firstPageMatches = matches
			if len(matches) > 0 {
				first = matches[0]
			}
			if resp.LastPage <= 1 {
				// The complete history is already in firstPageMatches. Leave
				// reviews empty so the fallback below assigns it exactly once;
				// duplicating the page would corrupt round/finding alignment.
				break
			}
			if resp.LastPage > 4 {
				// Missing intervening pages cannot establish a consecutive
				// sequence of verdicts. Keep page one as a fallback/baseline,
				// but do not mix it into rounds when newer bot history exists.
				gap = true
			}
			page = resp.LastPage
		} else {
			reviews = append(reviews, matches...)
			if page <= 2 {
				break
			}
			page--
		}
	}
	if len(reviews) == 0 {
		// A large human-only gap can push all recent bot verdicts outside the
		// backward scan. The checked first page is still valid history and must
		// not be discarded merely because LastPage is large.
		reviews = firstPageMatches
	} else if !gap {
		// With no page gap, page one is part of the consecutive oldest-first
		// review history rather than merely a fallback baseline.
		reviews = append(reviews, firstPageMatches...)
	}
	if len(reviews) == 0 {
		return nil, nil
	}
	sort.Slice(reviews, func(i, j int) bool {
		a, b := reviews[i], reviews[j]
		if a.GetSubmittedAt().Time.Equal(b.GetSubmittedAt().Time) {
			return a.GetID() > b.GetID()
		}
		return a.GetSubmittedAt().Time.After(b.GetSubmittedAt().Time)
	})
	latest := reviews[0]
	out := &PreviousReview{CommitID: latest.GetCommitID(), State: latest.GetState(), Body: latest.GetBody(), SubmittedAt: latest.GetSubmittedAt().Time}
	if !gap {
		first = reviews[len(reviews)-1]
	}
	if first != nil {
		out.FirstHead = first.GetCommitID()
		out.FirstBody = first.GetBody()
	}
	if maxFindings <= 0 {
		return out, nil
	}
	ids := map[int64]int{}
	for _, v := range reviews[:min(10, len(reviews))] {
		round := ReviewRound{Head: v.GetCommitID(), ChangesRequested: v.GetState() == "CHANGES_REQUESTED", Paths: map[string]bool{}}
		if round.ChangesRequested {
			ids[v.GetID()] = len(out.Rounds)
		}
		out.Rounds = append(out.Rounds, round)
	}
	if len(ids) == 0 {
		return out, nil
	}
	var comments []*go_github.PullRequestComment
	for page := 1; page <= 3; page++ {
		cm, resp, err := client.PullRequests.ListComments(ctx, owner, repo, number, &go_github.PullRequestListCommentsOptions{
			Sort: "created", Direction: "desc", ListOptions: go_github.ListOptions{Page: page, PerPage: 100},
		})
		if err != nil {
			return nil, fmt.Errorf("list review comments: %w", err)
		}
		comments = append(comments, cm...)
		if resp.NextPage == 0 {
			break
		}
		if page == 3 && latest.GetState() == "CHANGES_REQUESTED" {
			// A long discussion can push the actual findings outside the window.
			roots, _, err := client.PullRequests.ListReviewComments(ctx, owner, repo, number, latest.GetID(), &go_github.ListOptions{PerPage: 100})
			if err != nil {
				return nil, fmt.Errorf("list latest findings: %w", err)
			}
			comments = append(comments, roots...)
		}
	}
	reviewCommit := map[int64]string{}
	for _, v := range reviews {
		reviewCommit[v.GetID()] = v.GetCommitID()
	}
	type dismissalMeta struct {
		by, assoc string
		at        time.Time
	}
	dismissed := map[int64]dismissalMeta{}
	replies := map[int64][]PriorReply{}
	for _, cm := range comments {
		if parent := cm.GetInReplyTo(); parent != 0 && isDismissCommand(cm.GetBody(), botHandle) {
			switch cm.GetAuthorAssociation() {
			case "MEMBER", "OWNER", "COLLABORATOR":
				dismissed[parent] = dismissalMeta{by: cm.GetUser().GetLogin(), assoc: cm.GetAuthorAssociation(), at: cm.GetCreatedAt().Time}
			}
		}
		if parent := cm.GetInReplyTo(); parent != 0 && len(replies[parent]) < 3 {
			author := cm.GetUser().GetLogin()
			replies[parent] = append(replies[parent], PriorReply{Author: author, Body: boundedFeedback(cm.GetBody(), 1024), IsBot: strings.HasSuffix(strings.ToLower(author), "[bot]")})
		}
	}
	// capped records any finding dropped by the maxFindings budget: an
	// incomplete picture of open findings must fail closed downstream.
	capped := false
	seen := map[int64]bool{}
	for _, cm := range comments {
		id := cm.GetPullRequestReviewID()
		round, known := ids[id]
		if cm.GetInReplyTo() != 0 || !known || !isOurBot(cm.GetUser().GetLogin()) || seen[cm.GetID()] {
			continue
		}
		seen[cm.GetID()] = true
		line := cm.GetLine()
		if line == 0 {
			line = cm.GetOriginalLine()
		}
		finding := PriorFinding{
			CommentID: cm.GetID(), ReviewID: id,
			Path: cm.GetPath(), Line: line,
			Body: boundedFeedback(cm.GetBody(), 4096), Outdated: cm.Position == nil,
			Historical: id != latest.GetID(),
		}
		if dm, ok := dismissed[cm.GetID()]; ok {
			finding.DismissedBy = dm.by
			finding.DismissedAssoc = dm.assoc
			finding.DismissedAt = dm.at
			finding.DismissedRev = reviewCommit[id]
			if len(out.Dismissed) < maxFindings {
				out.Dismissed = append(out.Dismissed, finding)
			}
			continue
		}
		out.Rounds[round].Paths[cm.GetPath()] = true
		if finding.Historical {
			// Older-round comments are optional enrichment: overflowing the
			// cap loses context, never the current open set — it must not
			// fail the history closed.
			if len(out.Older) < maxFindings {
				out.Older = append(out.Older, finding)
			}
		} else if len(out.Findings) < maxFindings {
			finding.Replies = replies[cm.GetID()]
			out.Findings = append(out.Findings, finding)
		} else {
			capped = true
		}
	}

	// Inline comments are only half the publication: verified findings that
	// could not anchor inline — and every finding on a 422-fallback review —
	// live in the review body's summary section. Parse them back out so a
	// re-review re-verifies them like any other prior finding instead of
	// losing track of its own blockers.
	inlineKey := func(path string, line int, body string) string {
		return path + "\x00" + strconv.Itoa(line) + "\x00" + body
	}
	// Deduplication is per review: the same defect re-reported on a later
	// round is a separate round's finding, not a duplicate.
	byReview := map[int64]map[string]bool{}
	for _, f := range out.Findings {
		if byReview[f.ReviewID] == nil {
			byReview[f.ReviewID] = map[string]bool{}
		}
		byReview[f.ReviewID][inlineKey(f.Path, f.Line, f.Body)] = true
	}
	for _, f := range out.Older {
		if byReview[f.ReviewID] == nil {
			byReview[f.ReviewID] = map[string]bool{}
		}
		byReview[f.ReviewID][inlineKey(f.Path, f.Line, f.Body)] = true
	}
	for _, v := range reviews {
		round, tracked := ids[v.GetID()]
		if !tracked {
			continue
		}
		known := byReview[v.GetID()]
		if known == nil {
			known = map[string]bool{}
		}
		seen := map[string]bool{}
		for _, sf := range ParseSummaryFindings(v.GetBody()) {
			key := inlineKey(sf.Path, sf.Line, sf.Body)
			if known[key] || seen[key] {
				continue
			}
			seen[key] = true
			sf.ReviewID = v.GetID()
			out.Rounds[round].Paths[sf.Path] = true
			if v.GetID() != latest.GetID() {
				sf.Historical = true
				if len(out.Older) < maxFindings {
					out.Older = append(out.Older, sf)
				}
			} else if len(out.Findings) < maxFindings {
				out.Findings = append(out.Findings, sf)
			} else {
				capped = true
			}
		}
	}

	// The hidden carry-over block is authoritative for a review that has
	// one: it captures every verified finding whether it published inline
	// or in the body, plus still-open priors the round could not re-verify.
	// Without it a round that fails to re-read an earlier blocker publishes
	// only its own findings, and the NEXT round loses the original blocker.
	// Identity matching is exact: an explicit comment ID first, otherwise
	// the unambiguous (review, path, line, full normalized body) tuple. A
	// truncated-prefix key would collapse two distinct findings that happen
	// to share a lead-in — and a collision here decides whether a blocker
	// is carried or dropped.
	normBody := func(body string) string {
		return strings.ToLower(strings.Join(strings.Fields(body), " "))
	}
	exactKey := func(reviewID int64, path string, line int, body string) string {
		return fmt.Sprintf("%d\x00%s\x00%d\x00%s", reviewID, path, line, normBody(body))
	}
	sameFinding := func(a, b PriorFinding) bool {
		return a.Path == b.Path && a.Line == b.Line && normBody(a.Body) == normBody(b.Body)
	}
	extracted := append(append([]PriorFinding(nil), out.Findings...), out.Older...)
	// Dismissed threads join the enrichment LOOKUP only: a marker entry
	// published without its comment ID must still resolve onto the original
	// dismissed thread so it cannot resurface as open. They are never a
	// source of open findings themselves.
	lookup := append(append([]PriorFinding(nil), extracted...), out.Dismissed...)
	dismissedIDs := map[int64]bool{}
	for _, d := range out.Dismissed {
		dismissedIDs[d.CommentID] = true
	}
	// mergePayload converts one review's carry-over payload into prior
	// findings, enriching entries with the fuller inline/summary extraction
	// and routing dismissed threads into out.Dismissed.
	mergePayload := func(payload OpenFindings, reviewID int64) []PriorFinding {
		byID := map[int64]PriorFinding{}
		keyCount := map[string]int{}
		byKey := map[string]PriorFinding{}
		for _, f := range lookup {
			if f.CommentID != 0 {
				byID[f.CommentID] = f
			}
			k := exactKey(f.ReviewID, f.Path, f.Line, f.Body)
			keyCount[k]++
			byKey[k] = f
		}
		matched := map[string]bool{}
		var merged []PriorFinding
		for _, e := range payload.Findings {
			f := PriorFinding{Path: e.Path, Line: e.Line, Body: e.Body, CommentID: e.CommentID, ReviewID: reviewID}
			if x, ok := byID[e.CommentID]; e.CommentID != 0 && ok {
				// The inline/summary extraction carries the uncapped body and
				// the thread metadata — prefer it, keep the marker's identity.
				f.Body, f.Replies, f.Outdated = x.Body, x.Replies, x.Outdated
				matched[exactKey(x.ReviewID, x.Path, x.Line, x.Body)] = true
			} else if x, ok := byKey[exactKey(reviewID, e.Path, e.Line, e.Body)]; ok && keyCount[exactKey(reviewID, e.Path, e.Line, e.Body)] == 1 {
				// Positional enrichment is only trusted when exactly one
				// extracted finding shares the exact tuple — an ambiguous
				// match could lend the wrong thread identity to a finding.
				f.Body, f.Replies, f.Outdated = x.Body, x.Replies, x.Outdated
				if f.CommentID == 0 {
					f.CommentID = x.CommentID
				}
				matched[exactKey(x.ReviewID, x.Path, x.Line, x.Body)] = true
			}
			if dm, isDismissed := dismissed[f.CommentID]; f.CommentID != 0 && isDismissed {
				f.DismissedBy, f.DismissedAssoc, f.DismissedAt = dm.by, dm.assoc, dm.at
				f.DismissedRev = reviewCommit[reviewID]
				if !dismissedIDs[f.CommentID] && len(out.Dismissed) < maxFindings {
					dismissedIDs[f.CommentID] = true
					out.Dismissed = append(out.Dismissed, f)
				}
				continue
			}
			merged = append(merged, f)
		}
		// Findings the extraction recovered but the marker missed are kept:
		// the fail-safe direction is verifying more, not less.
		for _, x := range extracted {
			if x.ReviewID != reviewID {
				continue
			}
			k := exactKey(x.ReviewID, x.Path, x.Line, x.Body)
			if matched[k] {
				continue
			}
			dup := false
			for _, m := range merged {
				if sameFinding(m, x) {
					dup = true
					break
				}
			}
			if !dup {
				matched[k] = true
				merged = append(merged, x)
			}
		}
		return merged
	}
	// mergeIntoFindings dedupes additional open findings into out.Findings.
	mergeIntoFindings := func(extra []PriorFinding) {
		for _, f := range extra {
			dup := false
			for _, m := range out.Findings {
				if sameFinding(m, f) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			if len(out.Findings) < maxFindings {
				out.Findings = append(out.Findings, f)
			} else {
				capped = true
			}
		}
	}
	if payload, hasMarker := ParseOpenFindings(latest.GetBody()); hasMarker {
		out.Findings = mergePayload(payload, latest.GetID())
		if len(out.Findings) > maxFindings {
			out.Findings = out.Findings[:maxFindings]
			capped = true
		}
		if payload.Truncated {
			// The carry-over block itself admits it dropped open findings:
			// the set is knowingly incomplete regardless of what was parsed.
			capped = true
		}
		if payload.IncompleteHistory {
			// The latest review could not recover its own history — walk back
			// through earlier reviews until a complete baseline turns up.
			// Every CHANGES_REQUESTED round contributes its own open findings
			// along the way; a round that itself admitted incomplete history
			// can never be the end of the walk, and neither can loose older
			// comments attributed to it.
			resolved := false
			for _, v := range reviews[1:] {
				switch {
				case v.GetState() == "CHANGES_REQUESTED":
					if pp, ok := ParseOpenFindings(v.GetBody()); ok {
						mergeIntoFindings(mergePayload(pp, v.GetID()))
						switch {
						case pp.Truncated:
							// The round admits it dropped open findings — the
							// walk can never reach a complete baseline through
							// it, and further-back rounds are already merged
							// into its (truncated) carry-over by construction.
							out.HistoryIncomplete = true
							resolved = true
						case pp.IncompleteHistory:
							// Keep walking further back.
						default:
							resolved = true
						}
					} else {
						// Legacy review without a carry-over marker: only its
						// own extracted entries can speak for it.
						var extra []PriorFinding
						for _, f := range out.Older {
							if f.ReviewID == v.GetID() {
								extra = append(extra, f)
							}
						}
						hasEntries := len(extra) > 0
						for _, d := range out.Dismissed {
							if d.ReviewID == v.GetID() {
								hasEntries = true
								break
							}
						}
						if hasEntries {
							mergeIntoFindings(extra)
						} else {
							out.HistoryIncomplete = true
						}
						resolved = true
					}
				case v.GetState() == "APPROVED",
					v.GetState() == "COMMENTED" && strings.Contains(v.GetBody(), "<!-- elyoraa-verdict -->"):
					// A formal clean verdict is a complete baseline: nothing
					// before it can still be open.
					resolved = true
				}
				if resolved {
					break
				}
			}
			if !resolved && gap {
				// The fetched pages exhausted without a complete baseline —
				// skipped pages can still hide one.
				out.HistoryIncomplete = true
			}
		}
	}
	if capped {
		out.HistoryIncomplete = true
	}
	return out, nil
}

var summaryFindingsHeadingRe = regexp.MustCompile("(?m)^### Additional verified findings")
var summaryFindingHeaderRe = regexp.MustCompile(`(?m)^\*\*(HIGH|MEDIUM|LOW)\*\* \x{2014} `)
var summaryFileLineRe = regexp.MustCompile("^File: `([^`]+)`(?: \\(reported line (\\d+); not inline-anchored\\))?")

// ParseSummaryFindings extracts findings published in a review body's
// "### Additional verified findings" section — the rendering produced for
// verified findings that could not anchor inline (including 422-fallback
// reviews where every finding landed in the body). Parsing is deterministic
// against that exact rendering: a finding starts at a line beginning with
// "**SEVERITY** —", carries a 'File: `path`' line, and its body extends to
// the next finding header or the end of the section. Bodies are re-wrapped
// with the same "**SEVERITY**: " prefix inline comments carry so a finding
// that flips between inline and summary-only across rounds keeps a stable
// identity.
func ParseSummaryFindings(body string) []PriorFinding {
	loc := summaryFindingsHeadingRe.FindStringIndex(body)
	if loc == nil {
		return nil
	}
	section := body[loc[1]:]
	// The section ends only at a known footer — a finding body may itself
	// contain "###" headings or HTML comments, and cutting there would hide
	// every finding after it.
	end := len(section)
	for _, token := range []string{"\n### Suggested follow-up", "\n<!-- elyoraa-"} {
		if i := strings.Index(section, token); i >= 0 && i < end {
			end = i
		}
	}
	section = section[:end]

	type chunk struct {
		sev   string
		start int
		end   int
	}
	var chunks []chunk
	for _, m := range summaryFindingHeaderRe.FindAllStringSubmatchIndex(section, -1) {
		sev := section[m[2]:m[3]]
		if len(chunks) > 0 {
			chunks[len(chunks)-1].end = m[0]
		}
		chunks = append(chunks, chunk{sev: strings.ToUpper(sev), start: m[0], end: len(section)})
	}
	var out []PriorFinding
	for _, ch := range chunks {
		text := section[ch.start:ch.end]
		lines := strings.Split(text, "\n")
		path := ""
		line := 0
		fileAt := -1
		for i, ln := range lines {
			if fm := summaryFileLineRe.FindStringSubmatch(strings.TrimSpace(ln)); fm != nil {
				path = fm[1]
				if fm[2] != "" {
					line, _ = strconv.Atoi(fm[2])
				}
				fileAt = i
				break
			}
			if i > 6 {
				break
			}
		}
		if path == "" || fileAt < 0 {
			continue
		}
		findingBody := strings.TrimSpace(strings.Join(lines[fileAt+1:], "\n"))
		if findingBody == "" {
			continue
		}
		out = append(out, PriorFinding{
			Path: path,
			Line: line,
			Body: boundedFeedback("**"+ch.sev+"**: "+findingBody, 4096),
		})
	}
	return out
}

// isDismissCommand reports whether body starts with an authorized "@bot /dismiss"
// command (optionally followed by whitespace and a short rationale).
var githubFencedCodeBlockRe = regexp.MustCompile("(?s)(```[^\n]*\n.*?```|~~~[^\n]*\n.*?~~~)")

func stripNonActionableCommentMarkdown(body string) string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			continue
		}
		out = append(out, line)
	}
	return githubFencedCodeBlockRe.ReplaceAllString(strings.Join(out, "\n"), "\n")
}

func isDismissCommand(body, botHandle string) bool {
	if botHandle == "" {
		return false
	}
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(stripNonActionableCommentMarkdown(body))))
	return len(fields) >= 2 && fields[0] == "@"+strings.ToLower(strings.TrimPrefix(botHandle, "@")) && fields[1] == "/dismiss"
}

func boundedFeedback(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "") + "… [truncated]"
}

// PostPendingComment posts a temporary "Review in progress…" issue comment.
func (c *Client) PostPendingComment(ctx context.Context, installationID int64, owner, repo string, number int, body string) (int64, error) {
	client := c.installationClient(ctx, installationID)
	cm, _, err := client.Issues.CreateComment(ctx, owner, repo, number, &go_github.IssueComment{Body: go_github.Ptr(TruncateGitHubBody(redactSecrets(body)))})
	if err != nil {
		return 0, fmt.Errorf("create pending comment: %w", err)
	}
	return cm.GetID(), nil
}

// EditComment updates an existing issue/PR comment.
func (c *Client) EditComment(ctx context.Context, installationID int64, owner, repo string, commentID int64, body string) error {
	client := c.installationClient(ctx, installationID)
	_, _, err := client.Issues.EditComment(ctx, owner, repo, commentID, &go_github.IssueComment{Body: go_github.Ptr(TruncateGitHubBody(redactSecrets(body)))})
	if err != nil {
		return fmt.Errorf("edit comment: %w", err)
	}
	return nil
}

// DeleteComment removes an issue/PR comment.
func (c *Client) DeleteComment(ctx context.Context, installationID int64, owner, repo string, commentID int64) error {
	client := c.installationClient(ctx, installationID)
	_, err := client.Issues.DeleteComment(ctx, owner, repo, commentID)
	if err != nil {
		return fmt.Errorf("delete comment: %w", err)
	}
	return nil
}

// ValidReviewLocations checks head-side positions when GitHub supplied a
// hunk. Missing patches allow summary-only findings on known files.
func ValidReviewLocations(files []*FileInfo, comments []domain.Comment) bool {
	if len(comments) == 0 {
		return true
	}
	missing := map[string]bool{}
	for _, f := range files {
		if f.Patch == "" {
			missing[f.Path] = true
		}
	}
	lines := buildLineSet(files)
	for _, c := range comments {
		if !missing[c.Path] && !lines[positionKey{path: c.Path, line: c.Line}] {
			return false
		}
	}
	return true
}

// MapCommentsToPositions maps review comments (path+side+line) to GitHub diff positions.
func (c *Client) MapCommentsToPositions(files []*FileInfo, comments []domain.Comment) []FileComment {
	sideLines, sideLineHunks := BuildSideLineSetWithHunks(files)
	out := make([]FileComment, 0, len(comments))
	for _, cm := range comments {
		side := strings.ToUpper(strings.TrimSpace(cm.Side))
		if side != "LEFT" {
			side = "RIGHT"
		}
		key := SideLineKey{Path: cm.Path, Side: side, Line: cm.Line}
		if _, ok := sideLines[key]; !ok {
			continue
		}
		fc := FileComment{
			Path: cm.Path,
			Side: side,
			Line: cm.Line,
			Body: fmt.Sprintf("**%s**: %s", strings.ToUpper(cm.Severity), cm.Markdown()),
		}
		if cm.StartLine > 0 && cm.StartLine < cm.Line {
			startKey := SideLineKey{Path: cm.Path, Side: side, Line: cm.StartLine}
			if _, ok := sideLines[startKey]; ok && sideLineHunks[startKey] == sideLineHunks[key] {
				fc.StartLine = cm.StartLine
			}
		}
		out = append(out, fc)
	}
	// Sort by path then line for deterministic output.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Line < out[j].Line
	})
	return out
}

type positionKey struct {
	path string
	line int
}

// buildLineSet returns the set of (path, line) pairs that exist in the
// diff's new side, delegating to BuildSideLineSet so CRLF, no-newline markers,
// and zero-length hunks are handled consistently everywhere.
func buildLineSet(files []*FileInfo) map[positionKey]bool {
	m := make(map[positionKey]bool)
	for k := range BuildSideLineSet(files) {
		if k.Side == "RIGHT" {
			m[positionKey{path: k.Path, line: k.Line}] = true
		}
	}
	return m
}

func hasMarkerLine(body, marker string) bool {
	marker = strings.TrimSpace(marker)
	if marker == "" {
		return false
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// FindMarkedIssue resolves an uncertain write without issuing another POST.
// GitHub's issue list also returns PRs. Only trust our own bot's issues.
func (c *Client) FindMarkedIssue(ctx context.Context, installationID int64, owner, repo, handle, marker string) (string, error) {
	client := c.installationClient(ctx, installationID)
	for page := 1; page <= 5; page++ {
		items, resp, err := client.Issues.ListByRepo(ctx, owner, repo, &go_github.IssueListByRepoOptions{
			State: "all", Creator: handle + "[bot]", Sort: "created", Direction: "desc", ListOptions: go_github.ListOptions{PerPage: 100, Page: page},
		})
		if err != nil {
			return "", err
		}
		for _, item := range items {
			if !item.IsPullRequest() && strings.EqualFold(item.GetUser().GetLogin(), handle+"[bot]") && hasMarkerLine(item.GetBody(), marker) {
				return item.GetHTMLURL(), nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
	}
	return "", nil
}
