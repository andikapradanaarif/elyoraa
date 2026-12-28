package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var repoSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$`)

// SetRegisteredFunc installs the authoritative registration predicate used
// when an external registry (the Postgres projects table) owns eligibility.
// The callback is installed once at startup before workers begin.
func (c *Cache) SetRegisteredFunc(fn func(owner, repo string) bool) {
	c.registeredFunc = fn
}

// ConfigureRegistry is called once before workers start. An explicit list
// replaces disk-based registration so a removed repository stays disabled.
func (c *Cache) ConfigureRegistry(list string) error {
	if list == "" {
		return nil
	}
	allowed := map[string]bool{}
	for _, entry := range strings.Split(list, ",") {
		slug := strings.ToLower(strings.TrimSpace(entry))
		owner, repo, ok := strings.Cut(slug, "/")
		if !ok || !ValidRepoSlug(owner, repo) {
			return fmt.Errorf("invalid REGISTERED_REPOS entry %q", slug)
		}
		allowed[slug] = true
	}
	c.allowed = allowed
	return nil
}

func (c *Cache) Registered(owner, repo string) bool {
	if c.registeredFunc != nil {
		return c.registeredFunc(owner, repo)
	}
	if c.allowed == nil {
		return c.IsCloned(owner, repo)
	}
	return c.allowed[strings.ToLower(owner+"/"+repo)]
}

// A sibling lock survives atomic clone installation and eviction.
func (c *Cache) repoLock(ctx context.Context, bare string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(bare), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(bare+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c *Cache) cloneAllowed(ctx context.Context, owner, repo, tokenFile string) error {
	if (c.allowed == nil && c.registeredFunc == nil) || !c.Registered(owner, repo) {
		return ErrRepoNotCloned
	}
	dir, err := os.MkdirTemp(c.repoBase(owner), repo+"-*.tmp-clone")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	remote := strings.TrimSuffix(c.baseURL, "/") + "/" + owner + "/" + repo + ".git"
	cmd := c.gitCommand(ctx, tokenFile, "clone", "--bare", "--", remote, dir)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("clone registered repository: %w", err)
	}
	return os.Rename(dir, c.barePath(owner, repo))
}
