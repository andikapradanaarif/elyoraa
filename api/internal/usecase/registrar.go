package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// CloneStatus is the console-visible state of one repository registration.
type CloneStatus struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	State string `json:"state"` // "ready", "cloning", or "failed"
	Error string `json:"error,omitempty"`
}

// ProjectRegistrar registers repositories by bare-cloning them into the
// workspace — the clone is the registry in disk mode. Clones run in the
// background because large repositories outlast any reasonable HTTP write
// timeout; progress is exposed through List.
type ProjectRegistrar struct {
	cache *cache.Cache
	gh    *github.Client
	ctx   context.Context

	mu       sync.Mutex
	pending  map[string]*CloneStatus
	cloneSem chan struct{}
}

// NewProjectRegistrar creates the registrar. parent is the server lifetime
// context: shutdown cancels in-flight registration clones.
func NewProjectRegistrar(parent context.Context, c *cache.Cache, gh *github.Client) *ProjectRegistrar {
	if parent == nil {
		parent = context.Background()
	}
	return &ProjectRegistrar{cache: c, gh: gh, ctx: parent, pending: map[string]*CloneStatus{}, cloneSem: make(chan struct{}, 2)}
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

// Register validates the slug and starts a bounded background registration
// clone. Installation lookup and token minting run in that worker too, so a
// slow GitHub API cannot consume the console request's write timeout. A
// failed entry may be retried by registering the same repository again.
func (r *ProjectRegistrar) Register(ctx context.Context, owner, repo string) error {
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository — use owner/repo form")
	}
	key := owner + "/" + repo
	r.mu.Lock()
	if st, busy := r.pending[key]; busy && st.State != "failed" {
		r.mu.Unlock()
		return errCloneInProgress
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
		r.finish(key, errTooManyConcurrentClones)
		return errTooManyConcurrentClones
	}
	go func() {
		defer func() { <-r.cloneSem }()
		r.clone(key, owner, repo)
	}()
	return nil
}

func (r *ProjectRegistrar) clone(key, owner, repo string) {
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Minute)
	defer cancel()
	instID, err := r.gh.FindInstallationID(ctx, owner, repo)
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

// ClearFailed drops a failed entry so it stops cluttering the list. It
// reports whether such an entry existed.
func (r *ProjectRegistrar) ClearFailed(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.pending[key]; ok && st.State == "failed" {
		delete(r.pending, key)
		return true
	}
	return false
}

// Remove unregisters a repository by deleting its bare clone.
func (r *ProjectRegistrar) Remove(ctx context.Context, owner, repo string) error {
	if !cache.ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository slug")
	}
	return r.cache.RemoveClone(ctx, owner, repo)
}
