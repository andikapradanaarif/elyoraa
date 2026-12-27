package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestPublicationRedactionPreservesTrustedMarkers(t *testing.T) {
	var mu sync.Mutex
	var requests []struct {
		Body     string `json:"body"`
		Event    string `json:"event"`
		Comments []struct {
			Body string `json:"body"`
		} `json:"comments"`
	}
	failFirst := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":"head"}}`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			var req struct {
				Body     string `json:"body"`
				Event    string `json:"event"`
				Comments []struct {
					Body string `json:"body"`
				} `json:"comments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode review request: %v", err)
			}
			mu.Lock()
			requests = append(requests, req)
			posts := len(requests)
			shouldFail := failFirst && posts == 1
			mu.Unlock()
			if shouldFail {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"message":"Line could not be resolved"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":901}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{
		BaseSHA: "base", BaseRef: "main", HeadSHA: "head",
		Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	const (
		pemMaterial   = "MIIEpAIBAAKCAQEA7"
		verdictMarker = "<!-- elyoraa-verdict -->"
		sizeMarker    = "<!-- elyoraa-size-v1 false 1 1 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef -->"
		pubMarker     = "<!-- elyoraa-pub:0123456789abcdef0123 -->"
	)
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "COMMENT",
		outcome: "commented",
		target:  *j,
	}

	summary := "analysis quotes -----BEGIN RSA PRIVATE KEY-----\n" + pemMaterial + "\n\n" + verdictMarker + "\n\n" + sizeMarker + "\n\n" + github.HistoryIncompleteMarker
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, summary, "", "", "", pubMarker, "", true); err != nil {
		t.Fatalf("normal publication failed: %v", err)
	}
	mu.Lock()
	if len(requests) != 1 {
		t.Fatalf("normal publication posts = %d, want 1", len(requests))
	}
	body := requests[0].Body
	mu.Unlock()
	// Model text must never smuggle protocol markers into the body — the
	// verdict and size markers embedded in the prose are stripped, while
	// the server-appended publication marker survives.
	if strings.Contains(body, verdictMarker) || strings.Contains(body, sizeMarker) || strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatalf("spoofed markers survived into publication: %q", body)
	}
	if !strings.Contains(body, pubMarker) {
		t.Fatalf("server publication marker lost: %q", body)
	}
	if strings.Contains(body, pemMaterial) {
		t.Fatalf("private-key material survived redaction: %q", body)
	}
	// The publication marker is the only protocol marker in the body and it
	// anchors the end.
	if !strings.HasSuffix(strings.TrimSpace(body), pubMarker) {
		t.Fatalf("publication marker not terminal: %q", body)
	}

	mu.Lock()
	requests = nil
	failFirst = true
	mu.Unlock()
	validated.locations.Inline = []domain.Comment{{
		Path: "a.go", Line: 1, Severity: "high", RootCause: "bug", Baseline: "new behavior", Verification: "exercise the path",
		Body: "bad -----BEGIN RSA PRIVATE KEY-----\n" + pemMaterial,
	}}
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "ordinary summary\n\n"+verdictMarker, "", "", "", pubMarker, "", true); err != nil {
		t.Fatalf("summary fallback publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("summary fallback posts = %d, want 2", len(requests))
	}
	fallback := requests[1].Body
	if strings.Contains(fallback, verdictMarker) {
		t.Fatalf("spoofed verdict marker survived summary fallback redaction: %q", fallback)
	}
	if !strings.Contains(fallback, pubMarker) {
		t.Fatalf("server publication marker lost in summary fallback: %q", fallback)
	}
	if strings.Contains(fallback, pemMaterial) {
		t.Fatalf("private-key material survived summary fallback redaction: %q", fallback)
	}
}

func TestFallbackSingleFindingsSection(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":"head"}}`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			var req struct {
				Body     string `json:"body"`
				Comments []struct {
					Body string `json:"body"`
				} `json:"comments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode review request: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, req.Body)
			posts := len(bodies)
			mu.Unlock()
			if posts == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"message":"Line could not be resolved"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":901}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{
		BaseSHA: "base", BaseRef: "main", HeadSHA: "head",
		Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	pubMarker := "<!-- elyoraa-pub:0123456789abcdef0123 -->"
	nestedMarker := "<!-<!-- elyoraa-x -->-elyoraa-history-incomplete -->"
	summaryFinding := domain.Comment{
		Path: "a.go", Line: 1, Severity: "medium",
		RootCause: "summary defect " + github.HistoryIncompleteMarker,
		Baseline:  "b " + nestedMarker, Body: "summary-only finding " + github.HistoryIncompleteMarker,
		Verification: "v " + nestedMarker, RegressionTest: "rt " + github.HistoryIncompleteMarker,
	}
	inlineFinding := domain.Comment{
		Path: "a.go", Line: 1, Severity: "high",
		RootCause: "inline defect " + github.HistoryIncompleteMarker,
		Baseline:  "b " + nestedMarker, Body: "inline finding " + github.HistoryIncompleteMarker,
		Verification: "v " + nestedMarker, RegressionTest: "rt " + github.HistoryIncompleteMarker,
	}
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "REQUEST_CHANGES",
		outcome: "changes_requested",
		target:  *j,
	}
	validated.locations.Summary = []domain.Comment{summaryFinding}
	validated.locations.Inline = []domain.Comment{inlineFinding}

	tail := "\n\n### Suggested follow-up issues (out of scope for this PR)\n- **t** — d\n\n<!-- elyoraa-verdict -->\n<!-- elyoraa-size-v1 false 1 1 aaa -->"
	// The prose deliberately embeds the publication marker: it must be
	// stripped so the marker survives exactly once at the end.
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "prose summary "+pubMarker, "", "", tail, pubMarker, "", true); err != nil {
		t.Fatalf("fallback publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("posts = %d, want 2", len(bodies))
	}
	body := bodies[1]

	const heading = "### Additional verified findings"
	if n := strings.Count(body, heading); n != 1 {
		t.Fatalf("findings heading appears %d times, want exactly 1:\n%s", n, body)
	}
	// Both the summary-only finding and the demoted inline finding render in
	// the SAME section.
	if !strings.Contains(body, "summary-only finding") || !strings.Contains(body, "inline finding") {
		t.Fatalf("fallback body missing findings:\n%s", body)
	}
	if strings.Contains(body, github.HistoryIncompleteMarker) || strings.Contains(body, "elyoraa-x") {
		t.Fatalf("summary-finding protocol marker smuggling survived stripping:\n%s", body)
	}
	findingsAt := strings.Index(body, heading)
	followupsAt := strings.Index(body, "### Suggested follow-up issues")
	verdictAt := strings.Index(body, "<!-- elyoraa-verdict -->")
	sizeAt := strings.Index(body, "<!-- elyoraa-size-v1")
	pubAt := strings.Index(body, pubMarker)
	if findingsAt < 0 || followupsAt < 0 || verdictAt < 0 || sizeAt < 0 || pubAt < 0 {
		t.Fatalf("missing sections:\n%s", body)
	}
	ordered := findingsAt < followupsAt && followupsAt < verdictAt && verdictAt < sizeAt && sizeAt < pubAt
	if !ordered {
		t.Fatalf("section order wrong: findings=%d followups=%d verdict=%d size=%d pub=%d\n%s",
			findingsAt, followupsAt, verdictAt, sizeAt, pubAt, body)
	}
	// The demoted inline finding renders inside the findings section, before
	// the follow-ups — not appended after the markers.
	inlineAt := strings.Index(body, "inline finding")
	if inlineAt < findingsAt || inlineAt > followupsAt {
		t.Fatalf("demoted inline finding outside the findings section: inline=%d findings=%d followups=%d\n%s",
			inlineAt, findingsAt, followupsAt, body)
	}
	// The publication marker appears exactly once, terminating the body.
	if n := strings.Count(body, pubMarker); n != 1 {
		t.Fatalf("publication marker appears %d times:\n%s", n, body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), pubMarker) {
		t.Fatalf("publication marker not at body end:\n%s", body)
	}
}

// Thirty large verified summary findings must survive publication intact:
// visible evidence never yields to metadata inside the body budget.
func TestPublicationBudgetPreservesAllSummaryFindings(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":"head"}}`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				mu.Lock()
				bodies = append(bodies, req.Body)
				mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `{"id":42}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{
		BaseSHA: "base", BaseRef: "main", HeadSHA: "head",
		Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	var findings []domain.Comment
	for i := 0; i < 30; i++ {
		findings = append(findings, domain.Comment{
			Path: fmt.Sprintf("f%02d.go", i), Line: 1, Severity: "high",
			Verification: strings.Repeat("proof ", 30),
			Body:         strings.Repeat(fmt.Sprintf("detail-%02d ", i), 160)[:1600],
		})
	}
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "REQUEST_CHANGES",
		outcome: "changes_requested",
		target:  *j,
	}
	validated.locations.Summary = findings
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "prose", "", "", "", "<!-- elyoraa-pub:0123456789abcdef0123 -->", "", false); err != nil {
		t.Fatalf("publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("posts = %d", len(bodies))
	}
	body := bodies[0]
	if len(body) > github.MaxOutboundBodyBytes {
		t.Fatalf("body over budget: %d", len(body))
	}
	for i, f := range findings {
		if !strings.Contains(body, f.Body) {
			t.Fatalf("summary finding %d clipped or lost", i)
		}
	}
	if !strings.Contains(body, "<!-- elyoraa-pub:0123456789abcdef0123 -->") {
		t.Fatal("publication marker lost")
	}
}

// When verified summary findings overflow GitHub's body cap, blockers win:
// severity-ranked ordering keeps the high finding, lower-severity overflow
// is disclosed — never silently clipped mid-evidence — and a change-request
// admits the truncation to future rounds.
func TestSummaryOverflowKeepsBlockersAndDiscloses(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":"head"}}`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				mu.Lock()
				bodies = append(bodies, req.Body)
				mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `{"id":42}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{
		BaseSHA: "base", BaseRef: "main", HeadSHA: "head",
		Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	// 24 large lows first in discovery order, then the single high blocker —
	// total evidence far beyond the cap.
	var findings []domain.Comment
	for i := 0; i < 24; i++ {
		findings = append(findings, domain.Comment{
			Path: fmt.Sprintf("low%02d.go", i), Line: 1, Severity: "low",
			Verification: "proof",
			Body:         strings.Repeat(fmt.Sprintf("low-detail-%02d ", i), 200)[:2600],
		})
	}
	findings = append(findings, domain.Comment{
		Path: "critical.go", Line: 1, Severity: "high",
		Verification: "proof",
		Body:         "HIGH-BLOCKER-EVIDENCE " + strings.Repeat("critical-path-analysis ", 100),
	})
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "REQUEST_CHANGES",
		outcome: "changes_requested",
		target:  *j,
	}
	validated.locations.Summary = findings
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "prose", "", "", "", "<!-- elyoraa-pub:0123456789abcdef0123 -->", "", false); err != nil {
		t.Fatalf("publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("posts = %d", len(bodies))
	}
	body := bodies[0]
	t.Logf("body len %d cap %d", len(body), github.MaxOutboundBodyBytes)
	if len(body) > github.MaxOutboundBodyBytes {
		t.Fatalf("body over cap: %d", len(body))
	}
	if !strings.Contains(body, "HIGH-BLOCKER-EVIDENCE") {
		t.Fatal("high blocker lost to low-severity overflow")
	}
	if !strings.Contains(body, "additional verified finding(s) omitted") {
		t.Fatal("omission not disclosed")
	}
	if !strings.Contains(body, github.FindingsOmittedMarker) {
		t.Fatal("omitted findings not admitted to future rounds")
	}
	if strings.Contains(body, github.HistoryIncompleteMarker) {
		t.Fatal("omission must use the stronger findings-omitted admission, not the walkable history marker")
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "<!-- elyoraa-pub:0123456789abcdef0123 -->") {
		t.Fatal("publication marker not terminal")
	}
}

// A single finding larger than the entire body cap must not blackhole the
// findings behind it: greedy packing skips the oversized one and still
// publishes the smaller blocker, with the omission disclosed.
func TestOversizedFindingSkippedSmallerBlockerSurvives(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"number":7,"state":"open","base":{"sha":"base","ref":"main"},"head":{"sha":"head"}}`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, `[]`)
		case p == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				mu.Lock()
				bodies = append(bodies, req.Body)
				mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `{"id":42}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	r := &ReviewUsecase{cfg: &config.Config{BotHandle: "elyoraa", CommentTimeout: 2 * time.Second}, gh: gh}
	j := &domain.Review{InstallationID: 1, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "base"}
	pr := &github.PRInfo{
		BaseSHA: "base", BaseRef: "main", HeadSHA: "head",
		Files: []*github.FileInfo{{Path: "a.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "REQUEST_CHANGES",
		outcome: "changes_requested",
		target:  *j,
	}
	// Both HIGH — severity sorting keeps discovery order, so the oversized
	// one is evaluated first and the short one must pack behind it.
	validated.locations.Summary = []domain.Comment{
		{Path: "huge.go", Line: 1, Severity: "high", Verification: "proof",
			Body: "OVERSIZED-BLOCKER " + strings.Repeat("evidence-blob ", 6000)},
		{Path: "small.go", Line: 1, Severity: "high", Verification: "proof",
			Body: "SHORT-BLOCKER — nil dereference in handler"},
	}
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "prose", "", "", "", "<!-- elyoraa-pub:0123456789abcdef0123 -->", "", false); err != nil {
		t.Fatalf("publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("posts = %d", len(bodies))
	}
	body := bodies[0]
	if len(body) > github.MaxOutboundBodyBytes {
		t.Fatalf("body over cap: %d", len(body))
	}
	if strings.Contains(body, "OVERSIZED-BLOCKER") {
		t.Fatal("oversized finding published — it can never fit")
	}
	if !strings.Contains(body, "SHORT-BLOCKER") {
		t.Fatal("smaller blocker blackholed behind the oversized finding")
	}
	if !strings.Contains(body, "additional verified finding(s) omitted") {
		t.Fatal("omission not disclosed")
	}
	if !strings.Contains(body, github.FindingsOmittedMarker) {
		t.Fatal("findings-omitted marker missing")
	}
}

func TestPublicationDeadlineIsNotMisclassifiedAsCancellation(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	j := &domain.Review{}
	pr := &github.PRInfo{}
	if _, err := validateFinalReview(ctx, j, pr, &domain.Output{}, domain.RepoConfig{}, locationPlan{}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, queue.ErrJobCancelled) {
		t.Fatalf("validateFinalReview deadline mapped to %v", err)
	}
	r := &ReviewUsecase{}
	if err := r.verifyPublicationTarget(ctx, j, pr, ""); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, queue.ErrJobCancelled) {
		t.Fatalf("verifyPublicationTarget deadline mapped to %v", err)
	}
}
