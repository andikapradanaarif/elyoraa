package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// CloneStatus is the console-visible state of one repository registration.
type CloneStatus struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	State  string `json:"state"` // "ready", "cloning", or "failed"
	Error  string `json:"error,omitempty"`
}

// ProjectRegistrar registers repositories by bare-cloning them into the
// workspace — the clone is the registry in disk mode. Clones run in the
// background because large repositories outlast any reasonable HTTP write
// timeout; progress is exposed through List.
type ProjectRegistrar struct {
	cache *cache.Cache
	gh    *github.Client

	mu      sync.Mutex
	pending map[string]*CloneStatus
}

// NewProjectRegistrar creates the registrar.
func NewProjectRegistrar(c *cache.Cache, gh *github.Client) *ProjectRegistrar {
	return &ProjectRegistrar{cache: c, gh: gh, pending: map[string]*CloneStatus{}}
}

// List merges the on-disk registry with in-flight clone states.
func (r *ProjectRegistrar) List(ctx context.Context) ([]CloneStatus, error) {
	cloned, err := r.cache.ListCloned()
	if err != nil {
		return nil, err
	}
	out := make([]CloneStatus, 0, len(cloned))
	seen := map[string]bool{}
	for _, c := range cloned {
		out = append(out, CloneStatus{Owner: c.Owner, Repo: c.Repo, State: "ready"})
		seen[c.Owner+"/"+c.Repo] = true
	}
	r.mu.Lock()
	for key, st := range r.pending {
		if !seen[key] {
			out = append(out, *st)
		}
	}
	r.mu.Unlock()
	return out, nil
}

// Register validates the slug, confirms the App is installed on the repo,
// and starts the background clone. Returns immediately — poll List for the
// outcome.
func (r *ProjectRegistrar) Register(ctx context.Context, owner, repo string) error {
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository — use owner/repo form")
	}
	key := owner + "/" + repo
	r.mu.Lock()
	if _, busy := r.pending[key]; busy {
		r.mu.Unlock()
		return errCloneInProgress
	}
	r.pending[key] = &CloneStatus{Owner: owner, Repo: repo, State: "cloning"}
	r.mu.Unlock()

	if r.cache.IsCloned(owner, repo) {
		r.finish(key, nil)
		return nil
	}

	// The installation lookup and token minting are quick API calls — do them
	// in the request path so obvious failures (app not installed) surface
	// synchronously, then clone in the background.
	instID, err := r.gh.FindInstallationID(ctx, owner, repo)
	if err != nil {
		r.finish(key, err)
		return err
	}
	token, err := r.gh.InstallationToken(ctx, instID)
	if err != nil {
		r.finish(key, err)
		return fmt.Errorf("installation token: %w", err)
	}

	go r.clone(key, owner, repo, token)
	return nil
}

func (r *ProjectRegistrar) clone(key, owner, repo, token string) {
	tokenFile, cleanup, err := r.cache.WriteTokenFile(token)
	if err != nil {
		r.finish(key, err)
		return
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	slog.Info("registration clone started", "repo", key)
	r.finish(key, r.cache.CloneBare(ctx, owner, repo, tokenFile))
}

func (r *ProjectRegistrar) finish(key string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.pending[key]
	if !ok {
		return
	}
	if err != nil {
		st.State = "failed"
		st.Error = err.Error()
		slog.Warn("registration clone failed", "repo", key, "error", err)
		return
	}
	// Success — drop the pending entry; the disk scan now reports it ready.
	delete(r.pending, key)
	slog.Info("registration clone completed", "repo", key)
}

// ClearFailed drops failed entries so they stop cluttering the list and a
// retry becomes possible.
func (r *ProjectRegistrar) ClearFailed(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.pending[key]; ok && st.State == "failed" {
		delete(r.pending, key)
	}
}

// Remove unregisters a repository by deleting its bare clone.
func (r *ProjectRegistrar) Remove(owner, repo string) error {
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository slug")
	}
	return r.cache.RemoveClone(owner, repo)
}
