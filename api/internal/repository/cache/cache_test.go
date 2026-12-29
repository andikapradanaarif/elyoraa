package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// gitRun runs a git command that must succeed.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// gitRunQuiet runs a git command without failing the test, for use from
// goroutines (t.Fatalf may only be called from the test goroutine).
func gitRunQuiet(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

// gitSHA resolves a ref to a commit SHA in dir.
func gitSHA(t *testing.T, dir, ref string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", ref).Output()
	if err != nil {
		t.Fatalf("rev-parse %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}

// seedBareRepo builds a small source repo with one commit (containing
// .elyoraa.yml), then exposes it as a bare clone under
// <seedDir>/<owner>/<repo>.git so the cache can clone it via file://.
// The source repo's origin remote points at the published bare clone so
// tests can push follow-up commits.
func seedBareRepo(t *testing.T, owner, repo string) (seedDir, src, headSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	seedDir = t.TempDir()
	src = filepath.Join(seedDir, "src")

	gitRun(t, seedDir, "init", "-b", "main", "src")
	gitRun(t, src, "config", "user.email", "test@example.com")
	gitRun(t, src, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(src, ".elyoraa.yml"),
		[]byte("enabled: true\nbudget_minutes: 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-m", "init")
	headSHA = gitSHA(t, src, "HEAD")

	// Publish as <seedDir>/<owner>/<repo>.git — the cache joins
	// gitBaseURL/owner/repo.git, so the file:// layout must match.
	if err := os.MkdirAll(filepath.Join(seedDir, owner), 0o755); err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(seedDir, owner, repo+".git")
	gitRun(t, seedDir, "clone", "--bare", src, origin)
	gitRun(t, src, "remote", "add", "origin", origin)
	return seedDir, src, headSHA
}

// preClone registers a repo the way an operator does: a manual
// `git clone --bare` into the cache base. A plain clone writes no fetch
// refspec, so tests exercising it also cover Fetch's refspec self-repair.
func preClone(t *testing.T, c *Cache, seedDir, owner, repo string) {
	t.Helper()
	bare := c.barePath(owner, repo)
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seedDir, "clone", "--bare",
		"file://"+filepath.Join(seedDir, owner, repo+".git"), bare)
}

// pushSeedChange commits a new file on main in src and pushes it to the
// published bare origin, returning the new head SHA.
func pushSeedChange(t *testing.T, src, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-m", "add "+name)
	gitRun(t, src, "push", "origin", "main")
	return gitSHA(t, src, "HEAD")
}

func TestFetch_RegisteredRepo(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	base := t.TempDir()
	c := New(base, "", t.TempDir(), "file://"+seedDir)

	// Unregistered repo: Fetch must refuse — the cache never clones.
	if err := c.Fetch(context.Background(), owner, repo, "tok"); !errors.Is(err, ErrRepoNotCloned) {
		t.Fatalf("Fetch on unregistered repo = %v, want ErrRepoNotCloned", err)
	}

	// Registration is a plain manual `git clone --bare`, which writes no
	// fetch refspec — Fetch must repair it so branches AND PR heads stay
	// fetchable.
	preClone(t, c, seedDir, owner, repo)
	if err := c.Fetch(context.Background(), owner, repo, "tok"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	out, err := exec.Command("git", "-C", c.barePath(owner, repo), "config", "--get-all", "remote.origin.fetch").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range fetchRefspecs {
		if !strings.Contains(string(out), want) {
			t.Fatalf("clone missing refspec %q, got: %s", want, out)
		}
	}
}

// TestFetch_RefreshesBranches is the staleness regression: a clone made once
// must see branch updates pushed later — `git fetch` previously refreshed
// only refs/pull/*, leaving refs/heads/* frozen at clone time.
func TestFetch_RefreshesBranches(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	ctx := context.Background()

	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)
	before := gitSHA(t, bare, "refs/heads/main")

	newSHA := pushSeedChange(t, src, "new.txt", "v2\n")
	if newSHA == before {
		t.Fatal("seed push did not move main")
	}
	if err := c.Fetch(ctx, owner, repo, "tok"); err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if got := gitSHA(t, bare, "refs/heads/main"); got != newSHA {
		t.Fatalf("refs/heads/main not refreshed: got %s, want %s", got, newSHA)
	}
}

// TestFetch_RepairsLegacyRefspec covers clones created before the heads
// refspec was configured: the clone has only the PR refspec, and Fetch must
// repair it so branch state refreshes again.
func TestFetch_RepairsLegacyRefspec(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	base := t.TempDir()
	c := New(base, "", t.TempDir(), "file://"+seedDir)

	// Simulate the old clone layout: a bare clone whose only fetch refspec
	// covers PR heads.
	bare := c.barePath(owner, repo)
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, base, "clone", "--bare", "file://"+filepath.Join(seedDir, owner, repo+".git"), bare)
	gitRun(t, bare, "config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/remotes/origin/pr/*")

	newSHA := pushSeedChange(t, src, "later.txt", "v3\n")
	if err := c.Fetch(context.Background(), owner, repo, "tok"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := gitSHA(t, bare, "refs/heads/main"); got != newSHA {
		t.Fatalf("legacy clone not repaired: refs/heads/main=%s, want %s", got, newSHA)
	}
}

func TestFetch_UnregisteredRepo(t *testing.T) {
	c := New(t.TempDir(), "", t.TempDir(), "file://"+t.TempDir())

	if err := c.Fetch(context.Background(), "o", "missing", "tok"); !errors.Is(err, ErrRepoNotCloned) {
		t.Fatalf("Fetch = %v, want ErrRepoNotCloned", err)
	}
	if c.IsCloned("o", "missing") {
		t.Fatal("unregistered fetch must not create a clone")
	}
}

func TestFetch_ConcurrentFetches(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	preClone(t, c, seedDir, owner, repo)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Fetch(context.Background(), owner, repo, "tok")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Fetch: %v", err)
		}
	}
}

// TestFetch_ConcurrentFetchesWhileRemoteAdvances is the ref-race regression:
// a fetch that starts before another writer moves a branch aborts with
// "cannot lock ref ... is at X but expected Y", which used to fail the whole
// review job. Every fetch must succeed and the clone must end up current.
func TestFetch_ConcurrentFetchesWhileRemoteAdvances(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	preClone(t, c, seedDir, owner, repo)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			if err := os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.txt", i)), []byte("x\n"), 0o644); err != nil {
				return
			}
			gitRunQuiet(src, "add", ".")
			gitRunQuiet(src, "commit", "-m", "advance")
			gitRunQuiet(src, "push", "origin", "main")
			time.Sleep(10 * time.Millisecond)
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Fetch(context.Background(), owner, repo, "tok")
		}()
	}
	wg.Wait()
	<-done
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Fetch during advance: %v", err)
		}
	}

	if err := c.Fetch(context.Background(), owner, repo, "tok"); err != nil {
		t.Fatalf("final Fetch: %v", err)
	}
	bare := c.barePath(owner, repo)
	if got, want := gitSHA(t, bare, "refs/heads/main"), gitSHA(t, src, "refs/heads/main"); got != want {
		t.Fatalf("refs/heads/main = %s, want %s", got, want)
	}
}

// TestFetch_SerializesPerClone proves the per-clone fetch lock: two fetches
// for the same repo never overlap, two repos still fetch in parallel.
func TestFetch_SerializesPerClone(t *testing.T) {
	c := New(t.TempDir(), "", t.TempDir(), "")

	var inFlight, maxInFlight int32
	var mu sync.Mutex
	enter := func() func() {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		return func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := c.lockFetch("same")
			defer enter()()
			time.Sleep(20 * time.Millisecond)
			unlock()
		}()
	}
	wg.Wait()
	if maxInFlight != 1 {
		t.Fatalf("max concurrent holders of one clone's fetch lock = %d, want 1", maxInFlight)
	}

	if a, b := c.lockFetch("a"), c.lockFetch("b"); a != nil && b != nil {
		a()
		b()
	} else {
		t.Fatal("locks for distinct clones must both be acquirable")
	}
}

func TestIsFetchRace(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{
			name: "ref value moved under us",
			out: "error: cannot lock ref 'refs/heads/feat/x': is at 8b6cf4190000 " +
				"but expected 8abce5ad0000\n",
			want: true,
		},
		{
			name: "packed refs lock held",
			out:  "fatal: unable to create '/ws/o/r.git/packed-refs.lock': File exists.\n",
			want: true,
		},
		{
			name: "authentication failure",
			out:  "fatal: Authentication failed for 'https://github.com/o/r.git/'\n",
			want: false,
		},
		{
			name: "unknown ref",
			out:  "fatal: couldn't find remote ref refs/pull/1/head\n",
			want: false,
		},
	}
	for _, tc := range cases {
		if got := isFetchRace([]byte(tc.out)); got != tc.want {
			t.Fatalf("%s: isFetchRace = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReadRepoFile_DefaultBranch(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	preClone(t, c, seedDir, owner, repo)
	data, err := c.ReadRepoFile(context.Background(), owner, repo, ".elyoraa.yml")
	if err != nil {
		t.Fatalf("ReadRepoFile: %v", err)
	}
	if !strings.Contains(string(data), "budget_minutes: 42") {
		t.Fatalf("unexpected file content: %s", data)
	}
	if _, err := c.ReadRepoFile(context.Background(), owner, repo, "nonexistent.txt"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestSweep_RemovesStaleTmpClone(t *testing.T) {
	c := New(t.TempDir(), "", t.TempDir(), "")
	stale := filepath.Join(c.repoBase("o"), "r.git.tmp-clone")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	// Make it look old.
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(stale, old, old)

	if err := c.Sweep(context.Background(), time.Hour); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale tmp-clone dir not removed")
	}
}

func TestSweepAndEvictionProtectSingleWorktree(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")
	if c.hasActiveWorktrees(bare) {
		t.Fatal("bare repo reported active")
	}
	wt, done, err := c.AddWorktree(t.Context(), "o", "r", 5, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if !c.hasActiveWorktrees(bare) {
		t.Fatal("single worktree was evictable")
	}
	nested := filepath.Join(wt, "wt-child", "sample.tmp-clone")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(filepath.Dir(wt), "wt-stale")
	if err := os.Mkdir(orphan, 0700); err != nil {
		t.Fatal(err)
	}
	if err := c.Sweep(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan survived")
	}
	done()
	if c.hasActiveWorktrees(bare) {
		t.Fatal("stale registration after cleanup")
	}
}

func TestKillableProcessGroupGuardsServer(t *testing.T) {
	selfPID := os.Getpid()
	selfPGID := syscall.Getpgrp()
	for _, tc := range []struct {
		name string
		pid  int
		pgid int
		want bool
	}{
		{"server pid", selfPID, selfPGID + 1000, false},
		{"server process group", selfPID + 1000, selfPGID, false},
		{"init group", selfPID + 1000, 1, false},
		{"kernel group", selfPID + 1000, 0, false},
		{"isolated child group", selfPID + 1000, selfPGID + 1000, true},
	} {
		if got := killableProcessGroup(tc.pid, tc.pgid); got != tc.want {
			t.Errorf("%s: killableProcessGroup(%d, %d) = %v, want %v", tc.name, tc.pid, tc.pgid, got, tc.want)
		}
	}
}

func TestConfiguredRegistry(t *testing.T) {
	seed, _, _ := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	if c.ConfigureRegistry("o/..") == nil {
		t.Fatal("invalid registration")
	}
	for _, slug := range []string{"o/x.git", "o/x.git.lock", "o/x.tmp-clone"} {
		if c.ConfigureRegistry(slug) == nil {
			t.Fatalf("reserved registration path %q accepted", slug)
		}
	}
	if err := c.ConfigureRegistry("o/r"); err != nil {
		t.Fatal(err)
	}
	if c.Registered("o", "other") || !c.Registered("o", "r") {
		t.Fatal("registration mismatch")
	}
	if err := c.Fetch(t.Context(), "o", "r", "fixture"); err != nil {
		t.Fatal(err)
	}
	if !c.IsCloned("o", "r") {
		t.Fatal("clone not installed")
	}
}

func TestGitEnvAllowlist(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "POSTGRES_PASSWORD", "ADMIN_TOKEN", "MASTER_ADMIN_EMAIL", "GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_TOKEN", "GITHUB_WEBHOOK_SECRET", "GH_TOKEN", "GHCR_TOKEN", "OPENAI_API_KEY"} {
		t.Setenv(key, "secret-value")
	}
	t.Setenv("PATH", "/test/bin")
	t.Setenv("HTTPS_PROXY", "https://proxy.example")
	t.Setenv("https_proxy", "https://lower-proxy.example")
	t.Setenv("all_proxy", "socks5://lower-all-proxy.example")
	c := New(t.TempDir(), "/askpass", t.TempDir(), "https://github.com")
	env := c.gitEnv("token-file")
	values := map[string]string{}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		values[key] = value
	}
	for _, key := range []string{"DATABASE_URL", "POSTGRES_PASSWORD", "ADMIN_TOKEN", "MASTER_ADMIN_EMAIL", "GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_TOKEN", "GITHUB_WEBHOOK_SECRET", "GH_TOKEN", "GHCR_TOKEN", "OPENAI_API_KEY"} {
		if _, ok := values[key]; ok {
			t.Fatalf("git environment forwarded %s", key)
		}
	}
	for key, want := range map[string]string{
		"PATH":                   "/test/bin",
		"HOME":                   "/nonexistent",
		"HTTPS_PROXY":            "https://proxy.example",
		"https_proxy":            "https://lower-proxy.example",
		"all_proxy":              "socks5://lower-all-proxy.example",
		"GIT_CONFIG_NOSYSTEM":    "1",
		"GIT_CONFIG_GLOBAL":      "/dev/null",
		"GIT_TERMINAL_PROMPT":    "0",
		"GIT_ASKPASS":            "/askpass",
		"ELYORAA_GIT_TOKEN_FILE": "token-file",
		"ELYORAA_GIT_HOST":       "github.com",
	} {
		if values[key] != want {
			t.Fatalf("git environment %s = %q, want %q (all env: %v)", key, values[key], want, env)
		}
	}
}

func TestTokenDirectoryPermissionsAndStartupSweep(t *testing.T) {
	tokenDir := filepath.Join(t.TempDir(), "tokens")
	if err := os.MkdirAll(tokenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := New(t.TempDir(), "", tokenDir, "")
	stale := filepath.Join(tokenDir, "github-token-stale")
	other := filepath.Join(tokenDir, "other-file")
	for path := range map[string]bool{stale: true, other: true} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SweepStaleTokens(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale token survived startup sweep")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("startup sweep removed an unrelated file")
	}
	info, err := os.Stat(tokenDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("token dir mode = %o, want 700", got)
	}
	tokenFile, cleanup, err := c.WriteTokenFile("token")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Fatal("token cleanup did not remove the token file")
	}
}

func TestWorktreeRefValidation(t *testing.T) {
	for _, ref := range []string{"-x", "", "abc", strings.Repeat("A", 40), strings.Repeat("g", 40)} {
		if validWorktreeRef(ref) {
			t.Fatalf("invalid ref %q accepted", ref)
		}
		if _, _, err := New(t.TempDir(), "", t.TempDir(), "").AddWorktree(t.Context(), "o", "r", 1, ref); err == nil {
			t.Fatalf("AddWorktree accepted invalid ref %q", ref)
		}
	}
	if !validWorktreeRef("HEAD") || !validWorktreeRef(strings.Repeat("a", 40)) || !validWorktreeRef(strings.Repeat("0123456789", 4)) {
		t.Fatal("valid HEAD or lowercase hex SHA rejected")
	}
}

func TestReadRepoFileOutputBound(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	preClone(t, c, seedDir, owner, repo)
	oldLimit := readRepoFileLimit
	readRepoFileLimit = 4
	t.Cleanup(func() { readRepoFileLimit = oldLimit })
	data, err := c.ReadRepoFile(t.Context(), owner, repo, ".elyoraa.yml")
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("oversized default-branch file was not bounded: len=%d err=%v data=%q", len(data), err, data)
	}
}

func TestServerGitCommandHardening(t *testing.T) {
	cmd := serverGitCommand(t.Context(), "-C", "repo", "status")
	argv := strings.Join(cmd.Args, " ")
	for _, want := range []string{"core.hooksPath=/dev/null", "core.fsmonitor=false", "--no-pager"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("server git argv missing %q: %v", want, cmd.Args)
		}
	}
}

func TestRemoveCloneValidatesSlugAndRefusesActiveWorktrees(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")

	if err := c.RemoveClone(t.Context(), "owner", "."); err == nil {
		t.Fatal("dot repository slug accepted")
	}
	wt, done, err := c.AddWorktree(t.Context(), "o", "r", 5, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveClone(t.Context(), "o", "r"); err == nil || !strings.Contains(err.Error(), "active worktrees") {
		t.Fatalf("RemoveClone with active worktree error = %v", err)
	}
	done()
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree cleanup left %s", wt)
	}
	if err := c.RemoveClone(t.Context(), "o", "r"); err != nil {
		t.Fatalf("RemoveClone after worktree cleanup: %v", err)
	}
	if c.IsCloned("o", "r") {
		t.Fatal("bare clone still exists after removal")
	}
	if _, err := os.Stat(c.worktreeBase("o", "r")); !os.IsNotExist(err) {
		t.Fatal("empty worktree base was not removed")
	}
}

func TestRemoveCloneWaitsForRepoLock(t *testing.T) {
	seed, _, _ := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")

	release, err := c.repoLock(t.Context(), bare)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	err = c.RemoveClone(ctx, "o", "r")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("RemoveClone while repo lock held error = %v, want deadline", err)
	}
	release()

	if err := c.RemoveClone(t.Context(), "o", "r"); err != nil {
		t.Fatalf("RemoveClone after lock release: %v", err)
	}
}

func TestRemoveCloneSerializesWithFetchLock(t *testing.T) {
	seed, _, _ := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")

	unlock := c.lockFetch(bare)
	doneCh := make(chan error, 1)
	go func() { doneCh <- c.RemoveClone(context.Background(), "o", "r") }()
	select {
	case err := <-doneCh:
		unlock()
		t.Fatalf("RemoveClone completed while fetch lock held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("RemoveClone after fetch lock release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveClone did not finish after fetch lock release")
	}
}

// A worktree registered in git but created by a process that died must not
// survive Sweep forever — git's registry cannot tell it apart from a live
// one, so the in-process active set is authoritative.
func TestSweepRemovesCrashOrphanedRegisteredWorktree(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")

	// Simulate another (now-dead) process's worktree: registered with git,
	// unknown to this process.
	orphan := filepath.Join(c.worktreeBase("o", "r"), "wt-5-deadbeef00-dead")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, "worktree", "add", "--detach", orphan, sha)
	// Registrations alone are no longer the liveness signal — an unlocked
	// orphan must NOT count as active even before the sweep.
	if c.hasActiveWorktrees(bare) {
		t.Fatal("unlocked orphan counts as active before sweep")
	}
	// A crash also strands the sibling lock file — nobody holds it (the
	// process is dead) but the file itself must not leak forever.
	lockLeftover := worktreeLockPath(orphan)
	if err := os.WriteFile(lockLeftover, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}

	// Age it past the TTL.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	if err := c.Sweep(t.Context(), time.Hour); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("crash-orphaned worktree survived sweep")
	}
	if _, err := os.Stat(lockLeftover); !os.IsNotExist(err) {
		t.Fatal("crash-orphaned .elyoraa-active lock file survived sweep")
	}
	// The git registration must be pruned too, or RemoveClone stays locked out.
	if c.hasActiveWorktrees(bare) {
		t.Fatal("dead registration still blocks clone removal after sweep")
	}
}

// A worktree owned by a live in-process job must survive the same sweep.
func TestSweepKeepsInProcessWorktree(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")

	wt, done, err := c.AddWorktree(t.Context(), "o", "r", 5, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	// Even aged past the TTL, in-process use wins.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(wt, old, old); err != nil {
		t.Fatal(err)
	}
	if err := c.Sweep(t.Context(), time.Hour); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("active in-process worktree deleted by sweep")
	}
}

// RemoveClone must succeed once the dead worktree is gone — the prune inside
// hasActiveWorktrees drops the stale registration.
func TestRemoveCloneAfterPruningDeadWorktree(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")

	orphan := filepath.Join(c.worktreeBase("o", "r"), "wt-9-deadbeef01-dead")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, "worktree", "add", "--detach", orphan, sha)

	// The dead process's directory disappears (crash cleanup, sweep, or
	// manual removal) but the git registration remains.
	if err := os.RemoveAll(orphan); err != nil {
		t.Fatal(err)
	}
	// Prune inside hasActiveWorktrees must clear the stale registration so
	// the removal is not locked out forever.
	if err := c.RemoveClone(t.Context(), "o", "r"); err != nil {
		t.Fatalf("RemoveClone after prune: %v", err)
	}
	if c.IsCloned("o", "r") {
		t.Fatal("clone still present after removal")
	}
}

// A peer replica's live checkout must survive our sweep: replicas share
// WORKSPACE_BASE with the Postgres queue, and the flock is the only
// cross-process liveness signal. Two Cache instances over one workspace
// stand in for two replica processes — flock open-file-description
// semantics make separate opens conflict even in-process.
func TestSweepPreservesPeerLockedWorktree(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	cacheA := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, cacheA, seed, "o", "r")
	// Both caches share one workspace, standing in for two replicas.
	cacheB := New(cacheA.base, "", t.TempDir(), "file://"+seed)
	ctx := context.Background()

	wtPath, cleanup, err := cacheA.AddWorktree(ctx, "o", "r", 1, sha)
	if err != nil {
		t.Fatalf("add worktree: %v", err)
	}
	defer cleanup()

	// Age the worktree past the TTL so only liveness protects it.
	aged := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(wtPath, aged, aged); err != nil {
		t.Fatal(err)
	}

	if err := cacheB.Sweep(ctx, time.Hour); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatal("peer-locked worktree was swept out from under its live user")
	}

	// After the peer finishes, the lock releases and the aged orphan goes.
	cleanup()
	done := false
	for i := 0; i < 50 && !done; i++ {
		if err := cacheB.Sweep(ctx, time.Hour); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		_, err := os.Stat(wtPath)
		done = os.IsNotExist(err)
		if !done {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !done {
		t.Fatal("worktree survived the sweep after its lock was released")
	}
}

// An orphaned lock file leftover from a crash must not count as liveness.
func TestWorktreeHeldElsewhereCrashOrphan(t *testing.T) {
	dir := t.TempDir()
	if worktreeHeldElsewhere(dir) {
		t.Fatal("no lock file — nothing can be held")
	}
	f, err := lockWorktreeFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !worktreeHeldElsewhere(dir) {
		t.Fatal("held lock not detected")
	}
	unlockWorktreeFile(f, dir)
	if worktreeHeldElsewhere(dir) {
		t.Fatal("released lock still counts as held")
	}
	// Simulate the crash leftover: lock file exists but nobody holds it.
	if err := os.WriteFile(dir+".elyoraa-active", []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if worktreeHeldElsewhere(dir) {
		t.Fatal("crash-orphaned lock file counts as held")
	}
}

// FetchPR pulls only the job's PR head and base branch — never every
// branch and every open PR in the repository.
func TestFetchPR_NarrowRefspecs(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	ctx := context.Background()

	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)

	// PR head: commit on a feature branch, push it as refs/pull/7/head.
	gitRun(t, src, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(src, "feature.txt"), []byte("pr change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-m", "feature work")
	prSHA := gitSHA(t, src, "HEAD")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/7/head")

	// Noise that a narrow fetch must NOT pull in: an unrelated branch and
	// a second PR.
	gitRun(t, src, "push", "origin", "HEAD:refs/heads/unrelated")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/99/head")
	gitRun(t, src, "checkout", "main")

	// Move the base branch so the base refspec is observable.
	baseSHA := pushSeedChange(t, src, "base.txt", "v2\n")

	if err := c.FetchPR(ctx, owner, repo, "tok", "main", "", 7); err != nil {
		t.Fatalf("FetchPR: %v", err)
	}

	if got := gitSHA(t, bare, "refs/remotes/origin/pr/7"); got != prSHA {
		t.Fatalf("pr head missing/stale: got %s want %s", got, prSHA)
	}
	if got := gitSHA(t, bare, "refs/heads/main"); got != baseSHA {
		t.Fatalf("base not refreshed: got %s want %s", got, baseSHA)
	}
	cmd := exec.Command("git", "-C", bare, "rev-parse", "--verify", "refs/heads/unrelated")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("unrelated branch fetched by narrow fetch: %s", strings.TrimSpace(string(out)))
	}
	cmd = exec.Command("git", "-C", bare, "rev-parse", "--verify", "refs/remotes/origin/pr/99")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("other PR fetched by narrow fetch: %s", strings.TrimSpace(string(out)))
	}

	// Empty baseRef falls back to HEAD without erroring.
	if err := c.FetchPR(ctx, owner, repo, "tok", "", "", 7); err != nil {
		t.Fatalf("FetchPR empty base: %v", err)
	}
}

// FetchPR on a non-default base still refreshes the default branch — repo
// policy and exclusions are read from it — while never widening to
// unrelated branches or other PRs.
func TestFetchPR_RefreshesDefaultBranch(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	ctx := context.Background()

	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)

	// A develop branch the PR targets.
	gitRun(t, src, "checkout", "-b", "develop")
	if err := os.WriteFile(filepath.Join(src, "dev.txt"), []byte("dev\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-m", "develop work")
	gitRun(t, src, "push", "origin", "develop")
	// What the origin has for develop — local develop moves on with the PR
	// commit below, so capture the pushed value now.
	devSHA := gitSHA(t, src, "HEAD")

	// The PR head on top of develop.
	if err := os.WriteFile(filepath.Join(src, "feature.txt"), []byte("pr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-m", "pr work")
	prSHA := gitSHA(t, src, "HEAD")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/7/head")

	// Noise that must never arrive.
	gitRun(t, src, "push", "origin", "HEAD:refs/heads/unrelated")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/99/head")

	// Advance main AFTER the clone — policy reads must see this.
	gitRun(t, src, "checkout", "main")
	mainSHA := pushSeedChange(t, src, "policy.txt", "enabled: false\n")

	if err := c.FetchPR(ctx, owner, repo, "tok", "develop", "", 7); err != nil {
		t.Fatalf("FetchPR: %v", err)
	}
	if got := gitSHA(t, bare, "refs/heads/main"); got != mainSHA {
		t.Fatalf("default branch not refreshed: got %s want %s", got, mainSHA)
	}
	if got := gitSHA(t, bare, "refs/heads/develop"); got != devSHA {
		t.Fatalf("base branch not refreshed: got %s want %s", got, devSHA)
	}
	if got := gitSHA(t, bare, "refs/remotes/origin/pr/7"); got != prSHA {
		t.Fatalf("pr head missing: got %s want %s", got, prSHA)
	}
	for _, ref := range []string{"refs/heads/unrelated", "refs/remotes/origin/pr/99"} {
		cmd := exec.Command("git", "-C", bare, "rev-parse", "--verify", ref)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("%s fetched by narrow fetch: %s", ref, strings.TrimSpace(string(out)))
		}
	}
}

// Renaming the remote default branch master → main leaves the bare clone's
// HEAD pointing at a deleted ref. The narrow fetch must discover the new
// default via ls-remote, repair HEAD, and still succeed.
func TestFetchPR_DefaultBranchRenamed(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	ctx := context.Background()
	origin := filepath.Join(seedDir, owner, repo+".git")

	// Origin starts with master as default; the cache clones in that state.
	gitRun(t, src, "checkout", "-b", "master")
	gitRun(t, src, "push", "origin", "master")
	gitRun(t, origin, "symbolic-ref", "HEAD", "refs/heads/master")
	gitRun(t, src, "push", "origin", ":main")
	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)
	if got := gitSHA(t, bare, "HEAD"); got == "" {
		t.Fatal("bare HEAD missing")
	}
	out, err := exec.Command("git", "-C", bare, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "master" {
		t.Fatalf("precondition: bare HEAD = %q err %v", strings.TrimSpace(string(out)), err)
	}

	// The rename: master → main on the remote, master deleted. The local
	// main branch still exists from seeding — check it out, don't create it.
	gitRun(t, src, "checkout", "main")
	gitRun(t, src, "push", "origin", "main")
	gitRun(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRun(t, src, "push", "origin", ":master")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/7/head")

	if err := c.FetchPR(ctx, owner, repo, "tok", "main", "", 7); err != nil {
		t.Fatalf("FetchPR after rename: %v", err)
	}
	out, err = exec.Command("git", "-C", bare, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("bare HEAD not repaired: %q err %v", strings.TrimSpace(string(out)), err)
	}
	if got := gitSHA(t, bare, "refs/remotes/origin/pr/7"); got == "" {
		t.Fatal("pr head missing after rename recovery")
	}
}

// Deleting branch release and creating release/1.0 is a D/F conflict the
// narrow fetch cannot repair locally — it must fall back to the full pruned
// fetch and converge.
func TestFetchPR_RefDFConflictFallsBack(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, src, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	ctx := context.Background()
	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)

	// Publish release and get it into the cache clone.
	gitRun(t, src, "checkout", "-b", "release")
	gitRun(t, src, "push", "origin", "release")
	if err := c.Fetch(ctx, owner, repo, "tok"); err != nil {
		t.Fatalf("initial fetch: %v", err)
	}
	if got := gitSHA(t, bare, "refs/heads/release"); got == "" {
		t.Fatal("precondition: release not in bare clone")
	}

	// Replace release with release/1.0 on the remote — the local release
	// ref file blocks the release/ directory hierarchy. The same conflict
	// applies inside src, so push through a temporary branch name.
	gitRun(t, src, "checkout", "-b", "r10")
	gitRun(t, src, "push", "origin", ":release")
	gitRun(t, src, "push", "origin", "r10:refs/heads/release/1.0")
	gitRun(t, src, "push", "origin", "HEAD:refs/pull/7/head")

	if err := c.FetchPR(ctx, owner, repo, "tok", "release/1.0", "", 7); err != nil {
		t.Fatalf("FetchPR with D/F conflict: %v", err)
	}
	if got := gitSHA(t, bare, "refs/heads/release/1.0"); got == "" {
		t.Fatal("release/1.0 missing after fallback")
	}
	cmd := exec.Command("git", "-C", bare, "rev-parse", "--verify", "refs/heads/release")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("stale release ref survived: %s", strings.TrimSpace(string(out)))
	}
	if got := gitSHA(t, bare, "refs/remotes/origin/pr/7"); got == "" {
		t.Fatal("pr head missing after fallback")
	}
}

func TestServerGitCommandIsolatesProcessGroup(t *testing.T) {
	cmd := serverGitCommand(t.Context(), "--version")
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.Cancel == nil {
		t.Fatalf("server git command is not process-group isolated: %+v", cmd.SysProcAttr)
	}
}

// A failed fetch must not move the bare HEAD to the hinted default branch:
// the symref is proof that the branch exists locally, so it is repaired only
// after a successful fetch.
func TestFetchPRDoesNotMoveHEADWhenFetchFails(t *testing.T) {
	owner, repo := "o", "r"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)
	preClone(t, c, seedDir, owner, repo)
	bare := c.barePath(owner, repo)
	out, err := exec.Command("git", "-C", bare, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("precondition HEAD = %q err %v", strings.TrimSpace(string(out)), err)
	}
	// Break the file:// remote after registration. The hint says the default
	// moved, but no successful fetch may validate that claim.
	if err := os.RemoveAll(filepath.Join(seedDir, owner, repo+".git")); err != nil {
		t.Fatal(err)
	}
	if err := c.FetchPR(t.Context(), owner, repo, "tok", "main", "renamed-main", 7); err == nil {
		t.Fatal("FetchPR unexpectedly succeeded with missing remote")
	}
	out, err = exec.Command("git", "-C", bare, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("failed fetch moved HEAD: %q err %v", strings.TrimSpace(string(out)), err)
	}
}

// Under budget, EvictLRU must be a pure no-op — even the worktree prune
// hidden inside its candidate scan must not run without the repo locks.
func TestEvictLRUUnderBudgetDoesNotPruneWorktrees(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	bare := c.barePath("o", "r")
	orphan := filepath.Join(c.worktreeBase("o", "r"), "wt-1-deadbeef00-dead")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, "worktree", "add", "--detach", orphan, sha)
	if err := os.RemoveAll(orphan); err != nil {
		t.Fatal(err)
	}
	before, err := exec.Command("git", "-C", bare, "worktree", "list", "--porcelain").Output()
	if err != nil || !strings.Contains(string(before), orphan) {
		t.Fatalf("precondition missing stale worktree registration: %q, %v", before, err)
	}
	if err := c.EvictLRU(t.Context(), 1); err != nil {
		t.Fatalf("EvictLRU under budget: %v", err)
	}
	after, err := exec.Command("git", "-C", bare, "worktree", "list", "--porcelain").Output()
	if err != nil || !strings.Contains(string(after), orphan) {
		t.Fatalf("under-budget eviction scan pruned worktree metadata: %q, %v", after, err)
	}
}

// Routine worktree cleanup participates in the same clone/fetch exclusion as
// eviction and removal. Otherwise a cleanup can race those operations and
// delete repository metadata underneath them.
func TestWorktreeCleanupWaitsForFetchLock(t *testing.T) {
	seed, _, sha := seedBareRepo(t, "o", "r")
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seed)
	preClone(t, c, seed, "o", "r")
	wt, cleanup, err := c.AddWorktree(t.Context(), "o", "r", 5, sha)
	if err != nil {
		t.Fatal(err)
	}
	bare := c.barePath("o", "r")
	unlock := c.lockFetch(bare)
	done := make(chan struct{})
	go func() { cleanup(); close(done) }()
	select {
	case <-done:
		t.Fatal("cleanup finished while fetch lock was held")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not finish after fetch lock release")
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatal("worktree survived cleanup")
	}
}

func TestFetchRegisteredFuncCloneOnDemand(t *testing.T) {
	owner, repo := "o", "ondemand"
	seedDir, _, _ := seedBareRepo(t, owner, repo)
	c := New(t.TempDir(), "", t.TempDir(), "file://"+seedDir)

	registered := false
	c.SetRegisteredFunc(func(_ context.Context, gotOwner, gotRepo string) (bool, error) {
		return gotOwner == owner && gotRepo == repo && registered, nil
	})
	if err := c.Fetch(context.Background(), owner, repo, "tok"); !errors.Is(err, ErrRepoNotCloned) {
		t.Fatalf("unregistered callback Fetch = %v, want ErrRepoNotCloned", err)
	}
	if c.IsCloned(owner, repo) {
		t.Fatal("unregistered callback Fetch created a clone")
	}

	registered = true
	if err := c.Fetch(context.Background(), owner, repo, "tok"); err != nil {
		t.Fatalf("registered callback Fetch did not clone on demand: %v", err)
	}
	if !c.IsCloned(owner, repo) {
		t.Fatal("registered callback Fetch did not materialize the bare clone")
	}
	out, err := exec.Command("git", "-C", c.barePath(owner, repo), "config", "--get-all", "remote.origin.fetch").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range fetchRefspecs {
		if !strings.Contains(string(out), want) {
			t.Fatalf("on-demand clone missing refspec %q, got: %s", want, out)
		}
	}
}

func TestFetchRegistryLookupErrorFailsClosed(t *testing.T) {
	lookupErr := errors.New("project registry unavailable")
	newCache := func() *Cache {
		c := New(t.TempDir(), "", t.TempDir(), "file://"+t.TempDir())
		c.SetRegisteredFunc(func(context.Context, string, string) (bool, error) {
			return false, lookupErr
		})
		return c
	}

	c := newCache()
	err := c.Fetch(context.Background(), "o", "r", "tok")
	if err == nil || errors.Is(err, ErrRepoNotCloned) || !errors.Is(err, lookupErr) {
		t.Fatalf("Fetch registry lookup error = %v, want wrapped lookup error", err)
	}

	c = newCache()
	err = c.FetchPR(context.Background(), "o", "r", "tok", "main", "main", 7)
	if err == nil || errors.Is(err, ErrRepoNotCloned) || !errors.Is(err, lookupErr) {
		t.Fatalf("FetchPR registry lookup error = %v, want wrapped lookup error", err)
	}
}
