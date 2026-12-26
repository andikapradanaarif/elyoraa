package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gh "github.com/google/go-github/v88/github"
)

func TestReviewHistoryNewestFirst(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=2>; rel="last"`)
				fmt.Fprint(w, `[{"id":1,"commit_id":"initial","body":"baseline","state":"CHANGES_REQUESTED","user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`)
				return
			}
			fmt.Fprint(w, `[{"id":2,"commit_id":"latest","state":"CHANGES_REQUESTED","user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-02T00:00:00Z"},
        {"id":3,"state":"APPROVED","user":{"login":"other-elyoraa[bot]"},"submitted_at":"2026-01-03T00:00:00Z"}]`)
		case "/repos/o/r/pulls/1/comments":
			if r.URL.Query().Get("direction") != "desc" {
				t.Error("oldest first")
			}
			fmt.Fprint(w, `[{"id":12,"in_reply_to_id":11,"user":{"login":"alice"},"body":"reply"},
        {"id":11,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"b","line":6,"side":"LEFT","body":"new"},
        {"id":10,"pull_request_review_id":1,"user":{"login":"elyoraa[bot]"},"path":"a","original_line":5,"body":"old"}]`)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}

	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil || prev.FirstHead != "initial" || prev.FirstBody != "baseline" || prev.CommitID != "latest" || len(prev.Findings) != 1 || len(prev.Findings[0].Replies) != 1 || len(prev.Older) != 1 || !prev.Older[0].Historical || prev.Older[0].Line != 5 {
		t.Fatalf("history %+v error %v", prev, err)
	}
	if prev.Findings[0].Side != "LEFT" {
		t.Fatalf("inline finding side not preserved: %+v", prev.Findings[0])
	}
	if len(prev.Rounds) != 2 || prev.Rounds[0].Head != "latest" || !prev.Rounds[0].Paths["b"] || prev.Rounds[0].Paths["a"] || !prev.Rounds[1].Paths["a"] {
		t.Fatalf("wrong revision paths: %+v", prev.Rounds)
	}
}

func TestReviewHistoryGapPreservesBaselineOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/repos/o/r/pulls/1/reviews" {
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		switch page {
		case "1":
			w.Header().Set("Link", `<https://api.github.com/reviews?page=2>; rel="next", <https://api.github.com/reviews?page=5>; rel="last"`)
			fmt.Fprint(w, `[{"id":1,"commit_id":"opening","state":"CHANGES_REQUESTED","user":{"login":"elyoraa[bot]"}}]`)
		case "5":
			fmt.Fprint(w, `[{"id":5,"commit_id":"latest","state":"APPROVED","user":{"login":"elyoraa[bot]"}}]`)
		case "4", "3":
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected review page %s", page)
		}
	}))
	defer server.Close()
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil || prev.FirstHead != "opening" || len(prev.Rounds) != 1 || prev.Rounds[0].Head != "latest" {
		t.Fatalf("history %+v error %v", prev, err)
	}
}

func TestDismissedFindingAndNeutralVerdict(t *testing.T) {
	for _, tc := range []struct {
		association string
		neutral     bool
		want        int
	}{{"MEMBER", false, 0}, {"NONE", false, 1}, {"NONE", true, 0}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/o/r/pulls/1/reviews" {
				latest := ""
				if tc.neutral {
					latest = `,{"id":3,"state":"COMMENTED","body":"<!-- elyoraa-verdict -->","user":{"login":"bot[bot]"}}`
				}
				fmt.Fprintf(w, `[{"id":2,"state":"CHANGES_REQUESTED","user":{"login":"bot[bot]"}}%s]`, latest)
				return
			}
			fmt.Fprintf(w, `[{"id":5,"in_reply_to_id":4,"author_association":%q,"body":"@bot /dismiss"},{"id":4,"pull_request_review_id":2,"path":"a","body":"test","user":{"login":"bot[bot]"}}]`, tc.association)
		}))
		client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
		if err != nil {
			t.Fatal(err)
		}
		prev, err := previousReview(t.Context(), client, "o", "r", 1, "bot", 30)
		server.Close()
		if err != nil || prev == nil || len(prev.Findings) != tc.want || tc.neutral && prev.State != "COMMENTED" {
			t.Errorf("%+v history %+v %v", tc, prev, err)
		}
	}
}

func TestSummaryBodyFindingsTracked(t *testing.T) {
	// A 422-fallback publication carries every finding in the review body —
	// no inline comments exist. The next re-review must still re-verify
	// those findings instead of losing track of its own blockers.
	summaryBody := "Review notes.\n\n### Additional verified findings (outside inline diff context)\n\n**HIGH** — unchecked write\n\nFile: `store.go` (reported line 42; not inline-anchored)\n\nThe write fails silently.\n\n**MEDIUM** — missing timeout\n\nFile: `client.go`\n\nNo timeout on the call.\n\n### Suggested follow-up issues (out of scope for this PR)\n\n- **t** — d\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"older","state":"CHANGES_REQUESTED","body":%q,"user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-01T00:00:00Z"},{"id":2,"commit_id":"latest","state":"CHANGES_REQUESTED","body":%q,"user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-02T00:00:00Z"}]`, summaryBody, summaryBody)
		case "/repos/o/r/pulls/1/comments":
			// One genuine inline finding on the latest review plus noise.
			_, _ = fmt.Fprint(w, `[{"id":11,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"inline.go","line":9,"body":"**HIGH**: inline finding body"}]`)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	// Latest round: 1 inline + 2 body findings.
	if len(prev.Findings) != 3 {
		t.Fatalf("latest findings: %+v", prev.Findings)
	}
	paths := map[string]int{}
	for _, f := range prev.Findings {
		paths[f.Path]++
	}
	if paths["inline.go"] != 1 || paths["store.go"] != 1 || paths["client.go"] != 1 {
		t.Fatalf("missing summary findings: %+v", prev.Findings)
	}
	for _, f := range prev.Findings {
		if f.Path == "store.go" {
			if f.Line != 42 {
				t.Fatalf("reported line lost: %+v", f)
			}
			if f.Body == "" || f.Historical {
				t.Fatalf("bad latest body finding: %+v", f)
			}
		}
	}
	// Older round: the same body findings tracked as historical.
	if len(prev.Older) != 2 {
		t.Fatalf("older findings: %+v", prev.Older)
	}
	for _, f := range prev.Older {
		if !f.Historical {
			t.Fatalf("older finding not historical: %+v", f)
		}
	}
	// Round paths include the body-only files.
	if !prev.Rounds[0].Paths["store.go"] || !prev.Rounds[0].Paths["inline.go"] {
		t.Fatalf("round paths missing summary files: %+v", prev.Rounds)
	}
}

func TestSummaryFindingsParser(t *testing.T) {
	body := "prose\n\n### Additional verified findings (outside inline diff context)\n\n**HIGH** — title one\n\nFile: `a.go` (reported line 7; not inline-anchored)\n\nbody one\n\n**LOW** — title two\n\nFile: `b.go`\n\nbody two\n\n<!-- elyoraa-verdict -->\n"
	fs := ParseSummaryFindings(body)
	if len(fs) != 2 {
		t.Fatalf("parsed %d findings: %+v", len(fs), fs)
	}
	if fs[0].Path != "a.go" || fs[0].Line != 7 || fs[1].Path != "b.go" || fs[1].Line != 0 {
		t.Fatalf("bad parse: %+v", fs)
	}
	if fs[0].Body == "" || !strings.HasPrefix(fs[0].Body, "**HIGH**: ") {
		t.Fatalf("severity prefix missing: %q", fs[0].Body)
	}
	// No section, no findings.
	if len(ParseSummaryFindings("just a review")) != 0 {
		t.Fatal("phantom findings")
	}
	// A truncated final finding (no body) drops out rather than fabricating.
	truncated := "\n### Additional verified findings\n\n**HIGH** — t\n\nFile: `x.go`\n\n"
	if len(ParseSummaryFindings(truncated)) != 0 {
		t.Fatal("bodiless finding parsed")
	}
}

func TestSummaryFindingsSubheadingDoesNotHide(t *testing.T) {
	// A finding body containing its own "###" heading or HTML comment must
	// not terminate the section: every finding after it used to vanish.
	body := "prose\n\n### Additional verified findings (outside inline diff context)\n\n" +
		"**HIGH** — first\n\nFile: `a.go` (reported line 3; not inline-anchored)\n\n" +
		"body one\n\n### Subheading inside the finding\n\nmore detail <!-- a note --> here\n\n" +
		"**HIGH** — second\n\nFile: `b.go`\n\nbody two\n\n<!-- elyoraa-pub:abc -->\n"
	fs := ParseSummaryFindings(body)
	if len(fs) != 2 {
		t.Fatalf("subheading hid findings: parsed %d: %+v", len(fs), fs)
	}
	if fs[1].Path != "b.go" {
		t.Fatalf("second blocker lost: %+v", fs)
	}
	if !strings.Contains(fs[0].Body, "Subheading inside the finding") {
		t.Fatalf("first finding body truncated early: %q", fs[0].Body)
	}
	// The hidden elyoraa markers still terminate the section.
	if strings.Contains(fs[1].Body, "elyoraa-pub") {
		t.Fatal("publication marker leaked into finding body")
	}
}

func TestOlderOverflowDoesNotPoisonHistory(t *testing.T) {
	// 32 older-round inline comments overflow the optional Older cap while
	// the latest round's 2 open findings fit cleanly — the history is
	// complete for everything that matters.
	var older strings.Builder
	for i := 0; i < 32; i++ {
		fmt.Fprintf(&older, `{"id":%d,"pull_request_review_id":1,"user":{"login":"elyoraa[bot]"},"path":"old%d.go","line":1,"body":"**HIGH**: old finding %d"},`, i+100, i, i)
	}
	comments := `[` + strings.TrimRight(older.String(), ",") + `,{"id":1,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"cur1.go","line":5,"body":"**HIGH**: current one"},{"id":2,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"cur2.go","line":9,"body":"**HIGH**: current two"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			_, _ = fmt.Fprint(w, `[{"id":1,"commit_id":"h1","state":"CHANGES_REQUESTED","body":"round one","user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-01T00:00:00Z"},{"id":2,"commit_id":"h2","state":"CHANGES_REQUESTED","body":"round two","user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-02T00:00:00Z"}]`)
		case "/repos/o/r/pulls/1/comments":
			_, _ = fmt.Fprint(w, comments)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if len(prev.Findings) != 2 {
		t.Fatalf("current findings lost: %+v", prev.Findings)
	}
	if prev.HistoryIncomplete {
		t.Fatal("older-round overflow poisoned completeness")
	}
}

// summaryFindingsSection renders one body-section finding exactly as the
// publisher does, so parsing round-trips through GitHub's own storage.
func summaryFindingsSection(sev, file string, line int, body string) string {
	return fmt.Sprintf("\n\n### Additional verified findings (outside inline diff context)\n\n**%s** — blocker\n\nFile: `%s` (reported line %d; not inline-anchored)\n\n%s\n", sev, file, line, body)
}

func historyClient(t *testing.T, reviews string, comments string) *gh.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			_, _ = fmt.Fprint(w, reviews)
		case "/repos/o/r/pulls/1/comments":
			_, _ = fmt.Fprint(w, comments)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func histReviewJSON(id int, commit, state, body, date string) string {
	return fmt.Sprintf(`{"id":%d,"commit_id":%q,"state":%q,"body":%q,"user":{"login":"elyoraa[bot]"},"submitted_at":%q}`, id, commit, state, body, date)
}

// Round 2 admitted incomplete history while publishing new blocker B. The
// walkback must promote round 1's blocker A out of GitHub's stored summary
// section — round 3 verifies both.
func TestIncompleteRoundWalkbackRecoversBothBlockers(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one"+summaryFindingsSection("HIGH", "a.go", 1, "blocker A body"), "2026-01-01T00:00:00Z")
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two"+summaryFindingsSection("HIGH", "b.go", 1, "blocker B body")+"\n"+HistoryIncompleteMarker, "2026-01-02T00:00:00Z")
	client := historyClient(t, `[`+round1+`,`+round2+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	paths := map[string]bool{}
	for _, f := range prev.Findings {
		paths[f.Path] = true
	}
	if !paths["a.go"] || !paths["b.go"] {
		t.Fatalf("walkback lost a blocker: %+v", prev.Findings)
	}
	if prev.HistoryIncomplete {
		t.Fatal("complete baseline reached — flag must not be set")
	}
}

// Two consecutive incomplete rounds: the walk crosses both and recovers
// round 1's complete baseline — A, B, and C are all open.
func TestIncompleteHistoryWalksBackAcrossRounds(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one"+summaryFindingsSection("HIGH", "a.go", 10, "blocker A body"), "2026-01-01T00:00:00Z")
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two"+summaryFindingsSection("HIGH", "b.go", 20, "blocker B body")+"\n"+HistoryIncompleteMarker, "2026-01-02T00:00:00Z")
	round3 := histReviewJSON(3, "h3", "CHANGES_REQUESTED", "round three"+summaryFindingsSection("HIGH", "c.go", 30, "blocker C body")+"\n"+HistoryIncompleteMarker, "2026-01-03T00:00:00Z")
	client := historyClient(t, `[`+round1+`,`+round2+`,`+round3+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	paths := map[string]bool{}
	for _, f := range prev.Findings {
		paths[f.Path] = true
	}
	if !paths["a.go"] || !paths["b.go"] || !paths["c.go"] {
		t.Fatalf("walkback lost findings: %+v", prev.Findings)
	}
	if prev.HistoryIncomplete {
		t.Fatal("complete baseline reached — flag must not be set")
	}
}

// A single round that hit a transient failure reading its own (nonexistent)
// history: the complete PR history is visible and there IS no earlier
// rejection — nothing is missing, approval stays possible.
func TestIncompleteHistorySingleRoundIsNotStuck(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one"+summaryFindingsSection("HIGH", "a.go", 10, "blocker A body")+"\n"+HistoryIncompleteMarker, "2026-01-01T00:00:00Z")
	client := historyClient(t, `[`+round1+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if prev.HistoryIncomplete {
		t.Fatal("single transient round poisoned approval permanently")
	}
}

// The preceding rejection exists but nothing readable survived from it —
// no summary section, no inline comments, no dismissals. The open set is
// genuinely unknowable and must fail closed.
func TestIncompleteHistoryUnrecoverableFailsClosed(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one, legacy format with no findings section", "2026-01-01T00:00:00Z")
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two"+summaryFindingsSection("HIGH", "b.go", 20, "blocker B body")+"\n"+HistoryIncompleteMarker, "2026-01-02T00:00:00Z")
	client := historyClient(t, `[`+round1+`,`+round2+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if !prev.HistoryIncomplete {
		t.Fatal("unreadable preceding rejection must fail closed")
	}
}

// A formal clean verdict between the rejections is a complete baseline:
// nothing before it can still be open, so the walk stops there.
func TestVerdictBaselineStopsWalkback(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one"+summaryFindingsSection("HIGH", "a.go", 10, "ancient blocker"), "2026-01-01T00:00:00Z")
	verdict := histReviewJSON(2, "h2", "COMMENTED", "clean\n\n<!-- elyoraa-verdict -->", "2026-01-02T00:00:00Z")
	round3 := histReviewJSON(3, "h3", "CHANGES_REQUESTED", "round three"+summaryFindingsSection("HIGH", "c.go", 30, "blocker C body")+"\n"+HistoryIncompleteMarker, "2026-01-03T00:00:00Z")
	client := historyClient(t, `[`+round1+`,`+verdict+`,`+round3+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	for _, f := range prev.Findings {
		if f.Path == "a.go" {
			t.Fatal("verdict baseline crossed — ancient blocker resurfaced")
		}
	}
	if prev.HistoryIncomplete {
		t.Fatal("verdict baseline is complete — flag must not be set")
	}
}

// The c850ad3 regression: a real finding longer than the carry-over cap
// must keep its exact identity. With GitHub's storage as the only source
// of truth there is no truncation anywhere — a >400-byte inline finding
// dismissed by a collaborator stays dismissed across an incomplete round
// and never reappears or duplicates.
func TestLongFindingDismissalSurvivesIncompleteRound(t *testing.T) {
	longBody := "**HIGH**: " + strings.Repeat("detailed root-cause analysis ", 16) // ~470 bytes
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one", "2026-01-01T00:00:00Z")
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two"+summaryFindingsSection("HIGH", "b.go", 20, "blocker B body")+"\n"+HistoryIncompleteMarker, "2026-01-02T00:00:00Z")
	comments := fmt.Sprintf(`[{"id":101,"pull_request_review_id":1,"user":{"login":"elyoraa[bot]"},"path":"a.go","line":10,"body":%q},{"id":102,"in_reply_to_id":101,"user":{"login":"human"},"author_association":"COLLABORATOR","body":"@elyoraa /dismiss not exploitable"}]`, longBody)
	client := historyClient(t, `[`+round1+`,`+round2+`]`, comments)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	for _, f := range prev.Findings {
		if f.CommentID == 101 || strings.Contains(f.Body, "detailed root-cause") {
			t.Fatalf("dismissed long finding resurfaced: %+v", f)
		}
	}
	if len(prev.Dismissed) != 1 || prev.Dismissed[0].CommentID != 101 {
		t.Fatalf("dismissal not tracked: %+v", prev.Dismissed)
	}
	if len(prev.Dismissed[0].Body) < 400 {
		t.Fatalf("dismissed body truncated: %d bytes", len(prev.Dismissed[0].Body))
	}
	if prev.HistoryIncomplete {
		t.Fatal("dismissal entries prove readability — flag must not be set")
	}
	// Round 2's own blocker is still open — the walkback does not confuse
	// "nothing readable" with "everything dismissed".
	found := false
	for _, f := range prev.Findings {
		if f.Path == "b.go" {
			found = true
		}
	}
	if !found {
		t.Fatalf("active blocker lost: %+v", prev.Findings)
	}
}

// Round 2 rediscovered round 1's exact blocker while admitting incomplete
// history. Promotion dedupes the repeat — convergence is not data loss.
func TestDuplicateRediscoveryRecovers(t *testing.T) {
	round1 := histReviewJSON(1, "h1", "CHANGES_REQUESTED", "round one"+summaryFindingsSection("HIGH", "a.go", 10, "blocker A body"), "2026-01-01T00:00:00Z")
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two"+summaryFindingsSection("HIGH", "a.go", 10, "blocker A body")+"\n"+HistoryIncompleteMarker, "2026-01-02T00:00:00Z")
	client := historyClient(t, `[`+round1+`,`+round2+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if prev.HistoryIncomplete {
		t.Fatal("duplicate rediscovery must recover cleanly")
	}
	if len(prev.Findings) != 1 {
		t.Fatalf("duplicate merged twice: %+v", prev.Findings)
	}
}

// Exceeding the active-findings cap is genuine data loss and must fail
// closed — but optional older-round context overflowing never is.
func TestActiveFindingsCapFailsClosed(t *testing.T) {
	var inline strings.Builder
	for i := 0; i < 31; i++ {
		fmt.Fprintf(&inline, `{"id":%d,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"f%02d.go","line":1,"body":"**HIGH**: finding %d"},`, i+1, i, i)
	}
	comments := `[` + strings.TrimRight(inline.String(), ",") + `]`
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", "round two", "2026-01-02T00:00:00Z")
	client := historyClient(t, `[`+round2+`]`, comments)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if !prev.HistoryIncomplete {
		t.Fatal("capped active findings did not fail closed")
	}
}

// A round whose verified findings overflowed the body cap published only a
// prefix — the omitted ones exist nowhere, so no walkback can recover them.
// Even fully readable findings plus a complete older baseline cannot lift
// the poison: history is unconditionally incomplete.
func TestFindingsOmittedPoisonsHistoryUnconditionally(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/1/reviews":
			// Round 1 (only round): both blockers verified, A published in
			// the summary section, B omitted by the body cap.
			body := "review body\n\n### Additional verified findings (outside inline diff context)\n\n**HIGH** — blocker A\n\nFile: `a.go` (reported line 3; not inline-anchored)\n\nA details\n" +
				"\n_1 additional verified finding(s) omitted due to GitHub's comment size limit._\n\n" + FindingsOmittedMarker
			_, _ = fmt.Fprintf(w, `[{"id":1,"commit_id":"head","body":%q,"state":"CHANGES_REQUESTED","user":{"login":"elyoraa[bot]"},"submitted_at":"2026-01-01T00:00:00Z"}]`, body)
		case "/repos/o/r/pulls/1/comments":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := gh.NewClient(gh.WithHTTPClient(server.Client()), gh.WithURLs(gh.Ptr(server.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}

	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 30)
	if err != nil {
		t.Fatal(err)
	}
	if prev == nil || len(prev.Findings) == 0 {
		t.Fatalf("published finding A not recovered: %+v", prev)
	}
	if !prev.HistoryIncomplete {
		t.Fatal("omitted findings did not poison history — approval could pass over never-published blockers")
	}
}

// Walkback must not mistake a truncated older-round extraction for a complete
// baseline. The duplicate A keeps the active-findings cap out of the fixture,
// so HistoryIncomplete is attributable specifically to dropped older entries.
func TestWalkbackOlderTruncationFailsClosed(t *testing.T) {
	finding := func(file string, line int, body string) string {
		return fmt.Sprintf("**HIGH** — blocker %s\n\nFile: `%s` (reported line %d; not inline-anchored)\n\n%s\n", file, file, line, body)
	}
	sectionA := "\n\n### Additional verified findings (outside inline diff context)\n\n" + finding("a.go", 10, "A body")
	round2Body := "round two" + sectionA + "\n" + finding("b.go", 20, "B body") + "\n" + finding("c.go", 30, "C body")
	round3Body := "round three" + sectionA + "\n" + HistoryIncompleteMarker
	round2 := histReviewJSON(2, "h2", "CHANGES_REQUESTED", round2Body, "2026-01-02T00:00:00Z")
	round3 := histReviewJSON(3, "h3", "CHANGES_REQUESTED", round3Body, "2026-01-03T00:00:00Z")
	client := historyClient(t, `[`+round2+`,`+round3+`]`, `[]`)
	prev, err := previousReview(t.Context(), client, "o", "r", 1, "elyoraa", 2)
	if err != nil || prev == nil {
		t.Fatalf("history %v", err)
	}
	if len(prev.Findings) != 2 {
		t.Fatalf("fixture no longer isolates older truncation from the active cap: %+v", prev.Findings)
	}
	if !prev.HistoryIncomplete {
		t.Fatal("older findings dropped by the bounded window did not fail closed")
	}
}
