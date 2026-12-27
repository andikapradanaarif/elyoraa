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
			server := policyFixtureGitHub(t)
			defer server.Close()
			r := &ReviewUsecase{
				cfg:   &config.Config{BotHandle: "elyoraa", CommentTimeout: time.Second, ReviewTimeout: time.Minute, RespondTimeout: time.Minute},
				d:     dedup.New(),
				gh:    fixtureClient(t, server.URL),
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

func policyFixtureGitHub(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues/3/comments":
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"id":77}`)
				return
			}
		}
		http.NotFound(w, r)
	}))
}

func policyRepoFixture(t *testing.T, enabled bool) (base, src string) {
	t.Helper()
	base = t.TempDir()
	runGit(t, base, "init", "-b", "main", "src")
	src = filepath.Join(base, "src")
	runGit(t, src, "config", "user.email", "fixture@example.com")
	runGit(t, src, "config", "user.name", "fixture")
	policy := "enabled: false\n"
	if enabled {
		policy = "enabled: true\n"
	}
	if err := os.WriteFile(filepath.Join(src, ".elyoraa.yml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", ".elyoraa.yml")
	runGit(t, src, "commit", "-m", "policy")
	if err := os.MkdirAll(filepath.Join(base, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, base, "clone", "--bare", src, filepath.Join(base, "o", "r.git"))
	return base, src
}

func commitPolicy(t *testing.T, src string, enabled bool) {
	t.Helper()
	policy := "enabled: false\n"
	if enabled {
		policy = "enabled: true\n"
	}
	if err := os.WriteFile(filepath.Join(src, ".elyoraa.yml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", ".elyoraa.yml")
	runGit(t, src, "commit", "-m", "policy update")
}

// Policy is intentionally read only after Fetch refreshes the default branch.
// These fixtures leave the bare clone stale, then flip the source policy:
// re-enabled repos must reach normal job processing, while newly disabled
// repos must be skipped before a visible status comment or Crush run.
func TestProcessIssueAndRespondPolicyUseFetchedDefaultBranch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		initial     bool
		updated     bool
		wantSkipped bool
	}{
		{"re-enabled stale clone", false, true, false},
		{"disabled after enqueue", true, false, true},
	} {
		for _, typ := range []string{"issue", "respond"} {
			t.Run(tc.name+"/"+typ, func(t *testing.T) {
				base, src := policyRepoFixture(t, tc.initial)
				commitPolicy(t, src, tc.updated)
				server := policyFixtureGitHub(t)
				defer server.Close()
				store := &countingWebhookStore{}
				r := &ReviewUsecase{
					cfg: &config.Config{
						BotHandle: "elyoraa", CommentTimeout: time.Second,
						ReviewTimeout: time.Minute, RespondTimeout: time.Minute,
						PromptsDir: filepath.Join(t.TempDir(), "missing-prompts"),
					},
					d:     dedup.New(),
					gh:    fixtureClient(t, server.URL),
					store: store,
					cache: cache.New(base, filepath.Join(base, "askpass"), filepath.Join(base, "tokens"), "https://github.com"),
				}
				j := domain.Review{
					JobKey: "job/" + typ, DeliveryID: "delivery-" + typ,
					Owner: "o", Repo: "r", PRNumber: 3, Type: typ, InstallationID: 1,
				}
				_, err := r.Process(context.Background(), j)
				if tc.wantSkipped {
					if !errors.Is(err, queue.ErrJobCancelled) || store.lastStatus() != "skipped" {
						t.Fatalf("disabled repo err=%v status=%q", err, store.lastStatus())
					}
					return
				}
				if errors.Is(err, queue.ErrJobCancelled) || store.lastStatus() == "skipped" {
					t.Fatalf("re-enabled repo was skipped: err=%v status=%q", err, store.lastStatus())
				}
				if err == nil || !strings.Contains(err.Error(), "render") {
					t.Fatalf("re-enabled repo did not reach normal processing: err=%v status=%q", err, store.lastStatus())
				}
			})
		}
	}
}

// A stale disabled bare HEAD must not terminally disable the PR path either:
// FetchPR first refreshes the default branch, then the post-fetch policy check
// sees the re-enabled config. The publication replay gives this test a clean
// completion path without invoking the model.
func TestProcessReviewReadsReenabledPolicyAfterFetchPR(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(root, ".elyoraa.yml"), []byte("enabled: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "base")
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	// The bare clone is now stale: main re-enables the repo, then the PR head
	// branches from that updated default branch.
	if err := os.WriteFile(filepath.Join(root, ".elyoraa.yml"), []byte("enabled: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".elyoraa.yml")
	runGit(t, root, "commit", "-m", "re-enable elyoraa")
	repo := crushRepo{root: root}
	baseOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(baseOut)
	runGit(t, root, "checkout", "-b", "pr-head")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc x() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-m", "head")
	headOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)

	marker := buildPublicationMarker("o/r", 7, head, "delivery-reenabled")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"user":{"login":"alice"},"base":{"sha":%q,"ref":"main","repo":{"default_branch":"main"}},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"main.go","additions":2,"deletions":0,"patch":"@@ -1 +1,3 @@\n package main\n+\n+func x() {}"}]`)
		case "/repos/o/r/pulls/7/reviews":
			_, _ = fmt.Fprintf(w, `[{"id":555,"user":{"login":"bot[bot]"},"commit_id":%q,"state":"COMMENTED","body":"already reviewed\n%s\n"}]`, head, marker)
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	worker := NewReviewUsecase(
		&config.Config{BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: time.Second, MaxChangedFiles: 50, MaxPatchBytes: 100000},
		cache.New(workspace, "", t.TempDir(), "file://"), fixtureClient(t, server.URL), dedup.New(), nil, nil,
	)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-reenabled", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("re-enabled repo did not reach post-fetch processing: %v", err)
	}
	raw, err := worker.cache.ReadRepoFile(t.Context(), "o", "r", ".elyoraa.yml")
	if err != nil || !strings.Contains(string(raw), "enabled: true") {
		t.Fatalf("FetchPR did not refresh default-branch policy: %q, %v", raw, err)
	}
}

func TestAcceptedSplitRefreshesDisabledPolicyBeforeExecution(t *testing.T) {
	base, src := policyRepoFixture(t, true)
	commitPolicy(t, src, false)
	var issuePosts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"state":"open","base":{"ref":"main"},"head":{"sha":"head"}}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"elyoraa"}]`)
		case "/repos/o/r/issues":
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			issuePosts.Add(1)
			_, _ = fmt.Fprint(w, `{"number":8,"html_url":"https://example.com/8"}`)
		case "/repos/o/r/issues/7/comments":
			_, _ = fmt.Fprint(w, `{"id":123}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store := &countingWebhookStore{}
	r := &ReviewUsecase{
		cfg: &config.Config{
			BotHandle: "elyoraa", CommentTimeout: time.Second,
			ReviewTimeout: time.Minute, RespondTimeout: time.Minute,
		},
		d:     dedup.New(),
		gh:    fixtureClient(t, server.URL),
		store: store,
		cache: cache.New(base, filepath.Join(base, "askpass"), filepath.Join(base, "tokens"), "https://github.com"),
		q:     queue.New(1, nil, nil, 2),
	}
	j := domain.Review{
		JobKey: "o/r/7/head", DeliveryID: "accept-delivery", Owner: "o", Repo: "r", PRNumber: 7,
		Type: "split", SplitCreate: true, InstallationID: 1, HeadSHA: "head", TriggerAssociation: "MEMBER",
	}
	proposal, err := parseProposal("```json\n" + `{"proposal_markdown":"Sequence","issues":[{"title":"Store","body":"Original scope"}]}` + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	proposal.ID, proposal.Status, proposal.Head, proposal.Base = "version", "open", "head", "main"
	if err := r.q.Journal().ReplaceProposal(t.Context(), proposalKey(&j), queue.Proposal{}, proposal); err != nil {
		t.Fatal(err)
	}
	if !bindProposal(r.q.Journal(), t.Context(), &j) {
		t.Fatal("proposal did not bind")
	}

	_, err = r.Process(t.Context(), j)
	if !errors.Is(err, queue.ErrJobCancelled) || store.lastStatus() != "skipped" {
		t.Fatalf("disabled accepted split err=%v status=%q", err, store.lastStatus())
	}
	if issuePosts.Load() != 0 {
		t.Fatalf("disabled accepted split created %d issues", issuePosts.Load())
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
