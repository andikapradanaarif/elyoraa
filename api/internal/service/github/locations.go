package github

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	go_github "github.com/google/go-github/v88/github"
)

var errUnconfirmedReview = errors.New("GitHub response did not confirm a submitted review")

// Publication error categories for CreateReview recovery decisions.
const (
	PubErrInvalidLocation = "invalid_location"
	PubErrStaleRevision   = "stale_revision"
	PubErrPermission      = "permission"
	PubErrAuth            = "auth"
	PubErrRateLimit       = "rate_limit"
	PubErrMalformed       = "malformed"
	PubErrUncertain       = "uncertain"
	PubErrOther           = "other"
)

// SideLineKey uniquely identifies a diff side and line number within a file.
type SideLineKey struct {
	Path string
	Side string // "RIGHT" or "LEFT"
	Line int
}

// BuildSideLineSet returns all valid diff locations on both RIGHT (new/head)
// and LEFT (old/base) sides. Properly handles CRLF, "\ No newline at end of
// file" markers, zero-length hunks, and multiple hunks.
func BuildSideLineSet(files []*FileInfo) map[SideLineKey]string {
	lines, _ := BuildSideLineSetWithHunks(files)
	return lines
}

// BuildSideLineSetWithHunks additionally returns the hunk index owning every
// valid side/line. GitHub rejects multi-line ranges spanning separate hunks,
// so endpoint validation must compare hunk identity rather than line existence
// alone.
func BuildSideLineSetWithHunks(files []*FileInfo) (map[SideLineKey]string, map[SideLineKey]int) {
	m := make(map[SideLineKey]string)
	hunks := make(map[SideLineKey]int)
	for _, f := range files {
		if f.Patch == "" {
			continue
		}
		oldLine, newLine := 0, 0
		inHunk := false
		hunkIndex := -1
		for raw := range strings.SplitSeq(f.Patch, "\n") {
			line := strings.TrimSuffix(raw, "\r")
			if strings.HasPrefix(line, "@@") {
				oldStart, newStart, err := ParseHunkHeader(line)
				if err != nil {
					inHunk = false
					continue
				}
				oldLine, newLine = oldStart, newStart
				inHunk = true
				hunkIndex++
				continue
			}
			if !inHunk || line == "" {
				continue
			}
			if strings.HasPrefix(line, `\`) {
				// "\ No newline at end of file" — never increments line counters.
				continue
			}
			switch line[0] {
			case '+':
				if newLine > 0 {
					key := SideLineKey{Path: f.Path, Side: "RIGHT", Line: newLine}
					m[key] = line[1:]
					hunks[key] = hunkIndex
				}
				newLine++
			case '-':
				if oldLine > 0 {
					key := SideLineKey{Path: f.Path, Side: "LEFT", Line: oldLine}
					m[key] = line[1:]
					hunks[key] = hunkIndex
				}
				oldLine++
			case ' ':
				if newLine > 0 {
					key := SideLineKey{Path: f.Path, Side: "RIGHT", Line: newLine}
					m[key] = line[1:]
					hunks[key] = hunkIndex
				}
				if oldLine > 0 {
					key := SideLineKey{Path: f.Path, Side: "LEFT", Line: oldLine}
					m[key] = line[1:]
					hunks[key] = hunkIndex
				}
				oldLine++
				newLine++
			}
		}
	}
	return m, hunks
}

// ParseHunkHeader extracts oldStart and newStart from "@@ -a[,b] +c[,d] @@".
// Zero-length hunks (e.g. -0,0 +1,12 or -5,3 +0,0) return 0 for the empty side.
func ParseHunkHeader(header string) (oldStart, newStart int, err error) {
	parts := strings.Split(header, " ")
	var gotOld, gotNew bool
	for i, p := range parts {
		if i == 0 {
			continue
		}
		if strings.HasPrefix(p, "-") && !gotOld {
			num, _, _ := strings.Cut(strings.TrimPrefix(p, "-"), ",")
			oldStart, err = strconv.Atoi(num)
			if err != nil {
				return 0, 0, err
			}
			gotOld = true
		} else if strings.HasPrefix(p, "+") && !gotNew {
			num, _, _ := strings.Cut(strings.TrimPrefix(p, "+"), ",")
			newStart, err = strconv.Atoi(num)
			if err != nil {
				return 0, 0, err
			}
			gotNew = true
			break
		}
	}
	if !gotOld || !gotNew {
		return 0, 0, errors.New("invalid hunk header")
	}
	return oldStart, newStart, nil
}

var sideWordRe = regexp.MustCompile(`\bside\b`)

// ClassifyPublicationError distinguishes confirmed uncreated rejections (such
// as HTTP 422 invalid inline locations) from uncertain outcomes where GitHub
// may already have accepted the review before the connection dropped.
func ClassifyPublicationError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, errUnconfirmedReview) {
		return PubErrUncertain
	}
	var netErr net.Error
	var syntaxErr *json.SyntaxError
	var decodeErr *json.UnmarshalTypeError
	transportMsg := strings.ToLower(err.Error())
	if errors.As(err, &netErr) || errors.As(err, &syntaxErr) || errors.As(err, &decodeErr) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) ||
		strings.Contains(transportMsg, "stream error:") || strings.Contains(transportMsg, "http2:") ||
		strings.Contains(transportMsg, "goaway") || strings.Contains(transportMsg, "broken pipe") {
		return PubErrUncertain
	}
	var rlErr *go_github.RateLimitError
	if errors.As(err, &rlErr) {
		return PubErrRateLimit
	}
	var abuseErr *go_github.AbuseRateLimitError
	if errors.As(err, &abuseErr) {
		return PubErrRateLimit
	}
	var ghErr *go_github.ErrorResponse
	if !errors.As(err, &ghErr) || ghErr.Response == nil {
		// Unwrapped IO/EOF/transport error after POST send -> uncertain!
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "eof") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "timeout") {
			return PubErrUncertain
		}
		return PubErrOther
	}
	code := ghErr.Response.StatusCode
	body := strings.ToLower(ghErr.Message)
	for _, e := range ghErr.Errors {
		body += " " + strings.ToLower(e.Field+" "+e.Code+" "+e.Message)
	}
	switch code {
	case http.StatusUnauthorized:
		return PubErrAuth
	case http.StatusForbidden:
		if strings.Contains(body, "rate limit") || strings.Contains(body, "secondary rate") {
			return PubErrRateLimit
		}
		return PubErrPermission
	case http.StatusTooManyRequests:
		return PubErrRateLimit
	case http.StatusUnprocessableEntity:
		switch {
		case strings.Contains(body, "commit_id") || strings.Contains(body, "not part of the pull request") || strings.Contains(body, "head sha"):
			return PubErrStaleRevision
		case strings.Contains(body, "line") || strings.Contains(body, "position") || strings.Contains(body, "path") || strings.Contains(body, "could not be resolved") || strings.Contains(body, "start_line") || strings.Contains(body, "pull_request_review_thread") || sideWordRe.MatchString(body):
			return PubErrInvalidLocation
		default:
			return PubErrMalformed
		}
	default:
		if code >= 500 {
			return PubErrUncertain
		}
		return PubErrOther
	}
}

// PostReviewWithSides posts a formal PR review preserving explicit RIGHT/LEFT
// diff side and optional start_line/end_line multi-line comment ranges.
func (c *Client) PostReviewWithSides(ctx context.Context, installationID int64, owner, repo string, number int, summary string, comments []FileComment, headSHA, state string) (int64, error) {
	client := c.installationClient(ctx, installationID)

	draftComments := make([]*go_github.DraftReviewComment, 0, len(comments))
	for _, cm := range comments {
		if cm.Line < 1 {
			continue
		}
		side := cm.Side
		if side != "LEFT" {
			side = "RIGHT"
		}
		dc := &go_github.DraftReviewComment{
			Path: go_github.Ptr(cm.Path),
			Line: go_github.Ptr(cm.Line),
			Side: go_github.Ptr(side),
			Body: go_github.Ptr(TruncateGitHubBody(redactSecrets(cm.Body))),
		}
		if cm.StartLine > 0 && cm.StartLine < cm.Line {
			dc.StartLine = go_github.Ptr(cm.StartLine)
			dc.StartSide = go_github.Ptr(side)
		}
		draftComments = append(draftComments, dc)
	}

	posted, _, err := client.PullRequests.CreateReview(ctx, owner, repo, number, &go_github.PullRequestReviewRequest{
		Body:     go_github.Ptr(TruncateGitHubBody(redactSecrets(summary))),
		Event:    go_github.Ptr(state),
		Comments: draftComments,
		CommitID: go_github.Ptr(headSHA),
	})
	if err != nil {
		return 0, err
	}
	expected := map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[state]
	if posted.GetID() <= 0 || posted.GetState() != "" && posted.GetState() != expected {
		return 0, errUnconfirmedReview
	}
	return posted.GetID(), nil
}
