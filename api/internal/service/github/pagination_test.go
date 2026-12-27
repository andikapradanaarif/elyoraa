package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	go_github "github.com/google/go-github/v88/github"
)

func testGoClient(t *testing.T, server *httptest.Server) *go_github.Client {
	t.Helper()
	client, err := go_github.NewClient(go_github.WithHTTPClient(server.Client()), go_github.WithURLs(go_github.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// reviewJSON renders one review object for pagination fixtures.
func reviewJSON(id int, login, state, commit string) string {
	return fmt.Sprintf(`{"id":%d,"commit_id":%q,"state":%q,"user":{"login":%q},"submitted_at":"2026-01-%02dT00:00:00Z"}`, id, commit, state, login, (id%28)+1)
}

func TestPreviousReviewBotBehindHumanOnlyRecentPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/repos/o/r/pulls/1/reviews" {
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		switch page {
		case "", "1":
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=6>; rel="last"`)
			_, _ = fmt.Fprint(w, `[`+reviewJSON(1, "elyoraa[bot]", "CHANGES_REQUESTED", "opening")+`]`)
		case "6", "5", "4":
			// Recent pages contain only human reviews: the backward scan
			// budget is exhausted before any newer bot verdict appears.
			_, _ = fmt.Fprint(w, `[`+reviewJSON(90, "alice", "APPROVED", "human")+`]`)
		default:
			t.Errorf("unexpected review page %s", page)
		}
	}))
	defer server.Close()

	prev, err := previousReview(t.Context(), testGoClient(t, server), "o", "r", 1, "elyoraa", 0)
	if err != nil {
		t.Fatal(err)
	}
	if prev == nil || prev.FirstHead != "opening" || prev.CommitID != "opening" {
		t.Fatalf("old bot review lost behind human-only pages: %+v", prev)
	}
}

func TestListReviewSummariesNewestWindow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		if p == "/app/installations/1/access_tokens" {
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
			return
		}
		if p != "/repos/o/r/pulls/1/reviews" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("page") == "1" || r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=3>; rel="last"`)
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		var lo, hi int
		switch page {
		case "1":
			lo, hi = 1, 100
		case "2":
			lo, hi = 101, 200
		case "3":
			lo, hi = 201, 250
		}
		var items []string
		for id := lo; id <= hi; id++ {
			items = append(items, reviewJSON(id, "alice", "COMMENTED", "c"))
		}
		_, _ = fmt.Fprintf(w, `[%s]`, strings.Join(items, ","))
	}))
	defer server.Close()

	// The fixture server speaks the installation-token flow: wrap it so the
	// production pagination path runs end to end.
	c := newEnterpriseTestClient(t, server.URL)
	summaries, err := c.ListReviewSummaries(t.Context(), 1, "o", "r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 200 || summaries[0].ID != 51 || summaries[len(summaries)-1].ID != 250 {
		t.Fatalf("wrong window: len=%d first=%d last=%d", len(summaries), summaries[0].ID, summaries[len(summaries)-1].ID)
	}
	for i := 1; i < len(summaries); i++ {
		if summaries[i].ID != summaries[i-1].ID+1 {
			t.Fatalf("non-chronological output at %d: %+v", i, summaries[i-1:i+1])
		}
	}
}

func TestListIssueCommentsKeepsNewest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		if p == "/app/installations/1/access_tokens" {
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
			return
		}
		if p != "/repos/o/r/issues/1/comments" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("direction") != "" || r.URL.Query().Get("sort") != "" {
			t.Error("single-issue comments endpoint does not support newest-first ordering")
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		switch page {
		case "1":
			w.Header().Set("Link", `<https://api.github.com/comments?page=2>; rel="next", <https://api.github.com/comments?page=3>; rel="last"`)
		case "2":
			w.Header().Set("Link", `<https://api.github.com/comments?page=3>; rel="next", <https://api.github.com/comments?page=3>; rel="last"`)
		}
		// Real GitHub behavior: oldest-first pages hold ids 1..100,
		// 101..200, and 201..250 regardless of requested sort parameters.
		var lo, hi int
		switch page {
		case "1":
			lo, hi = 1, 100
		case "2":
			lo, hi = 101, 200
		case "3":
			lo, hi = 201, 250
		default:
			t.Errorf("unexpected comments page %s", page)
			return
		}
		var items []string
		for id := lo; id <= hi; id++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"body":"c%d","user":{"login":"alice"},"created_at":"2026-01-01T00:00:00Z"}`, id, id))
		}
		_, _ = fmt.Fprintf(w, `[%s]`, strings.Join(items, ","))
	}))
	defer server.Close()

	c := newEnterpriseTestClient(t, server.URL)
	got, err := c.ListIssueComments(t.Context(), 1, "o", "r", 1, 200, 256<<10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 200 || got[0].ID != 51 || got[len(got)-1].ID != 250 {
		t.Fatalf("wrong window: len=%d first=%d last=%d", len(got), got[0].ID, got[len(got)-1].ID)
	}
	for i := 1; i < len(got); i++ {
		if got[i].ID != got[i-1].ID+1 {
			t.Fatalf("non-chronological output at %d", i)
		}
	}
}

func TestBotHandleLeadingAtIsNormalized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/1/reviews":
			_, _ = fmt.Fprint(w, `[{"id":1,"commit_id":"head","state":"COMMENTED","user":{"login":"elyoraa[bot]"},"body":"x\n<!-- elyoraa-verdict -->","submitted_at":"2026-01-01T00:00:00Z"}]`)
		case "/repos/o/r/issues":
			if got := r.URL.Query().Get("creator"); got != "elyoraa[bot]" {
				t.Errorf("creator query = %q, want elyoraa[bot]", got)
			}
			_, _ = fmt.Fprint(w, `[{"number":2,"user":{"login":"elyoraa[bot]"},"body":"x\n<!-- elyoraa-issue:abc -->","html_url":"https://example.com/issues/2"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	prev, err := previousReview(t.Context(), testGoClient(t, server), "o", "r", 1, "@elyoraa", 0)
	if err != nil || prev == nil {
		t.Fatalf("@-prefixed handle did not match prior review: %+v, %v", prev, err)
	}
	c := newEnterpriseTestClient(t, server.URL)
	url, err := c.FindMarkedIssue(t.Context(), 1, "o", "r", "@elyoraa", "<!-- elyoraa-issue:abc -->")
	if err != nil || url != "https://example.com/issues/2" {
		t.Fatalf("@-prefixed handle issue lookup = %q, %v", url, err)
	}
}

func TestFindMarkedIssueStopsNonAdvancingPagination(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues":
			requests++
			w.Header().Set("Link", `<https://api.github.com/issues?page=2>; rel="next"`)
			_, _ = fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := newEnterpriseTestClient(t, server.URL)
	url, err := c.FindMarkedIssue(t.Context(), 1, "o", "r", "elyoraa", "<!-- elyoraa-issue:missing -->")
	if err != nil || url != "" {
		t.Fatalf("missing marked issue = %q, %v", url, err)
	}
	if requests != 2 {
		t.Fatalf("non-advancing pagination requests = %d, want 2", requests)
	}
}

func TestListIssueCommentsResolvesNextOnlyPagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		if p == "/app/installations/1/access_tokens" {
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
			return
		}
		if p != "/repos/o/r/issues/1/comments" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		// Some GitHub Enterprise responses expose rel="next" but no rel="last".
		// The resolver must scan forward instead of treating next=2 as the tail.
		switch page {
		case "1":
			w.Header().Set("Link", `<https://api.github.com/comments?page=2>; rel="next"`)
		case "2":
			w.Header().Set("Link", `<https://api.github.com/comments?page=3>; rel="next"`)
		case "3":
		default:
			t.Errorf("unexpected comments page %s", page)
			return
		}
		var lo, hi int
		switch page {
		case "1":
			lo, hi = 1, 100
		case "2":
			lo, hi = 101, 200
		case "3":
			lo, hi = 201, 220
		}
		var items []string
		for id := lo; id <= hi; id++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"body":"c%d","user":{"login":"alice"},"created_at":"2026-01-01T00:00:00Z"}`, id, id))
		}
		_, _ = fmt.Fprintf(w, `[%s]`, strings.Join(items, ","))
	}))
	defer server.Close()

	c := newEnterpriseTestClient(t, server.URL)
	got, err := c.ListIssueComments(t.Context(), 1, "o", "r", 1, 100, 256<<10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 100 || got[0].ID != 121 || got[len(got)-1].ID != 220 {
		t.Fatalf("wrong next-only window: len=%d first=%d last=%d", len(got), got[0].ID, got[len(got)-1].ID)
	}
}

func TestTruncateGitHubBodyPreservesMarkers(t *testing.T) {
	pub := "<!-- elyoraa-pub:0123456789abcdef0123 -->"
	verdict := "<!-- elyoraa-verdict -->"
	size := "<!-- elyoraa-size-v1 false 100 50 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef -->"
	body := strings.Repeat("x", maxOutboundBodyBytes) + "\n" + pub + "\n" + verdict + "\n" + size
	got := TruncateGitHubBody(body)
	if len(got) > maxOutboundBodyBytes {
		t.Fatalf("truncated body len=%d exceeds cap %d", len(got), maxOutboundBodyBytes)
	}
	for _, marker := range []string{pub, verdict, size} {
		if !strings.Contains(got, marker) {
			t.Fatalf("marker %q lost in truncation", marker)
		}
		if strings.Count(got, marker) != 1 {
			t.Fatalf("marker %q duplicated", marker)
		}
	}
	if !strings.Contains(got, "truncated to fit") {
		t.Fatal("missing truncation notice")
	}
	// Under-limit bodies must pass through byte-for-byte unchanged.
	small := "hello\n" + pub
	if TruncateGitHubBody(small) != small {
		t.Fatal("small body mutated")
	}
	// Multibyte characters must never be split mid-rune.
	multibyte := strings.Repeat("héllo", maxOutboundBodyBytes/5+1) + "\n" + pub
	got = TruncateGitHubBody(multibyte)
	if len(got) > maxOutboundBodyBytes || !strings.Contains(got, pub) {
		t.Fatalf("multibyte truncation: len=%d", len(got))
	}
	for _, r := range got {
		if r == 0xFFFD {
			t.Fatal("replacement rune indicates split UTF-8 sequence")
		}
	}
}

func TestSplitElyoraaMarkerLinesRequiresServerFormat(t *testing.T) {
	pub := "<!-- elyoraa-pub:0123456789abcdef0123 -->"
	content, markers := splitElyoraaMarkerLines("text\n<!-- elyoraa-not a server marker -->\n" + pub)
	if len(markers) != 1 || markers[0] != pub {
		t.Fatalf("malformed marker-shaped line classified as protocol: %v", markers)
	}
	if !strings.Contains(content, "elyoraa-not a server marker") {
		t.Fatal("ordinary marker-shaped content removed")
	}
}

func TestTruncateGitHubBodyIgnoresLongMarkerShapedContent(t *testing.T) {
	pub := "<!-- elyoraa-pub:0123456789abcdef0123 -->"
	longMarkerShapedLine := "<!-- elyoraa-" + strings.Repeat("z", maxOutboundBodyBytes) + " -->"
	body := strings.Repeat("x", maxOutboundBodyBytes-100) + "\n" + longMarkerShapedLine + "\n" + pub
	got := TruncateGitHubBody(body)
	if len(got) > maxOutboundBodyBytes {
		t.Fatalf("truncated body len=%d exceeds cap %d", len(got), maxOutboundBodyBytes)
	}
	if !strings.HasSuffix(strings.TrimSpace(got), pub) {
		t.Fatalf("long marker-shaped content evicted the publication marker: %.120q", got)
	}
}

func TestClassifyPublicationErrorSideWordBoundary(t *testing.T) {
	mkErr := func(msg string) error {
		return &go_github.ErrorResponse{Response: &http.Response{StatusCode: 422}, Message: msg}
	}
	for _, tc := range []struct {
		msg  string
		want string
	}{
		{"Validation Failed: consider using a different approach", PubErrMalformed},
		{"Validation Failed: value outside the allowed range", PubErrMalformed},
		{"Validation Failed: side is invalid", PubErrInvalidLocation},
		{"Validation Failed: start_line must be part of the same hunk", PubErrInvalidLocation},
	} {
		if got := ClassifyPublicationError(mkErr(tc.msg)); got != tc.want {
			t.Errorf("%q: got %s want %s", tc.msg, got, tc.want)
		}
	}
}

// Single-page history must not duplicate rounds: the round/finding index
// depends on each review appearing exactly once.
func TestPreviousReviewSinglePageDistinctRounds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			// No Link header — the entire history fits on page one.
			_, _ = fmt.Fprint(w, `[`+reviewJSON(1, "elyoraa[bot]", "CHANGES_REQUESTED", "first")+`,`+reviewJSON(2, "elyoraa[bot]", "CHANGES_REQUESTED", "second")+`]`)
		case "/repos/o/r/pulls/1/comments":
			_, _ = fmt.Fprint(w, `[{"id":11,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"billing.go","line":6,"body":"new"},
			{"id":10,"pull_request_review_id":1,"user":{"login":"elyoraa[bot]"},"path":"billing.go","line":5,"body":"old"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	prev, err := previousReview(t.Context(), testGoClient(t, server), "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %+v err %v", prev, err)
	}
	if len(prev.Rounds) != 2 || prev.Rounds[0].Head != "second" || prev.Rounds[1].Head != "first" {
		t.Fatalf("duplicated or misordered rounds: %+v", prev.Rounds)
	}
	if !prev.Rounds[0].Paths["billing.go"] || !prev.Rounds[1].Paths["billing.go"] {
		t.Fatalf("findings not attached to both rounds: %+v", prev.Rounds)
	}
}

// Redaction must run before truncation: a credential whose closing delimiter
// would be cut off is already replaced, so no fragment can leak.
func TestRedactBeforeTruncateOrdering(t *testing.T) {
	secret := `{"password":"sup3r-secret-value-12345"}`
	// Place the secret so truncation would cut inside its closing delimiter.
	padding := strings.Repeat("x", maxOutboundBodyBytes-len(secret)-30)
	body := padding + secret + strings.Repeat("y", 500)
	got := TruncateGitHubBody(redactSecrets(body))
	if strings.Contains(got, "sup3r-secret-value-12345") {
		t.Fatal("credential fragment survived outbound pipeline")
	}
	if len(got) > maxOutboundBodyBytes {
		t.Fatalf("outbound len=%d exceeds cap", len(got))
	}
}

// Skipped middle pages make "no bot verdict found" unproven: with nothing
// recoverable at all, previousReview must still report incomplete history
// rather than a clean nil slate.
func TestPreviousReviewGapEmptyHistoryFailsClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		switch page {
		case "1":
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=5>; rel="last"`)
			// Page one: humans only. The bot's CHANGES_REQUESTED lives on
			// page 2 — inside the skipped window.
			_, _ = fmt.Fprint(w, `[`+reviewJSON(10, "alice", "COMMENTED", "c")+`]`)
		case "5", "4", "3":
			_, _ = fmt.Fprint(w, `[`+reviewJSON(90, "alice", "COMMENTED", "c")+`]`)
		default:
			t.Errorf("unexpected review page %s", page)
		}
	}))
	defer server.Close()

	prev, err := previousReview(t.Context(), testGoClient(t, server), "o", "r", 1, "elyoraa", 0)
	if err != nil {
		t.Fatal(err)
	}
	if prev == nil {
		t.Fatal("unproven empty history returned as clean nil — gaps must fail closed")
	}
	if !prev.HistoryIncomplete {
		t.Fatalf("gap with empty scan not flagged incomplete: %+v", prev)
	}
}

// When the backward scan finds nothing newer and falls back to old page-one
// verdicts, those verdicts are a baseline, not proof of what followed: the
// result must carry HistoryIncomplete.
func TestPreviousReviewGapFallbackFlagsIncomplete(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		switch page {
		case "1":
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=5>; rel="last"`)
			_, _ = fmt.Fprint(w, `[`+reviewJSON(1, "elyoraa[bot]", "APPROVED", "opening")+`]`)
		case "5", "4", "3":
			// Human-only recent pages exhaust the scan; the bot rejection
			// on skipped page 2 stays invisible.
			_, _ = fmt.Fprint(w, `[`+reviewJSON(90, "alice", "COMMENTED", "c")+`]`)
		default:
			t.Errorf("unexpected review page %s", page)
		}
	}))
	defer server.Close()

	prev, err := previousReview(t.Context(), testGoClient(t, server), "o", "r", 1, "elyoraa", 0)
	if err != nil {
		t.Fatal(err)
	}
	if prev == nil || prev.CommitID != "opening" {
		t.Fatalf("page-one baseline lost: %+v", prev)
	}
	if !prev.HistoryIncomplete {
		t.Fatal("gap fallback not flagged incomplete — skipped pages could hide a rejection")
	}
}
