package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
)

func TestAttemptsEndpoint(t *testing.T) {
	q := queue.New(1, nil, nil, 2)
	cfg := &config.Config{AdminToken: "test", MetricsPath: "/metrics"}
	m := metrics.New()
	u := usecase.NewWebhookUsecase(cfg, nil, nil, q, nil, nil, m)
	h := New(cfg, u, m)
	mux := http.NewServeMux()
	h.Register(mux)
	for _, a := range []queue.ReviewAttempt{{Repo: "o/r", Number: 280, Outcome: "timeout"}, {Repo: "other/r", Number: 280, Outcome: "approved"}} {
		if err := q.Journal().Record(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query, token string
		want         int
	}{{"", "", 401}, {"?pr=280", "test", 400}, {"?repo=o/r&pr=280", "test", 200}} {
		req := httptest.NewRequest("GET", "/review-attempts"+tc.query, nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatal(w.Code, w.Body)
		}
		if w.Code == 200 && (!strings.Contains(w.Body.String(), `"timeouts":1`) || strings.Contains(w.Body.String(), "other/r")) {
			t.Fatal(w.Body)
		}
	}
}
