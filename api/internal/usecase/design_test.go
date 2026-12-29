package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestVerdictPolicy(t *testing.T) {
	for _, tc := range []struct {
		threshold, level string
		auto             bool
		event            string
	}{
		{"", "", false, "COMMENT"}, {"", "low", false, "COMMENT"}, {"", "medium", false, "REQUEST_CHANGES"},
		{"", "low", true, "APPROVE"}, {"low", "low", true, "REQUEST_CHANGES"}, {"high", "medium", false, "COMMENT"},
		{"high", "high", true, "REQUEST_CHANGES"}, {"invalid", "medium", true, "REQUEST_CHANGES"},
	} {
		rc := parseRepoConfig([]byte(fmt.Sprintf("auto_approve: %t\nblock_on_severity: %s", tc.auto, tc.threshold)), "test")
		var comments []domain.Comment
		if tc.level != "" {
			comments = []domain.Comment{{Severity: tc.level}}
		}
		if got, _ := verdict(rc, comments); got != tc.event {
			t.Errorf("%+v got %s", tc, got)
		}
	}
}

func TestReviewableLimitAndRecovery(t *testing.T) {
	cfg := p2Config()
	cfg.MaxChangedFiles = 50
	cfg.PRSizeGate = true
	u := testWebhookUsecase(cfg)
	for _, src := range []int{10, 51} {
		files := make([]*github.FileInfo, 0)
		for i := range 51 {
			name := fmt.Sprintf("file%d.go", i)
			if i >= src {
				name = "generated/" + name
			}
			files = append(files, &github.FileInfo{Path: name, Additions: 1})
		}
		info := &github.PRInfo{Files: files, ChangedFiles: 51}
		u.getPRStats = func(_ context.Context, _ int64, _, _ string, _, _, cap int) (*github.PRInfo, error) {
			if cap < 300 {
				t.Fatal("raw cap")
			}
			return info, nil
		}
		j := autoJob()
		u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, nil, sizeStats{additions: 51, changedFiles: 51})
		if j.IsSplit() != (src > 50) || info.ReviewableFiles != src {
			t.Fatalf("unexpected gate %+v", j)
		}
	}
}

func TestPinnedReviewGitPolicy(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "a@b.test")
	runGit(t, dir, "config", "user.name", "a")
	repo := crushRepo{root: dir}
	commit := func(content string) string {
		if err := os.WriteFile(filepath.Join(dir, "a.sql"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "fixture")
		id, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(id)
	}
	base := commit("start\n")
	head := commit(strings.Repeat("some data\n", 16000))
	pinned := crushRepo{root: dir, base: base, head: head, changedPaths: map[string]bool{"a.sql": true}}

	// The pinned diff is served in UTF-8-aligned byte pages with continuation
	// hints — no receipts, no coverage tracking.
	first, err := pinned.reviewGit(t.Context(), []string{"diff", base + "..." + head, "--", "a.sql"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first, "[truncated; continue with offset=") {
		t.Fatalf("large diff was not paged: %d bytes", len(first))
	}
	// Walking the continuation offsets must reassemble the complete diff —
	// a silently truncated first read would lose the tail additions.
	var assembled string
	for offset := int64(0); ; {
		page, err := pinned.reviewGit(t.Context(), []string{"diff", base + "..." + head, "--", "a.sql"}, offset)
		if err != nil {
			t.Fatal(err)
		}
		marker := "\n[truncated; continue with offset="
		idx := strings.LastIndex(page, marker)
		if idx < 0 {
			assembled += page
			break
		}
		assembled += page[:idx]
		if n, err := fmt.Sscanf(page[idx+len(marker):], "%d]", &offset); n != 1 || err != nil {
			t.Fatalf("bad continuation hint in %q", page[idx:])
		}
	}
	if lines := strings.Count(assembled, "+some data"); lines != 16000 {
		t.Fatalf("paged diff incomplete: got %d additions, want 16000", lines)
	}
	// History, blame, and arbitrary revisions are unreachable.
	for _, args := range [][]string{
		{"log", "--oneline"},
		{"blame", "a.sql"},
		{"diff", base + ".." + head, "--", "a.sql"},
		{"diff", "HEAD~1...HEAD", "--", "a.sql"},
		{"show", "HEAD~1:a.sql"},
		{"diff", base + "..." + head, "--", "other.sql"},
	} {
		if _, err := pinned.reviewGit(t.Context(), args, 0); err == nil {
			t.Fatalf("pinned review git allowed %v", args)
		}
	}
	// Pinned show works for both revisions and nothing else.
	for _, sha := range []string{base, head} {
		if _, err := pinned.reviewGit(t.Context(), []string{"show", sha + ":a.sql"}, 0); err != nil {
			t.Fatalf("pinned show %s: %v", sha[:8], err)
		}
	}
}

func TestStoredAcceptanceAndGitHubContext(t *testing.T) {
	var writes, checks, replies atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch p := strings.TrimPrefix(req.URL.Path, "/api/v3"); p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"state":"open","base":{"sha":"new-base","ref":"main"},"head":{"sha":"head"}}`)
		case "/repos/o/r/issues/42":
			_, _ = fmt.Fprint(w, `{"number":42,"title":"requirement","body":"specific constraint"}`)
		case "/repos/o/r/commits/head/check-runs":
			_, _ = fmt.Fprint(w, `{"check_runs":[{"name":"build","conclusion":"failure","head_sha":"head"}]}`)
		case "/repos/o/r/check-runs", "/repos/o/r/check-runs/11":
			checks.Add(1)
			_, _ = fmt.Fprint(w, `{"id":11}`)
		case "/repos/o/r/pulls/7/comments":
			var payload struct {
				InReplyTo int64 `json:"in_reply_to"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.InReplyTo != 13 {
				t.Errorf("incorrect reply target %v", payload)
			}
			replies.Add(1)
			_, _ = fmt.Fprint(w, `{"id":55}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			var payload struct{ Title, Body string }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Title != "Store" || !strings.HasPrefix(payload.Body, "Original scope\n") {
				t.Errorf("unexpected issue %+v", payload)
			}
			writes.Add(1)
			_, _ = fmt.Fprint(w, `{"number":8,"html_url":"https://example.com/8"}`)
		case "/repos/o/r/issues/7/comments":
			_, _ = fmt.Fprint(w, `{"id":123}`)
		default:
			t.Errorf("unexpected %s", p)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	gh := fixtureClient(t, srv.URL)
	r := ReviewUsecase{cfg: &config.Config{BotHandle: "bot", CommentTimeout: time.Second * 5, CheckRuns: true, CrushBin: "missing"}, gh: gh, q: queue.New(1, nil, nil, 2)}
	j := domain.Review{Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base", DeliveryID: "event", InstallationID: 1, TriggerAssociation: "MEMBER", Body: "Fixes #42", Type: "split", SplitCreate: true}
	ctx := t.Context()
	p, err := parseProposal("```json\n" + `{"proposal_markdown":"Sequence","issues":[{"title":"Store","body":"Original scope"}]}` + "\n```")
	if err != nil || !strings.Contains(renderProposal(p), "Original scope") {
		t.Fatal(err)
	}
	p.ID, p.Status, p.Head, p.Base = "version", "open", "head", "main"
	if err := r.q.Journal().ReplaceProposal(ctx, proposalKey(&j), queue.Proposal{}, p); err != nil {
		t.Fatal(err)
	}
	if !bindProposal(r.q.Journal(), ctx, &j) {
		t.Fatal("no proposal")
	}
	for range 2 {
		if err := r.acceptProposal(ctx, &j); err != nil {
			t.Fatal(err)
		}
	}
	j.DeliveryID = "second"
	if !errors.Is(r.acceptProposal(ctx, &j), queue.ErrProposalChanged) || writes.Load() != 1 {
		t.Fatal("duplicate acceptance")
	}
	extra := gh.IntentContext(ctx, &j, true)
	if !strings.Contains(extra, "specific constraint") || !strings.Contains(extra, "build") {
		t.Fatal(extra)
	}
	if !queueStatus(ctx, gh, r.cfg, &j) {
		t.Fatal("check failed")
	}
	gh.UpdateCheck(j, "", "")
	gh.UpdateCheck(j, "neutral", "done")
	j.TriggerCommentID = 13
	j.Type = "respond"
	if _, err := r.publishResult(ctx, j, "reply"); err != nil || checks.Load() != 3 || replies.Load() != 1 {
		t.Fatal(err, checks.Load(), replies.Load())
	}
}

func TestUsageSidecar(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "usage-1.json"), []byte(`{"model":"provider/model","tokens":{"input":100,"output":40,"cache_read":20}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var a queue.ReviewAttempt
	readUsage(dir, 1, &a)
	readUsage(dir, 2, &a)
	if a.InputTokens != 100 || a.OutputTokens != 40 || a.CachedTokens != 20 || a.UsageReports != 1 || a.Model != "provider/model" {
		t.Fatal(a)
	}
}
