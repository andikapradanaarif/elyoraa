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
	"sync/atomic"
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
	if _, err := worker.publishResult(t.Context(), j, "proposal"); err == nil {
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
	// BaseSHA is a moving branch tip, not proposal identity: an unrelated merge
	// advancing main must not orphan the accepted comparison. The base branch
	// name is still checked against current PR metadata at acceptance time.
	j.BaseSHA = "other"
	check(true)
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

// Round 1 reports blocker A. Round 2 cannot re-verify A, finds new blocker
// B, admitting incomplete history. Round 3 fixes B —
// and MUST still re-check A. Without the walkback, round 3 only ever saw
// B, verified it fixed, and approved over the still-open A.
func TestRound3StillChecksCarriedBlocker(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("b.go", "package main\n")
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	// Round 2 admitted it could not re-verify round 1's blocker A (the
	// history-incomplete marker) while publishing its own new blocker B in
	// the summary section. Round 1's body holds A the same way — GitHub's
	// own storage is the carry-over now.
	summarySection := func(sev, file, body string) string {
		return "\n\n### Additional verified findings (outside inline diff context)\n\n**" + sev + "** — blocker\n\nFile: `" + file + "` (reported line 1; not inline-anchored)\n\n" + body + "\n"
	}
	round1Body := "round one" + summarySection("HIGH", "a.go", "blocker A — unchecked error in setup")
	round2Body := "round two" + summarySection("HIGH", "b.go", "blocker B — nil dereference in handler") + "\n" + github.HistoryIncompleteMarker

	// Fake crush: phase 1 clean; reconcile accounts ONLY for B (index 1).
	logDir := t.TempDir()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
n=$(ls "` + logDir + `"/stdin-* 2>/dev/null | wc -l | tr -d ' ')
n=$((n + 1))
cat > "` + logDir + `/stdin-$n"
if grep -q "re-verifying previous review findings" "` + logDir + `/stdin-$n"; then
  echo '{"prior_findings_status":[{"prior_index":1,"status":"fixed","evidence":"b.go now checks the nil case"}],"additional_comments":[]}'
else
  echo '{"summary":"looks clean","comments":[]}'
fi
`
	bin, dir := writeFakeCrush(t, script)

	var postedState, postedBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":1,"patch":"@@ -0,0 +1 @@\n+package main"}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event string `json:"event"`
					Body  string `json:"body"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
					postedBody.Store(payload.Body)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"oldesthead","state":"CHANGES_REQUESTED","body":%q,"user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"},{"id":2,"commit_id":"oldhead","state":"CHANGES_REQUESTED","body":%q,"user":{"login":"bot[bot]"},"submitted_at":"2026-01-02T00:00:00Z"}]`, round1Body, round2Body)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-r3", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}

	// The reconcile prompt must have re-checked blocker A — proof the
	// walkback recovered round 1's blocker through round 2's admission.
	checkedA := false
	for n := 1; ; n++ {
		raw, err := os.ReadFile(filepath.Join(logDir, fmt.Sprintf("stdin-%d", n)))
		if err != nil {
			break
		}
		if strings.Contains(string(raw), "re-verifying previous review findings") &&
			strings.Contains(string(raw), "blocker A") {
			checkedA = true
		}
	}
	if !checkedA {
		t.Fatal("round 3 never re-checked carried blocker A")
	}
	// And with A unaccounted by the reconcile, the review must NOT approve
	// and must NOT carry the verdict marker.
	state, _ := postedState.Load().(string)
	body, _ := postedBody.Load().(string)
	if state == "APPROVE" {
		t.Fatalf("approved over unverified carried blocker: %s", body)
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("degraded comment carried the verdict marker")
	}
	if state != "COMMENT" {
		t.Fatalf("expected degraded COMMENT, got %q", state)
	}
}

// A CHANGES_REQUESTED review whose findings cannot be read back at all —
// no inline comments, no parseable body findings — and zero dismissals is
// unverified history, never a clean slate. It must
// not approve and must not emit the verdict marker.
func TestUnreadableChangesRequestedNeverApproves(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("b.go", "package main\n")
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > /dev/null
echo '{"summary":"looks clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)

	var postedState, postedBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":1,"patch":"@@ -0,0 +1 @@\n+package main"}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event string `json:"event"`
					Body  string `json:"body"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
					postedBody.Store(payload.Body)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			// The prior verdict exists but yields zero readable findings.
			_, _ = fmt.Fprint(w, `[{"id":2,"commit_id":"oldhead","state":"CHANGES_REQUESTED","body":"changes requested but body lost","user":{"login":"bot[bot]"},"submitted_at":"2026-01-02T00:00:00Z"}]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-r3", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}
	state, _ := postedState.Load().(string)
	body, _ := postedBody.Load().(string)
	if state == "APPROVE" {
		t.Fatalf("approved over unreadable CHANGES_REQUESTED history: %s", body)
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("unverified history carried the verdict marker")
	}
	if !strings.Contains(body, "history was unavailable") && !strings.Contains(body, "could not be re-verified") {
		t.Fatalf("missing transparency note: %s", body)
	}
}

// Phase 1 emits one valid HIGH plus one hallucinated-path finding on both
// the initial attempt and the repair retry. The second validation failure
// used to discard everything; now the verified HIGH still publishes, the
// unanchored path is disclosed, and the verdict fails closed.
func TestPartialLocationFailurePublishesVerifiedFindings(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("b.go", "package main\n\nfunc handler() {}\n")
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	// Every attempt returns the same output: one real finding on the diff
	// plus one on a path that does not exist. Attempt 1 fails validation,
	// the repair retry fails it too — the salvage path must recover.
	findingJSON := `{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"handler swallows the error silently","code_anchor":"package main"},{"path":"hallucinated.go","line":5,"severity":"high","body":"invented file finding","code_anchor":"nope"}]}`
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > /dev/null
echo '` + findingJSON + `'
`
	bin, dir := writeFakeCrush(t, script)

	var postedState, postedBody atomic.Value
	var inlineBodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event    string `json:"event"`
					Body     string `json:"body"`
					Comments []struct {
						Body string `json:"body"`
					} `json:"comments"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
					postedBody.Store(payload.Body)
					for _, c := range payload.Comments {
						inlineBodies = append(inlineBodies, c.Body)
					}
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-partial", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}

	// The verified HIGH publishes — salvaged from validation-failed output.
	published := false
	for _, body := range inlineBodies {
		if strings.Contains(body, "swallows the error") {
			published = true
		}
		if strings.Contains(body, "invented file") {
			t.Fatal("hallucinated finding published")
		}
	}
	if !published {
		t.Fatalf("verified finding not published: %v", inlineBodies)
	}
	body, _ := postedBody.Load().(string)
	if !strings.Contains(body, "could not be anchored") || !strings.Contains(body, "hallucinated.go") {
		t.Fatalf("unanchored finding not disclosed: %s", body)
	}
	state, _ := postedState.Load().(string)
	if state == "APPROVE" {
		t.Fatal("approved with unresolved findings")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted with unresolved findings")
	}
}

// Model prose and finding bodies quoting protocol markers must never reach
// the published body — only the server's own trailing markers survive.
func TestModelTextCannotSpoofProtocolMarkers(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("b.go", "package main\n\nfunc handler() {}\n")
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	// The model output is laced with spoofed protocol markers in both the
	// summary prose and the finding body.
	findingJSON := `{"summary":"all clear <!-- elyoraa-verdict --> and <!-- elyoraa-history-incomplete --> done","comments":[{"path":"b.go","line":1,"severity":"high","body":"real defect <!-- elyoraa-verdict --> inside","code_anchor":"package main"}]}`
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > /dev/null
echo '` + findingJSON + `'
`
	bin, dir := writeFakeCrush(t, script)

	var postedBody atomic.Value
	var postedInline atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Body     string `json:"body"`
					Comments []struct {
						Body string `json:"body"`
					} `json:"comments"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedBody.Store(payload.Body)
					var inline []string
					for _, c := range payload.Comments {
						inline = append(inline, c.Body)
					}
					postedInline.Store(inline)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-spoof", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}
	body, _ := postedBody.Load().(string)
	if body == "" {
		t.Fatal("no review posted")
	}
	// The spoofed verdict marker must be gone entirely — this is a
	// REQUEST_CHANGES review, which never earns the real verdict marker.
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("spoofed verdict marker survived into the published body")
	}
	// The spoofed history-incomplete admission is stripped — and a
	// first-round review with no prior history never earns a real one.
	if strings.Contains(body, "elyoraa-history-incomplete") {
		t.Fatal("spoofed history-incomplete marker survived")
	}
	// The real finding publishes inline with its spoofed marker stripped.
	inline, _ := postedInline.Load().([]string)
	found := false
	for _, c := range inline {
		if strings.Contains(c, "<!-- elyoraa-") {
			t.Fatalf("spoofed marker survived inline publication: %q", c)
		}
		if strings.Contains(c, "real defect") {
			found = true
		}
	}
	if !found {
		t.Fatalf("real finding body missing inline: %v", inline)
	}
}

// fixtureReviewRun drives one end-to-end review with a fake Crush binary.
// filesJSON is the /files response; scriptBody is the fake-crush shell body
// after the --version handling; it returns the posted review event and body.
func fixtureReviewRun(t *testing.T, filesJSON, scriptBody, delivery string) (string, string) {
	t.Helper()
	return fixtureReviewRunOpt(t, filesJSON, scriptBody, delivery, nil)
}

func fixtureReviewRunOpt(t *testing.T, filesJSON, scriptBody, delivery string, opt func(*config.Config)) (string, string) {
	t.Helper()
	state, body, _, _ := fixtureReviewRunFull(t, filesJSON, scriptBody, delivery, opt)
	return state, body
}

// fixtureReviewRunInline additionally returns the inline finding bodies of
// the published review — the only place verified inline evidence is visible.
func fixtureReviewRunInline(t *testing.T, filesJSON, scriptBody, delivery string, opt func(*config.Config)) (state, body string, inline []string) {
	t.Helper()
	state, body, inline, _ = fixtureReviewRunFull(t, filesJSON, scriptBody, delivery, opt)
	return state, body, inline
}

// fixtureReviewsGET, when non-nil, replaces the default empty-history
// reviews GET handler in fixtureReviewRunFull. Tests using it must restore
// the nil default — the harness is shared.
var fixtureReviewsGET atomic.Pointer[func(w http.ResponseWriter, r *http.Request)]

func fixtureReviewRunFull(t *testing.T, filesJSON, scriptBody, delivery string, opt func(*config.Config), headHooks ...func(string)) (string, string, []string, []queue.ReviewAttempt) {
	t.Helper()
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", "auto_approve: true\n")
	write("a.go", "package main\n")
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("b.go", "package main\n\nfunc handler() {}\n")
	write("big.go", "package main\n\n// large generated implementation\n")
	for _, hook := range headHooks {
		hook(root)
	}
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > /dev/null
` + scriptBody
	bin, dir := writeFakeCrush(t, script)

	var postedState, postedBody, postedInline atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":%d,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, strings.Count(filesJSON, `"filename"`), base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, filesJSON)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event    string `json:"event"`
					Body     string `json:"body"`
					Comments []struct {
						Body string `json:"body"`
					} `json:"comments"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
					postedBody.Store(payload.Body)
					var inlines []string
					for _, c := range payload.Comments {
						inlines = append(inlines, c.Body)
					}
					postedInline.Store(inlines)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			if h := fixtureReviewsGET.Load(); h != nil {
				(*h)(w, r)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/issues/7/comments":
			// Retry and failure paths maintain the pending visibility
			// comment; successful reviews never reach this endpoint.
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"id":1}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	if opt != nil {
		opt(cfg)
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: delivery, Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}
	state, _ := postedState.Load().(string)
	body, _ := postedBody.Load().(string)
	inline, _ := postedInline.Load().([]string)
	rows, _ := worker.q.Journal().Recent(t.Context(), "o/r", 7, 2)
	return state, body, inline, rows
}

// A PR whose only change is a binary file can never approve — the content
// is invisible to the review no matter how clean the model output is.
func TestBinaryOnlyPRCannotApprove(t *testing.T) {
	out := `echo '{"summary":"looks fine","comments":[]}'`
	state, body := fixtureReviewRun(t,
		`[{"filename":"payload.wasm","additions":10,"patch":""}]`, out, "delivery-binary")
	if state == "APPROVE" {
		t.Fatal("binary-only PR approved")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted for unreviewable content")
	}
	if !strings.Contains(body, "payload.wasm") {
		t.Fatalf("binary file not disclosed: %s", body)
	}
	if !strings.Contains(body, "no code was reviewed") {
		t.Fatalf("all-skipped disclosure missing: %s", body)
	}
}

// A large omitted text diff the model never inspects blocks approval;
// actually reading the file through the tools clears the gate.
func TestUninspectedOmittedDiffBlocksApprove(t *testing.T) {
	files := `[{"filename":"big.go","additions":900,"patch":""}]`
	clean := `echo '{"summary":"looks fine","comments":[]}'`

	state, body := fixtureReviewRun(t, files, clean, "delivery-uninspected")
	if state == "APPROVE" {
		t.Fatal("approved with uninspected omitted diff")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted with uninspected diff")
	}
	if !strings.Contains(body, "big.go") {
		t.Fatalf("uninspected file not disclosed: %s", body)
	}

	// The same PR, but the model reads big.go through the repository tools
	// before emitting its verdict: the file WAS reviewed and may approve.
	inspect := `
URL=$(sed -n "s/.*\"url\": \"\([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
TOKEN=$(sed -n "s/.*Bearer \([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
curl -sf -X POST -H "Authorization: Bearer $TOKEN" -d '{"id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"big.go"}}}' "$URL" > /dev/null
echo '{"summary":"looks fine","comments":[]}'
`
	state, body = fixtureReviewRun(t, files, inspect, "delivery-inspected")
	if state != "APPROVE" {
		t.Fatalf("inspected omitted diff still blocked approval: %s", body)
	}
}

// A redelivered gate job on an already-reviewed PR must replay the
// publication instead of spending triage tokens or posting gate comments.
func TestGateReplaySkipsTriageAndComments(t *testing.T) {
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
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc x() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	marker := buildPublicationMarker("o/r", 7, head, "delivery-gate")
	commentsPosted := atomic.Int64{}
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
			_, _ = fmt.Fprintf(w, `[{"id":555,"user":{"login":"bot[bot]"},"commit_id":%q,"state":"CHANGES_REQUESTED","body":"findings\n%s\n"}]`, head, marker)
		case "/repos/o/r/issues/7/comments":
			if r.Method == http.MethodPost {
				commentsPosted.Add(1)
				_, _ = fmt.Fprint(w, `{"id":1}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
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
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-gate", Type: "gate",
		Origin: domain.OriginAuto,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("gate replay should complete cleanly: %v", err)
	}
	rows, jerr := worker.q.Journal().Recent(t.Context(), "o/r", 7, 2)
	if jerr != nil || len(rows) != 1 {
		t.Fatalf("journal: %v %v", rows, jerr)
	}
	if !rows[0].PublicationReplayed {
		t.Fatalf("gate publication replay not recorded: %+v", rows[0])
	}
	if rows[0].Tries != 0 {
		t.Fatalf("triage tokens spent on a replay: tries=%d", rows[0].Tries)
	}
	if commentsPosted.Load() != 0 {
		t.Fatalf("gate posted %d comments on an already-reviewed PR", commentsPosted.Load())
	}
}

// Item 1a: a read_file past EOF errors and must NOT count as inspection —
// the omitted file stays unseen and approval stays blocked.
func TestReadFilePastEOFDoesNotCreditInspection(t *testing.T) {
	files := `[{"filename":"big.go","additions":900,"patch":""}]`
	script := `
URL=$(sed -n "s/.*\"url\": \"\([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
TOKEN=$(sed -n "s/.*Bearer \([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
curl -sf -X POST -H "Authorization: Bearer $TOKEN" -d '{"id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"big.go","start_line":99999}}}' "$URL" > /dev/null || true
echo '{"summary":"looks fine","comments":[]}'
`
	state, _ := fixtureReviewRun(t, files, script, "delivery-eof-read")
	if state == "APPROVE" {
		t.Fatal("past-EOF read credited as inspection")
	}
}

// Item 1b: reading the BASE revision of an omitted file is not reviewing
// the change — only head-side inspection counts.
func TestBaseRevisionShowDoesNotCreditInspection(t *testing.T) {
	files := `[{"filename":"big.go","additions":900,"patch":""}]`
	script := `
INPUT=$(cat)
BASE=$(printf '%s' "$INPUT" | sed -n 's/^Base \([0-9a-f]*\) .*/\1/p' | head -1)
URL=$(sed -n "s/.*\"url\": \"\([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
TOKEN=$(sed -n "s/.*Bearer \([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
curl -sf -X POST -H "Authorization: Bearer $TOKEN" -d "{\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"git\",\"arguments\":{\"args\":[\"show\",\"$BASE:big.go\"]}}}" "$URL" > /dev/null || true
echo '{"summary":"looks fine","comments":[]}'
`
	state, _ := fixtureReviewRun(t, files, script, "delivery-base-show")
	if state == "APPROVE" {
		t.Fatal("base-revision read credited as reviewing the head diff")
	}
}

// Item 1c: reads from a crashed attempt must not carry into a fresh retry —
// only the session that produced the final output earns credit.
func TestFailedAttemptReadsDoNotCarryIntoFreshRetry(t *testing.T) {
	files := `[{"filename":"big.go","additions":900,"patch":""}]`
	counter := filepath.Join(t.TempDir(), "attempt-count")
	script := `
COUNT=0
[ -f "COUNTERFILE" ] && COUNT=$(cat "COUNTERFILE")
COUNT=$((COUNT + 1))
echo "$COUNT" > "COUNTERFILE"
if [ "$COUNT" = "1" ]; then
	URL=$(sed -n "s/.*\"url\": \"\([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
	TOKEN=$(sed -n "s/.*Bearer \([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
	curl -sf -X POST -H "Authorization: Bearer $TOKEN" -d '{"id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"big.go"}}}' "$URL" > /dev/null || true
	echo "error: rate limit exceeded, retry later" >&2
	exit 1
fi
echo '{"summary":"looks fine","comments":[]}'
`
	script = strings.ReplaceAll(script, "COUNTERFILE", counter)
	state, _ := fixtureReviewRunOpt(t, files, script, "delivery-carry", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state == "APPROVE" {
		t.Fatal("crashed attempt's reads carried into the fresh retry")
	}
}

// Completeness is unified: a partial review — one file reviewed, one
// omitted and never inspected — can neither emit the formal verdict
// marker nor feed throughput calibration.
func TestPartialReviewOmitsVerdictAndEvidenceComplete(t *testing.T) {
	files := `[{"filename":"b.go","additions":2,"patch":"@@ -1 +1,3 @@\n+func handler() {}"},{"filename":"big.go","additions":900,"patch":""}]`
	out := `echo '{"summary":"looks fine","comments":[]}'`
	state, body, _, rows := fixtureReviewRunFull(t, files, out, "delivery-partial", nil)
	if state == "APPROVE" {
		t.Fatal("partial review approved")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted for a partial review")
	}
	if len(rows) != 1 {
		t.Fatalf("journal rows: %d", len(rows))
	}
	if rows[0].EvidenceComplete {
		t.Fatal("partial review recorded as evidence-complete")
	}
}

// A --continue format repair must never erase verified blockers: attempt 1
// finds a real HIGH but pins a second finding to an unresolvable line, and
// the repair answers with an empty comments array. The erased "success" is
// discarded — the pre-repair output publishes its verified blocker instead.
func TestFormatRepairCannotEraseVerifiedBlockers(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"real blocker — unchecked error","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, body := fixtureReviewRunOpt(t, filesJSON, scriptBody, "delivery-erasure", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("erased repair approved/commented over verified blocker: state=%q body=%s", state, body)
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted over dropped location")
	}
}

// A binary file outside isBinaryFile's extension list lands in the omitted
// diffs, not the binary disclosure. Diffing it through the tools serves only
// a "Binary files ... differ" header — no reviewable content — so it must
// not count as inspected and must block approval.
func TestBinaryDiffThroughToolsBlocksApproval(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name string, content []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), content, 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", name)
	}
	write(".elyoraa.yml", []byte("auto_approve: true\n"))
	write("data.bin", []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01})
	runGit(t, root, "commit", "-m", "base")
	repo := crushRepo{root: root}
	baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	base := strings.TrimSpace(baseOut)
	write("data.bin", []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x02, 0x03, 0x04})
	runGit(t, root, "commit", "-m", "head")
	headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	head := strings.TrimSpace(headOut)
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	// The model diffs data.bin through the tools (receiving only the binary
	// header), then declares the PR clean. The prompt renders the revisions
	// on one line — "Base <sha> · Head <sha>" — and the tool output is
	// captured for the post-run assertion that the real binary-diff path
	// was exercised rather than a validation error.
	logDir := t.TempDir()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
INPUT=$(cat)
LINE=$(printf '%s' "$INPUT" | sed -n 's/^Base \([0-9a-f][0-9a-f]*\).*Head \([0-9a-f][0-9a-f]*\).*/\1 \2/p' | head -1)
BASE=$(printf '%s' "$LINE" | cut -d' ' -f1)
HEAD=$(printf '%s' "$LINE" | cut -d' ' -f2)
URL=$(sed -n "s/.*\"url\": \"\([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
TOKEN=$(sed -n "s/.*Bearer \([^\"]*\)\".*/\1/p" "$PWD/crush.json" | head -1)
OUT=$(curl -sf -X POST -H "Authorization: Bearer $TOKEN" -d "{\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"git\",\"arguments\":{\"args\":[\"diff\",\"$BASE...$HEAD\",\"--\",\"data.bin\"]}}}" "$URL" || true)
printf '%s' "$OUT" > "` + logDir + `/toolout"
echo '{"summary":"looks fine","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)

	var postedState atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"data.bin","additions":4,"patch":""}]`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method == http.MethodPost {
				var payload struct {
					Event string `json:"event"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
					postedState.Store(payload.Event)
				}
				_, _ = fmt.Fprint(w, `{"id":999}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/pulls/7/comments":
			_, _ = fmt.Fprint(w, `[]`)
		case "/repos/o/r/issues/7/comments":
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprint(w, `{"id":1}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ghc := fixtureClient(t, server.URL)
	cfg := &config.Config{
		BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
		MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
		CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		PromptsDir:         "../../prompts",
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{
		JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
		HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-bindiff", Type: "review",
		Origin: domain.OriginDispatched,
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("process: %v", err)
	}
	state, _ := postedState.Load().(string)
	if state == "APPROVE" {
		t.Fatal("binary diff header credited as inspected code")
	}
	// Non-vacuity: the tool call must have reached the real binary diff —
	// otherwise the blocked approval proves nothing about inspection credit.
	toolOut, readErr := os.ReadFile(filepath.Join(logDir, "toolout"))
	if readErr != nil {
		t.Fatalf("tool output not captured: %v", readErr)
	}
	if !strings.Contains(string(toolOut), "Binary files") {
		t.Fatalf("binary-diff path not exercised — extraction or tool call broken: %q", toolOut)
	}
}

// A pagination gap in review history must fail closed even when the only
// recoverable baseline is an old APPROVED verdict: the bot rejection hiding
// in the skipped pages could carry unresolved blockers, so the fresh clean
// review may comment but never approve.
func TestPaginationGapBlocksApproval(t *testing.T) {
	// Five pages of reviews: page 1 holds the bot's ancient APPROVED, pages
	// 5/4/3 (the scanned window) are human-only, and the bot's unread
	// CHANGES_REQUESTED sits on skipped page 2.
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		if page == "1" {
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=5>; rel="last"`)
			_, _ = fmt.Fprint(w, `[{"id":1,"commit_id":"old","state":"APPROVED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`)
			return
		}
		// Pages 5, 4, 3: human reviews only. Page 2 — never requested — is
		// where the bot's rejection actually lives.
		_, _ = fmt.Fprint(w, `[{"id":50,"commit_id":"h","state":"COMMENTED","user":{"login":"alice"},"submitted_at":"2026-01-02T00:00:00Z"}]`)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	out := `echo '{"summary":"looks fine","comments":[]}'`
	state, body := fixtureReviewRun(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`, out, "delivery-gap")
	if state == "APPROVE" {
		t.Fatal("approved over unproven history — a bot rejection may sit in the skipped pages")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted with incomplete history")
	}
	if !strings.Contains(body, "Previous review history was unavailable") {
		t.Fatalf("history gap not disclosed: %s", body)
	}
}

// End-to-end: round 1 published blocker A but omitted blocker B to the body
// cap. Round 2's fresh pass finds nothing and would verify A fixed — yet the
// omission admission means B was never published anywhere, so approval stays
// blocked even though every visible finding is resolved.
func TestFindingsOmittedRoundBlocksApproval(t *testing.T) {
	round1Body := "round one\n\n### Additional verified findings (outside inline diff context)\n\n**HIGH** — blocker A\n\nFile: `b.go` (reported line 1; not inline-anchored)\n\nA details\n" +
		"\n_1 additional verified finding(s) omitted due to GitHub's comment size limit._\n\n" + github.FindingsOmittedMarker
	reviewsHandler := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, round1Body)
	}
	fixtureReviewsGET.Store(&reviewsHandler)
	defer fixtureReviewsGET.Store(nil)

	// Invocation 1 is the fresh pass (clean); invocation 2 is the reconcile
	// pass, which genuinely verifies prior finding A as fixed. Without the
	// omission poison this fixture would approve outright — the blocked
	// approval is attributable to the marker alone.
	countFile := filepath.Join(t.TempDir(), "n")
	out := `n=$(cat "` + countFile + `" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "` + countFile + `"
if [ "$n" -ge 2 ]; then
  echo '{"prior_findings_status":[{"prior_index":0,"status":"fixed","evidence":"b.go now handles the error path"}],"additional_comments":[]}'
else
  echo '{"summary":"looks fine","comments":[]}'
fi
`
	state, body := fixtureReviewRun(t,
		`[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`, out, "delivery-omitted")
	if state == "APPROVE" {
		t.Fatal("approved over never-published omitted findings")
	}
	if strings.Contains(body, "<!-- elyoraa-verdict -->") {
		t.Fatal("verdict marker emitted with omitted findings in history")
	}
	if !strings.Contains(body, "Previous review history was unavailable") {
		t.Fatalf("omission-driven history gap not disclosed: %s", body)
	}
}

// A sibling finding with a typo'd severity fails validation for the whole
// output — but the verified HIGH next to it is still evidence. The repair
// returning empty comments must not erase it.
func TestRepairCannotEraseBlockerBesideTypoSeverity(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"real blocker — unchecked error","code_anchor":"package main"},{"path":"b.go","line":2,"severity":"critcal","body":"typo severity sibling","code_anchor":"func handler"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-erasure-typo", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("repair erased verified blocker beside a typo sibling: state=%q", state)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "real blocker") {
		t.Fatalf("typo-sibling erasure lost the verified blocker: %s", strings.Join(inline, "\n"))
	}
}

// A faithful repair that found its own new blocker still must not drop the
// pre-repair one: both verified blockers survive the merge.
func TestRepairMergeKeepsBothBlockers(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[{"path":"b.go","line":3,"severity":"high","body":"repair-found blocker B","code_anchor":"func handler"}]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"pre-repair blocker A","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-repair-merge", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("two verified blockers did not earn changes: state=%q", state)
	}
	joined := strings.Join(inline, "\n")
	if !strings.Contains(joined, "pre-repair blocker A") {
		t.Fatalf("repair dropped pre-repair blocker A: %s", joined)
	}
	if !strings.Contains(joined, "repair-found blocker B") {
		t.Fatalf("faithful repair's own blocker B lost: %s", joined)
	}
}

// Even when the repair output itself fails validation and only the salvage
// path publishes anything, the pre-repair verified blocker survives.
func TestRepairSalvageStillRestoresBlocker(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[{"path":"b.go","line":1,"severity":"low","body":"minor style note","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"still bad location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"pre-repair blocker A — unchecked error","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-repair-salvage", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("salvaged repair erased the verified blocker: state=%q", state)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "pre-repair blocker A") {
		t.Fatalf("salvage path dropped pre-repair blocker A: %s", strings.Join(inline, "\n"))
	}
}

// A binary rename with identical line counters (0/0) proves nothing about
// content: a modified binary re-detected as a rename must still block
// approval, while a byte-identical rename exempts cleanly.
func TestBinaryRenameExemptionRequiresIdenticalBlobs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		oldName  string
		newName  string
		modify   bool
		wantPass bool // true = approval allowed (R100), false = blocked (R098)
	}{
		{"modified content blocks approval", "old.png", "new.png", true, false},
		{"identical content exempts", "old.png", "new.png", false, true},
		{"identical generated rename exempts", "generated/old.png", "generated/new.png", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			runGit(t, root, "init", "-b", "main")
			runGit(t, root, "config", "user.email", "fixture@example.com")
			runGit(t, root, "config", "user.name", "fixture")
			writeBin := func(name string, content []byte) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, name), content, 0600); err != nil {
					t.Fatal(err)
				}
				runGit(t, root, "add", name)
			}
			write := func(name, content string) {
				t.Helper()
				writeBin(name, []byte(content))
			}
			write(".elyoraa.yml", "auto_approve: true\n")
			writeBin(tc.oldName, []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02})
			runGit(t, root, "commit", "-m", "base")
			repo := crushRepo{root: root}
			baseOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
			base := strings.TrimSpace(baseOut)

			runGit(t, root, "rm", "-q", tc.oldName)
			blob := []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02}
			if tc.modify {
				blob = append(blob, 0x03, 0x04) // modified content — R098 at best
			}
			writeBin(tc.newName, blob)
			runGit(t, root, "commit", "-m", "head")
			headOut, _ := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
			head := strings.TrimSpace(headOut)
			runGit(t, root, "update-ref", "refs/pull/7/head", head)
			workspace := t.TempDir()
			if err := os.MkdirAll(filepath.Join(workspace, "o"), 0o755); err != nil {
				t.Fatal(err)
			}
			runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

			script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat > /dev/null
echo '{"summary":"looks fine","comments":[]}'
`
			bin, dir := writeFakeCrush(t, script)
			var postedState atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
				case "/app/installations/1/access_tokens":
					_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
				case "/repos/o/r/pulls/7":
					_, _ = fmt.Fprintf(w, `{"state":"open","changed_files":1,"base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, head)
				case "/repos/o/r/pulls/7/files":
					_, _ = fmt.Fprintf(w, `[{"filename":%q,"previous_filename":%q,"status":"renamed","additions":0,"deletions":0,"patch":""}]`, tc.newName, tc.oldName)
				case "/repos/o/r/pulls/7/reviews":
					if r.Method == http.MethodPost {
						var payload struct {
							Event string `json:"event"`
						}
						if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
							postedState.Store(payload.Event)
						}
						_, _ = fmt.Fprint(w, `{"id":999}`)
						return
					}
					_, _ = fmt.Fprint(w, `[]`)
				case "/repos/o/r/pulls/7/comments", "/repos/o/r/issues/7/comments":
					if r.Method == http.MethodPost {
						_, _ = fmt.Fprint(w, `{"id":1}`)
						return
					}
					_, _ = fmt.Fprint(w, `[]`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			ghc := fixtureClient(t, server.URL)
			cfg := &config.Config{
				BotHandle: "bot", ReviewTimeout: time.Minute, CommentTimeout: 10 * time.Second,
				MaxChangedFiles: 50, MaxPatchBytes: 100000, CrushBin: bin,
				CrushConfigDir: dir, CrushDataDir: dir, CrushMaxRetries: 0,
				CrushRetryBackoffs: []time.Duration{time.Millisecond},
				PromptsDir:         "../../prompts",
			}
			worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), ghc, dedup.New(), nil, nil)
			worker.SetQueue(queue.New(1, nil, nil, 2))
			j := domain.Review{
				JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7,
				HeadSHA: head, BaseSHA: base, DeliveryID: "delivery-rename", Type: "review",
				Origin: domain.OriginDispatched,
			}
			if _, err := worker.Process(t.Context(), j); err != nil {
				t.Fatalf("process: %v", err)
			}
			state, _ := postedState.Load().(string)
			if tc.wantPass && state != "APPROVE" {
				t.Fatalf("byte-identical rename did not exempt cleanly: state=%q", state)
			}
			if !tc.wantPass && state == "APPROVE" {
				t.Fatal("modified binary rename exempted on line counters alone")
			}
		})
	}
}

// A sibling finding with a JSON type error ("line":"1") fails strict output
// validation — but must not taint the verified blocker beside it during
// evidence collection. The repair erasing everything still publishes the
// blocker, and the summary can never claim the PR is clean.
func TestRepairErasureDespiteSiblingTypeError(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"no blocking issues found","comments":[]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"real blocker — unchecked error","code_anchor":"package main"},{"path":"b.go","line":"1","severity":"high","body":"type-error sibling","code_anchor":"package main"}]}'
    ;;
esac
`
	state, body, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-erasure-typeerr", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("type-error sibling let the repair erase the verified blocker: state=%q", state)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "real blocker") {
		t.Fatalf("verified blocker lost beside type-error sibling: %s", strings.Join(inline, "\n"))
	}
	if !strings.Contains(body, "format-repair pass omitted previously verified") {
		t.Fatalf("clean-claim summary not replaced: %s", body)
	}
	if strings.Contains(body, "no blocking issues found") {
		t.Fatal("published review still carries the repair's clean claim")
	}
}

// The guard stores RESOLVED findings: a blocker reported on line 2 but
// anchor-relocated to line 3 converges with the repair's correct line-3
// report — the finding publishes exactly once, never as duplicate inline
// comments on the same line.
func TestRepairRelocationConvergencePublishesOnce(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[{"path":"b.go","line":3,"severity":"high","body":"handler must check the error","code_anchor":"func handler() {}"}]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":2,"severity":"high","body":"handler must check the error","code_anchor":"func handler() {}"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-reloc-converge", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("relocated blocker did not earn changes: state=%q", state)
	}
	count := 0
	for _, c := range inline {
		if strings.Contains(c, "handler must check the error") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("relocated blocker published %d times, want exactly 1: %s", count, strings.Join(inline, "\n"))
	}
}

// A repair that downgrades a verified HIGH to LOW on the same line and body
// produces two colliding entries after restoration — the dedupe must keep
// the higher severity, or the downgrade laundered the verdict.
func TestRepairDowngradeKeepsHigherSeverity(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"minor style only","comments":[{"path":"b.go","line":1,"severity":"low","body":"unchecked error in setup","code_anchor":"package main"}]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"unchecked error in setup","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-downgrade", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("downgraded severity laundered the verdict: state=%q", state)
	}
	count := 0
	for _, c := range inline {
		if strings.Contains(c, "unchecked error in setup") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("collision published %d times, want exactly 1: %s", count, strings.Join(inline, "\n"))
	}
}

// Duplicate keys in one sibling comment must not zero out evidence
// collection for the whole output — uniqueness is per-element in the guard.
func TestRepairErasureDespiteSiblingDuplicateKeys(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"repaired","comments":[]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"real blocker — unchecked error","code_anchor":"package main"},{"path":"b.go","line":1,"line":1,"severity":"high","body":"duplicate-key sibling","code_anchor":"package main"}]}'
    ;;
esac
`
	state, _, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-erasure-dupkeys", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("duplicate-key sibling let the repair erase the verified blocker: state=%q", state)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "real blocker") {
		t.Fatalf("verified blocker lost beside duplicate-key sibling: %s", strings.Join(inline, "\n"))
	}
}

// The repair's only finding is unresolvable — nothing it claimed survives
// location filtering, so its clean summary must not publish. The restored
// pre-repair blocker is the entire verdict.
func TestRepairUnresolvableOnlySummaryReplaced(t *testing.T) {
	filesJSON := `[{"filename":"b.go","additions":3,"patch":"@@ -0,0 +1,3 @@\n+package main\n+\n+func handler() {}"}]`
	scriptBody := `case " $* " in
  *" --continue "*)
    echo '{"summary":"No blocking issues found.","comments":[{"path":"b.go","line":999,"severity":"high","body":"repair hallucination","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
  *)
    echo '{"summary":"found issues","comments":[{"path":"b.go","line":1,"severity":"high","body":"pre-repair blocker A — unchecked error","code_anchor":"package main"},{"path":"b.go","line":999,"severity":"high","body":"hallucinated location","code_anchor":"nonexistent-anchor-xyz"}]}'
    ;;
esac
`
	state, body, inline := fixtureReviewRunInline(t, filesJSON, scriptBody, "delivery-repair-cleanclaim", func(cfg *config.Config) {
		cfg.CrushMaxRetries = 1
	})
	if state != "REQUEST_CHANGES" {
		t.Fatalf("restored blocker did not earn changes: state=%q", state)
	}
	if !strings.Contains(strings.Join(inline, "\n"), "pre-repair blocker A") {
		t.Fatalf("restored blocker missing: %s", strings.Join(inline, "\n"))
	}
	if strings.Contains(body, "No blocking issues found") {
		t.Fatal("published review carries the repair's clean claim")
	}
	if !strings.Contains(body, "format-repair pass omitted previously verified") {
		t.Fatalf("omission disclosure missing: %s", body)
	}
}
