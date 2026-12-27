package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	ghservice "github.com/andikapradanaarif/elyoraa/internal/service/github"
	go_github "github.com/google/go-github/v88/github"
)

func freezeIssueLeaseClock(t *testing.T, start time.Time) func(time.Duration) {
	t.Helper()
	current := start
	previous := issueLeaseNow
	issueLeaseNow = func() time.Time { return current }
	t.Cleanup(func() { issueLeaseNow = previous })
	return func(d time.Duration) { current = current.Add(d) }
}

func TestIssueReplay(t *testing.T) {
	var mu sync.Mutex
	var titles []string
	var uncertain string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if r.Method == "GET" {
				fmt.Fprintf(w, `[{"user":{"login":"other"},"body":%q,"html_url":"forged"},{"user":{"login":"bot[bot]"},"body":%q,"html_url":"https://example.com/2"}]`, uncertain, uncertain)
				return
			}
			var issue struct{ Title, Body string }
			if err := json.NewDecoder(r.Body).Decode(&issue); err != nil {
				t.Error(err)
			}
			titles = append(titles, issue.Title)
			if issue.Title == "Second" {
				uncertain = issue.Body
				http.Error(w, "response lost", 502)
				return
			}
			fmt.Fprintf(w, `{"number":%d,"html_url":"https://example.com/%d"}`, len(titles), len(titles))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "bot"}, gh: fixtureClient(t, server.URL), q: queue.New(1, nil, nil, 3)}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, DeliveryID: "event", Type: "issue", PriorBotReply: true}
	props := []domain.ProposedIssue{{Title: "First"}, {Title: " FIRST "}, {Title: "Second"}, {Title: "Third"}}
	if got, _ := r.createIssues(t.Context(), j, props); !strings.Contains(got, "skipped") {
		t.Fatal(got)
	}
	j.TriggerAssociation = "OWNER"
	if got, err := r.createIssues(t.Context(), j, props); err == nil || !strings.Contains(got, "paused") {
		t.Fatal(got, err)
	}
	for range 2 {
		got, err := r.createIssues(t.Context(), j, []domain.ProposedIssue{{Title: "Changed output"}})
		if err != nil || strings.Count(got, "https://example.com/") != 3 || strings.Contains(got, "forged") {
			t.Fatal(got, err)
		}
	}
	j.DeliveryID = "next"
	if _, err := r.createIssues(t.Context(), j, props); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(titles, ",") != "First,Second,Third" {
		t.Fatal(titles)
	}
}

func TestCreateIssuesRecreatesAfterConfirmedAbsence(t *testing.T) {
	advanceLease := freezeIssueLeaseClock(t, time.Unix(1_800_000_000, 0))
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if r.Method == "GET" {
				// A complete, successful scan proves the lost write never created
				// the issue; this is different from a search/List error.
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			attempt := posts.Add(1)
			if attempt == 1 {
				http.Error(w, "lost before commit", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprint(w, `{"number":9,"html_url":"https://example.com/9"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "bot"}, gh: fixtureClient(t, server.URL), q: queue.New(1, nil, nil, 3)}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, DeliveryID: "event", Type: "issue", PriorBotReply: true, TriggerAssociation: "OWNER"}
	props := []domain.ProposedIssue{{Title: "Recreate me"}}
	if note, err := r.createIssues(t.Context(), j, props); err == nil || !strings.Contains(note, "Could not confirm") {
		t.Fatalf("first unconfirmed attempt note=%q err=%v", note, err)
	}
	advanceLease(2*time.Minute + time.Second)
	note, err := r.createIssues(t.Context(), j, props)
	if err != nil || !strings.Contains(note, "https://example.com/9") {
		t.Fatalf("confirmed-absent retry note=%q err=%v", note, err)
	}
	if posts.Load() != 2 {
		t.Fatalf("issue create posts = %d, want initial attempt plus one recreation", posts.Load())
	}
}

func TestCreateIssuesCancelledWriteKeepsLeaseUntilExpiry(t *testing.T) {
	advanceLease := freezeIssueLeaseClock(t, time.Unix(1_800_000_000, 0))
	postStarted := make(chan struct{})
	allowPost := make(chan struct{})
	committed := make(chan struct{})
	var postStartedOnce sync.Once
	var posts atomic.Int32
	var mu sync.Mutex
	committedBody := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if r.Method == "GET" {
				mu.Lock()
				body := committedBody
				mu.Unlock()
				if body == "" {
					_, _ = fmt.Fprint(w, `[]`)
					return
				}
				bodyJSON, _ := json.Marshal(body)
				_, _ = fmt.Fprintf(w, `[{"user":{"login":"bot[bot]"},"body":%s,"html_url":"https://example.com/9"}]`, bodyJSON)
				return
			}
			var issue struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&issue); err != nil {
				t.Error(err)
			}
			attempt := posts.Add(1)
			if attempt == 1 {
				postStartedOnce.Do(func() { close(postStarted) })
				select {
				case <-allowPost:
				case <-time.After(3 * time.Second):
				}
				mu.Lock()
				committedBody = issue.Body
				mu.Unlock()
				close(committed)
			}
			_, _ = fmt.Fprintf(w, `{"number":%d,"html_url":"https://example.com/%d"}`, attempt, attempt)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "bot"}, gh: fixtureClient(t, server.URL), q: queue.New(1, nil, nil, 3)}
	props := []domain.ProposedIssue{{Title: "Interrupted write"}}
	base := domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, Type: "issue", PriorBotReply: true, TriggerAssociation: "OWNER"}

	first := base
	first.DeliveryID = "first"
	createCtx, cancelCreate := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)
	go func() {
		_, err := r.createIssues(createCtx, &first, props)
		firstDone <- err
	}()
	select {
	case <-postStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first issue creation did not reach GitHub")
	}
	cancelCreate()
	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("cancelled first issue write unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled first issue write did not finish")
	}

	second := base
	second.DeliveryID = "second"
	note, err := r.createIssues(t.Context(), &second, props)
	if err == nil || !strings.Contains(note, "Could not confirm") {
		t.Fatalf("active lease retry note=%q err=%v", note, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("active lease allowed a duplicate POST: posts=%d", posts.Load())
	}

	close(allowPost)
	select {
	case <-committed:
	case <-time.After(3 * time.Second):
		t.Fatal("interrupted write did not commit")
	}
	advanceLease(2*time.Minute + time.Second)
	third := base
	third.DeliveryID = "third"
	note, err = r.createIssues(t.Context(), &third, props)
	if err != nil || !strings.Contains(note, "https://example.com/9") {
		t.Fatalf("post-expiry reconciliation note=%q err=%v", note, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("committed interrupted write was duplicated after expiry: posts=%d", posts.Load())
	}
}

func TestConcurrentCreateIssuesLiveLeasePostsOnce(t *testing.T) {
	postStarted := make(chan struct{})
	allowPostReturn := make(chan struct{})
	var postStartedOnce sync.Once
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if r.Method == "GET" {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			attempt := posts.Add(1)
			if attempt == 1 {
				postStartedOnce.Do(func() { close(postStarted) })
				select {
				case <-allowPostReturn:
				case <-time.After(3 * time.Second):
				}
			}
			_, _ = fmt.Fprintf(w, `{"number":%d,"html_url":"https://example.com/%d"}`, attempt, attempt)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "bot"}, gh: fixtureClient(t, server.URL), q: queue.New(1, nil, nil, 3)}
	base := domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, Type: "issue", PriorBotReply: true, TriggerAssociation: "OWNER"}
	props := []domain.ProposedIssue{{Title: "Only once"}}
	type result struct {
		note string
		err  error
	}
	firstCh := make(chan result, 1)
	secondCh := make(chan result, 1)
	first := base
	first.DeliveryID = "first"
	go func() {
		note, err := r.createIssues(t.Context(), &first, props)
		firstCh <- result{note, err}
	}()
	select {
	case <-postStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first issue creation did not reach GitHub")
	}
	second := base
	second.DeliveryID = "second"
	go func() {
		note, err := r.createIssues(t.Context(), &second, props)
		secondCh <- result{note, err}
	}()
	var secondResult result
	select {
	case secondResult = <-secondCh:
	case <-time.After(3 * time.Second):
		t.Fatal("second issue creation blocked behind the live lease")
	}
	close(allowPostReturn)
	var firstResult result
	select {
	case firstResult = <-firstCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first issue creation did not finish")
	}
	if firstResult.err != nil || !strings.Contains(firstResult.note, "https://example.com/") {
		t.Fatalf("first result note=%q err=%v", firstResult.note, firstResult.err)
	}
	if secondResult.err == nil || !strings.Contains(secondResult.note, "Could not confirm") {
		t.Fatalf("second result note=%q err=%v", secondResult.note, secondResult.err)
	}
	if posts.Load() != 1 {
		t.Fatalf("issue create posts = %d, want exactly one", posts.Load())
	}
}

func TestCreateIssuesPreservesPartialLinksOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if posts.Add(1) == 1 {
				_, _ = fmt.Fprint(w, `{"number":1,"html_url":"https://example.com/1"}`)
				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel()
				}()
				return
			}
			// The second write may already be in flight when cancellation lands;
			// either it fails or the next loop iteration observes ctx.Err(). Both
			// paths must preserve the first confirmed link.
			time.Sleep(100 * time.Millisecond)
			_, _ = fmt.Fprint(w, `{"number":2,"html_url":"https://example.com/2"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "bot"}, gh: fixtureClient(t, server.URL), q: queue.New(1, nil, nil, 3)}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 7, InstallationID: 1, DeliveryID: "event", Type: "issue", PriorBotReply: true, TriggerAssociation: "OWNER"}
	note, err := r.createIssues(ctx, j, []domain.ProposedIssue{{Title: "First"}, {Title: "Second"}})
	if err == nil {
		t.Fatal("cancellation did not stop the batch")
	}
	if !strings.Contains(note, "https://example.com/1") || strings.Contains(note, "https://example.com/2") {
		t.Fatalf("partial links were not preserved: %q", note)
	}
}

func TestIssueCreateRequestTimeoutRemainsUnconfirmed(t *testing.T) {
	mkErr := func(status int) error {
		return &go_github.ErrorResponse{Response: &http.Response{StatusCode: status}, Message: "x"}
	}
	if ghservice.IsConfirmedIssueNotCreated(mkErr(http.StatusRequestTimeout)) {
		t.Fatal("408 must remain ambiguous because the write may have committed")
	}
	if !ghservice.IsConfirmedIssueNotCreated(mkErr(http.StatusUnprocessableEntity)) {
		t.Fatal("422 is a definitive non-creation rejection")
	}
}

func TestTimePressureCalibration(t *testing.T) {
	a := queue.ReviewAttempt{Effort: 100, ModelMS: 60000, Outcome: "approved", BudgetMinutes: 1, EvidenceComplete: true}
	rows := []queue.ReviewAttempt{a, a, a, a, a}
	if got := historyRate(rows, 150); got != 100 {
		t.Fatal(got)
	}
	for _, v := range []string{"failed", "incomplete_manifest", "cancelled", "missing_evidence", "timeout"} {
		a.Outcome = v
		rows = append(rows, a)
	}
	if got := historyRate(rows, 150); got != 100 {
		t.Fatal(got)
	}
	a.Outcome = "partial"
	a.ModelMS = 1000
	rows = append(rows, a)
	if got := historyRate(rows, 150); got != 100 {
		t.Fatal(got)
	}
	a.ModelMS = 55000
	rows = append(rows, a)
	if got := historyRate(rows, 150); got != 75 {
		t.Fatal(got)
	}
	if got := historyRate(rows[5:], 100); got != 100 {
		t.Fatal("not enough samples", got)
	}
}

func TestAttemptReport(t *testing.T) {
	a := queue.ReviewAttempt{Repo: "o/r", Number: 1, Outcome: "changes_requested"}
	out := &domain.Output{Comments: []domain.Comment{{Path: "x", RootCause: "Index offset"}, {Path: "x", RootCause: "index  offset"}}, PriorFindings: []domain.PriorFindingStatus{{Status: "fixed"}, {Status: "unclear"}}}
	reviewEvidence(&a, out, 1)
	if len(a.Causes) != 1 || a.Fresh != 1 || a.Rechecked != 1 {
		t.Fatal(a)
	}
	b := a
	b.Number = 2
	report := summarizeAttempts([]queue.ReviewAttempt{a, b, {Outcome: "timeout"}, {Outcome: "partial"}, a})
	if report.Verdicts != 3 || report.RepeatedCauses != 1 || report.DistinctCauses != 2 || report.FirstObservedRound != 2 || report.Fixed != 3 || report.Unclear != 3 || report.Timeouts != 1 || report.Partials != 1 {
		t.Fatal(report)
	}
}

func TestSizeGateUsesPressureHistory(t *testing.T) {
	u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRLinesPerMinute: 100, PRReviewBudgetMinutes: 10})
	for _, result := range []string{"timeout", "timeout", "approved", "approved", "approved"} {
		if err := u.q.Journal().Record(t.Context(), queue.ReviewAttempt{Repo: "a/r", Outcome: result, Effort: 900, ModelMS: 600000, EvidenceComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{"r", "other"} {
		j := domain.Review{Owner: "a", Repo: repo}
		u.applySizeGate(t.Context(), &j, domain.RepoConfig{}, nil, sizeStats{additions: 900, changedFiles: 1})
		if j.IsSplit() != (repo == "r") {
			t.Fatalf("unexpected routing %+v", j)
		}
	}
}
