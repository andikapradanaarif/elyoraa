package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
)

func testWebhookUsecase(t *testing.T, cfg *config.Config) *usecase.WebhookUsecase {
	t.Helper()
	return testWebhookUsecaseWithQueue(t, cfg, queue.New(1, nil, nil, 2))
}

func testWebhookUsecaseWithQueue(t *testing.T, cfg *config.Config, q *queue.Queue) *usecase.WebhookUsecase {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyfile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyfile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	gh, err := github.NewClient(1, keyfile)
	if err != nil {
		t.Fatal(err)
	}
	return usecase.NewWebhookUsecase(cfg, gh, dedup.New(), q, repository.NewWebhookStore(nil), nil, metrics.New())
}

// Unsupported GitHub event types must be acknowledged with 200 so GitHub does
// not retry deliveries the bot can never use.
func TestWebhookUnsupportedEventReturns200Ignored(t *testing.T) {
	cfg := &config.Config{GitHubWebhookSecret: "secret", MetricsPath: "/metrics", WebhookMaxBytes: 1 << 20}
	h := New(cfg, testWebhookUsecase(t, cfg), metrics.New())

	payload := []byte(`{"action":"created","repository":{"full_name":"o/r"}}`)
	mac := hmac.New(sha256.New, []byte(cfg.GitHubWebhookSecret))
	mac.Write(payload)

	req := httptest.NewRequest(http.MethodPost, "/webhook/gh", strings.NewReader(string(payload)))
	req.Header.Set("X-GitHub-Event", "label")
	req.Header.Set("X-GitHub-Delivery", "delivery-1")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unsupported event got %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"ignored"`) {
		t.Fatalf("missing ignored status body: %q", rec.Body.String())
	}
}
