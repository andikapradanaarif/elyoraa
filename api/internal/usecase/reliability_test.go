package usecase

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestMentionDetectionMatrix(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		allowBare bool
		want      bool
	}{
		{"explicit PR 303", "@elyoraa please re-review", false, true},
		{"explicit PR 290", "@elyoraa please rereview", false, true},
		{"explicit review again", "@elyoraa review again", false, true},
		{"slash review", "@elyoraa /review", false, true},
		{"slash split", "@elyoraa /split", false, true},
		{"slash accept", "@elyoraa /accept", false, true},
		{"uppercase", "@Elyoraa please review", false, true},
		{"comma", "@elyoraa, please review", false, true},
		{"colon", "@elyoraa: review this", false, true},
		{"parenthesized", "(@elyoraa) please check", false, true},
		{"sentence end", "Please check this @elyoraa.", false, true},
		{"bare PR 290 default off", "elyoraa please re-review", false, false},
		{"bare PR 290 opt-in", "elyoraa please re-review", true, true},
		{"bare review this opt-in", "elyoraa review this", true, true},
		{"bare slash opt-in", "elyoraa /review", true, true},
		{"bare prose rejected even opt-in", "I installed elyoraa yesterday.", true, false},
		{"bare doc path rejected", "Read docs/elyoraa.md.", true, false},
		{"bare URL rejected", "https://github.com/example/elyoraa", true, false},
		{"bare subject rejected", "The elyoraa implementation needs changes.", true, false},
		{"partial username rejected", "@elyoraabot please review", false, false},
		{"email rejected", "dev@elyoraa.dev please review", false, false},
		{"url with @ rejected", "https://example.com/@elyoraa/review", false, false},
		{"quoted mention rejected", "> @elyoraa please re-review\nLooks good now.", false, false},
		{"fenced code rejected", "```text\n@elyoraa /review\n```\nJust an example.", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectMention(tc.body, "elyoraa", tc.allowBare); got != tc.want {
				t.Errorf("detectMention(%q, allowBare=%t) = %t, want %t", tc.body, tc.allowBare, got, tc.want)
			}
		})
	}
}

func TestPR303LocationSeparationAndSummaryVerdict(t *testing.T) {
	// Synthetic approximation mirroring verified PR #303 evidence:
	// backfill_credit_facility_state_down.sql:8 IS valid inline;
	// payment_usecase.go:687 is 4 lines past the hunk ending at 683.
	worktree := t.TempDir()
	payDir := filepath.Join(worktree, "backend/internal/usecase")
	if err := os.MkdirAll(payDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var payLines []string
	for i := 1; i <= 700; i++ {
		switch i {
		case 687:
			payLines = append(payLines, "\t\t\treturn paymentErr(errs.ErrFailedSettlePayment, \"wallet\")")
		default:
			payLines = append(payLines, fmt.Sprintf("// line %d", i))
		}
	}
	if err := os.WriteFile(filepath.Join(payDir, "payment_usecase.go"), []byte(strings.Join(payLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pr := &github.PRInfo{
		BaseSHA: "base", HeadSHA: "head",
		Files: []*github.FileInfo{
			{
				Path:  "backend/migration/backfill_credit_facility_state_down.sql",
				Patch: "@@ -0,0 +1,12 @@\n+-- 1\n+-- 2\n+-- 3\n+-- 4\n+-- 5\n+-- 6\n+\n+UPDATE user_balance_limits\n+   SET principal_outstanding = 0,\n+       initial_criteria_code = NULL,\n+       initial_limit_amount = NULL,\n+       initial_granted_at = NULL;",
			},
			{
				Path:  "backend/internal/usecase/payment_usecase.go",
				Patch: "@@ -672,7 +672,12 @@ func settle() {\n // c\n // c\n // c\n-if err := old(); err != nil {\n+if err := new(); err != nil {\n+ // a\n+ // b\n+ // c\n+ // d\n+ // e\n if errors.Is(err, errs.ErrBalanceLimitExceeded) {\n return\n }",
			},
		},
	}

	findings := []domain.Comment{
		{Path: "backend/migration/backfill_credit_facility_state_down.sql", Line: 8, Severity: "medium", RootCause: "trigger blocks down migration", Baseline: "up stamps initial_*", Body: "Down fails with 23514", Verification: "Seed row, run up then down"},
		{Path: "backend/internal/usecase/payment_usecase.go", Line: 687, CodeAnchor: `return paymentErr(errs.ErrFailedSettlePayment, "wallet")`, Severity: "medium", RootCause: "ErrCreditFacilityInactive maps to 500", Baseline: "PR adds ErrCreditFacilityInactive", Body: "Frozen facility returns 500", Verification: "Freeze limit and settle"},
	}

	plan := resolveReviewLocations(t.Context(), pr, worktree, findings)
	if len(plan.Inline) != 1 || len(plan.Summary) != 1 || len(plan.Unresolved) != 0 {
		t.Fatalf("unexpected plan: inline=%d summary=%d unresolved=%d (%+v)", len(plan.Inline), len(plan.Summary), len(plan.Unresolved), plan.All)
	}
	if plan.All[0].Result != locExactInline || plan.All[1].Result != locVerifiedSummaryOnly {
		t.Fatalf("unexpected results: %s / %s", plan.All[0].Result, plan.All[1].Result)
	}

	// Summary-only medium blocker MUST produce REQUEST_CHANGES even with empty inline list!
	ev, out := verdict(domain.RepoConfig{AutoApprove: true, BlockOnSeverity: "medium"}, plan.Summary)
	if ev != "REQUEST_CHANGES" || out != "changes_requested" {
		t.Fatalf("summary-only blocker did not block: event=%s outcome=%s", ev, out)
	}
	// Summary text explains accurately without fabricating inline line positions.
	rendered := formatSummaryFindings(plan.Summary)
	if !strings.Contains(rendered, "Additional verified findings") || !strings.Contains(rendered, "payment_usecase.go") || !strings.Contains(rendered, "not inline-anchored") {
		t.Fatalf("bad summary rendering: %s", rendered)
	}
	// Location partial message must NOT suggest /split!
	locPartial := locationPartialBody(pr, &domain.Output{FilesReviewed: []string{pr.Files[0].Path, pr.Files[1].Path}}, plan.Unresolved, "code_anchor mismatch")
	if strings.Contains(locPartial, "/split") || !strings.Contains(locPartial, "No approval was submitted") {
		t.Fatalf("bad location partial: %s", locPartial)
	}
}

func TestLocationRecoveryUniqueVsAmbiguousAndContradiction(t *testing.T) {
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "a.go"), []byte("line1\nline2\nactualLine3\nline4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pr := &github.PRInfo{
		Files: []*github.FileInfo{
			{Path: "a.go", Patch: "@@ -1,4 +1,4 @@\n line1\n-old2\n+uniqueTargetLine()\n+dupLine()\n+dupLine()"},
			{Path: "renamed.go", PreviousPath: "old_name.go", Patch: "@@ -1,1 +1,1 @@\n-old\n+new"},
		},
	}

	// 1. Unique code anchor relocates deterministically.
	p1 := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{{Path: "a.go", Line: 99, CodeAnchor: "uniqueTargetLine()", Severity: "high", RootCause: "r", Baseline: "b", Body: "x", Verification: "v"}})
	if len(p1.Inline) != 1 || p1.Inline[0].Line != 2 || p1.All[0].Result != locVerifiedRelocatedInline {
		t.Fatalf("expected deterministic relocation to line 2: %+v", p1.All)
	}
	// 2. Ambiguous repeated anchor does NOT relocate inline; out-of-bounds line becomes unresolved!
	p2 := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{{Path: "a.go", Line: 99, CodeAnchor: "dupLine()", Severity: "high", RootCause: "r", Baseline: "b", Body: "x", Verification: "v"}})
	if len(p2.Inline) != 0 || len(p2.Unresolved) != 1 || p2.All[0].Result != locUnresolved {
		t.Fatalf("expected ambiguous out-of-bounds anchor to stay unresolved: %+v", p2.All)
	}
	// 3. Contradicting anchor on in-bounds line stays unresolved (never hides mismatch).
	p3 := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{{Path: "a.go", Line: 3, CodeAnchor: "completelyDifferentCode()", Severity: "high", RootCause: "r", Baseline: "b", Body: "x", Verification: "v"}})
	if len(p3.Unresolved) != 1 || p3.All[0].Result != locUnresolved {
		t.Fatalf("contradicting anchor was accepted: %+v", p3.All)
	}
	// 4. Rename mapping resolves old path to canonical new path.
	p4 := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{{Path: "old_name.go", Line: 1, Severity: "low", RootCause: "r", Baseline: "b", Body: "x", Verification: "v"}})
	if len(p4.Inline) != 1 || p4.Inline[0].Path != "renamed.go" || p4.All[0].Result != locExactInline {
		t.Fatalf("rename mapping failed: %+v", p4.All)
	}
	// 5. Unknown / sensitive path is invalid_path.
	p5 := resolveReviewLocations(t.Context(), pr, worktree, []domain.Comment{{Path: "missing.go", Line: 1, Severity: "high"}})
	if len(p5.Unresolved) != 1 || p5.All[0].Result != locInvalidPath {
		t.Fatalf("unknown path accepted: %+v", p5.All)
	}
}

func TestHybridAckAndOperationalFeedback(t *testing.T) {
	var mu sync.Mutex
	var reactions, comments, checks, reactionDeletes int
	var lastComment string
	var reactionFail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","draft":false,"base":{"sha":"base"},"head":{"sha":"abcdef123456"},"user":{"login":"alice"},"changed_files":1,"additions":5}`)
		case p == "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"a.go","additions":5,"patch":"@@ -1 +1 @@\n+x"}]`)
		case p == "/repos/o/r/check-runs":
			mu.Lock()
			checks++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":44,"html_url":"https://github.com/o/r/runs/44"}`)
		case r.Method == http.MethodDelete && strings.Contains(p, "/reactions/"):
			mu.Lock()
			reactionDeletes++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(p, "/reactions"):
			if reactionFail.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
				return
			}
			mu.Lock()
			reactions++
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"id":88,"content":"eyes"}`)
		case p == "/repos/o/r/issues/7/comments":
			var payload struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			comments++
			lastComment = payload.Body
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":99}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		BotHandle: "elyoraa", GitHubWebhookSecret: "sec",
		MentionAckMode: "reaction", CheckRuns: true,
		MentionRateLimit: 2, MentionRateWindow: time.Hour,
		CommentTimeout: 2 * time.Second, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, MaxChangedFiles: 50,
	}
	m := metrics.New()
	d := dedup.New()
	q := queue.New(1, nil, m, 1) // capacity 1 to test queue full easily
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, repository.NewWebhookStore(nil), nil, m)
	sign := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte("sec"))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	makeMention := func(id int64, text string) []byte {
		return []byte(fmt.Sprintf(`{"action":"created","installation":{"id":1},"repository":{"full_name":"o/r"},"issue":{"number":7,"pull_request":{}},"comment":{"id":%d,"body":%q,"author_association":"MEMBER","user":{"login":"alice"}}}`, id, text))
	}

	// 1. Accepted human mention gets 👀 reaction and NO noisy queued comment when Check Run exists.
	b1 := makeMention(1001, "@elyoraa please re-review")
	ctx1 := WithDeliveryID(WithEventType(t.Context(), "issue_comment"), "del-1")
	job1, err := u.Handle(ctx1, b1, sign(b1))
	if err != nil || job1.AckState != "reaction" || job1.CheckRunID != 44 {
		t.Fatalf("accepted mention: job=%+v err=%v", job1, err)
	}
	if reactions != 1 || comments != 0 || checks != 1 {
		t.Fatalf("expected 1 reaction, 0 comments, 1 check; got reactions=%d comments=%d checks=%d", reactions, comments, checks)
	}
	if rec, ok := q.Tracker().Get(t.Context(), job1.JobKey); !ok || rec.Job.AckReactionID != 88 || rec.Job.AckAt.IsZero() || rec.Job.CheckRunID != 44 {
		t.Fatalf("queued payload missing ack/check fields: %+v", rec.Job)
	}

	// 2. Duplicate different comment gets concise feedback with short SHA + Check Run link.
	b2 := makeMention(1002, "@elyoraa please re-review")
	ctx2 := WithDeliveryID(WithEventType(t.Context(), "issue_comment"), "del-2")
	if _, err := u.Handle(ctx2, b2, sign(b2)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("expected ErrDuplicate, got %v", err)
	}
	if !strings.Contains(lastComment, "abcdef1") || !strings.Contains(lastComment, "runs/44") {
		t.Fatalf("duplicate feedback missing SHA/link: %q", lastComment)
	}

	// 3. Redelivery (same delivery ID del-1) stays silent (no extra comment or reaction).
	prevComments := comments
	if _, err := u.Handle(ctx1, b1, sign(b1)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("expected redelivery ErrDuplicate, got %v", err)
	}
	if comments != prevComments || reactions != 1 {
		t.Fatalf("redelivery produced duplicate notification: comments %d->%d reactions=%d", prevComments, comments, reactions)
	}

	// 4. Rate-limited mention gets retry estimate and never runs LLM.
	b3 := makeMention(1003, "@elyoraa please re-review")
	ctx3 := WithDeliveryID(WithEventType(t.Context(), "issue_comment"), "del-3")
	if _, err := u.Handle(ctx3, b3, sign(b3)); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if !strings.Contains(lastComment, "mention limit") || !strings.Contains(lastComment, "minute") {
		t.Fatalf("rate limit feedback missing wait info: %q", lastComment)
	}

	// 5. Reaction failure falls back cleanly to a comment without cancelling the job.
	u.limiter = newRateLimiter(10, time.Hour)
	reactionFail.Store(true)
	q2 := queue.New(1, nil, m, 2)
	u2 := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q2, repository.NewWebhookStore(nil), nil, m)
	b4 := makeMention(1004, "@elyoraa please re-review")
	ctx4 := WithDeliveryID(WithEventType(t.Context(), "issue_comment"), "del-4")
	job4, err := u2.Handle(ctx4, b4, sign(b4))
	if err != nil || job4.AckState != "comment" {
		t.Fatalf("reaction fallback failed: job=%+v err=%v", job4, err)
	}
	if !strings.Contains(lastComment, "Review request received") {
		t.Fatalf("unexpected fallback ack: %q", lastComment)
	}

	// 6. Queue full MUST NOT add a 👀 reaction!
	reactionFail.Store(false)
	prevReactions := reactions
	qFull := queue.New(0, nil, m, 1)
	qFull.Submit(t.Context(), domain.Review{JobKey: "filler"})
	u3 := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), qFull, repository.NewWebhookStore(nil), nil, m)
	b5 := makeMention(1005, "@elyoraa please re-review")
	ctx5 := WithDeliveryID(WithEventType(t.Context(), "issue_comment"), "del-5")
	if _, err := u3.Handle(ctx5, b5, sign(b5)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}
	if reactions != prevReactions+1 || reactionDeletes == 0 {
		t.Fatalf("queue-full ack was not rolled back: reactions %d->%d deletes=%d", prevReactions, reactions, reactionDeletes)
	}
}

func TestCheckControllerTerminalLatchAndPublicationRecovery(t *testing.T) {
	var mu sync.Mutex
	var checkStatuses []string
	var reviewPosts int
	var mode string // "invalid_location" | "invalid_then_uncertain" | "uncertain_found" | "uncertain_late" | "stale" | "prewrite_read_error"
	var reviewReads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/check-runs/55":
			var body struct{ Status, Conclusion string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			checkStatuses = append(checkStatuses, body.Status+":"+body.Conclusion)
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":55}`)
		case p == "/repos/o/r/pulls/7":
			mu.Lock()
			head := "head"
			if mode == "bot_fallback_stale" && reviewPosts > 0 {
				head = "new-head"
			}
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":%q}}`, head)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			mu.Lock()
			reviewPosts++
			n := reviewPosts
			mu.Unlock()
			switch mode {
			case "invalid_location":
				if n == 1 {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = fmt.Fprint(w, `{"message":"Line could not be resolved"}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"id":901}`)
			case "invalid_then_uncertain":
				if n == 1 {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = fmt.Fprint(w, `{"message":"Line could not be resolved"}`)
					return
				}
				w.WriteHeader(http.StatusBadGateway)
				_, _ = fmt.Fprint(w, `{"message":"gateway timeout"}`)
			case "uncertain_found", "uncertain_late":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = fmt.Fprint(w, `{"message":"gateway timeout"}`)
			case "bot_fallback_stale":
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"message":"Validation Failed"}`)
			case "stale":
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"message":"commit_id is not part of the pull request"}`)
			}
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			mu.Lock()
			reviewReads++
			reads := reviewReads
			posts := reviewPosts
			mu.Unlock()
			if mode == "prewrite_read_error" {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = fmt.Fprint(w, `{"message":"temporary read failure"}`)
				return
			}
			if mode == "pending" {
				_, _ = fmt.Fprint(w, `[{"id":902,"state":"PENDING","commit_id":"head","user":{"login":"elyoraa[bot]"},"body":"body\n<!-- elyoraa-pub:m1 -->"}]`)
				return
			}
			if mode != "preexisting" && posts == 0 {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			if mode == "uncertain_late" && reads <= 2 {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			_, _ = fmt.Fprint(w, `[{"id":902,"state":"CHANGES_REQUESTED","commit_id":"head","user":{"login":"elyoraa[bot]"},"body":"body\n<!-- elyoraa-pub:m1 -->"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	// 1. Terminal Check Run latch prevents delayed progress updates from overwriting completion.
	ctrl := newCheckController(gh, metrics.New(), domain.Review{InstallationID: 1, Owner: "o", Repo: "r", CheckRunID: 55}, 0)
	ctrl.finish("neutral", "done")
	ctrl.progress(1, 2, time.Minute)
	ctrl.start("late")
	if len(checkStatuses) != 1 || checkStatuses[0] != "completed:neutral" {
		t.Fatalf("late update overwrote terminal Check Run: %v", checkStatuses)
	}

	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{BaseSHA: "base", BaseRef: "main", HeadSHA: "head"}
	inline := []domain.Comment{{Path: "a.go", Line: 5, Severity: "high", RootCause: "bug", Body: "bad"}}

	publish := func(ctx context.Context, job *domain.Review, target *github.PRInfo, summary string, comments []github.FileComment, inline []domain.Comment, event, outcome, marker string) (int64, string, error) {
		result, err := r.publishReviewWithRecovery(ctx, job, target, summary, comments, inline, event, outcome, marker, "")
		return result.id, result.outcome, err
	}
	// 1b. A retried/crashed logical delivery reconciles an already committed
	// review before POSTing again.
	mode = "preexisting"
	reviewPosts, reviewReads = 0, 0
	id, out, err := publish(t.Context(), j, pr, "sum", nil, nil, "APPROVE", "approved", "<!-- elyoraa-pub:m1 -->")
	if err != nil || id != 902 || out != "changes_requested" || reviewPosts != 0 || reviewReads == 0 {
		t.Fatalf("pre-publication reconcile failed: id=%d posts=%d reads=%d err=%v", id, reviewPosts, reviewReads, err)
	}

	// 1c. If even the pre-write reconciliation read is unavailable, the write
	// fails closed: availability is sacrificed rather than risking a duplicate
	// non-idempotent review.
	mode = "prewrite_read_error"
	reviewPosts, reviewReads = 0, 0
	_, _, err = publish(t.Context(), j, pr, "sum", nil, nil, "REQUEST_CHANGES", "changes_requested", "<!-- elyoraa-pub:m1 -->")
	if err == nil || !strings.Contains(err.Error(), "pre-write marker reconciliation") || reviewPosts != 0 || reviewReads == 0 {
		t.Fatalf("pre-write read failure did not fail closed: posts=%d reads=%d err=%v", reviewPosts, reviewReads, err)
	}

	// 2. Confirmed 422 invalid location retries once via summary fallback (no duplicate model call).
	mode = "invalid_location"
	reviewPosts = 0
	id, out, err = publish(t.Context(), j, pr, "sum", []github.FileComment{{Path: "a.go", Line: 5, Body: "bad"}}, inline, "REQUEST_CHANGES", "changes_requested", "<!-- elyoraa-pub:m1 -->")
	if err != nil || id != 901 || out != "changes_requested" || reviewPosts != 2 {
		t.Fatalf("summary fallback failed: id=%d posts=%d err=%v", id, reviewPosts, err)
	}

	// 3. Uncertain 502 reconciles via hidden marker WITHOUT re-POSTing!
	mode = "uncertain_found"
	reviewPosts = 0
	id, _, err = publish(t.Context(), j, pr, "sum", nil, nil, "REQUEST_CHANGES", "changes_requested", "<!-- elyoraa-pub:m1 -->")
	if err != nil || id != 902 || reviewPosts != 1 {
		t.Fatalf("uncertain reconcile failed or retried POST: id=%d posts=%d err=%v", id, reviewPosts, err)
	}

	// 3b. A temporarily invisible committed review is found by the bounded
	// reconciliation read retry, still without any duplicate POST.
	mode = "uncertain_late"
	reviewPosts, reviewReads = 0, 0
	id, _, err = publish(t.Context(), j, pr, "sum", nil, nil, "REQUEST_CHANGES", "changes_requested", "<!-- elyoraa-pub:m1 -->")
	if err != nil || id != 902 || reviewPosts != 1 || reviewReads < 2 {
		t.Fatalf("late publication reconcile failed: id=%d posts=%d reads=%d err=%v", id, reviewPosts, reviewReads, err)
	}

	// 4. If the summary fallback itself has an uncertain outcome, the same
	// marker reconciliation applies; there is still no blind duplicate POST.
	mode = "invalid_then_uncertain"
	reviewPosts = 0
	id, _, err = publish(t.Context(), j, pr, "sum", []github.FileComment{{Path: "a.go", Line: 5, Body: "bad"}}, inline, "REQUEST_CHANGES", "changes_requested", "<!-- elyoraa-pub:m1 -->")
	if err != nil || id != 902 || reviewPosts != 2 {
		t.Fatalf("uncertain summary fallback failed: id=%d posts=%d err=%v", id, reviewPosts, err)
	}

	mode = "pending"
	reviewPosts = 0
	if _, _, err := publish(t.Context(), j, pr, "sum", nil, nil, "APPROVE", "approved", "<!-- elyoraa-pub:m1 -->"); err == nil || reviewPosts != 0 {
		t.Fatalf("pending marked review was treated as a submitted verdict: posts=%d err=%v", reviewPosts, err)
	}
	mode = "bot_fallback_stale"
	reviewPosts = 0
	botJob := *j
	botJob.Author = "builder[bot]"
	if _, _, err := publish(t.Context(), &botJob, pr, "sum", nil, nil, "APPROVE", "approved", "<!-- elyoraa-pub:m1 -->"); !errors.Is(err, queue.ErrJobCancelled) || reviewPosts != 1 {
		t.Fatalf("bot COMMENT fallback ignored a changed head: posts=%d err=%v", reviewPosts, err)
	}

	// 5. Stale revision cancels cleanly without retry.
	mode = "stale"
	reviewPosts = 0
	_, _, err = publish(t.Context(), j, pr, "sum", nil, nil, "APPROVE", "approved", "<!-- elyoraa-pub:m1 -->")
	if !errors.Is(err, queue.ErrJobCancelled) || reviewPosts != 1 {
		t.Fatalf("stale revision did not cancel cleanly: posts=%d err=%v", reviewPosts, err)
	}
}
