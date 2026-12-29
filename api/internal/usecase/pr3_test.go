package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestMentionAuthorizationIntake(t *testing.T) {
	for _, tc := range []struct {
		name   string
		router string
		body   string
	}{
		{"keywords slash review", "keywords", "@elyoraa /review"},
		{"keywords natural mention", "keywords", "@elyoraa please look at this"},
		{"agent slash split", "agent", "@elyoraa /split"},
		{"agent slash accept", "agent", "@elyoraa /accept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := p2Config()
			cfg.MentionRouter = tc.router
			u := testWebhookUsecase(cfg)

			activeJob := autoJob()
			activeJob.DeliveryID = "active"
			activeCtx, _, ok := u.d.TryStart(t.Context(), activeJob)
			if !ok {
				t.Fatal("could not seed active job")
			}

			j := autoJob()
			j.DeliveryID = "unauthorized"
			j.TriggerKind = "issue_comment"
			j.TriggerID = 99
			j.TriggerComment = tc.body
			j.TriggerAuthor = "mallory"
			j.TriggerAssociation = "NONE"
			j.Origin = domain.OriginMentionKeyword
			_, err := u.enqueueReview(t.Context(), j, nil, domain.RepoConfig{})
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("expected ErrUnauthorized, got %v", err)
			}
			select {
			case <-activeCtx.Done():
				t.Fatal("unauthorized mention superseded active work")
			default:
			}
			if u.d.Active() != 1 {
				t.Fatalf("unauthorized mention changed dedup state: active=%d", u.d.Active())
			}
		})
	}

	// Agent mode still permits a read-only conversational question from an
	// outsider; only declared work is re-authorized before execution.
	cfg := p2Config()
	cfg.MentionRouter = "agent"
	u := testWebhookUsecase(cfg)
	j := autoJob()
	j.Type = "respond"
	j.JobKey = "respond/o/r/7/100"
	j.DeliveryID = "question"
	j.TriggerKind = "issue_comment"
	j.TriggerID = 100
	j.TriggerComment = "@elyoraa what does this function do?"
	j.TriggerAuthor = "mallory"
	j.TriggerAssociation = "NONE"
	if _, err := u.enqueueReview(t.Context(), j, nil, domain.RepoConfig{}); err != nil {
		t.Fatalf("read-only agent question rejected: %v", err)
	}
}

func TestQuotedMarkdownDoesNotTriggerCommands(t *testing.T) {
	quoted := "> @elyoraa /accept\n> @elyoraa /split"
	if got := mentionCommand(quoted, "elyoraa", false); got != "" {
		t.Fatalf("quoted slash command parsed as %q", got)
	}
	if got := classifyOversize("> @elyoraa go ahead and create the issues"); got != oversizePropose {
		t.Fatalf("quoted acceptance classified as %v", got)
	}
	if isDismissMention("> @elyoraa /dismiss", "elyoraa") {
		t.Fatal("quoted dismiss mention parsed")
	}
	// A quoted opening fence must not swallow the real unquoted mention below.
	mixed := "> ```text\n> example\n> ```\n@elyoraa /review"
	if got := mentionCommand(mixed, "elyoraa", false); got != "review" {
		t.Fatalf("real mention after quoted fence parsed as %q", got)
	}
	for _, body := range []string{
		"```text\n@elyoraa /accept\n```",
		"`@elyoraa /accept`",
		"``@elyoraa /accept``",
		"@elyoraa don't /accept this yet",
		"@elyoraa explain the /review handler",
	} {
		if got := mentionCommand(body, "elyoraa", false); got != "" {
			t.Fatalf("non-command %q parsed as %q", body, got)
		}
	}
	for body, want := range map[string]string{
		"@elyoraa: /accept": "accept",
		"@elyoraa, /review": "review",
		"@elyoraa   /split": "split",
		"@elyoraa; /review": "review",
	} {
		if got := mentionCommand(body, "elyoraa", false); got != want {
			t.Fatalf("anchored command %q parsed as %q, want %q", body, got, want)
		}
	}

	if got := mentionCommand("```@elyoraa /accept```\n@elyoraa /review", "elyoraa", false); got != "review" {
		t.Fatalf("inline triple-backtick span swallowed the real mention: %q", got)
	}
	fourBackticks := "````text\n```\n@elyoraa /accept\n```\n````\n@elyoraa /review"
	if got := mentionCommand(fourBackticks, "elyoraa", false); got != "review" {
		t.Fatalf("four-backtick fence with inner triple fence parsed as %q", got)
	}
	escapedBacktick := "Type a backtick (\\`) to quote `@elyoraa /accept please` in chat."
	if got := mentionCommand(escapedBacktick, "elyoraa", false); got != "" {
		t.Fatalf("escaped backtick altered inline-span parsing: %q", got)
	}
	if detectMention(escapedBacktick, "elyoraa", false) {
		t.Fatal("escaped backtick exposed an inline-code mention")
	}
	doubleEscapedBacktick := "\\\\`@elyoraa /accept`"
	if got := mentionCommand(doubleEscapedBacktick, "elyoraa", false); got != "" {
		t.Fatalf("backslash pair should leave the backtick available as a code-span delimiter: %q", got)
	}
	if detectMention(doubleEscapedBacktick, "elyoraa", false) {
		t.Fatal("backslash-pair inline code exposed a mention")
	}
	if got := mentionCommand("elyoraa /review", "elyoraa", true); got != "review" {
		t.Fatalf("bare-handle command parsed as %q", got)
	}
	if got := mentionCommand("/review", "elyoraa", true); got != "review" {
		t.Fatalf("bare slash command parsed as %q", got)
	}
	if got := mentionCommand("don't /review", "elyoraa", true); got != "" {
		t.Fatalf("negated bare command parsed as %q", got)
	}
}

func TestSlashCommandsSurviveMissingGateStats(t *testing.T) {
	u := testWebhookUsecase(p2Config())
	for _, tc := range []struct {
		body       string
		wantType   string
		wantOrigin string
	}{
		{"@elyoraa /split", "split", domain.OriginDispatched},
		{"@elyoraa /review", "review", domain.OriginDispatched},
	} {
		j := autoJob()
		j.TriggerComment = tc.body
		j.TriggerAssociation = "MEMBER"
		u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, nil, sizeStats{})
		if j.Type != tc.wantType || j.Origin != tc.wantOrigin {
			t.Fatalf("%s: type=%q origin=%q", tc.body, j.Type, j.Origin)
		}
	}

	j := autoJob()
	j.TriggerComment = "@elyoraa /accept"
	j.TriggerAssociation = "MEMBER"
	u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, nil, sizeStats{})
	if j.Type == "split" || j.SplitCreate || j.Origin != domain.OriginDispatched {
		t.Fatalf("rejected accept entered size gate: %+v", j)
	}
}

func TestJSONFencesAllowEmbeddedMarkdownFenceStrings(t *testing.T) {
	reviewBody := "```json\n{\"summary\":\"use:\\n```go\\ncode\\n```\\n\",\"comments\":[],\"files_reviewed\":[\"a.go\"],\"partial\":false,\"passes_completed\":[\"correctness\"]}\n```"
	review, err := parseReviewOutput(reviewBody)
	if err != nil {
		t.Fatalf("review JSON with embedded fence rejected: %v", err)
	}
	if !strings.Contains(review.Summary, "```go") {
		t.Fatalf("embedded fence lost from summary: %q", review.Summary)
	}

	issueBody := "visible\n```json\n{\"create_issues\":[{\"title\":\"T\",\"body\":\"example:\\n```go\\ncode\\n```\\n\"}]}\n```"
	issueActs, cleaned := parseIssueActions(issueBody)
	if len(issueActs.CreateIssues) != 1 || !strings.Contains(issueActs.CreateIssues[0].Body, "```go") || strings.Contains(cleaned, "create_issues") {
		t.Fatalf("issue actions parse failed: %+v cleaned=%q", issueActs, cleaned)
	}

	respondBody := "visible\n```elyoraa-actions\n{\"actions\":[{\"type\":\"create_issues\",\"issues\":[{\"title\":\"T\",\"body\":\"example:\\n```go\\ncode\\n```\\n\"}]}]}\n```"
	respondActs, cleaned, err := parseRespondActions(respondBody)
	if err != nil {
		t.Fatalf("respond actions with embedded fence rejected: %v", err)
	}
	if len(respondActs.Actions) != 1 || !strings.Contains(respondActs.Actions[0].Issues[0].Body, "```go") || strings.Contains(cleaned, "elyoraa-actions") {
		t.Fatalf("respond actions parse failed: %+v cleaned=%q", respondActs, cleaned)
	}
}

func TestCrossHunkStartRangeRejected(t *testing.T) {
	files := []*github.FileInfo{{Path: "a.go", Patch: "@@ -1,2 +1,2 @@\n one\n+two\n@@ -3,2 +3,2 @@\n three\n+four"}}
	lines, hunks := github.BuildSideLineSetWithHunks(files)
	if !startRangeValid(lines, "a.go", "RIGHT", 1, 2, hunks) {
		t.Fatal("same-hunk range rejected")
	}
	if startRangeValid(lines, "a.go", "RIGHT", 2, 3, hunks) {
		t.Fatal("adjacent cross-hunk range accepted")
	}
}

func TestLeftVerificationAllowsLargeBaseFile(t *testing.T) {
	root := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")

	lines := make([]string, 5000)
	for i := range lines {
		lines[i] = fmt.Sprintf("padding line %04d with enough text to exceed one hundred twenty eight kibibytes", i+1)
	}
	lines[2499] = "targetAnchor_unique()"
	data := strings.Join(lines, "\n") + "\n"
	if len(data) < 128<<10 || len(data) > 2<<20 {
		t.Fatalf("test file size %d outside intended bounds", len(data))
	}
	if err := os.WriteFile(filepath.Join(root, "large.go"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "large.go")
	runGit("commit", "-q", "-m", "base")
	base := runGit("rev-parse", "HEAD")

	pr := &github.PRInfo{
		BaseSHA: base,
		Files: []*github.FileInfo{{
			Path:  "large.go",
			Patch: "@@ -2499,3 +2499,3 @@\n context\n-old implementation\n+new implementation\n context",
		}},
	}
	plan := resolveReviewLocations(t.Context(), pr, root, []domain.Comment{{
		Path: "large.go", Side: "LEFT", Line: 2500, CodeAnchor: "targetAnchor_unique()",
		Severity: "medium", RootCause: "r", Baseline: "b", Body: "x", Verification: "v",
	}})
	if len(plan.Summary) != 1 || len(plan.Unresolved) != 0 || plan.All[0].Result != locVerifiedSummaryOnly {
		t.Fatalf("large LEFT-side base file was not verified: %+v", plan.All)
	}
}

func TestPostRespondReplyDeadlineExceededStillPublishesInline(t *testing.T) {
	var replies int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7/comments":
			replies++
			_, _ = fmt.Fprint(w, `{"id":55}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := &ReviewUsecase{cfg: p2Config(), gh: fixtureClient(t, srv.URL), q: queue.New(1, nil, nil, 1)}
	r.cfg.CommentTimeout = time.Second
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, Type: "respond", TriggerCommentID: 42}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := r.postRespondReply(ctx, j, "reply"); err != nil || replies != 1 {
		t.Fatalf("deadline-expired inline reply: err=%v replies=%d", err, replies)
	}
}

func TestUnregisteredRepoMentionGetsNoDraftOrClosedFeedback(t *testing.T) {
	prJSON := func(draft bool, state string) string {
		return fmt.Sprintf(`"number":7,"state":%q,"draft":%t,"merged":false,"head":{"sha":"abc"},"base":{"sha":"base"},"user":{"login":"alice"}`, state, draft)
	}
	for _, tc := range []struct {
		name    string
		payload string
		handle  func(u *WebhookUsecase, payload []byte) error
	}{
		{
			name:    "review on draft",
			payload: `{"action":"submitted","installation":{"id":1},"repository":{"full_name":"o/r"},"pull_request":{` + prJSON(true, "open") + `},"review":{"id":55,"body":"@elyoraa /review","author_association":"MEMBER","user":{"login":"alice"}}}`,
			handle: func(u *WebhookUsecase, payload []byte) error {
				_, err := u.handlePullRequestReview(t.Context(), "delivery", payload)
				return err
			},
		},
		{
			name:    "review on closed",
			payload: `{"action":"submitted","installation":{"id":1},"repository":{"full_name":"o/r"},"pull_request":{` + prJSON(false, "closed") + `},"review":{"id":55,"body":"@elyoraa /review","author_association":"MEMBER","user":{"login":"alice"}}}`,
			handle: func(u *WebhookUsecase, payload []byte) error {
				_, err := u.handlePullRequestReview(t.Context(), "delivery", payload)
				return err
			},
		},
		{
			name:    "review comment on draft",
			payload: `{"action":"created","installation":{"id":1},"repository":{"full_name":"o/r"},"pull_request":{` + prJSON(true, "open") + `},"comment":{"id":56,"body":"@elyoraa /review","author_association":"MEMBER","user":{"login":"alice"},"path":"a.go","line":1}}`,
			handle: func(u *WebhookUsecase, payload []byte) error {
				_, err := u.handlePullRequestReviewComment(t.Context(), "delivery", payload)
				return err
			},
		},
		{
			name:    "review comment on closed",
			payload: `{"action":"created","installation":{"id":1},"repository":{"full_name":"o/r"},"pull_request":{` + prJSON(false, "closed") + `},"comment":{"id":56,"body":"@elyoraa /review","author_association":"MEMBER","user":{"login":"alice"},"path":"a.go","line":1}}`,
			handle: func(u *WebhookUsecase, payload []byte) error {
				_, err := u.handlePullRequestReviewComment(t.Context(), "delivery", payload)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var commentPosts int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
				case "/app/installations/1/access_tokens":
					_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
				case "/repos/o/r/issues/7/comments":
					commentPosts++
					_, _ = fmt.Fprint(w, `{"id":1}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			u := testWebhookUsecase(p2Config())
			u.gh = fixtureClient(t, srv.URL)
			u.cache = cache.New(t.TempDir(), "", t.TempDir(), "")
			store := &recordingStore{}
			u.store = store

			if err := tc.handle(u, []byte(tc.payload)); err != nil {
				t.Fatal(err)
			}
			if commentPosts != 0 {
				t.Fatalf("unregistered repo received %d feedback comments", commentPosts)
			}
			if len(store.events) == 0 || store.events[len(store.events)-1].Status != "dropped" {
				t.Fatalf("drop was not audited: %+v", store.events)
			}
		})
	}
}

// Concurrent progress/finish calls must serialize their HTTP writes: no
// in-progress PATCH may land after the terminal update.
func TestCheckControllerSerializesConcurrentWrites(t *testing.T) {
	var mu sync.Mutex
	var statuses []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/check-runs/55":
			var body struct {
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			statuses = append(statuses, body.Status+":"+body.Conclusion)
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":55}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctrl := newCheckController(fixtureClient(t, srv.URL), nil, domain.Review{InstallationID: 1, Owner: "o", Repo: "r", CheckRunID: 55}, 0)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctrl.progress(1, 4, time.Minute)
		}()
		go func() {
			defer wg.Done()
			ctrl.finish("success", "done")
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	terminal := -1
	for i, st := range statuses {
		if strings.HasPrefix(st, "completed:") {
			terminal = i
			break
		}
	}
	if terminal < 0 {
		t.Fatalf("no terminal update recorded: %v", statuses)
	}
	for _, st := range statuses[terminal+1:] {
		if !strings.HasPrefix(st, "completed:") {
			t.Fatalf("in-progress update landed after terminal state: %v", statuses)
		}
	}
}

// A rejected /accept must be feedback-only intake: it neither claims a review
// slot nor cancels the in-flight split whose proposal generation is running.
func TestRejectedAcceptDoesNotCancelInFlightSplit(t *testing.T) {
	var comments int
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues/7/comments":
			var payload struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			lastBody = payload.Body
			comments++
			_, _ = fmt.Fprint(w, `{"id":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := p2Config()
	cfg.CommentTimeout = 5 * time.Second
	u := testWebhookUsecase(cfg)
	u.gh = fixtureClient(t, srv.URL)
	store := &recordingStore{}
	u.store = store

	// Seed the in-flight split job a maintainer started moments ago.
	split := autoJob()
	split.Type = "split"
	split.Origin = domain.OriginDispatched
	splitCtx, _, ok := u.d.TryStart(t.Context(), split)
	if !ok {
		t.Fatal("could not seed split job")
	}

	j := autoJob()
	j.InstallationID = 1
	j.DeliveryID = "accept-mention"
	j.TriggerKind = "issue_comment"
	j.TriggerID = 99
	j.TriggerComment = "@elyoraa /accept"
	j.TriggerAuthor = "alice"
	j.TriggerAssociation = "MEMBER"
	j.Origin = domain.OriginMentionKeyword
	u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, bigPRInfo(), sizeStats{})

	if _, err := u.enqueueReview(t.Context(), j, nil, domain.RepoConfig{}); err != nil {
		t.Fatalf("rejected accept should be a completed intake outcome, got %v", err)
	}
	select {
	case <-splitCtx.Done():
		t.Fatal("rejected accept cancelled the in-flight split")
	default:
	}
	if comments != 1 || !strings.Contains(lastBody, "No issues created") {
		t.Fatalf("expected one deterministic rejection comment, got %d body=%q", comments, lastBody)
	}
	if u.d.Active() != 1 {
		t.Fatalf("rejected accept claimed a slot: active=%d", u.d.Active())
	}
	if len(store.statuses) == 0 || store.statuses[len(store.statuses)-1] != "completed" {
		t.Fatalf("delivery not marked completed: %v", store.statuses)
	}
}

// Inline mention acknowledgements are deferred until after durable queue
// admission: a queue-full drop must never leave a stranded "I'll post the
// result here" reply in the thread.
func TestInlineAckDeferredUntilAdmission(t *testing.T) {
	var mu sync.Mutex
	var inlineBodies []string
	var issueComments int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7/comments" && r.Method == http.MethodPost:
			var payload struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			inlineBodies = append(inlineBodies, payload.Body)
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":88}`)
		case p == "/repos/o/r/issues/7/comments":
			mu.Lock()
			issueComments++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":99}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	inlineJob := func(delivery string) domain.Review {
		j := autoJob()
		j.InstallationID = 1
		j.DeliveryID = delivery
		j.Type = "respond"
		j.JobKey = "respond/o/r/7/" + delivery
		j.TriggerKind = "pr_review_comment"
		j.TriggerID = 55
		j.TriggerThreadRootID = 55
		j.TriggerCommentID = 55
		j.TriggerComment = "@elyoraa what does this do?"
		j.TriggerAuthor = "alice"
		j.TriggerAssociation = "MEMBER"
		return j
	}

	// Success path: admitted inline mention receives exactly one threaded ack.
	cfg := p2Config()
	cfg.CommentTimeout = 5 * time.Second
	u := testWebhookUsecase(cfg)
	u.gh = fixtureClient(t, srv.URL)
	u.store = &recordingStore{}
	if _, err := u.enqueueReview(t.Context(), inlineJob("d1"), nil, domain.RepoConfig{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(inlineBodies) != 1 || !strings.Contains(inlineBodies[0], "request received") || issueComments != 0 {
		t.Fatalf("admitted inline mention: replies=%q issue-comments=%d", inlineBodies, issueComments)
	}
	mu.Unlock()

	// Queue-full path: the drop must not leave any ack reply behind.
	cfg2 := p2Config()
	cfg2.CommentTimeout = 5 * time.Second
	q := queue.New(1, nil, nil, 1)
	if !q.Submit(t.Context(), autoJob()) {
		t.Fatal("could not fill queue")
	}
	u2 := testWebhookUsecase(cfg2)
	u2.gh = fixtureClient(t, srv.URL)
	u2.q = q
	u2.store = &recordingStore{}
	beforeReplies := len(inlineBodies)
	_, err := u2.enqueueReview(t.Context(), inlineJob("d2"), nil, domain.RepoConfig{})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, body := range inlineBodies[beforeReplies:] {
		if strings.Contains(body, "request received") {
			t.Fatalf("queue-full inline mention left an ack promise behind: %q", body)
		}
	}
	// The single queue-full feedback note may itself be threaded — that is
	// the one truthful user-facing outcome.
	if len(inlineBodies) != beforeReplies+1 || !strings.Contains(inlineBodies[len(inlineBodies)-1], "wasn't queued") {
		t.Fatalf("expected exactly one queue-full feedback reply: %q", inlineBodies[beforeReplies:])
	}
}

// Verdict evidence must survive publication even when the model writes a
// very long summary: prose is trimmed, findings/structure are not.
func TestFitReviewBodyProtectsFindings(t *testing.T) {
	finding := "#### `high` — sql injection in query builder\nverified evidence"
	tail := "\n\n### Additional verified findings\n" + finding + "\n\n<!-- elyoraa-verdict -->"
	prose := strings.Repeat("prose ", 20000) // ~120 KB of model prose
	got := fitReviewBody(prose, "", tail)
	if len(got) > github.MaxOutboundBodyBytes {
		t.Fatalf("body len=%d exceeds cap", len(got))
	}
	if !strings.Contains(got, finding) {
		t.Fatal("blocking finding dropped by body budgeting")
	}
	if !strings.Contains(got, "review summary truncated") {
		t.Fatal("missing prose truncation notice")
	}

	// Pathological case: structural sections nearly fill the cap — prose is
	// dropped entirely rather than displacing evidence.
	bigTail := strings.Repeat("f", github.MaxOutboundBodyBytes-400)
	got = fitReviewBody("some prose", "", bigTail)
	if strings.Contains(got, "some prose") {
		t.Fatal("prose displaced evidence in a nearly-full body")
	}
	if len(got) > github.MaxOutboundBodyBytes {
		t.Fatalf("structural body len=%d exceeds cap", len(got))
	}

	// Small bodies pass through unchanged.
	if got := fitReviewBody("short", "pre:", ":tail"); got != "pre:short:tail" {
		t.Fatalf("small body mutated: %q", got)
	}
	// Multibyte prose is never split mid-rune.
	mb := strings.Repeat("héllo wörld ", 6000)
	got = fitReviewBody(mb, "", tail)
	for _, r := range got {
		if r == 0xFFFD {
			t.Fatal("replacement rune indicates split UTF-8 sequence")
		}
	}
}

// LEFT-side verification must read the file at the true merge-base, not
// the moving base-branch tip: content the PR actually branched from
// verifies even after the base branch rewrote those lines.
func TestLeftVerificationUsesMergeBase(t *testing.T) {
	worktree := t.TempDir()
	runGit(t, worktree, "init", "-b", "main")
	runGit(t, worktree, "config", "user.email", "fixture@example.com")
	runGit(t, worktree, "config", "user.name", "fixture")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(worktree, "x.go"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, worktree, "add", "x.go")
	}
	sha := func() string {
		t.Helper()
		out, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	// Merge-base: the line the finding targets.
	write("package x\n\nfunc fragile() int { return call() }\n")
	runGit(t, worktree, "commit", "-m", "merge base")
	mergeBase := sha()
	// Base tip moves on: the line no longer exists here.
	write("package x\n\nfunc fragile() int { return rewritten() }\n")
	runGit(t, worktree, "commit", "-m", "base moved")
	baseTip := sha()
	// The PR head is the merge-base plus its own change.
	runGit(t, worktree, "checkout", "-b", "pr", mergeBase)
	write("package x\n\nfunc fragile() int { return call() }\n\nfunc added() {}\n")
	runGit(t, worktree, "commit", "-m", "pr work")

	pr := &github.PRInfo{
		BaseSHA: baseTip, MergeBaseSHA: mergeBase,
		Files: []*github.FileInfo{
			{Path: "x.go", Patch: "@@ -3 +3 @@ func fragile() int { return call() }\n+func added() {}"},
		},
	}
	finding := domain.Comment{
		Path: "x.go", Line: 3, Side: "LEFT", Severity: "high",
		Body:       "call() now returns an error the caller ignores",
		CodeAnchor: "func fragile() int { return call() }",
	}
	plan := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{finding})
	if len(plan.Unresolved) != 0 {
		t.Fatalf("merge-base line unverified: %+v", plan.Unresolved)
	}
	if len(plan.Summary)+len(plan.Inline) == 0 {
		t.Fatalf("merge-base finding resolved nowhere: %+v", plan)
	}

	// Without the merge-base the same finding CANNOT verify — the base tip
	// rewrote the line — proving the resolution above came from the
	// merge-base and not the tip.
	pr.MergeBaseSHA = ""
	plan = resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{finding})
	if len(plan.Unresolved) == 0 {
		t.Fatalf("tip-only verification should fail for rewritten lines: %+v", plan)
	}
}
