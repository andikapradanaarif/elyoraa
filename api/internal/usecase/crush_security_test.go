package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCrushRepoRejectsTraversalAndSymlinkedAncestors(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub", "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "real", "config"), []byte("safe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	for _, path := range []string{
		"sub/link/../config",
		"sub/../sub/real/config",
		"sub//real/config",
		"./sub/real/config",
		"sub/link/config",
	} {
		if out, err := repo.read(path, 0); err == nil {
			t.Fatalf("read %q succeeded: %q", path, out)
		}
	}
	if out, err := repo.read("sub/real/config", 0); err != nil || !strings.Contains(out, "safe") {
		t.Fatalf("valid file rejected: %q, %v", out, err)
	}
}

func TestVerifyWorktreeLineRejectsSymlinkedParent(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "file.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyWorktreeLine(dir, "real/file.go", 1, "package main"); !ok {
		t.Fatal("valid direct file was not verified")
	}
	if _, ok := verifyWorktreeLine(dir, "link/file.go", 1, "package main"); ok {
		t.Fatal("symlinked parent directory was verified")
	}
}

func TestCrushRepoSearchBoundsAndDirectoryBoundary(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"src", "src2"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "hit.go"), []byte("needle\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "binary.bin"), []byte{'n', 0, 'e', 'e', 'd', 'l', 'e'}, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	out, err := repo.call(context.Background(), "search", json.RawMessage(`{"pattern":"needle","path":"src"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "src/hit.go:1:needle") {
		t.Fatalf("search missed in-scope file: %q", out)
	}
	if strings.Contains(out, "src2/") || strings.Contains(out, "binary.bin") {
		t.Fatalf("search crossed a directory boundary or scanned binary content: %q", out)
	}

	listed, err := repo.call(context.Background(), "list_files", json.RawMessage(`{"path":"src"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed, "src/hit.go") || strings.Contains(listed, "src2/") {
		t.Fatalf("list_files crossed a directory boundary: %q", listed)
	}

	longPattern := strings.Repeat("a", searchMaxPatternBytes+1)
	if _, err := repo.call(context.Background(), "search", json.RawMessage(`{"pattern":"`+longPattern+`"}`)); err == nil {
		t.Fatal("overlong search pattern accepted")
	}

	oldCap := searchMaxScanBytes
	searchMaxScanBytes = 1
	t.Cleanup(func() { searchMaxScanBytes = oldCap })
	out, err = repo.call(context.Background(), "search", json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[truncated;") {
		t.Fatalf("byte cap did not truncate search: %q", out)
	}

	oldTimeout := searchCallTimeout
	searchCallTimeout = 0
	t.Cleanup(func() { searchCallTimeout = oldTimeout })
	if _, err := repo.call(context.Background(), "search", json.RawMessage(`{"pattern":"needle"}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("search did not enforce its call timeout: %v", err)
	}
}

func TestCrushRepoGitObjectAndListingPolicy(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	for name, body := range map[string]string{"code.txt": "visible\n", ".env.local": "secret\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	repo, err := startCrushRepo(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	for _, args := range [][]string{
		{"show", ":0:.env.local"},
		{"rev-parse", "--show-toplevel"},
		{"blame", "code.txt"},
	} {
		if out, err := repo.git(context.Background(), args); err == nil {
			t.Fatalf("unsafe git %v succeeded: %s", args, out)
		}
	}

	for _, args := range [][]string{{"ls-files"}, {"ls-tree", "HEAD"}} {
		out, err := repo.git(context.Background(), args)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		if !strings.Contains(out, "code.txt") || strings.Contains(out, ".env.local") {
			t.Fatalf("git %v sensitive listing filter wrong: %q", args, out)
		}
	}
	if out := filterSensitiveGitListing("ls-files", "\".env.local\"\ncode.txt\n"); strings.Contains(out, ".env.local") || !strings.Contains(out, "code.txt") {
		t.Fatalf("quoted ls-files sensitive path survived: %q", out)
	}
	if out := filterSensitiveGitListing("ls-tree", "100644 blob abcdef\t\".env.local\"\n100644 blob abcdef\tcode.txt\n"); strings.Contains(out, ".env.local") || !strings.Contains(out, "code.txt") {
		t.Fatalf("quoted ls-tree sensitive path survived: %q", out)
	}
}

func TestCrushSyncVisibilityAndCallCap(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	repo, err := startCrushRepo(context.Background(), dir, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	toolNames := func(tools []any) string {
		names := make([]string, 0, len(tools))
		for _, tool := range tools {
			names = append(names, tool.(map[string]any)["name"].(string))
		}
		return strings.Join(names, ",")
	}
	if !strings.Contains(toolNames(repo.crushRepoTools()), "sync") {
		t.Fatal("non-review tools/list omitted sync")
	}
	for i := 0; i < 2; i++ {
		if _, err := repo.call(context.Background(), "sync", json.RawMessage(`{}`)); err != nil {
			t.Fatalf("sync call %d: %v", i+1, err)
		}
	}
	if _, err := repo.call(context.Background(), "sync", json.RawMessage(`{}`)); err == nil {
		t.Fatal("third sync call in one run succeeded")
	}
	if calls != 2 {
		t.Fatalf("sync function invoked %d times, want 2", calls)
	}

	pinnedCalls := 0
	pinned, err := startReviewRepo(context.Background(), dir, func(context.Context) error {
		pinnedCalls++
		return nil
	}, &reviewProgress{})
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if strings.Contains(toolNames(pinned.crushRepoTools()), "sync") {
		t.Fatal("pinned review tools/list exposed sync")
	}
	if _, err := pinned.call(context.Background(), "sync", json.RawMessage(`{}`)); err == nil {
		t.Fatal("pinned review sync call succeeded")
	}
	if pinnedCalls != 0 {
		t.Fatal("pinned review invoked repository sync")
	}

	type crushPolicy struct {
		Permissions struct {
			AllowedTools []string `json:"allowed_tools"`
		} `json:"permissions"`
		Hooks map[string][]struct {
			Command string `json:"command"`
		} `json:"hooks"`
	}
	var policy crushPolicy
	readPolicy := func(repo *crushRepo) {
		t.Helper()
		dir := t.TempDir()
		if err := writeCrushConfig(dir, repo); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "crush.json"))
		if err != nil {
			t.Fatal(err)
		}
		policy = crushPolicy{}
		if err := json.Unmarshal(raw, &policy); err != nil {
			t.Fatal(err)
		}
	}
	readPolicy(repo)
	allowed := strings.Join(policy.Permissions.AllowedTools, ",")
	if !strings.Contains(allowed, "mcp__elyoraa__sync") || !strings.Contains(policy.Hooks["PreToolUse"][0].Command, "mcp__elyoraa__sync") {
		t.Fatal("non-review policy omitted sync")
	}
	readPolicy(pinned)
	allowed = strings.Join(policy.Permissions.AllowedTools, ",")
	if strings.Contains(allowed, "mcp__elyoraa__sync") || strings.Contains(policy.Hooks["PreToolUse"][0].Command, "mcp__elyoraa__sync") {
		t.Fatal("pinned review policy exposed sync")
	}
}

func TestCrushMemoryUnavailableWithoutRepoIsolation(t *testing.T) {
	t.Setenv("MEM0_API_KEY", "memory-secret")
	dir := t.TempDir()
	repo := &crushRepo{url: "http://127.0.0.1:0/mcp", token: "fixture"}
	if err := writeCrushConfig(dir, repo); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "crush.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "mem0") || strings.Contains(string(b), "mcp__mem0__*") {
		t.Fatalf("unscoped remote memory must not be attached: %s", b)
	}
}
