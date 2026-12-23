package usecase

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Exercise the actual review worker with a local Git remote, installation
// transport and GitHub fixture. A model invocation would fail this test.
func TestTruncatedStackReview(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	repo := crushRepo{root: root}
	commit := func(file string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, file), []byte("change\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", file)
		runGit(t, root, "commit", "-m", file)
		id, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(id)
	}
	base, parent, head := commit("base"), commit("parent"), commit("customer")
	runGit(t, root, "update-ref", "refs/pull/290/head", parent)
	runGit(t, root, "update-ref", "refs/pull/280/head", head)
	workspace := t.TempDir()
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))
	// Narrow fetches only pull the job's own PR ref; a long-lived clone has
	// the parent's cached ref because the parent was reviewed when it opened.
	runGit(t, filepath.Join(workspace, "o", "r.git"), "update-ref", "refs/remotes/origin/pr/290", parent)
	posted := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/280":
			fmt.Fprintf(w, `{"state":"open","changed_files":2,"base":{"sha":%q},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/280/files":
			fmt.Fprint(w, `[{"filename":"parent","additions":1},{"filename":"customer","additions":1}]`)
		case "/repos/o/r/pulls/280/reviews":
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/290":
			fmt.Fprintf(w, `{"state":"open","head":{"sha":%q}}`, parent)
		case "/repos/o/r/issues/280/comments":
			var payload struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			posted <- payload.Body
			fmt.Fprint(w, `{"id":77}`)
		case "/repos/o/r/issues/comments/77":
			http.Error(w, "failed write", http.StatusForbidden)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := fixtureClient(t, server.URL)
	cfg := &config.Config{BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second, MaxChangedFiles: 1, MaxPatchBytes: 1000, CrushBin: "missing-model"}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), gh, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{JobKey: "o/r/280/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 280, HeadSHA: head, TriggerComment: "@bot /review", Origin: domain.OriginDispatched}
	if _, err := worker.Process(t.Context(), j); err == nil || !strings.Contains(err.Error(), "incomplete file list") {
		t.Fatalf("worker error %v", err)
	}
	rows, err := worker.q.Journal().Recent(t.Context(), "o/r", 280, 2)
	if err != nil || len(rows) != 1 || rows[0].Outcome != "incomplete_manifest" || rows[0].Tries != 0 {
		t.Fatal(rows, err)
	}
	select {
	case body := <-posted:
		for _, want := range []string{"no verdict", "2 files", "limit is 1", "@bot /split", "#290", "from 2 files to 1"} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %s in %s", want, body)
			}
		}
	default:
		t.Fatal("no actionable result")
	}
	j.PendingCommentID = 77
	if err := worker.publishResult(t.Context(), j, "proposal"); err == nil {
		t.Fatal("failed write reported success")
	}
}

func TestOnlyPublishedProposalCanBeAccepted(t *testing.T) {
	tracker := queue.NewMemoryJobTracker(10)
	store := queue.NewJournal(nil)
	j := domain.Review{JobKey: "k", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "head", BaseSHA: "base", Type: "split"}
	check := func(want bool) {
		t.Helper()
		if got := bindProposal(store, t.Context(), &j); got != want {
			t.Fatalf("outstanding %t, want %t", got, want)
		}
	}
	tracker.Enqueued(t.Context(), j)
	check(false)
	tracker.Started(t.Context(), j)
	check(false)
	tracker.Failed(t.Context(), j, 1, fmt.Errorf("publish"))
	check(false)
	tracker.Completed(t.Context(), j, 1)
	check(false)
	if err := store.ReplaceProposal(t.Context(), proposalKey(&j), queue.Proposal{}, queue.Proposal{Head: j.HeadSHA, Base: j.BaseSHA, ID: "id", Status: "open"}); err != nil {
		t.Fatal(err)
	}
	j.Type = "review"
	tracker.Enqueued(t.Context(), j)
	check(true)
	j.HeadSHA = "other"
	check(false)
	j.HeadSHA = "head"
	j.BaseSHA = "other"
	check(false)
}

func fixtureClient(t *testing.T, url string) *github.Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyfile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyfile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	gh, err := github.NewEnterpriseClient(1, keyfile, url)
	if err != nil {
		t.Fatal(err)
	}
	return gh
}

// A worker retry of an already-published delivery must never spend model
// tokens again: the pre-Phase-1 marker scan finds the existing review and
// replays its outcome with zero Crush invocations.
func TestPrePhase1ReplaySkipsCrush(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	repo := crushRepo{root: root}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-m", "base")
	baseOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(baseOut)
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc x() {}\n"), 0600); err != nil {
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
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	marker := buildPublicationMarker("o/r", 7, head, "delivery-1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"main.go","additions":2,"patch":"@@ -1 +1,3 @@\n+func x() {}"}]`)
		case "/repos/o/r/pulls/7/reviews":
			// The prior delivery's published review carries the marker.
			_, _ = fmt.Fprintf(w, `[{"id":555,"user":{"login":"bot[bot]"},"commit_id":%q,"state":"CHANGES_REQUESTED","body":"findings\n%s\n"}]`, head, marker)
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := fixtureClient(t, server.URL)
	cfg := &config.Config{BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second, MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: "missing-model"}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), gh, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-1", Type: "review",
		Origin: domain.OriginDispatched,
	}
	attempts, err := worker.Process(t.Context(), j)
	if err != nil {
		t.Fatalf("replay should complete cleanly: %v", err)
	}
	rows, jerr := worker.q.Journal().Recent(t.Context(), "o/r", 7, 2)
	if jerr != nil || len(rows) != 1 {
		t.Fatalf("journal: %v %v", rows, jerr)
	}
	if !rows[0].PublicationReplayed {
		t.Fatalf("publication replay not recorded: %+v", rows[0])
	}
	if rows[0].Outcome != "changes_requested" {
		t.Fatalf("outcome %q, want replayed changes_requested", rows[0].Outcome)
	}
	if rows[0].Tries != 0 {
		// Model invocations are the expensive part — attempts counts job
		// attempts (cheap), Tries counts Crush runs (the tokens).
		t.Fatalf("model tokens spent on a replay: tries=%d (job attempts %d)", rows[0].Tries, attempts)
	}
	if rows[0].ReviewID != 555 {
		t.Fatalf("replayed review id %d, want 555", rows[0].ReviewID)
	}
}
