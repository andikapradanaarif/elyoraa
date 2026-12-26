package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

func testHandler(adminToken string) *Handler {
	cfg := &config.Config{
		AdminToken:  adminToken,
		MetricsPath: "/metrics",
	}
	return New(cfg, nil, metrics.New())
}

func TestRequireAdmin_UnconfiguredTokenIs404(t *testing.T) {
	h := testHandler("")
	mux := http.NewServeMux()
	h.Register(mux)

	for _, path := range []string{"/metrics", "/review-attempts", "/jobs", "/jobs/o/r/1/abc", "/jobs/retry/o/r/1/abc"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if path == "/jobs/retry/o/r/1/abc" {
			req = httptest.NewRequest(http.MethodPost, path, nil)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: got %d, want 404 (unconfigured admin token must hide the route)", path, rec.Code)
		}
	}
}

func TestRequireAdmin_TokenEnforcement(t *testing.T) {
	h := testHandler("s3cret-token")
	mux := http.NewServeMux()
	h.Register(mux)

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong", http.StatusUnauthorized},
		{"basic scheme", "Basic s3cret-token", http.StatusUnauthorized},
		{"bare token", "s3cret-token", http.StatusUnauthorized},
		{"correct", "Bearer s3cret-token", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("got %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 should set WWW-Authenticate")
			}
		})
	}
}

func signedWebhookRequest(t *testing.T, cfg *config.Config, eventType string, payload []byte) *http.Request {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(cfg.GitHubWebhookSecret))
	mac.Write(payload)
	req := httptest.NewRequest(http.MethodPost, "/webhook/gh", strings.NewReader(string(payload)))
	req.Header.Set("X-GitHub-Event", eventType)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return req
}

func TestWebhookPaused_DropsEvents(t *testing.T) {
	cfg := &config.Config{GitHubWebhookSecret: "secret", MetricsPath: "/metrics", WebhookMaxBytes: 1 << 20, Paused: true}
	h := New(cfg, testWebhookUsecase(t, cfg), metrics.New())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedWebhookRequest(t, cfg, "pull_request", []byte(`{"action":"opened"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("paused webhook should acknowledge with 200, got %d", rec.Code)
	}
}

func TestWebhookPing_StillWorksWhenPaused(t *testing.T) {
	cfg := &config.Config{GitHubWebhookSecret: "secret", MetricsPath: "/metrics", WebhookMaxBytes: 1 << 20, Paused: true}
	h := New(cfg, testWebhookUsecase(t, cfg), metrics.New())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedWebhookRequest(t, cfg, "ping", []byte(`{"zen":"keep it logically awesome"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("ping should be answered while paused, got %d", rec.Code)
	}
}

var errTestJobFilter = errors.New("failed")

func domainReviewForJobFilter(key, typ string) domain.Review {
	return domain.Review{JobKey: key, DeliveryID: key, Owner: "o", Repo: "r", PRNumber: 1, Type: typ}
}

func TestListJobsStatusFilterUsesFilteredListing(t *testing.T) {
	cfg := &config.Config{AdminToken: "admin", MetricsPath: "/metrics", GitHubWebhookSecret: "secret", WebhookMaxBytes: 1 << 20}
	q := queue.New(1, nil, nil, 4)
	uc := testWebhookUsecaseWithQueue(t, cfg, q)
	h := New(cfg, uc, metrics.New())
	ctx := t.Context()
	failed := domainReviewForJobFilter("failed-key", "review")
	q.Tracker().Enqueued(ctx, failed)
	q.Tracker().Failed(ctx, failed, 1, errTestJobFilter)
	completed := domainReviewForJobFilter("completed-key", "review")
	q.Tracker().Enqueued(ctx, completed)
	q.Tracker().Completed(ctx, completed, 1)

	req := httptest.NewRequest(http.MethodGet, "/jobs?status=failed", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec := httptest.NewRecorder()
	h.ListJobs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "failed-key") || strings.Contains(body, "completed-key") {
		t.Fatalf("status filter returned wrong rows: %s", body)
	}
}
