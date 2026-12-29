package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// CloneStatus is the console-visible state of one repository registration in
// disk-registry mode. DB-backed projects return repository.Project instead.
type CloneStatus struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	State string `json:"state"` // "ready", "cloning", or "failed"
	Error string `json:"error,omitempty"`
}

// ProjectRegistrar registers repositories by bare-cloning them into the
// workspace. Without a ProjectStore the clone itself remains the registry;
// with one the Postgres projects table is authoritative and the bare clone is
// local execution state that can be recreated on demand. Clones run in the
// background because large repositories outlast any reasonable HTTP write
// timeout.
type ProjectRegistrar struct {
	cache *cache.Cache
	gh    *github.Client
	ctx   context.Context
	store *repository.ProjectStore

	mu           sync.Mutex
	pending      map[string]*CloneStatus
	activeClones map[string]bool
	cloneSem     chan struct{}
}

// NewProjectRegistrar creates the registrar. parent is the server lifetime
// context: shutdown cancels in-flight registration clones. An optional
// ProjectStore switches registration/policy state to Postgres; omitting it
// preserves the original disk-only behavior exactly.
func NewProjectRegistrar(parent context.Context, c *cache.Cache, gh *github.Client, stores ...*repository.ProjectStore) *ProjectRegistrar {
	if parent == nil {
		parent = context.Background()
	}
	var store *repository.ProjectStore
	if len(stores) > 0 {
		store = stores[0]
	}
	return &ProjectRegistrar{cache: c, gh: gh, ctx: parent, store: store, pending: map[string]*CloneStatus{}, activeClones: map[string]bool{}, cloneSem: make(chan struct{}, 2)}
}

// DBBacked reports whether the registrar uses the Postgres project registry.
func (r *ProjectRegistrar) DBBacked() bool {
	return r.store != nil
}

// List returns []repository.Project when DB-backed and []CloneStatus in
// disk-registry mode. The handler serializes either shape directly; the two
// console API shapes are intentionally different because disk mode has no
// policy or audit metadata to report.
func (r *ProjectRegistrar) List(ctx context.Context) (any, error) {
	if r.store != nil {
		return r.store.List(ctx)
	}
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

func normalizeProjectSlug(owner, repo string) (string, string) {
	return strings.ToLower(strings.TrimSpace(owner)), strings.ToLower(strings.TrimSpace(repo))
}

// Register validates the slug and starts a bounded background registration
// clone. Installation lookup and token minting run in that worker too, so a
// slow GitHub API cannot consume the console request's write timeout. A
// failed entry may be retried by registering the same repository again.
func (r *ProjectRegistrar) Register(ctx context.Context, owner, repo, addedBy string) error {
	if r.store != nil {
		owner, repo = normalizeProjectSlug(owner, repo)
	}
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("%w — use owner/repo form", ErrInvalidRepository)
	}
	if r.store != nil {
		return r.registerDB(ctx, owner, repo, addedBy)
	}
	return r.registerDisk(owner, repo)
}

func (r *ProjectRegistrar) registerDisk(owner, repo string) error {
	key := owner + "/" + repo
	r.mu.Lock()
	if st, busy := r.pending[key]; busy && st.State != "failed" {
		r.mu.Unlock()
		return ErrCloneInProgress
	}
	r.pending[key] = &CloneStatus{Owner: owner, Repo: repo, State: "cloning"}
	r.mu.Unlock()

	if r.cache.IsCloned(owner, repo) {
		r.finish(key, nil)
		return nil
	}

	select {
	case r.cloneSem <- struct{}{}:
	default:
		r.finish(key, ErrTooManyConcurrentClones)
		return ErrTooManyConcurrentClones
	}
	go func() {
		defer func() { <-r.cloneSem }()
		r.clone(key, owner, repo)
	}()
	return nil
}

func (r *ProjectRegistrar) slugCloneActive(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeClones[key]
}

func (r *ProjectRegistrar) beginSlugClone(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeClones[key] {
		return false
	}
	r.activeClones[key] = true
	return true
}

func (r *ProjectRegistrar) endSlugClone(key string) {
	r.mu.Lock()
	delete(r.activeClones, key)
	r.mu.Unlock()
}

func (r *ProjectRegistrar) registerDB(ctx context.Context, owner, repo, addedBy string) error {
	key := owner + "/" + repo
	if r.slugCloneActive(key) {
		return ErrCloneInProgress
	}
	proj, err := r.store.Get(ctx, owner, repo)
	switch {
	case err == nil && proj.CloneStatus == "cloning":
		return ErrCloneInProgress
	case err != nil && !errors.Is(err, repository.ErrProjectNotFound):
		return err
	}

	if r.cache.IsCloned(owner, repo) {
		branch := r.cache.DefaultBranch(ctx, owner, repo)
		_, err := r.store.Upsert(ctx, repository.Project{
			Owner:              owner,
			Repo:               repo,
			Enabled:            true,
			PRReviewEnabled:    true,
			IssueReviewEnabled: true,
			CloneStatus:        "ready",
			DefaultBranch:      branch,
			AddedBy:            addedBy,
		})
		return err
	}

	// Acquire the worker slot before writing 'cloning': a saturated semaphore
	// must never leave a DB row behind that looks like live clone progress.
	select {
	case r.cloneSem <- struct{}{}:
	default:
		return ErrTooManyConcurrentClones
	}
	if !r.beginSlugClone(key) {
		<-r.cloneSem
		return ErrCloneInProgress
	}
	if _, err := r.store.Upsert(ctx, repository.Project{
		Owner:              owner,
		Repo:               repo,
		Enabled:            true,
		PRReviewEnabled:    true,
		IssueReviewEnabled: true,
		CloneStatus:        "cloning",
		AddedBy:            addedBy,
	}); err != nil {
		r.endSlugClone(key)
		<-r.cloneSem
		return err
	}
	go func() {
		defer func() { <-r.cloneSem }()
		r.cloneDB(owner, repo)
	}()
	return nil
}

// RetryClone restarts clone acquisition for an existing DB project. It is
// deliberately conservative: an actively cloning row is never double-started.
func (r *ProjectRegistrar) RetryClone(ctx context.Context, owner, repo string) error {
	if r.store != nil {
		owner, repo = normalizeProjectSlug(owner, repo)
	}
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("%w", ErrInvalidRepository)
	}
	if r.store == nil {
		return fmt.Errorf("retry clone requires the database project registry")
	}
	key := owner + "/" + repo
	if r.slugCloneActive(key) {
		return ErrCloneInProgress
	}
	proj, err := r.store.Get(ctx, owner, repo)
	if err != nil {
		return err
	}
	if proj.CloneStatus == "cloning" {
		return ErrCloneInProgress
	}
	if r.cache.IsCloned(owner, repo) {
		branch := r.cache.DefaultBranch(ctx, owner, repo)
		return r.store.UpdateCloneState(ctx, owner, repo, "ready", "", branch, proj.InstallationID)
	}

	select {
	case r.cloneSem <- struct{}{}:
	default:
		return ErrTooManyConcurrentClones
	}
	if !r.beginSlugClone(key) {
		<-r.cloneSem
		return ErrCloneInProgress
	}
	if err := r.store.UpdateCloneState(ctx, owner, repo, "cloning", "", "", 0); err != nil {
		r.endSlugClone(key)
		<-r.cloneSem
		return err
	}
	go func() {
		defer func() { <-r.cloneSem }()
		r.cloneDB(owner, repo)
	}()
	return nil
}

// Get returns one DB-backed project after slug normalization.
func (r *ProjectRegistrar) Get(ctx context.Context, owner, repo string) (repository.Project, error) {
	if r.store == nil {
		return repository.Project{}, fmt.Errorf("project lookup requires the database project registry")
	}
	owner, repo = normalizeProjectSlug(owner, repo)
	if !cache.ValidRepoSlug(owner, repo) {
		return repository.Project{}, fmt.Errorf("%w", ErrInvalidRepository)
	}
	return r.store.Get(ctx, owner, repo)
}

// UpdatePolicy applies a partial project switchboard update.
func (r *ProjectRegistrar) UpdatePolicy(ctx context.Context, owner, repo string, patch repository.ProjectPatch) (repository.Project, error) {
	if r.store != nil {
		owner, repo = normalizeProjectSlug(owner, repo)
	}
	if !cache.ValidRepoSlug(owner, repo) {
		return repository.Project{}, fmt.Errorf("%w", ErrInvalidRepository)
	}
	if r.store == nil {
		return repository.Project{}, fmt.Errorf("project policy requires the database project registry")
	}
	return r.store.UpdatePolicy(ctx, owner, repo, patch)
}

func (r *ProjectRegistrar) clone(key, owner, repo string) {
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Minute)
	defer cancel()
	instID, err := r.findInstallation(ctx, owner, repo)
	if err != nil {
		r.finish(key, err)
		return
	}
	token, err := r.gh.InstallationToken(ctx, instID)
	if err != nil {
		r.finish(key, fmt.Errorf("installation token: %w", err))
		return
	}
	tokenFile, cleanup, err := r.cache.WriteTokenFile(token)
	if err != nil {
		r.finish(key, err)
		return
	}
	defer cleanup()
	slog.Info("registration clone started", "repo", key)
	r.finish(key, r.cache.CloneBare(ctx, owner, repo, tokenFile))
}

func (r *ProjectRegistrar) findInstallation(ctx context.Context, owner, repo string) (int64, error) {
	if r.gh == nil {
		return 0, fmt.Errorf("github client unavailable")
	}
	return r.gh.FindInstallationID(ctx, owner, repo)
}

func (r *ProjectRegistrar) cloneDB(owner, repo string) {
	key := owner + "/" + repo
	defer r.endSlugClone(key)
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Minute)
	defer cancel()

	instID, err := r.findInstallation(ctx, owner, repo)
	if err == nil {
		var token string
		token, err = r.gh.InstallationToken(ctx, instID)
		if err != nil {
			err = fmt.Errorf("installation token: %w", err)
		} else {
			var tokenFile string
			var cleanup func()
			tokenFile, cleanup, err = r.cache.WriteTokenFile(token)
			if err == nil {
				slog.Info("registration clone started", "repo", key)
				err = r.cache.CloneBare(ctx, owner, repo, tokenFile)
			}
			if cleanup != nil {
				defer cleanup()
			}
		}
	}

	branch := ""
	status := "ready"
	cloneErr := ""
	if err != nil {
		status = "failed"
		cloneErr = publicCloneError(err)
		slog.Warn("registration clone failed", "repo", key, "error", cloneErr)
	} else {
		branch = r.cache.DefaultBranch(ctx, owner, repo)
		slog.Info("registration clone completed", "repo", key)
	}
	stateCtx, stateCancel := context.WithTimeout(context.Background(), 15*time.Second)
	updateErr := r.store.UpdateCloneState(stateCtx, owner, repo, status, cloneErr, branch, instID)
	stateCancel()
	if updateErr != nil {
		slog.Error("failed to persist registration clone state", "repo", key, "error", updateErr)
	}
}

var filesystemPathPattern = regexp.MustCompile(`(^|[\s"'(=])/[^\s"')]+`)

// publicCloneError is shown to console members, so it carries the failure
// class without exposing server filesystem paths or credential material from
// git stderr. URLs are preserved: their slashes follow a host character, not
// whitespace or an opening quote/paren.
func publicCloneError(err error) string {
	const maxLen = 300
	msg := strings.TrimSpace(github.RedactIssueField(err.Error()))
	msg = filesystemPathPattern.ReplaceAllString(msg, `$1[path]`)
	if len(msg) > maxLen {
		msg = msg[:maxLen-len("…")] + "…"
	}
	return msg
}

func (r *ProjectRegistrar) finish(key string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.pending[key]
	if !ok {
		return
	}
	if err != nil {
		safeErr := publicCloneError(err)
		st.State = "failed"
		st.Error = safeErr
		slog.Warn("registration clone failed", "repo", key, "error", safeErr)
		return
	}
	// Success — drop the pending entry; the disk scan now reports it ready.
	delete(r.pending, key)
	slog.Info("registration clone completed", "repo", key)
}

// ClearFailed drops a failed disk-mode entry so it stops cluttering the list.
// It reports whether such an entry existed.
func (r *ProjectRegistrar) ClearFailed(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.pending[key]; ok && st.State == "failed" {
		delete(r.pending, key)
		return true
	}
	return false
}

// Remove unregisters a repository. DB mode removes local execution state
// before deleting the project row so an active-worktree refusal cannot leave
// a half-deleted project. Historical publications and agent runs survive the
// row delete through ON DELETE SET NULL. Pending/failed projects often have
// no clone, so ErrRepoNotCloned is success there.
func (r *ProjectRegistrar) Remove(ctx context.Context, owner, repo string) error {
	if r.store != nil {
		owner, repo = normalizeProjectSlug(owner, repo)
	}
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("%w", ErrInvalidRepository)
	}
	if r.store == nil {
		return r.cache.RemoveClone(ctx, owner, repo)
	}
	proj, err := r.store.Get(ctx, owner, repo)
	if err != nil {
		return err
	}
	if proj.CloneStatus == "cloning" {
		return ErrCloneInProgress
	}
	if err := r.cache.RemoveClone(ctx, owner, repo); err != nil && !errors.Is(err, cache.ErrRepoNotCloned) {
		return err
	}
	if err := r.store.Delete(ctx, owner, repo); err != nil {
		return err
	}
	return nil
}
