package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	go_github "github.com/google/go-github/v88/github"
)

func TestWantQueuedComment(t *testing.T) {
	auto := &domain.Review{Type: "review"}
	mention := &domain.Review{Type: "review", TriggerKind: "issue_comment"}

	cases := []struct {
		name     string
		cfg      *config.Config
		job      *domain.Review
		hasCheck bool
		want     bool
	}{
		{"auto with check, ack on", &config.Config{ReviewThreadAck: true}, auto, true, true},
		{"auto with check, ack off", &config.Config{}, auto, true, false},
		{"auto without check, ack off", &config.Config{}, auto, false, true},
		{"auto without check, ack on", &config.Config{ReviewThreadAck: true}, auto, false, true},
		{"mention with check, reaction ack", &config.Config{MentionAckMode: "reaction"}, mention, true, false},
		{"mention without check, reaction ack", &config.Config{MentionAckMode: "reaction"}, mention, false, false},
		{"mention without check, ack disabled", &config.Config{MentionAckMode: "disabled"}, mention, false, true},
		{"mention with check, ack disabled", &config.Config{MentionAckMode: "disabled"}, mention, true, false},
	}
	for _, tc := range cases {
		if got := wantQueuedComment(tc.cfg, tc.job, tc.hasCheck); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
		}
	}
}

// commentsRecordingServer stubs the installation-token exchange and records
// every issue-comment post body.
func commentsRecordingServer(t *testing.T, posted *atomic.Int32, bodies *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch p := strings.TrimPrefix(req.URL.Path, "/api/v3"); p {
		case "/app/installations/1/access_tokens":
			fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues/7/comments":
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err == nil {
				*bodies = append(*bodies, payload.Body)
			}
			posted.Add(1)
			fmt.Fprint(w, `{"id":99}`)
		default:
			t.Errorf("unexpected %s %s", req.Method, p)
			http.NotFound(w, req)
		}
	}))
}

// An auto-review suppressed by the opt-out label explains itself in the
// thread when thread ack is on — the author can tell the skip apart from a
// review in progress.
func TestEnqueueReview_SkipLabelPostsNotice(t *testing.T) {
	var posted atomic.Int32
	var bodies []string
	srv := commentsRecordingServer(t, &posted, &bodies)
	defer srv.Close()

	cfg := p2Config()
	cfg.ReviewThreadAck = true
	cfg.CommentTimeout = 5e9 // 5s
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q, &recordingStore{}, nil, nil)

	j := autoJob()
	j.InstallationID = 1
	j.PRLabels = []string{"elyoraa:skip"}

	if _, err := u.enqueueReview(context.Background(), j, nil, domain.RepoConfig{}); err != nil {
		t.Fatalf("skip drop should not error: %v", err)
	}
	if posted.Load() != 1 {
		t.Fatalf("expected one skip notice, got %d", posted.Load())
	}
	if !strings.Contains(bodies[0], "elyoraa:skip") || !strings.Contains(bodies[0], inProgressMarker) {
		t.Fatalf("unexpected notice body: %q", bodies[0])
	}
}

// With thread ack off the skip stays silent — forks that prefer quiet
// automation keep the old behavior.
func TestEnqueueReview_SkipLabelSilentWhenAckOff(t *testing.T) {
	var posted atomic.Int32
	var bodies []string
	srv := commentsRecordingServer(t, &posted, &bodies)
	defer srv.Close()

	cfg := p2Config() // ReviewThreadAck zero = false
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q, &recordingStore{}, nil, nil)

	j := autoJob()
	j.InstallationID = 1
	j.PRLabels = []string{"elyoraa:skip"}

	if _, err := u.enqueueReview(context.Background(), j, nil, domain.RepoConfig{}); err != nil {
		t.Fatalf("skip drop should not error: %v", err)
	}
	if posted.Load() != 0 {
		t.Fatalf("expected silence, got %d comments", posted.Load())
	}
}

func draftPREvent(t *testing.T) []byte {
	t.Helper()
	draft := true
	ev := go_github.PullRequestEvent{
		Action: go_github.Ptr("opened"),
		PullRequest: &go_github.PullRequest{
			Draft:  &draft,
			Number: go_github.Ptr(7),
			Head:   &go_github.PullRequestBranch{SHA: go_github.Ptr("abc")},
			Base:   &go_github.PullRequestBranch{SHA: go_github.Ptr("base")},
			User:   &go_github.User{Login: go_github.Ptr("alice")},
		},
		Repo:         &go_github.Repository{FullName: go_github.Ptr("o/r")},
		Installation: &go_github.Installation{ID: go_github.Ptr(int64(1))},
	}
	body, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// A draft PR opened on a served repo gets a thread note explaining the skip
// and the path back (mark ready).
func TestHandlePullRequest_DraftPostsNotice(t *testing.T) {
	var posted atomic.Int32
	var bodies []string
	srv := commentsRecordingServer(t, &posted, &bodies)
	defer srv.Close()

	cfg := p2Config()
	cfg.ReviewThreadAck = true
	cfg.CommentTimeout = 5e9
	q := queue.New(1, nil, nil, 8)
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q, &recordingStore{}, nil, nil)

	if _, err := u.handlePullRequest(context.Background(), "d-draft", draftPREvent(t)); err != nil {
		t.Fatalf("draft should not error: %v", err)
	}
	if posted.Load() != 1 {
		t.Fatalf("expected one draft notice, got %d", posted.Load())
	}
	if !strings.Contains(bodies[0], "draft") || !strings.Contains(bodies[0], "ready for review") {
		t.Fatalf("unexpected notice body: %q", bodies[0])
	}
}

// A draft PR on an unregistered repo stays silent — the notice must never
// promise a review the deployment can't deliver.
func TestHandlePullRequest_DraftUnregisteredRepoSilent(t *testing.T) {
	var posted atomic.Int32
	var bodies []string
	srv := commentsRecordingServer(t, &posted, &bodies)
	defer srv.Close()

	cfg := p2Config()
	cfg.ReviewThreadAck = true
	cfg.CommentTimeout = 5e9
	q := queue.New(1, nil, nil, 8)
	c := cache.New(t.TempDir(), "", t.TempDir(), "")
	u := NewWebhookUsecase(cfg, fixtureClient(t, srv.URL), dedup.New(), q, &recordingStore{}, c, nil)

	if _, err := u.handlePullRequest(context.Background(), "d-draft", draftPREvent(t)); err != nil {
		t.Fatalf("draft should not error: %v", err)
	}
	if posted.Load() != 0 {
		t.Fatalf("expected silence for unregistered repo, got %d comments", posted.Load())
	}
}
