package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
