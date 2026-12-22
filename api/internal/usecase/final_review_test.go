package usecase

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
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
		pubMarker     = "<!-- elyoraa-pub:m1 -->"
	)
	validated := validatedReview{
		output:  &domain.Output{},
		state:   "COMMENT",
		outcome: "commented",
		target:  *j,
	}

	summary := "analysis quotes -----BEGIN RSA PRIVATE KEY-----\n" + pemMaterial + "\n\n" + verdictMarker + "\n\n" + sizeMarker
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, summary, "", "", pubMarker, ""); err != nil {
		t.Fatalf("normal publication failed: %v", err)
	}
	mu.Lock()
	if len(requests) != 1 {
		t.Fatalf("normal publication posts = %d, want 1", len(requests))
	}
	body := requests[0].Body
	mu.Unlock()
	if !strings.Contains(body, verdictMarker) || !strings.Contains(body, pubMarker) {
		t.Fatalf("trusted markers did not survive redaction: %q", body)
	}
	if strings.Contains(body, pemMaterial) {
		t.Fatalf("private-key material survived redaction: %q", body)
	}
	verdictAt, sizeAt, pubAt := strings.Index(body, verdictMarker), strings.Index(body, sizeMarker), strings.Index(body, pubMarker)
	if verdictAt < 0 || sizeAt < 0 || pubAt < 0 || verdictAt >= sizeAt || sizeAt >= pubAt {
		t.Fatalf("trusted marker order changed: verdict=%d size=%d publication=%d body=%q", verdictAt, sizeAt, pubAt, body)
	}

	mu.Lock()
	requests = nil
	failFirst = true
	mu.Unlock()
	validated.locations.Inline = []domain.Comment{{
		Path: "a.go", Line: 1, Severity: "high", RootCause: "bug", Baseline: "new behavior", Verification: "exercise the path",
		Body: "bad -----BEGIN RSA PRIVATE KEY-----\n" + pemMaterial,
	}}
	if _, err := r.publishValidatedReview(t.Context(), j, pr, validated, "ordinary summary\n\n"+verdictMarker, "", "", pubMarker, ""); err != nil {
		t.Fatalf("summary fallback publication failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("summary fallback posts = %d, want 2", len(requests))
	}
	fallback := requests[1].Body
	if !strings.Contains(fallback, verdictMarker) || !strings.Contains(fallback, pubMarker) {
		t.Fatalf("trusted markers did not survive summary fallback redaction: %q", fallback)
	}
	if strings.Contains(fallback, pemMaterial) {
		t.Fatalf("private-key material survived summary fallback redaction: %q", fallback)
	}
}
