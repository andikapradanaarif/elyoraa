package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrRepoNotCloned is returned when no bare clone exists for a repository
// under the workspace base — i.e. the repo is not registered. Registration
// is manual (`git clone --bare` into WORKSPACE_BASE/{owner}/{repo}.git);
// elyoraa never clones on its own.
var ErrRepoNotCloned = errors.New("repository not cloned on server")

// fetchRefspecs are the refspecs every managed bare clone must fetch: heads
// (branch state) and PR head refs. git clone --bare persists no refspec of
// its own, and a `clone -c remote.origin.fetch=...` value becomes the ONLY
// refspec — without the heads refspec, `git fetch` refreshes PR refs but
// leaves every branch frozen at clone time.
var fetchRefspecs = []string{
	"+refs/heads/*:refs/heads/*",
	"+refs/pull/*/head:refs/remotes/origin/pr/*",
}

// fetchRetryDelays back off and retry a fetch that lost a ref race. Each
// `git fetch` validates the ref values it read at start, so a concurrent
// writer (another replica, a manual fetch) makes it abort with "cannot lock
// ref ... is at X but expected Y" while the clone itself stays consistent —
// re-running picks up the current values.
var fetchRetryDelays = []time.Duration{250 * time.Millisecond, time.Second, 3 * time.Second}

// fetchRacePatterns are the git messages that mean "someone else moved a ref
// under us", i.e. a retry will succeed.
var fetchRacePatterns = []string{
	"cannot lock ref",
	"failed to lock",
	"unable to create",
	"cannot lock",
}

// serverGitCommand applies global hardening to every server-side git invocation.
// Hooks and fsmonitor are untrusted repository-controlled execution surfaces.
func serverGitCommand(ctx context.Context, args ...string) *exec.Cmd {
	argv := []string{"--no-pager", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	isolateChildProcessGroup(cmd)
	return cmd
}

// isolateChildProcessGroup mirrors the worker-side git/crush process
// isolation. Server-side fetches can spawn credential helpers and transports;
// cancellation must kill that tree rather than only the git leader.
func isolateChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if err == syscall.ESRCH {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
}

func (c *Cache) gitCommand(ctx context.Context, tokenFile string, args ...string) *exec.Cmd {
	cmd := serverGitCommand(ctx, args...)
	cmd.Env = c.gitEnv(tokenFile)
	return cmd
}

// Cache manages bare clones and per-review worktrees.
type Cache struct {
	allowed        map[string]bool
	registeredFunc func(ctx context.Context, owner, repo string) (bool, error)
	baseURL        string
	base           string
	askpassPath    string
	tokenDir       string
	gitHost        string // host the askpass credential helper may answer for
	mu             sync.Mutex
	fetchMu        sync.Mutex
	fetchLocks     map[string]*sync.Mutex
	// activeWts tracks worktree paths created by this process, each mapped
	// to the open file holding its flock. The lock file is the cross-process
	// "in use" signal for sweeping: replicas share WORKSPACE_BASE when using
	// the Postgres queue, and neither git's worktree registry (which keeps
	// crash-orphaned entries forever) nor an in-process set can tell a peer
	// replica's live checkout from a dead one's leftover. A crashed process
	// releases its flock at the OS level, so an acquirable lock means the
	// worktree is orphaned no matter what the registry says.
	activeWts map[string]*os.File
}

// GitHost extracts the hostname from a git base URL — the only host the
// GIT_ASKPASS helper is allowed to answer credential prompts for.
// Empty/unparseable/file:// bases yield "" (https prompts never arise).
func GitHost(gitBaseURL string) string {
	if gitBaseURL == "" {
		return "github.com"
	}
	if u, err := url.Parse(gitBaseURL); err == nil {
		return u.Hostname()
	}
	return ""
}

// New creates a cache rooted at base using the given GIT_ASKPASS script.
// gitBaseURL ("https://github.com") determines which host the askpass helper
// may answer credential prompts for; empty defaults to github.com. Repos are
// registered by manually cloning them into base — the cache never clones.
func New(base, askpassPath, tokenDir, gitBaseURL string) *Cache {
	if gitBaseURL == "" {
		gitBaseURL = "https://github.com"
	}
	return &Cache{
		base: base, baseURL: gitBaseURL,
		askpassPath: askpassPath,
		tokenDir:    tokenDir,
		gitHost:     GitHost(gitBaseURL),
		activeWts:   make(map[string]*os.File),
	}
}

// IsCloned reports whether a bare clone exists for owner/repo.
func (c *Cache) IsCloned(owner, repo string) bool {
	info, err := os.Stat(c.barePath(owner, repo))
	return err == nil && info.IsDir()
}

// Fetch refreshes refs in the bare clone and ensures PR heads are available.
// The clone must already exist — the workspace base is the repo registry, so
// a missing clone means the repo was never registered (or was unregistered
// after the job enqueued). Any missing heads/PR-head fetch refspec is added
// before the fetch, so a plain manual `git clone --bare` is enough to
// register a repo.
func (c *Cache) Fetch(ctx context.Context, owner, repo, token string) error {
	registered, err := c.checkRegistered(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("check repository registration: %w", err)
	}
	if !registered {
		return ErrRepoNotCloned
	}
	bare := c.barePath(owner, repo)

	// One fetch per clone at a time: concurrent fetches into the same bare
	// repo race on ref updates and abort each other ("cannot lock ref ...
	// is at X but expected Y"), which used to fail a review outright.
	unlock := c.lockFetch(bare)
	defer unlock()

	release, err := c.repoLock(ctx, bare)
	if err != nil {
		return err
	}
	defer release()
	tokenFile, cleanup, err := c.writeToken(token)
	if err != nil {
		return err
	}
	defer cleanup()
	if !c.IsCloned(owner, repo) {
		if err := c.cloneAllowed(ctx, owner, repo, tokenFile); err != nil {
			return err
		}
	}
	if err := c.ensureFetchRefspecs(ctx, bare); err != nil {
		return fmt.Errorf("configure fetch refspecs: %w", err)
	}
	if err := c.updateLastReviewed(bare); err != nil {
		// non-fatal
	}

	return c.fetch(ctx, bare, tokenFile)
}

// FetchPR refreshes only what one PR job needs: the PR's head ref and its
// base branch. A full Fetch pulls every branch and every open PR's head —
// on a busy repository most of that work is irrelevant to the job paying
// for it. When baseRef is empty the default branch HEAD is fetched instead.
func (c *Cache) FetchPR(ctx context.Context, owner, repo, token, baseRef, defaultBranchHint string, prNumber int) error {
	registered, err := c.checkRegistered(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("check repository registration: %w", err)
	}
	if !registered {
		return ErrRepoNotCloned
	}
	bare := c.barePath(owner, repo)

	unlock := c.lockFetch(bare)
	defer unlock()

	release, err := c.repoLock(ctx, bare)
	if err != nil {
		return err
	}
	defer release()
	tokenFile, cleanup, err := c.writeToken(token)
	if err != nil {
		return err
	}
	defer cleanup()
	if !c.IsCloned(owner, repo) {
		if err := c.cloneAllowed(ctx, owner, repo, tokenFile); err != nil {
			return err
		}
	}
	if err := c.ensureFetchRefspecs(ctx, bare); err != nil {
		return fmt.Errorf("configure fetch refspecs: %w", err)
	}
	_ = c.updateLastReviewed(bare) // non-fatal

	// Repo policy (.elyoraa.yml) and exclusions (.gitattributes) are read
	// from the default branch — it must stay fresh even when the PR targets
	// a different base, or a policy change on main is silently missed.
	defBranch := ""
	if out, err := c.gitCommand(ctx, "", "-C", bare, "symbolic-ref", "--short", "-q", "HEAD").Output(); err == nil {
		defBranch = strings.TrimSpace(string(out))
	}
	updateHEAD := func(branch string) {
		if err := c.gitCommand(ctx, "", "-C", bare, "symbolic-ref", "HEAD", "refs/heads/"+branch).Run(); err == nil {
			defBranch = branch
		}
	}
	// GitHub knows the remote's default branch authoritatively. Use it to
	// select this fetch's refspecs, but do not move the symref until a fetch
	// actually succeeds — otherwise a failed fetch can leave HEAD pointing at
	// a ref the clone has never fetched.
	effectiveDefBranch := defBranch
	desiredHEAD := ""
	if defaultBranchHint != "" && defaultBranchHint != defBranch {
		effectiveDefBranch = defaultBranchHint
		desiredHEAD = defaultBranchHint
	}
	buildRefspecs := func() []string {
		rs := []string{
			fmt.Sprintf("+refs/pull/%d/head:refs/remotes/origin/pr/%d", prNumber, prNumber),
		}
		switch {
		case baseRef != "":
			rs = append(rs, "+refs/heads/"+baseRef+":refs/heads/"+baseRef)
			if effectiveDefBranch != "" && effectiveDefBranch != baseRef {
				rs = append(rs, "+refs/heads/"+effectiveDefBranch+":refs/heads/"+effectiveDefBranch)
			}
		case effectiveDefBranch != "":
			rs = append(rs, "+refs/heads/"+effectiveDefBranch+":refs/heads/"+effectiveDefBranch)
		default:
			rs = append(rs, "HEAD")
		}
		return rs
	}
	refspecs := buildRefspecs()
	resolvedRemote := false
	for attempt := 0; ; {
		args := append([]string{"-C", bare, "fetch", "--update-head-ok", "origin"}, refspecs...)
		cmd := c.gitCommand(ctx, tokenFile, args...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			if desiredHEAD != "" {
				updateHEAD(desiredHEAD)
			}
			return nil
		}
		fetchErr := fmt.Errorf("git fetch: %w\n%s", err, out)
		if ctx.Err() != nil {
			return fetchErr
		}
		msg := strings.ToLower(string(out))
		// A deleted branch replaced by a branch "directory" (release →
		// release/1.0) is a D/F conflict the narrow fetch can never repair:
		// the stale ref blocks creating the new hierarchy. This is not a
		// transient ref-lock race — retrying the same refspecs cannot help.
		// The full pruned fetch removes the stale ref and converges.
		if strings.Contains(msg, "exists; cannot create") || strings.Contains(msg, "some local refs could not be updated") {
			slog.Warn("narrow fetch hit a ref conflict, falling back to full pruned fetch", "repo", bare)
			if ferr := c.fetch(ctx, bare, tokenFile); ferr != nil {
				return ferr
			}
			if desiredHEAD != "" {
				updateHEAD(desiredHEAD)
			}
			return nil
		}
		// The remote default branch may have been renamed without the hint
		// (or the hint was absent): discover it once via ls-remote and retry
		// with corrected refspecs.
		if strings.Contains(msg, "couldn't find remote ref") && !resolvedRemote {
			resolvedRemote = true
			if branch := c.remoteDefaultBranch(ctx, bare, tokenFile); branch != "" {
				effectiveDefBranch = branch
				desiredHEAD = branch
				refspecs = buildRefspecs()
				continue
			}
		}
		if attempt >= len(fetchRetryDelays) || !isFetchRace(out) {
			return fetchErr
		}
		slog.Warn("narrow fetch lost a ref race, retrying",
			"repo", bare, "attempt", attempt+1, "error", strings.TrimSpace(string(out)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(fetchRetryDelays[attempt]):
		}
		attempt++
	}
}

// remoteDefaultBranch discovers the remote's actual default branch with one
// authenticated ls-remote — the only reliable answer when the bare clone's
// HEAD symref predates a rename.
func (c *Cache) remoteDefaultBranch(ctx context.Context, bare, tokenFile string) string {
	out, err := c.gitCommand(ctx, tokenFile, "-C", bare, "ls-remote", "--symref", "origin", "HEAD").Output()
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(out)) {
		if branch, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			// The line is "ref: refs/heads/<branch>\tHEAD" — the tab, not
			// the newline, terminates the branch name.
			return strings.TrimSpace(strings.SplitN(branch, "\t", 2)[0])
		}
	}
	return ""
}

// fetch runs the fetch command, retrying ref-lock races that a cross-process
// writer (another replica, a manual fetch) can still cause. The retry bounds
// describe waits between attempts, so the attempt count is one more.
func (c *Cache) fetch(ctx context.Context, bare, tokenFile string) error {
	for attempt := 0; ; attempt++ {
		// --update-head-ok: an agent may legitimately `git checkout <branch>` in
		// its worktree; without the flag that pins the shared ref and makes every
		// other job's fetch abort with "refusing to fetch into branch checked
		// out". The worst outcome here is one agent's own checkout going stale.
		cmd := c.gitCommand(ctx, tokenFile, "-C", bare, "fetch",
			"--prune", "--update-head-ok")
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}

		fetchErr := fmt.Errorf("git fetch: %w\n%s", err, out)
		if attempt >= len(fetchRetryDelays) || !isFetchRace(out) || ctx.Err() != nil {
			return fetchErr
		}
		slog.Warn("fetch lost a ref race, retrying",
			"repo", bare, "attempt", attempt+1, "error", strings.TrimSpace(string(out)))
		select {
		case <-ctx.Done():
			return fetchErr
		case <-time.After(fetchRetryDelays[attempt]):
		}
	}
}

// lockFetch serializes fetches per bare clone.
func (c *Cache) lockFetch(bare string) func() {
	c.fetchMu.Lock()
	if c.fetchLocks == nil {
		c.fetchLocks = make(map[string]*sync.Mutex)
	}
	m := c.fetchLocks[bare]
	if m == nil {
		m = &sync.Mutex{}
		c.fetchLocks[bare] = m
	}
	c.fetchMu.Unlock()

	m.Lock()
	return m.Unlock
}

// isFetchRace reports whether git aborted because another process moved a
// ref mid-fetch — transient, so a retry re-reads the current values.
func isFetchRace(out []byte) bool {
	msg := strings.ToLower(string(out))
	for _, p := range fetchRacePatterns {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

func validWorktreeRef(ref string) bool {
	if ref == "HEAD" {
		return true
	}
	if len(ref) != 40 {
		return false
	}
	for _, c := range ref {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// AddWorktree creates a detached-HEAD worktree at the given SHA.
func (c *Cache) AddWorktree(ctx context.Context, owner, repo string, prNumber int, sha string) (string, func(), error) {
	if strings.HasPrefix(sha, "-") || !validWorktreeRef(sha) {
		return "", nil, fmt.Errorf("invalid worktree revision %q", sha)
	}
	shortSHA := sha[:min(12, len(sha))]
	nonce, err := randomNonce()
	if err != nil {
		return "", nil, fmt.Errorf("nonce: %w", err)
	}

	worktreeName := fmt.Sprintf("wt-%d-%s-%s", prNumber, shortSHA, nonce)
	worktreePath := filepath.Join(c.worktreeBase(owner, repo), worktreeName)
	if err := os.MkdirAll(c.worktreeBase(owner, repo), 0o755); err != nil {
		return "", nil, fmt.Errorf("mkdir worktree base: %w", err)
	}

	bare := c.barePath(owner, repo)
	unlock := c.lockFetch(bare)
	defer unlock()
	release, err := c.repoLock(ctx, bare)
	if err != nil {
		return "", nil, err
	}
	defer release()
	cmd := c.gitCommand(ctx, "", "-c", "core.symlinks=false", "-C", bare, "worktree", "add", "--detach", worktreePath, sha)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("git worktree add: %w\n%s", err, out)
	}

	lockFile, err := lockWorktreeFile(worktreePath)
	if err != nil {
		_ = c.gitCommand(context.Background(), "", "-C", bare, "worktree", "remove", "--force", worktreePath).Run()
		return "", nil, fmt.Errorf("worktree liveness lock: %w", err)
	}

	c.mu.Lock()
	c.activeWts[worktreePath] = lockFile
	c.mu.Unlock()

	done := false
	cleanup := func() {
		if done {
			return
		}
		done = true
		unlock := c.lockFetch(bare)
		defer unlock()
		release, err := c.repoLock(context.Background(), bare)
		if err != nil {
			// The git removal must be retried by the sweeper, but this process's
			// liveness flock belongs to cleanup either way. Leaving it in
			// activeWts (and the FD open) leaks the descriptor for the process's
			// lifetime and falsely marks the orphan as actively used.
			c.mu.Lock()
			lockFile := c.activeWts[worktreePath]
			delete(c.activeWts, worktreePath)
			c.mu.Unlock()
			if lockFile != nil {
				unlockWorktreeFile(lockFile, worktreePath)
			}
			slog.Warn("worktree cleanup could not acquire repository lock", "worktree", worktreePath, "error", err)
			return
		}
		defer release()
		c.removeWorktree(worktreePath, bare)
	}

	return worktreePath, cleanup, nil
}

// Sweep removes orphaned worktrees and interrupted clone temp dirs older
// than ttl.
func (c *Cache) Sweep(ctx context.Context, ttl time.Duration) error {
	return filepath.Walk(c.base, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(c.base, path)
		if err != nil {
			return err
		}
		depth := strings.Count(filepath.ToSlash(rel), "/")
		if depth == 1 && strings.HasSuffix(info.Name(), ".git") {
			return filepath.SkipDir
		}
		if depth == 1 && strings.HasSuffix(info.Name(), ".tmp-clone") {
			// A clone temp dir abandoned by a crash — older versions cloned
			// on demand into .tmp-clone dirs; sweep just bounds the window.
			if time.Since(info.ModTime()) >= ttl {
				_ = os.RemoveAll(path)
			}
			return filepath.SkipDir
		}
		if depth == 2 {
			if strings.HasPrefix(info.Name(), "wt-") && time.Since(info.ModTime()) >= ttl && !c.isInProcessWorktree(path) && !worktreeHeldElsewhere(path) {
				// git worktree list cannot tell a crash-orphaned registration
				// from a live one — checking it here used to mean orphaned
				// wt-* dirs were "active" forever, leaking disk and blocking
				// clone removal permanently. The flock probe is the only
				// trustworthy cross-process signal: a live replica holds its
				// checkout's lock for the whole review, while a dead one's
				// lock is released by the OS — so anything lockable older
				// than the TTL truly belongs to no one.
				bare := filepath.Dir(path) + ".git"
				unlock := c.lockFetch(bare)
				release, err := c.repoLock(ctx, bare)
				if err != nil {
					unlock()
					return err
				}
				c.removeWorktree(path, bare)
				release()
				unlock()
			}
			return filepath.SkipDir
		}
		return nil
	})
}

// EvictLRU removes the least-recently-used bare clone if disk budget is exceeded.
// It is a best-effort safety valve; disk usage is estimated from the workspace
// base. Removing a clone unregisters the repo — under the manual registry
// model this stays off unless WORKSPACE_DISK_BUDGET_GB is set.
func (c *Cache) EvictLRU(ctx context.Context, budgetGB int) error {
	// hasActiveWorktrees prunes dead git metadata as a side effect. Check the
	// budget before scanning so an already-compliant workspace does not pay
	// for — or race with — unlocked maintenance it does not need.
	used, err := c.diskUsageGB(c.base)
	if err != nil {
		return err
	}
	if used < int64(budgetGB) {
		return nil
	}

	// Walk all bare clones and find the one with the oldest last-reviewed file
	// that has no active worktrees.
	var oldest string
	var oldestTime time.Time

	err = filepath.Walk(c.base, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(c.base, path)
		if err != nil {
			return err
		}
		if strings.Count(filepath.ToSlash(rel), "/") != 1 {
			return nil
		}
		if !strings.HasSuffix(info.Name(), ".git") {
			return filepath.SkipDir
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.hasActiveWorktrees(path) {
			return filepath.SkipDir
		}
		ts, err := c.readLastReviewed(path)
		if err != nil {
			return filepath.SkipDir
		}
		if oldest == "" || ts.Before(oldestTime) {
			oldest = path
			oldestTime = ts
		}
		return filepath.SkipDir
	})
	if err != nil {
		return err
	}

	if oldest == "" {
		return nil
	}

	unlock := c.lockFetch(oldest)
	defer unlock()
	release, err := c.repoLock(ctx, oldest)
	if err != nil {
		return err
	}
	defer release()
	if c.hasActiveWorktrees(oldest) {
		return nil
	}
	slog.Warn("disk budget exceeded, evicting least-recently-used clone — repo must be re-registered",
		"path", oldest, "last_reviewed", oldestTime, "used_gb", used, "budget_gb", budgetGB)
	return os.RemoveAll(oldest)
}

// DiskUsageGB returns the total disk usage of the workspace base in GB.
func (c *Cache) DiskUsageGB() (int64, error) {
	return c.diskUsageGB(c.base)
}

// ensureFetchRefspecs adds any missing fetch refspec to the bare clone's
// config. `git config --get-all` exits 1 when the key is absent — that is
// not an error here. Concurrent repairs on the same clone race on git's
// config.lock, so the check-and-add is serialized process-wide.
func (c *Cache) ensureFetchRefspecs(ctx context.Context, bare string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	getCmd := c.gitCommand(ctx, "", "-C", bare, "config",
		"--get-all", "remote.origin.fetch")
	out, _ := getCmd.Output()
	have := strings.Split(string(out), "\n")
	for _, want := range fetchRefspecs {
		found := false
		for _, h := range have {
			if strings.TrimSpace(h) == want {
				found = true
				break
			}
		}
		if found {
			continue
		}
		cmd := c.gitCommand(ctx, "", "-C", bare, "config",
			"--add", "remote.origin.fetch", want)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("add refspec %q: %w\n%s", want, err, out)
		}
	}
	return nil
}

var readRepoFileLimit = 1 << 20

type boundedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

var errBoundedOutputLimit = errors.New("bounded output limit exceeded")

func (w *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := w.limit - w.buf.Len()
	if remaining < 0 {
		remaining = 0
	}
	truncated := len(p) > remaining
	if truncated {
		w.overflow = true
		p = p[:remaining]
	}
	written, _ := w.buf.Write(p)
	if truncated {
		return written, errBoundedOutputLimit
	}
	return n, nil
}

func (w *boundedOutput) Bytes() []byte { return w.buf.Bytes() }

// ReadRepoFile returns a file's contents from the bare clone's default branch
// (HEAD). Used for repo-level config like .elyoraa.yml — always the default
// branch, never a PR head, so untrusted pushes can't change their own
// treatment. Returns an error when the repo isn't cloned or the file is
// absent.
func (c *Cache) ReadRepoFile(ctx context.Context, owner, repo, name string) ([]byte, error) {
	if !c.IsCloned(owner, repo) {
		return nil, ErrRepoNotCloned
	}
	cmd := c.gitCommand(ctx, "", "-C", c.barePath(owner, repo),
		"show", "HEAD:"+name)
	stdout := &boundedOutput{limit: readRepoFileLimit}
	cmd.Stdout = stdout
	err := cmd.Run()
	if stdout.overflow {
		return nil, fmt.Errorf("read %s: exceeds %d byte limit", name, readRepoFileLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return stdout.Bytes(), nil
}

func (c *Cache) removeWorktree(worktreePath, bare string) {
	c.mu.Lock()
	lockFile := c.activeWts[worktreePath]
	delete(c.activeWts, worktreePath)
	c.mu.Unlock()
	_ = c.killProcessGroup(worktreePath)

	cmd := c.gitCommand(context.Background(), "", "-C", bare, "worktree", "remove", "--force", worktreePath)
	if out, err := cmd.CombinedOutput(); err != nil {
		// If the git metadata is missing, just delete the directory.
		_ = os.RemoveAll(worktreePath)
		// Also remove worktree record from bare repo if it exists.
		_ = c.gitCommand(context.Background(), "", "-C", bare, "worktree", "prune").Run()
		_ = fmt.Errorf("worktree remove %s: %w\n%s", worktreePath, err, out)
	}
	// The flock stays held until the directory is actually gone: releasing it
	// mid-removal would let a concurrent RemoveClone/EvictLRU probe see no
	// active worktrees and delete the clone out from under the removal. And
	// the sibling lock file always goes — crash-orphaned worktrees swept by
	// Sweep have no in-process lockFile, but their leftover .elyoraa-active
	// file must not leak or owner/repo never empties for RemoveClone.
	if lockFile != nil {
		unlockWorktreeFile(lockFile, worktreePath)
	} else {
		_ = os.Remove(worktreeLockPath(worktreePath))
	}
}

func (c *Cache) killProcessGroup(worktreePath string) error {
	// Find processes with this as working directory and kill the process group.
	// This is a best-effort Linux implementation.
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		if err != nil {
			continue
		}
		if cwd == worktreePath {
			pgid, err := syscall.Getpgid(pid)
			if err != nil || !killableProcessGroup(pid, pgid) {
				continue
			}
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	return nil
}

// killableProcessGroup is the self-preservation boundary for worktree cleanup:
// never signal init/kernel process groups, this server process, or the process
// group shared with the server and its other workers.
func killableProcessGroup(pid, pgid int) bool {
	return pid != os.Getpid() && pgid > 1 && pgid != syscall.Getpgrp()
}

func (c *Cache) isInProcessWorktree(path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.activeWts[path]
	return ok
}

// worktreeLockName is the sibling file each live worktree user holds an
// flock on for the checkout's whole lifetime. It lives outside the worktree
// so git operations inside the checkout never interact with it.
const worktreeLockName = ".elyoraa-active"

func worktreeLockPath(worktreePath string) string {
	return worktreePath + worktreeLockName
}

// lockWorktreeFile creates the lock file and takes an exclusive flock. The
// returned file must stay open for as long as the worktree is in use —
// closing it (or the process dying) releases the lock.
func lockWorktreeFile(worktreePath string) (*os.File, error) {
	f, err := os.OpenFile(worktreeLockPath(worktreePath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockWorktreeFile(f *os.File, worktreePath string) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	_ = os.Remove(worktreeLockPath(worktreePath))
}

// worktreeHeldElsewhere probes whether ANY process holds the worktree's
// flock — a peer replica mid-review or this process on another fd. A
// missing or acquirable lock file means no live user exists: flock locks
// die with their holder, so a crashed process can never hold one. The probe
// never creates the file, so sweeping doesn't litter.
func worktreeHeldElsewhere(worktreePath string) bool {
	f, err := os.OpenFile(worktreeLockPath(worktreePath), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// pruneDeadWorktrees drops git worktree registrations whose directories no
// longer exist. Without this a crash-orphaned registration satisfies
// hasActiveWorktrees forever, permanently locking out RemoveClone/EvictLRU.
func (c *Cache) pruneDeadWorktrees(bare string) {
	_ = c.gitCommand(context.Background(), "", "-C", bare, "worktree", "prune").Run()
}

func (c *Cache) hasActiveWorktrees(bare string) bool {
	// The flock probe is the whole truth: a live user's checkout — this
	// process's or a peer replica's — holds its lock file for the review's
	// entire lifetime, while git's registry can't tell corpses from the
	// living. An unlocked wt-* dir is orphaned garbage and must not block
	// clone removal. Prune still runs so dead registrations don't pile up
	// in the bare repo's metadata.
	c.pruneDeadWorktrees(bare)
	worktreeBase := strings.TrimSuffix(bare, ".git")
	entries, err := os.ReadDir(worktreeBase)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "wt-") {
			continue
		}
		path := filepath.Join(worktreeBase, e.Name())
		if c.isInProcessWorktree(path) || worktreeHeldElsewhere(path) {
			return true
		}
	}
	return false
}

func (c *Cache) linkedWorktree(bare, want string) bool {
	out, err := c.gitCommand(context.Background(), "", "-C", bare, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil || !strings.HasPrefix(string(out), "worktree ") {
		return true
	}
	for _, field := range strings.Split(string(out), "\x00")[1:] {
		if path, ok := strings.CutPrefix(field, "worktree "); ok && (want == "" || path == want) {
			return true
		}
	}
	return false
}

// WriteTokenFile persists a server-side GitHub installation token for the
// askpass helper. Callers must clean it up when the operation finishes.
// Agent repository tools never expose the token directory or environment.
func (c *Cache) WriteTokenFile(token string) (string, func(), error) {
	return c.writeToken(token)
}

// SweepStaleTokens removes installation-token files abandoned by a process
// that exited before cleanup. It is startup-only: callers must not invoke it
// while another operation in the same token directory may still be active.
func (c *Cache) SweepStaleTokens() error {
	if err := os.MkdirAll(c.tokenDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.tokenDir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(c.tokenDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "github-token-") {
			continue
		}
		if err := os.Remove(filepath.Join(c.tokenDir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Cache) writeToken(token string) (string, func(), error) {
	if err := os.MkdirAll(c.tokenDir, 0o700); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(c.tokenDir, 0o700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(c.tokenDir, "github-token-*")
	if err != nil {
		return "", nil, err
	}
	if _, err := io.WriteString(f, token); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(f.Name()) }
	return f.Name(), cleanup, nil
}

func (c *Cache) gitEnv(tokenFile string) []string {
	env := []string{
		"HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, key := range []string{"PATH", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	if c.askpassPath != "" {
		env = append(env, "GIT_ASKPASS="+c.askpassPath)
	}
	if tokenFile != "" {
		env = append(env, "ELYORAA_GIT_TOKEN_FILE="+tokenFile)
	}
	if c.gitHost != "" {
		env = append(env, "ELYORAA_GIT_HOST="+c.gitHost)
	}
	return env
}

func (c *Cache) barePath(owner, repo string) string {
	return filepath.Join(c.base, owner, repo+".git")
}

func (c *Cache) repoBase(owner string) string {
	return filepath.Join(c.base, owner)
}

func (c *Cache) worktreeBase(owner, repo string) string {
	return filepath.Join(c.base, owner, repo)
}

func (c *Cache) updateLastReviewed(bare string) error {
	f := filepath.Join(bare, "elyoraa-last-reviewed")
	return os.WriteFile(f, []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644)
}

func (c *Cache) readLastReviewed(bare string) (time.Time, error) {
	f := filepath.Join(bare, "elyoraa-last-reviewed")
	b, err := os.ReadFile(f)
	if err != nil {
		// If missing, use directory mod time.
		info, err := os.Stat(bare)
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime(), nil
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(n, 0), nil
}

func (c *Cache) diskUsageGB(path string) (int64, error) {
	var total int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total / (1024 * 1024 * 1024), nil
}

func randomNonce() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}
