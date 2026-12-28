package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
)

func projectTestGitHubClient(t *testing.T, baseURL string) *github.Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyfile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyfile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := github.NewEnterpriseClient(1, keyfile, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func waitForProjectState(t *testing.T, registrar *usecase.ProjectRegistrar, owner, repo, state string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		projects, err := registrar.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		items, ok := projects.([]usecase.CloneStatus)
		if !ok {
			t.Fatalf("disk registry list type = %T", projects)
		}
		for _, project := range items {
			if project.Owner == owner && project.Repo == repo && project.State == state {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s/%s did not reach state %q", owner, repo, state)
}

func projectDeleteRequest(owner, repo string) (*http.Request, *httptest.ResponseRecorder) {
	req := httptest.NewRequest("DELETE", "/admin/api/projects/"+owner+"/"+repo, nil)
	req.SetPathValue("owner", owner)
	req.SetPathValue("repo", repo)
	return req, httptest.NewRecorder()
}

func TestRemoveProjectClearsFailedClone(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	gh := projectTestGitHubClient(t, srv.URL)
	registrar := usecase.NewProjectRegistrar(context.Background(), cache.New(t.TempDir(), "", t.TempDir(), ""), gh)
	a := NewAdmin(nil, registrar, nil, false)

	if err := registrar.Register(context.Background(), "o", "r", ""); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitForProjectState(t, registrar, "o", "r", "failed")

	req, rec := projectDeleteRequest("o", "r")
	a.removeProject(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("failed-project delete status = %d body=%s", rec.Code, rec.Body.String())
	}
	projects, err := registrar.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	items, ok := projects.([]usecase.CloneStatus)
	if !ok {
		t.Fatalf("disk registry list type = %T", projects)
	}
	for _, project := range items {
		if project.Owner == "o" && project.Repo == "r" {
			t.Fatalf("failed project still listed after delete: %+v", project)
		}
	}
}

func TestRemoveProjectRejectsExplicitRegistry(t *testing.T) {
	registrar := usecase.NewProjectRegistrar(context.Background(), cache.New(t.TempDir(), "", t.TempDir(), ""), nil)
	a := NewAdmin(nil, registrar, nil, true)
	req, rec := projectDeleteRequest("o", "r")
	a.removeProject(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("explicit-registry delete status = %d, want 409", rec.Code)
	}
}

func TestRemoveProjectStillRejectsMissingClone(t *testing.T) {
	registrar := usecase.NewProjectRegistrar(context.Background(), cache.New(t.TempDir(), "", t.TempDir(), ""), nil)
	a := NewAdmin(nil, registrar, nil, false)
	req, rec := projectDeleteRequest("o", "missing")
	a.removeProject(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing-project delete status = %d, want 400", rec.Code)
	}
}
