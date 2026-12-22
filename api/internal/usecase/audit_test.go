package usecase

import (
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
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestPolicyAndEvidenceAgree(t *testing.T) {
	marked := gitattrMatcher([]byte("*.go linguist-generated\nkeep.go -linguist-generated\nother.go linguist-generated=false\nthird.go !linguist-generated\nkeep.go linguist-vendored\n/only.txt linguist-generated=true"))
	for _, p := range []string{"other.go", "third.go", "sub/only.txt", "ungenerated/a", "redistribution/foo"} {
		if marked(p) || isGeneratedPath(p) {
			t.Errorf("excluded %s", p)
		}
	}
	for _, p := range []string{"keep.go", "only.txt", "sub/a.go"} {
		if !marked(p) {
			t.Errorf("missed %s", p)
		}
	}
	pr := &github.PRInfo{PatchText: "unsafe original", Files: []*github.FileInfo{
		{Path: "schema", Patch: strings.Repeat("x", 200000), MetadataOnly: true, Additions: 20},
		{Path: "main", Patch: "safe patch", Additions: 1},
		{Path: "missing", Additions: 1},
		{Path: "public", PreviousPath: ".env", Patch: "private"},
	}}
	for _, large := range []bool{true, false} {
		pr.PatchTooBig = large
		patch, missing := reviewPatch(pr, 100)
		if patch != "[1]\nsafe patch\n" || strings.Join(missing, ",") != "missing" {
			t.Fatalf("patch %q missing %v", patch, missing)
		}
		p := newReviewProgress(pr)
		p.requirePatches(pr, append(missing, "schema"))
		p.start(time.Now())
		if len(p.offsets) != 1 {
			t.Fatal(p.offsets)
		}
	}
}

func TestMentionAndRouting(t *testing.T) {
	cfg := p2Config()
	cfg.PRSizeGate = true
	u := testWebhookUsecase(cfg)
	for _, body := range []string{"elyoraa", "https://host/@elyoraa", "a@elyoraa.org", "@elyoraa-dev", "@elyoraabot"} {
		if u.isBotMentioned(body) {
			t.Fatal(body)
		}
	}
	for _, body := range []string{"@ELYORAA /review", "please @elyoraa, check", "(@elyoraa)"} {
		if !u.isBotMentioned(body) {
			t.Fatal(body)
		}
	}
	// Natural-language acceptance without a saved proposal falls through to
	// the normal oversize split-proposal path.
	j := autoJob()
	j.TriggerComment = "@elyoraa go ahead"
	j.TriggerAssociation = "MEMBER"
	u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, bigPRInfo(), sizeStats{})
	if j.Type != "split" || j.SplitCreate {
		t.Fatal(j)
	}
	// A rejected exact /accept is terminal intake intent: it must not fall
	// through into the size gate as an implicit split/review request.
	j = autoJob()
	j.TriggerComment = "@elyoraa /accept"
	j.TriggerAssociation = "MEMBER"
	u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, bigPRInfo(), sizeStats{})
	if j.Type == "split" || j.SplitCreate || j.Origin != domain.OriginDispatched {
		t.Fatal(j)
	}
	u.cache = cache.New(t.TempDir(), "", t.TempDir(), "")
	// A nil GitHub client would panic if the PR lookup ran.
	_, err := u.handleIssueComment(t.Context(), "d", []byte(`{"action":"created","repository":{"full_name":"o/r"},"issue":{"number":1,"pull_request":{"url":"x"}},"comment":{"body":"@elyoraa","user":{"login":"alice"}}}`))
	if err != nil {
		t.Fatal(err)
	}
}

func TestIssueRequiresPriorDelivery(t *testing.T) {
	u := testWebhookUsecase(p2Config())
	j := domain.Review{JobKey: "issue", DeliveryID: "one", Owner: "o", Repo: "r", PRNumber: 1, Type: "issue", TriggerAssociation: "MEMBER"}
	r := ReviewUsecase{}
	if note, err := r.createIssues(t.Context(), &j, nil); err != nil || !strings.Contains(note, "skipped") {
		t.Fatal(note, err)
	}
	tracker := u.q.Tracker()
	tracker.Enqueued(t.Context(), j)
	tracker.Completed(t.Context(), j, 1)
	if priorBotReply(tracker, t.Context(), &j) {
		t.Fatal("redelivery counted as history")
	}
	j.DeliveryID = "two"
	j.PriorBotReply = priorBotReply(tracker, t.Context(), &j)
	tracker.Enqueued(t.Context(), j)
	if !j.PriorBotReply {
		t.Fatal("previous issue reply lost")
	}
	if _, err := r.createIssues(t.Context(), &j, nil); err == nil {
		t.Fatal("follow-up never reached journal guard")
	}
}

func TestCachedTokensPerInstallation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`, r.URL.Path, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer srv.Close()
	gh := fixtureClient(t, srv.URL)
	var wg sync.WaitGroup
	for i := range 16 {
		id := int64(1 + i%2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := gh.InstallationToken(t.Context(), id)
			if err != nil || !strings.Contains(token, fmt.Sprintf("/installations/%d/", id)) {
				t.Errorf("installation mismatch %v", err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("minted %d times", calls.Load())
	}
}

func TestCrushChildAndRetryBoundary(t *testing.T) {
	for _, key := range []string{
		"GITHUB_WEBHOOK_SECRET", "GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_TOKEN", "GH_TOKEN", "GHCR_TOKEN",
		"ADMIN_TOKEN", "MASTER_ADMIN_EMAIL", "DATABASE_URL", "TEST_DATABASE_URL", "POSTGRES_PASSWORD",
		"MEM0_API_KEY", "ELYORAA_TOKEN_DIR", "QUEUE_FILE_PATH", "ENV_FILE", "GIT_ASKPASS", "GIT_ASKPASS_PATH",
		"LD_PRELOAD", "UNRELATED_SECRET",
	} {
		t.Setenv(key, "server-value")
	}
	for key, value := range map[string]string{
		"OPENAI_API_KEY": "provider-value", "ANTHROPIC_API_KEY": "anthropic-value", "GOOGLE_API_KEY": "google-value",
		"AWS_REGION": "us-east-1", "HTTP_PROXY": "http://proxy.example", "LC_ALL": "C.UTF-8", "TZ": "UTC", "TERM": "xterm",
	} {
		t.Setenv(key, value)
	}
	r := ReviewUsecase{cfg: &config.Config{CrushBin: "env"}}
	out, err := r.execCrush(t.Context(), t.TempDir(), nil, "", 1, 0)
	if err != nil {
		t.Fatalf("env probe: %v", err)
	}
	childEnv := map[string]string{}
	for line := range strings.Lines(out) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if ok {
			childEnv[key] = value
		}
	}
	for _, key := range []string{
		"GITHUB_WEBHOOK_SECRET", "GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_TOKEN", "GH_TOKEN", "GHCR_TOKEN",
		"ADMIN_TOKEN", "MASTER_ADMIN_EMAIL", "DATABASE_URL", "TEST_DATABASE_URL", "POSTGRES_PASSWORD",
		"MEM0_API_KEY", "ELYORAA_TOKEN_DIR", "QUEUE_FILE_PATH", "ENV_FILE", "GIT_ASKPASS", "GIT_ASKPASS_PATH",
		"LD_PRELOAD", "UNRELATED_SECRET",
	} {
		if _, ok := childEnv[key]; ok {
			t.Fatalf("child environment forwarded server secret %s", key)
		}
	}
	for key, want := range map[string]string{
		"OPENAI_API_KEY": "provider-value", "ANTHROPIC_API_KEY": "anthropic-value", "GOOGLE_API_KEY": "google-value",
		"AWS_REGION": "us-east-1", "HTTP_PROXY": "http://proxy.example", "LC_ALL": "C.UTF-8", "TZ": "UTC", "TERM": "xterm",
	} {
		if childEnv[key] != want {
			t.Fatalf("child environment %s = %q, want %q", key, childEnv[key], want)
		}
	}
	if childEnv["PATH"] == "" {
		t.Fatal("child environment did not preserve PATH")
	}
	for _, text := range []string{"timeout line 401", "dial tcp :4030 connection refused", "no such file or directory: timeout"} {
		if ok, _ := classifyCrushError(errors.New("run"), t.Context(), text); !ok {
			t.Fatal(text)
		}
	}
	if ok, _ := classifyCrushError(errors.New("run"), t.Context(), "HTTP 403 timeout"); ok {
		t.Fatal("retried credentials")
	}
}

func TestGitContentNeedsExactPath(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init")
	runGit(t, root, "config", "user.name", "test")
	runGit(t, root, "config", "user.email", "test@example.com")
	repo := crushRepo{root: root}
	commit := func() string {
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "--allow-empty", "-m", "change")
		id, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(id)
	}
	base := commit()
	if err := os.Mkdir(filepath.Join(root, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"src/public": "visible", "src/private.key": "hidden"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rev := base + "..." + commit()
	for _, args := range [][]string{{"diff", rev}, {"diff", rev, "--", "src"}, {"log", "-p"}, {"show", "HEAD"}, {"show", "HEAD:src/private.key"}} {
		if _, err := repo.modelGit(t.Context(), args); err == nil {
			t.Fatal(args)
		}
	}
	out, err := repo.modelGit(t.Context(), []string{"diff", rev, "--", "src/public"})
	if err != nil || !strings.Contains(out, "visible") || strings.Contains(out, "hidden") {
		t.Fatal(err)
	}
}

func TestUnknownActionBucket(t *testing.T) {
	m := metrics.New()
	m.IncRespondAction("unexpected-one")
	m.IncRespondAction("unexpected-two")
	w := httptest.NewRecorder()
	m.Handler(w, nil)
	if strings.Contains(w.Body.String(), "unexpected") || !strings.Contains(w.Body.String(), `action="unknown"} 2`) {
		t.Fatal(w.Body.String())
	}
}
