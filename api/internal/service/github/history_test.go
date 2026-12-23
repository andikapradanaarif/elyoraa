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
        {"id":11,"pull_request_review_id":2,"user":{"login":"elyoraa[bot]"},"path":"b","line":6,"body":"new"},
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
