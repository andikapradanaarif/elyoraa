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
		if out, err := repo.read(path, 0, 0); err == nil {
			t.Fatalf("read %q succeeded: %q", path, out)
		}
	}
	if out, err := repo.read("sub/real/config", 0, 0); err != nil || !strings.Contains(out, "safe") {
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
	if err := os.Mkdir(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"config/code.txt": "visible\n", "config/.env.production": "secret\n", "config/id_rsa": "secret\n"} {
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
	out, err := repo.git(context.Background(), []string{"show", "HEAD:config"})
	if err != nil {
		t.Fatalf("git show directory listing: %v", err)
	}
	if !strings.HasPrefix(out, "tree ") || !strings.Contains(out, "code.txt") || strings.Contains(out, ".env.production") || strings.Contains(out, "id_rsa") {
		t.Fatalf("git show directory listing not filtered: %q", out)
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

	pinned, err := startReviewRepo(context.Background(), dir, "0123456789abcdef0123456789abcdef01234567", "1123456789abcdef0123456789abcdef01234567", nil)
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

// A binary file outside the extension list must never earn inspection
// credit: git serves only a "Binary files ... differ" header, which carries
// no reviewable content — the path stays unseen and blocks approval.
func TestBinaryDiffDoesNotCreditInspection(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "a@b.test")
	runGit(t, dir, "config", "user.name", "a")
	commitBin := func(content []byte) string {
		if err := os.WriteFile(filepath.Join(dir, "data.bin"), content, 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "fixture")
		repo := crushRepo{root: dir}
		id, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(id)
	}
	base := commitBin([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01})
	head := commitBin([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x02, 0x03})

	inspect := newInspectionSet()
	pinned := &crushRepo{root: dir, base: base, head: head, changedPaths: map[string]bool{"data.bin": true}, inspect: inspect}
	out, err := pinned.reviewGit(t.Context(), []string{"diff", base + "..." + head, "--", "data.bin"}, 0)
	if err != nil {
		t.Fatalf("binary diff not served at all: %v", err)
	}
	if !strings.Contains(out, "Binary files") && !strings.Contains(out, "GIT binary patch") {
		t.Fatalf("fixture is not a binary diff: %q", out)
	}
	if inspect.has("data.bin") {
		t.Fatal("binary diff credited as inspected code")
	}

	// Control: a genuine text diff on the same layout still earns credit.
	writeText := func(content string) string {
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "text")
		repo := crushRepo{root: dir}
		id, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(id)
	}
	textBase := writeText("first line\n")
	textHead := writeText("first line\nsecond line\n")
	pinned2 := &crushRepo{root: dir, base: textBase, head: textHead, changedPaths: map[string]bool{"notes.txt": true}, inspect: inspect}
	if _, err := pinned2.reviewGit(t.Context(), []string{"diff", textBase + "..." + textHead, "--", "notes.txt"}, 0); err != nil {
		t.Fatalf("text diff not served: %v", err)
	}
	if !inspect.has("notes.txt") {
		t.Fatal("text diff lost inspection credit")
	}
}

// Reading binary content earns no inspection credit either — a NUL-bearing
// page is not reviewable text.
func TestBinaryReadDoesNotCreditInspection(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), append([]byte("header"), 0x00, 0x01, 0x02), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	out, err := repo.read("blob.bin", 0, 0)
	if err != nil || out == "" {
		t.Fatalf("binary read failed outright: %v", err)
	}
	if repo.inspect.has("blob.bin") {
		t.Fatal("binary read credited as inspected code")
	}
}

// A continuation read that skips the binary header must not launder
// inspection credit: the NUL bytes live in line 1, but the detection runs
// on the raw file from offset 0, not the served page.
func TestBinaryReadStartLineSkipsHeaderNoCredit(t *testing.T) {
	dir := t.TempDir()
	content := []byte("line one with NUL\x00 binary header\nline two is plain text\nline three\n")
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), content, 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	out, err := repo.read("blob.bin", 0, 2)
	if err != nil || out == "" {
		t.Fatalf("continuation read failed outright: %v", err)
	}
	if strings.Contains(out[:min(len(out), searchBinaryPrefixBytes)], "\x00") {
		t.Fatal("fixture invalid — NUL leaked into the continuation page")
	}
	if repo.inspect.has("blob.bin") {
		t.Fatal("binary file credited via header-skipping continuation read")
	}
}

// git show of a binary blob must not credit inspection even when the served
// page starts past the binary header.
func TestBinaryShowOffsetPageNoCredit(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "a@b.test")
	runGit(t, dir, "config", "user.name", "a")
	blob := append([]byte("PNG\x00\x01\x02 binary header\n"), []byte(strings.Repeat("x", 3000))...)
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), blob, 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "fixture")
	repo := crushRepo{root: dir}
	headOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(headOut)
	inspect := newInspectionSet()
	pinned := &crushRepo{root: dir, base: head, head: head, changedPaths: map[string]bool{"data.bin": true}, inspect: inspect}
	// Page past the binary header line: the continuation carries no NUL
	// bytes at all, so a page-based check would credit the read. Only
	// checking the raw blob catches it.
	headerLen := int64(len("PNG\x00\x01\x02 binary header\n"))
	page, err := pinned.reviewGit(t.Context(), []string{"show", head + ":data.bin"}, headerLen+5)
	if err != nil || page == "" {
		t.Fatalf("binary show not served at offset: %v", err)
	}
	if strings.Contains(page, "\x00") {
		t.Fatal("fixture invalid — NUL leaked into the continuation page")
	}
	if inspect.has("data.bin") {
		t.Fatal("binary blob credited via offset show page")
	}
}

// A NUL byte near the end of the raw detection window is pushed past it in
// the line-numbered page — the raw-file check must still catch it.
func TestBinaryNulNearWindowEdgeNoCredit(t *testing.T) {
	dir := t.TempDir()
	// One short line first (its line-number prefix inflates the page), then
	// padding so the NUL lands just inside the raw 8 KiB window.
	var buf []byte
	buf = append(buf, []byte("intro\n")...)
	for len(buf) < 8190 {
		buf = append(buf, 'x')
	}
	buf = append(buf, 0x00, '\n')
	if err := os.WriteFile(filepath.Join(dir, "edge.bin"), buf, 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := startCrushRepo(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err := repo.read("edge.bin", 0, 0); err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if repo.inspect.has("edge.bin") {
		t.Fatal("binary file credited — NUL at the window edge escaped detection")
	}
}

func TestCrushSensitivePathCoverage(t *testing.T) {
	for _, path := range []string{
		".env", ".env.local", ".env.production", "prod.env", "prod.env.local", "secrets/service.env.yaml",
		"cert.p12", "cert.pfx", "cert.p8", "ssh/id_rsa", ".npmrc", ".netrc",
	} {
		if !crushSensitivePath(path) {
			t.Errorf("%q not blocked", path)
		}
	}
	for _, path := range []string{".env.example", ".env.sample", ".env.template", ".env.dist", "api.env.example", "docs/api.env.sample", "docs/env.example", "code.txt"} {
		if crushSensitivePath(path) {
			t.Errorf("%q incorrectly blocked", path)
		}
	}
}

// Mode-only and truly empty non-binary diffs carry no hidden text. When the
// pinned git read succeeds cleanly they satisfy inspection credit; binary
// diffs remain excluded by TestBinaryDiffDoesNotCreditInspection.
func TestModeOnlyAndEmptyDiffsCreditInspection(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "a@b.test")
	runGit(t, dir, "config", "user.name", "a")
	if err := os.WriteFile(filepath.Join(dir, "script.sh"), []byte("#!/bin/sh\necho ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	repo := crushRepo{root: dir}
	baseOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(baseOut)
	if err := os.Chmod(filepath.Join(dir, "script.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "mode")
	headOut, err := repo.git(t.Context(), []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(headOut)

	inspect := newInspectionSet()
	pinned := &crushRepo{root: dir, base: base, head: head, changedPaths: map[string]bool{"script.sh": true}, inspect: inspect}
	out, err := pinned.reviewGit(t.Context(), []string{"diff", base + "..." + head, "--", "script.sh"}, 0)
	if err != nil {
		t.Fatalf("mode-only diff not served: %v", err)
	}
	if strings.Contains(out, "\n@@ ") {
		t.Fatalf("fixture is not mode-only: %q", out)
	}
	if !inspect.has("script.sh") {
		t.Fatal("mode-only non-binary diff did not earn inspection credit")
	}

	inspect = newInspectionSet()
	pinned = &crushRepo{root: dir, base: head, head: head, changedPaths: map[string]bool{"script.sh": true}, inspect: inspect}
	out, err = pinned.reviewGit(t.Context(), []string{"diff", head + "..." + head, "--", "script.sh"}, 0)
	if err != nil || out != "" {
		t.Fatalf("empty diff not served cleanly: out=%q err=%v", out, err)
	}
	if !inspect.has("script.sh") {
		t.Fatal("empty non-binary diff did not earn inspection credit")
	}
}
