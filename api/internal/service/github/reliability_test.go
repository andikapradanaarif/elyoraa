package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	go_github "github.com/google/go-github/v88/github"
)

func writeTempTestKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der})
	p := filepath.Join(t.TempDir(), "test-key.pem")
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReactionsAndEndpoints(t *testing.T) {
	var paths []string
	var delCalled atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		if p == "/app/installations/1/access_tokens" {
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
			return
		}
		if r.Method == http.MethodDelete {
			delCalled.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		paths = append(paths, r.Method+" "+p)
		switch p {
		case "/repos/o/r/issues/comments/101/reactions":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"id":501,"content":"eyes"}`)
		case "/repos/o/r/pulls/comments/202/reactions":
			// 200 OK = already reacted (idempotent).
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{"id":502,"content":"eyes"}`)
		case "/repos/o/r/issues/7/reactions":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"id":503,"content":"eyes"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newEnterpriseTestClient(t, srv.URL)
	if id, err := c.AddReaction(t.Context(), 1, "o", "r", "issue_comment", 101, 7, "eyes"); err != nil || id != 501 {
		t.Fatalf("issue_comment reaction: id=%d err=%v", id, err)
	}
	if id, err := c.AddReaction(t.Context(), 1, "o", "r", "pr_review_comment", 202, 7, "eyes"); err != nil || id != 502 {
		t.Fatalf("pr_review_comment reaction: id=%d err=%v", id, err)
	}
	if id, err := c.AddReaction(t.Context(), 1, "o", "r", "issue", 999, 7, "eyes"); err != nil || id != 503 {
		t.Fatalf("issue reaction: id=%d err=%v", id, err)
	}
	if _, err := c.AddReaction(t.Context(), 1, "o", "r", "pr_review", 303, 7, "eyes"); !errors.Is(err, ErrReactionUnsupported) {
		t.Fatalf("expected ErrReactionUnsupported for pr_review, got %v", err)
	}
	if _, err := c.AddReaction(t.Context(), 1, "o", "r", "issue_comment", 101, 7, "thumbs_up"); err == nil {
		t.Fatal("accepted unsupported reaction value")
	}
	if err := c.RemoveReaction(t.Context(), 1, "o", "r", "issue_comment", 101, 7, 501); err != nil || delCalled.Load() != 1 {
		t.Fatalf("remove reaction failed: %v count=%d", err, delCalled.Load())
	}
	want := "POST /repos/o/r/issues/comments/101/reactions,POST /repos/o/r/pulls/comments/202/reactions,POST /repos/o/r/issues/7/reactions"
	if strings.Join(paths, ",") != want {
		t.Fatalf("unexpected reaction endpoints: %v", paths)
	}
}

func TestBuildSideLineSetEdgeCases(t *testing.T) {
	files := []*FileInfo{
		{
			Path:  "a.sql",
			Patch: "@@ -0,0 +1,4 @@\r\n+line1\r\n+\r\n+line3\r\n+line4\r\n\\ No newline at end of file",
		},
		{
			Path:  "b.go",
			Patch: "@@ -5,3 +5,2 @@\n keep5\n-gone6\n+added6\n\\ No newline at end of file\n@@ -20,2 +19,0 @@\n-del20\n-del21",
		},
	}
	got := BuildSideLineSet(files)
	for _, want := range []SideLineKey{
		{Path: "a.sql", Side: "RIGHT", Line: 1},
		{Path: "a.sql", Side: "RIGHT", Line: 2},
		{Path: "a.sql", Side: "RIGHT", Line: 4},
		{Path: "b.go", Side: "RIGHT", Line: 5},
		{Path: "b.go", Side: "RIGHT", Line: 6},
		{Path: "b.go", Side: "LEFT", Line: 6},
		{Path: "b.go", Side: "LEFT", Line: 20},
		{Path: "b.go", Side: "LEFT", Line: 21},
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing expected diff key %+v", want)
		}
	}
	if _, ok := got[SideLineKey{Path: "b.go", Side: "RIGHT", Line: 7}]; ok {
		t.Fatal("deleted/no-newline marker incremented RIGHT line counter")
	}
	// Check ValidReviewLocations still matches RIGHT lines cleanly.
	if !ValidReviewLocations(files, []domain.Comment{{Path: "a.sql", Line: 4}, {Path: "b.go", Line: 6}}) {
		t.Fatal("ValidReviewLocations rejected valid RIGHT lines")
	}
}

func TestClassifyPublicationErrorAndFindMarkedReview(t *testing.T) {
	mkErr := func(status int, msg string) error {
		return &go_github.ErrorResponse{Response: &http.Response{StatusCode: status}, Message: msg}
	}
	cases := []struct {
		err  error
		want string
	}{
		{mkErr(422, "Line could not be resolved"), PubErrInvalidLocation},
		{mkErr(422, "commit_id is not part of the pull request"), PubErrStaleRevision},
		{mkErr(422, "Validation Failed"), PubErrMalformed},
		{mkErr(403, "Resource not accessible by integration"), PubErrPermission},
		{mkErr(403, "You have exceeded a secondary rate limit"), PubErrRateLimit},
		{mkErr(401, "Bad credentials"), PubErrAuth},
		{mkErr(429, "Too many requests"), PubErrRateLimit},
		{mkErr(502, "Bad gateway"), PubErrUncertain},
		{context.DeadlineExceeded, PubErrUncertain},
		{errors.New(`Post "https://api.github.com/x": stream error: stream ID 1; INTERNAL_ERROR`), PubErrUncertain},
		{errors.New(`Post "https://api.github.com/x": http2: server sent GOAWAY and closed the connection`), PubErrUncertain},
		{errors.New("write tcp: broken pipe"), PubErrUncertain},
		{fmt.Errorf("write: %w", syscall.EPIPE), PubErrUncertain},
		{fmt.Errorf("use closed conn: %w", net.ErrClosed), PubErrUncertain},
	}
	for _, tc := range cases {
		if got := ClassifyPublicationError(tc.err); got != tc.want {
			t.Errorf("err=%v got=%s want=%s", tc.err, got, tc.want)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/9/reviews":
			_, _ = fmt.Fprint(w, `[{"id":77,"state":"COMMENTED","commit_id":"abc","user":{"login":"elyoraa[bot]"},"body":"summary\n<!-- elyoraa-pub:deadbeef -->"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newEnterpriseTestClient(t, srv.URL)
	id, found, err := c.FindMarkedReview(t.Context(), 1, "o", "r", 9, "elyoraa", "abc", "<!-- elyoraa-pub:deadbeef -->")
	if err != nil || !found || id != 77 {
		t.Fatalf("FindMarkedReview: id=%d found=%t err=%v", id, found, err)
	}
}

func newEnterpriseTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	// Reuse redact test-safe ephemeral RSA key generation from crypto/rsa.
	keyPath := writeTempTestKey(t)
	c, err := NewEnterpriseClient(1, keyPath, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTruncatedNonemptyPatchRequiresPinnedGit(t *testing.T) {
	file := &FileInfo{Patch: "@@ -1 +1,2 @@\n-old\n+first", Additions: 2, Deletions: 1}
	if completeChangedLines(file) {
		t.Fatal("truncated nonempty patch was counted as complete")
	}
	file.Patch += "\n+second"
	if !completeChangedLines(file) {
		t.Fatal("complete patch failed verification")
	}
}
