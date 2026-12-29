package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ErrActiveWorktrees reports that a bare clone cannot be removed because a
// live review worktree still depends on it.
var ErrActiveWorktrees = errors.New("repository has active worktrees")

// ClonedRepo is one registered repository in the workspace.
type ClonedRepo struct {
	Owner string
	Repo  string
}

// ListCloned scans the workspace base for bare clones (owner/repo.git),
// which are the disk-based registry.
func (c *Cache) ListCloned() ([]ClonedRepo, error) {
	owners, err := os.ReadDir(c.base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := []ClonedRepo{}
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(c.base, owner.Name()))
		if err != nil {
			continue
		}
		for _, r := range repos {
			if r.IsDir() && strings.HasSuffix(r.Name(), ".git") {
				out = append(out, ClonedRepo{Owner: owner.Name(), Repo: strings.TrimSuffix(r.Name(), ".git")})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].Repo < out[j].Repo
	})
	return out, nil
}

// ValidRepoSlug reports whether owner/repo is a well-formed GitHub slug —
// the console writes this into the filesystem, so the shape is strict.
func ValidRepoSlug(owner, repo string) bool {
	lowerRepo := strings.ToLower(repo)
	return repoSlug.MatchString(owner+"/"+repo) &&
		owner != "." && repo != "." &&
		!strings.Contains(repo, "..") && !strings.Contains(owner, "..") &&
		!strings.HasSuffix(lowerRepo, ".git") &&
		!strings.HasSuffix(lowerRepo, ".git.lock") &&
		!strings.HasSuffix(lowerRepo, ".tmp-clone")
}

// DefaultBranch returns the bare clone HEAD branch name, or an empty string
// when the clone or symref is unavailable. It is metadata only — callers
// must tolerate empty values.
func (c *Cache) DefaultBranch(ctx context.Context, owner, repo string) string {
	if !c.IsCloned(owner, repo) {
		return ""
	}
	out, err := c.gitCommand(ctx, "", "-C", c.barePath(owner, repo), "symbolic-ref", "--short", "-q", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CloneBare performs the initial registration clone for a repository that
// may not be registered yet — the clone itself is the registration in
// disk-registry mode. The clone is atomic: it completes in a temp dir and
// is renamed into place, so a killed process never leaves half a clone.
func (c *Cache) CloneBare(ctx context.Context, owner, repo, tokenFile string) error {
	if !ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository slug %q", owner+"/"+repo)
	}
	bare := c.barePath(owner, repo)
	release, err := c.repoLock(ctx, bare)
	if err != nil {
		return err
	}
	defer release()
	if c.IsCloned(owner, repo) {
		return nil // already registered — the clone is the registry
	}
	if err := os.MkdirAll(c.repoBase(owner), 0755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(c.repoBase(owner), repo+"-*.tmp-clone")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	remote := strings.TrimSuffix(c.baseURL, "/") + "/" + owner + "/" + repo + ".git"
	cmd := c.gitCommand(ctx, tokenFile, "clone", "--bare", "--", remote, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("clone %s/%s: %w (%s)", owner, repo, err, strings.TrimSpace(string(out)))
	}
	if err := c.ensureFetchRefspecs(ctx, dir); err != nil {
		return fmt.Errorf("configure fetch refspecs: %w", err)
	}
	return os.Rename(dir, bare)
}

// RemoveClone unregisters a repository by deleting its bare clone. Refused
// while active worktrees exist — deleting the clone out from under a running
// review corrupts the job.
func (c *Cache) RemoveClone(ctx context.Context, owner, repo string) error {
	if !ValidRepoSlug(owner, repo) {
		return fmt.Errorf("invalid repository slug %q", owner+"/"+repo)
	}
	bare := c.barePath(owner, repo)
	unlock := c.lockFetch(bare)
	defer unlock()
	release, err := c.repoLock(ctx, bare)
	if err != nil {
		return err
	}
	defer release()
	if !c.IsCloned(owner, repo) {
		return ErrRepoNotCloned
	}
	if c.hasActiveWorktrees(bare) {
		return ErrActiveWorktrees
	}
	if err := os.RemoveAll(bare); err != nil {
		return err
	}
	// Worktrees live in the sibling owner/repo directory. os.Remove only
	// removes it when empty; ENOTEMPTY simply means unrelated state remains.
	_ = os.Remove(c.worktreeBase(owner, repo))
	return nil
}
