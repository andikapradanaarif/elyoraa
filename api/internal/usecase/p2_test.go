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
)

// recordingStore captures webhook audit records for assertions.
type recordingStore struct {
	events   []*domain.WebhookEvent
	statuses []string
}

func (s *recordingStore) Record(_ context.Context, e *domain.WebhookEvent) error {
	s.events = append(s.events, e)
	return nil
}

func (s *recordingStore) UpdateStatus(_ context.Context, _, status, _ string) error {
	s.statuses = append(s.statuses, status)
	return nil
}

func (s *recordingStore) DeleteOlderThan(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func p2Config() *config.Config {
	return &config.Config{
		PRReviewBudgetMinutes: 15,
		PRLinesPerMinute:      100,
		SizeGateMode:          "deterministic",
		MentionRouter:         "keywords",
		PRSkipLabel:           "elyoraa:skip",
		BotHandle:             "elyoraa",
		MentionRateLimit:      100,
		MentionRateWindow:     time.Hour,
	}
}

func newP2Usecase(cfg *config.Config, store repository.WebhookStore, m *metrics.Registry) *WebhookUsecase {
	q := queue.New(1, nil, nil, 8)
	return NewWebhookUsecase(cfg, nil, dedup.New(), q, store, nil, m)
}

func autoJob() domain.Review {
	return domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7,
		Author: "alice", HeadSHA: "abc", Origin: domain.OriginAuto,
	}
}

// A repo opt-out label must suppress pure automation.
func TestEnqueueReview_SkipLabelDrops(t *testing.T) {
	store := &recordingStore{}
	u := newP2Usecase(p2Config(), store, nil)

	j := autoJob()
	j.PRLabels = []string{"elyoraa:skip", "bug"}

	got, err := u.enqueueReview(context.Background(), j, nil, domain.RepoConfig{})
	if err != nil {
		t.Fatalf("skip drop should not error: %v", err)
	}
	if got.JobKey != "" && got.PendingCommentID != 0 {
		t.Fatal("job should be dropped before key assignment")
	}
	if len(store.statuses) == 0 || store.statuses[len(store.statuses)-1] != "dropped" {
		t.Fatalf("expected dropped status, got %v", store.statuses)
	}
}

// Explicit human intent overrides the label — a mention still runs. The
// mention is rate-limited here (limiter pre-consumed), which proves it
// passed the skip check: the label path returns nil error, not this one.
func TestEnqueueReview_SkipLabelOverriddenByMention(t *testing.T) {
	store := &recordingStore{}
	u := newP2Usecase(p2Config(), store, nil)

	u.limiter = newRateLimiter(1, time.Hour)
	if !u.limiter.allow("alice@o/r", time.Now()) {
		t.Fatal("limiter setup")
	} // slot consumed — the next mention hits ErrRateLimited

	j := autoJob()
	j.PRLabels = []string{"elyoraa:skip"}
	j.TriggerAuthor = "alice"
	j.TriggerComment = "@elyoraa rereview"
	j.Origin = domain.OriginMentionKeyword

	_, err := u.enqueueReview(context.Background(), j, nil, domain.RepoConfig{})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("mention should bypass the label and reach the limiter; got %v", err)
	}
}

// Per-repo skip_label overrides the global one.
func TestEnqueueReview_RepoSkipLabelOverride(t *testing.T) {
	store := &recordingStore{}
	u := newP2Usecase(p2Config(), store, nil)

	j := autoJob()
	j.PRLabels = []string{"repo:skip"} // global label absent, repo label present

	_, err := u.enqueueReview(context.Background(), j, nil, domain.RepoConfig{SkipLabel: "repo:skip"})
	if err != nil {
		t.Fatalf("expected silent drop, got %v", err)
	}
	if len(store.statuses) == 0 || store.statuses[len(store.statuses)-1] != "dropped" {
		t.Fatalf("expected dropped status, got %v", store.statuses)
	}
}

// enabled: false drops any job before it costs anything.
func TestEnqueueReview_RepoDisabled(t *testing.T) {
	store := &recordingStore{}
	u := newP2Usecase(p2Config(), store, nil)

	disabled := false
	_, err := u.enqueueReview(context.Background(), autoJob(), nil, domain.RepoConfig{Enabled: &disabled})
	if err != nil {
		t.Fatalf("expected silent drop, got %v", err)
	}
	if len(store.statuses) == 0 || store.statuses[len(store.statuses)-1] != "dropped" {
		t.Fatalf("expected dropped status, got %v", store.statuses)
	}
}

// A cancelled webhook HTTP context must not strand the job: admission —
// TryStart's parent, the durable Put, the visibility writes — is detached
// from the request lifecycle.
func TestEnqueueReview_CancelledHTTPContextStillAdmits(t *testing.T) {
	var posted atomic.Int32
	var bodies []string
	srv := commentsRecordingServer(t, &posted, &bodies)
	defer srv.Close()
	store := &recordingStore{}
	q := queue.New(1, nil, nil, 8)
	cfg := p2Config()
	cfg.CommentTimeout = 5e9
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q, store, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // GitHub already hung up

	j := autoJob()
	j.InstallationID = 1
	got, err := u.enqueueReview(ctx, j, nil, domain.RepoConfig{})
	if err != nil {
		t.Fatalf("cancelled HTTP context dropped the job: %v", err)
	}
	if got.JobKey == "" {
		t.Fatal("job never assigned a key")
	}
	if rec, ok := q.Tracker().Get(context.Background(), got.JobKey); !ok || rec.Status != queue.JobStatusQueued {
		t.Fatalf("job not admitted to the durable queue: %+v ok=%v", rec, ok)
	}
}

// A synchronize push cancels the stale in-flight review without touching
// the current head or respond jobs — and never enqueues a new review.
func TestSynchronizeCancelsStaleReview(t *testing.T) {
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(p2Config(), nil, d, q, store, nil, nil)

	staleJob := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7,
		HeadSHA: "oldhead", JobKey: dedup.JobKey("o", "r", 7, "oldhead"), DeliveryID: "d-old",
	}
	if _, _, ok := d.TryStart(context.Background(), staleJob); !ok {
		t.Fatal("stale job rejected")
	}
	if bound, err := d.BindCancel(staleJob, func() {}); err != nil || !bound {
		t.Fatal("stale job did not bind")
	}

	payload := []byte(`{
		"action": "synchronize",
		"before": "oldhead",
		"pull_request": {"number": 7, "head": {"sha": "newhead"}, "base": {"sha": "base"}},
		"repository": {"full_name": "o/r"},
		"installation": {"id": 1}
	}`)
	if _, err := u.handlePullRequest(context.Background(), "d-sync", payload); err != nil {
		t.Fatalf("synchronize: %v", err)
	}
	// The stale review is superseded — a queued instance can never bind.
	if bound, err := d.BindCancel(staleJob, func() {}); err != nil || bound {
		t.Fatalf("stale review still live after synchronize: bound=%v err=%v", bound, err)
	}
	// And crucially: no new review auto-enqueued on push.
	for _, key := range []string{dedup.JobKey("o", "r", 7, "newhead")} {
		if _, ok := q.Tracker().Get(context.Background(), key); ok {
			t.Fatalf("push enqueued a review: %s", key)
		}
	}
}

// A delayed synchronize (before: A, after: B) must NOT cancel the in-flight
// review of newer commit C.
func TestSynchronizeOutOfOrderKeepsNewerReview(t *testing.T) {
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(p2Config(), nil, d, q, store, nil, nil)

	jobC := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7,
		HeadSHA: "commitC", JobKey: dedup.JobKey("o", "r", 7, "commitC"), DeliveryID: "d-c",
	}
	if _, _, ok := d.TryStart(context.Background(), jobC); !ok {
		t.Fatal("job C rejected")
	}
	if bound, err := d.BindCancel(jobC, func() {}); err != nil || !bound {
		t.Fatal("job C did not bind")
	}

	payload := []byte(`{
		"action": "synchronize",
		"before": "commitA",
		"pull_request": {"number": 7, "head": {"sha": "commitB"}, "base": {"sha": "base"}},
		"repository": {"full_name": "o/r"},
		"installation": {"id": 1}
	}`)
	if _, err := u.handlePullRequest(context.Background(), "d-sync", payload); err != nil {
		t.Fatalf("synchronize: %v", err)
	}
	if bound, err := d.BindCancel(jobC, func() {}); err != nil || !bound {
		t.Fatal("out-of-order synchronize cancelled the newer review")
	}
}

// Cancelling the in-flight review clears its stuck "Review in progress…"
// pending comment — no replacement job would ever take it over.
func TestSynchronizeClearsPendingComment(t *testing.T) {
	var edited atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues/comments/4242":
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
				edited.Store(payload.Body)
			}
			_, _ = fmt.Fprint(w, `{"id":4242}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	cfg := p2Config()
	cfg.CommentTimeout = 5e9
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, &recordingStore{}, nil, nil)

	staleJob := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1,
		HeadSHA: "oldhead", JobKey: dedup.JobKey("o", "r", 7, "oldhead"), DeliveryID: "d-old",
		PendingCommentID: 4242,
	}
	if _, _, ok := d.TryStart(context.Background(), staleJob); !ok {
		t.Fatal("stale job rejected")
	}

	payload := []byte(`{
		"action": "synchronize",
		"before": "oldhead",
		"pull_request": {"number": 7, "head": {"sha": "newhead"}, "base": {"sha": "base"}},
		"repository": {"full_name": "o/r"},
		"installation": {"id": 1}
	}`)
	if _, err := u.handlePullRequest(context.Background(), "d-sync", payload); err != nil {
		t.Fatalf("synchronize: %v", err)
	}
	body, _ := edited.Load().(string)
	if !strings.Contains(body, "new commits were pushed") {
		t.Fatalf("pending comment not cleared: %q", body)
	}
	if strings.Contains(body, inProgressMarker) {
		t.Fatal("cleared comment still carries the in-progress marker")
	}
}

// Visibility writes (check-run creation, ack reaction) can legitimately
// consume time — admission must still complete on Submit's own context
// rather than inheriting a budget those writes already spent.
func TestEnqueueAdmitsAfterSlowVisibilityWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/api/v3")
		// Every visibility endpoint stalls — the pre-fix shared enqueue
		// budget erodes with each one.
		if strings.Contains(path, "check-runs") || strings.Contains(path, "reactions") || strings.Contains(path, "access_tokens") {
			time.Sleep(1200 * time.Millisecond)
		}
		switch path {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := p2Config()
	cfg.CommentTimeout = 2e9
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, store, nil, nil)

	job := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1,
		HeadSHA: "head", JobKey: dedup.JobKey("o", "r", 7, "head"), DeliveryID: "d-slow",
		TriggerKind: "rereview", TriggerAuthor: "human", TriggerAssociation: "COLLABORATOR",
		TriggerID: 99,
	}
	rc := domain.RepoConfig{}
	rc.Enabled = nil
	admitted, err := u.enqueueReview(context.Background(), job, nil, rc)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if admitted.JobKey != job.JobKey {
		t.Fatal("job not admitted after slow visibility writes")
	}
	for _, s := range store.statuses {
		if s == "dropped" {
			t.Fatal("job dropped after slow visibility writes")
		}
	}
}

// A webhook socket dropped mid-flight must never lose a verified mention:
// the intake detaches from request cancellation right after the signature
// check, so even a pre-cancelled caller context admits the job.
func TestHandleCancelledHTTPContextStillAdmitsMention(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"state":"open","user":{"login":"human"},"changed_files":1,"base":{"sha":"base","ref":"main"},"head":{"sha":"headsha"}}`)
		case "/repos/o/r/pulls/7/files":
			_, _ = fmt.Fprint(w, `[{"filename":"a.go","additions":2,"patch":"@@ -1 +1,2 @@\n+x"}]`)
		case "/repos/o/r/issues/7/reactions", "/repos/o/r/issues/comments/99/reactions":
			_, _ = fmt.Fprint(w, `{"id":1}`)
		default:
			_, _ = fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	cfg := p2Config()
	cfg.GitHubWebhookSecret = "whsec"
	cfg.CommentTimeout = 2e9
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, store, nil, nil)

	payload := []byte(`{
		"action": "created",
		"issue": {"number": 7, "pull_request": {}},
		"comment": {"id": 99, "body": "@elyoraa /review", "user": {"login": "human"}, "author_association": "COLLABORATOR"},
		"repository": {"full_name": "o/r"},
		"installation": {"id": 1}
	}`)
	m := hmac.New(sha256.New, []byte(cfg.GitHubWebhookSecret))
	m.Write(payload)
	sig := hex.EncodeToString(m.Sum(nil))

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // GitHub already hung up.
	ctx = context.WithValue(ctx, deliveryIDKey, "d-cancelled")
	ctx = context.WithValue(ctx, eventTypeKey, "issue_comment")
	job, err := u.Handle(ctx, payload, "sha256="+sig)
	if err != nil {
		t.Fatalf("mention lost with cancelled webhook context: %v", err)
	}
	if job.JobKey == "" {
		t.Fatal("mention produced no job")
	}
	for _, s := range store.statuses {
		if s == "dropped" {
			t.Fatal("job dropped despite valid mention")
		}
	}
}

// A synchronize cancellation landing while the pending comment is still
// being posted must not leave an orphaned "queued" note on the PR: the job
// is never submitted and the comment is repurposed to the terminal skip.
func TestCancelPRMidAdmissionCleansUpOrphanComment(t *testing.T) {
	var mu sync.Mutex
	var editedBody string
	var editCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case path == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case path == "/repos/o/r/issues/7/comments" && r.Method == http.MethodPost:
			_, _ = fmt.Fprint(w, `{"id":313}`)
		case path == "/repos/o/r/issues/comments/313" && r.Method == http.MethodPatch:
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				mu.Lock()
				editedBody = req.Body
				editCount++
				mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `{"id":313}`)
		default:
			_, _ = fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	cfg := p2Config()
	cfg.CommentTimeout = 2e9
	cfg.ReviewThreadAck = true
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, store, nil, nil)

	job := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1,
		HeadSHA: "stalehead", JobKey: dedup.JobKey("o", "r", 7, "stalehead"), DeliveryID: "d-race",
	}
	rc := domain.RepoConfig{}

	// Land the cancellation after the pending comment posts but before the
	// admission check — the window a synchronize push hits in production.
	u.afterPendingPost = func() {
		d.CancelPR(context.Background(), "o", "r", 7, "stalehead")
	}

	_, err := u.enqueueReview(context.Background(), job, nil, rc)
	if err == nil {
		t.Fatal("cancelled job admitted to the queue")
	}
	mu.Lock()
	defer mu.Unlock()
	if editCount != 1 || !strings.Contains(editedBody, "Review skipped because new commits were pushed") {
		t.Fatalf("orphan comment not cleaned up: edits=%d body=%q", editCount, editedBody)
	}
	if rec, ok := q.Tracker().Get(context.Background(), job.JobKey); ok && rec.Status == queue.JobStatusQueued {
		t.Fatalf("cancelled job submitted to queue: %+v", rec)
	}
}

func TestCancelPRMidAdmissionKeepsInheritedPendingComment(t *testing.T) {
	var mu sync.Mutex
	editCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case path == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case strings.HasPrefix(path, "/repos/o/r/issues/comments/") && r.Method == http.MethodPatch:
			mu.Lock()
			editCount++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"id":313}`)
		default:
			_, _ = fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	cfg := p2Config()
	cfg.CommentTimeout = 2e9
	cfg.ReviewThreadAck = true
	store := &recordingStore{}
	d := dedup.New()
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), d, q, store, nil, nil)
	rc := domain.RepoConfig{}

	// The first push's job posted the pending comment and is running.
	stale := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1,
		HeadSHA: "stalehead", JobKey: dedup.JobKey("o", "r", 7, "stalehead"), DeliveryID: "d-stale",
		PendingCommentID: 313,
	}
	if _, _, ok := d.TryStart(context.Background(), stale); !ok {
		t.Fatal("fixture: first job not admitted")
	}

	// The second push's admission supersedes it and inherits comment 313.
	// Mid-admission a THIRD push cancels everything — the replacement job
	// that inherits the comment next is the only legitimate owner, so this
	// dying admission must not edit it.
	replacement := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1,
		HeadSHA: "newhead", JobKey: dedup.JobKey("o", "r", 7, "newhead"), DeliveryID: "d-replacement",
	}
	u.afterPendingPost = func() {
		d.CancelPR(context.Background(), "o", "r", 7, "newhead")
	}
	if _, err := u.enqueueReview(context.Background(), replacement, nil, rc); err == nil {
		t.Fatal("cancelled job admitted to the queue")
	}
	mu.Lock()
	defer mu.Unlock()
	if editCount != 0 {
		t.Fatalf("inherited pending comment overwritten by dying admission: edits=%d", editCount)
	}
}
