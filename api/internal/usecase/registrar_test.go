package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
)

func TestRegistrarFailedCloneCanRetry(t *testing.T) {
	base := t.TempDir()
	c := cache.New(base, "", t.TempDir(), "")
	r := NewProjectRegistrar(context.Background(), c, nil)
	key := "o/r"
	r.pending[key] = &CloneStatus{Owner: "o", Repo: "r", State: "failed", Error: "boom"}

	// Once the clone exists, a retry must not be rejected as still in progress.
	if err := os.MkdirAll(filepath.Join(base, "o", "r.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(context.Background(), "o", "r", ""); err != nil {
		t.Fatalf("failed registration retry rejected: %v", err)
	}
	if _, exists := r.pending[key]; exists {
		t.Fatal("successful retry left a pending entry")
	}
}

func TestRegistrarRejectsActiveAndCapsConcurrentClones(t *testing.T) {
	c := cache.New(t.TempDir(), "", t.TempDir(), "")
	r := NewProjectRegistrar(context.Background(), c, nil)
	r.pending["o/r"] = &CloneStatus{Owner: "o", Repo: "r", State: "cloning"}
	if err := r.Register(context.Background(), "o", "r", ""); !errors.Is(err, ErrCloneInProgress) {
		t.Fatalf("active registration error = %v, want ErrCloneInProgress", err)
	}

	r.pending["o/r"] = &CloneStatus{Owner: "o", Repo: "r", State: "failed"}
	r.cloneSem <- struct{}{}
	r.cloneSem <- struct{}{}
	if err := r.Register(context.Background(), "o", "r", ""); !errors.Is(err, ErrTooManyConcurrentClones) {
		t.Fatalf("full clone semaphore error = %v, want ErrTooManyConcurrentClones", err)
	}
	<-r.cloneSem
	<-r.cloneSem
}

func TestRegistrarFailureStatusIsRedactedAndBounded(t *testing.T) {
	c := cache.New(t.TempDir(), "", t.TempDir(), "")
	r := NewProjectRegistrar(context.Background(), c, nil)
	key := "o/r"
	r.pending[key] = &CloneStatus{Owner: "o", Repo: "r", State: "cloning"}
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	r.finish(key, fmt.Errorf("clone failed with token %s at /var/lib/elyoraa/workspace/o/r.tmp and detail %s", secret, strings.Repeat("x", 500)))
	st := r.pending[key]
	if st.State != "failed" {
		t.Fatalf("state = %q", st.State)
	}
	if strings.Contains(st.Error, secret) {
		t.Fatalf("secret leaked in clone status: %q", st.Error)
	}
	if strings.Contains(st.Error, "/var/lib/elyoraa") {
		t.Fatalf("server path leaked in clone status: %q", st.Error)
	}
	if !strings.Contains(st.Error, "[path]") {
		t.Fatalf("server path was not replaced in clone status: %q", st.Error)
	}
	if len(st.Error) > 300 {
		t.Fatalf("clone status error is unbounded: %d bytes", len(st.Error))
	}
	if !r.ClearFailed(key) {
		t.Fatal("ClearFailed did not clear the failed entry")
	}
	if r.ClearFailed(key) {
		t.Fatal("ClearFailed reported success twice")
	}
}

func TestRegistrarCloneUsesServerLifetimeContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	r := NewProjectRegistrar(parent, cache.New(t.TempDir(), "", t.TempDir(), ""), nil)
	cancel()
	ctx, cancelClone := context.WithTimeout(r.ctx, time.Minute)
	defer cancelClone()
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("registrar parent context was not cancelled: %v", err)
	}
}
