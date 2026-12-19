package handler

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
)

func TestConcurrentHealthProbes(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, ".elyoraa-write-test")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	h := New(&config.Config{CrushBin: "git", GitHubAppPrivateKeyPath: sentinel, WorkspaceBase: dir, CrushConfigDir: dir}, nil, nil)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			h.Health(w, httptest.NewRequest("GET", "/health", nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), dir) || strings.Contains(w.Body.String(), "message") {
				t.Errorf("unsafe health %d %s", w.Code, w.Body.String())
			}
		}()
	}
	wg.Wait()
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatal("sentinel changed")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatal("probe files leaked")
	}
}
