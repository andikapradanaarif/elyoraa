package usecase

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

type countingWebhookStore struct {
	records atomic.Int32
	updates atomic.Int32
	mu      sync.Mutex
	last    string
}

func (s *countingWebhookStore) Record(context.Context, *domain.WebhookEvent) error {
	s.records.Add(1)
	return nil
}

func (s *countingWebhookStore) UpdateStatus(_ context.Context, _ string, status string, _ string) error {
	s.updates.Add(1)
	s.mu.Lock()
	s.last = status
	s.mu.Unlock()
	return nil
}

func (s *countingWebhookStore) lastStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *countingWebhookStore) DeleteOlderThan(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// An unauthenticated delivery must be rejected before it can create or
// overwrite audit state. In particular it must not be able to mark an
// existing authenticated delivery row failed by guessing its delivery ID.
func TestWebhookSignatureFailureLeavesAuditUntouched(t *testing.T) {
	store := &countingWebhookStore{}
	u := &WebhookUsecase{
		cfg:   &config.Config{GitHubWebhookSecret: "secret"},
		gh:    fixtureClient(t, "https://example.com"),
		store: store,
	}
	ctx := WithDeliveryID(context.Background(), "authentic-delivery")
	ctx = WithEventType(ctx, "pull_request")
	if _, err := u.Handle(ctx, []byte(`{"action":"opened"}`), "sha256=deadbeef"); err == nil ||
		!strings.Contains(err.Error(), "signature") {
		t.Fatalf("signature failure error = %v", err)
	}
	if store.records.Load() != 0 || store.updates.Load() != 0 {
		t.Fatalf("unauthenticated request touched audit rows: records=%d updates=%d", store.records.Load(), store.updates.Load())
	}
}

// Issues events are ambiently generated for bot edits too. The sender — not
// the issue author — decides whether this delivery is the bot talking to
// itself; closed issues are likewise inert even if their body mentions us.
func TestHandleIssuesIgnoresBotSenderAndClosedIssue(t *testing.T) {
	store := &countingWebhookStore{}
	u := &WebhookUsecase{cfg: &config.Config{BotHandle: "elyoraa"}, store: store}
	for _, tc := range []struct {
		name   string
		state  string
		author string
		sender string
	}{
		{"bot sender editing a human issue", "open", "alice", "elyoraa[bot]"},
		{"closed issue", "closed", "alice", "alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"action":"edited","issue":{"number":3,"state":"` + tc.state + `","body":"@elyoraa please look","user":{"login":"` + tc.author + `"},"author_association":"OWNER"},"sender":{"login":"` + tc.sender + `"},"repository":{"full_name":"o/r"}}`)
			if _, err := u.handleIssues(context.Background(), "delivery", body); err != nil {
				t.Fatalf("inert issues delivery was processed: %v", err)
			}
		})
	}
}

// Registration and enabled policy are worker-side invariants for every job
// type, including jobs that never enter the PR-review machinery.
func TestProcessSkipsNonReviewJobsForDisabledRepo(t *testing.T) {
	base := t.TempDir()
	runGit(t, base, "init", "-b", "main", "src")
	src := filepath.Join(base, "src")
	runGit(t, src, "config", "user.email", "fixture@example.com")
	runGit(t, src, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(src, ".elyoraa.yml"), []byte("enabled: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", ".elyoraa.yml")
	runGit(t, src, "commit", "-m", "policy")
	if err := os.MkdirAll(filepath.Join(base, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, base, "clone", "--bare", src, filepath.Join(base, "o", "r.git"))
	probeCache := cache.New(base, filepath.Join(base, "askpass"), filepath.Join(base, "tokens"), "https://github.com")
	if raw, err := probeCache.ReadRepoFile(t.Context(), "o", "r", ".elyoraa.yml"); err != nil || !strings.Contains(string(raw), "enabled: false") {
		t.Fatalf("policy fixture unreadable: %q, %v", raw, err)
	}
	if rc := loadRepoConfig(t.Context(), probeCache, "o", "r"); repoEnabled(rc) {
		t.Fatalf("policy fixture did not disable repo: %+v", rc)
	}

	for _, typ := range []string{"issue", "respond", "split"} {
		t.Run(typ, func(t *testing.T) {
			store := &countingWebhookStore{}
			r := &ReviewUsecase{
				cfg:   &config.Config{BotHandle: "elyoraa", CommentTimeout: time.Second, ReviewTimeout: time.Minute, RespondTimeout: time.Minute},
				d:     dedup.New(),
				store: store,
				cache: cache.New(base, filepath.Join(base, "askpass"), filepath.Join(base, "tokens"), "https://github.com"),
			}
			j := domain.Review{
				JobKey: "job/" + typ, DeliveryID: "delivery-" + typ,
				Owner: "o", Repo: "r", PRNumber: 3, HeadSHA: "head", Type: typ,
			}
			if typ == "split" {
				j.SplitCreate = true
			}
			_, err := r.Process(context.Background(), j)
			if !errors.Is(err, queue.ErrJobCancelled) {
				t.Fatalf("disabled repo job error = %v", err)
			}
			if got := store.lastStatus(); got != "skipped" {
				t.Fatalf("last audit status = %q, want skipped", got)
			}
		})
	}
}

func TestProcessSkipsUnregisteredNonReviewJobAndDeletesPendingComment(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues/comments/77":
			if r.Method == http.MethodDelete {
				deleted.Store(true)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	store := &countingWebhookStore{}
	r := &ReviewUsecase{
		cfg:   &config.Config{BotHandle: "elyoraa", CommentTimeout: time.Second, ReviewTimeout: time.Minute, RespondTimeout: time.Minute},
		d:     dedup.New(),
		gh:    fixtureClient(t, server.URL),
		store: store,
		cache: cache.New(t.TempDir(), "", t.TempDir(), "https://github.com"),
	}
	j := domain.Review{
		JobKey: "job/issue", DeliveryID: "delivery", Owner: "o", Repo: "r", PRNumber: 3,
		Type: "issue", InstallationID: 1, PendingCommentID: 77,
	}
	_, err := r.Process(context.Background(), j)
	if !errors.Is(err, queue.ErrJobCancelled) {
		t.Fatalf("unregistered repo job error = %v", err)
	}
	if !deleted.Load() {
		t.Fatal("pending comment was not deleted for skipped non-review job")
	}
	if got := store.lastStatus(); got != "skipped" {
		t.Fatalf("last audit status = %q, want skipped", got)
	}
}
