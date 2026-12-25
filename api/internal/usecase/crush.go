package usecase

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// Crush's permissions are tool-level, not Devin's path/command deny rules.
// Disable native tools and expose only server-enforced repository operations.
// Keep in sync with allToolNames in the pinned Crush fork.
var crushDisabledTools = []string{
	"agent", "agent_dispatch", "agent_send", "agent_status", "agent_stop",
	"bash", "crush_info", "crush_logs", "job_output", "job_kill", "job_list", "terminal", "download",
	"edit", "multiedit", "lsp_diagnostics", "lsp_references", "lsp_restart",
	"lsp_symbols", "lsp_definition", "lsp_call_hierarchy", "lsp_rename",
	"lsp_replace_symbol", "fetch", "agentic_fetch", "glob", "grep", "ls",
	"question", "sourcegraph", "todos", "view", "write", "list_mcp_resources",
	"read_mcp_resource", "map", "recall", "notebook_recall", "notebook_search",
}

// elyoraaCoderPrompt replaces Crush's built-in ~20 KB coder system prompt.
// The stock prompt instructs a general-purpose coding agent — editing files,
// running shell commands, writing tests — that actively conflicts with the
// review task and burns input tokens on every single turn. This override is
// deliberately concise: the user prompt carries the actual task.
const elyoraaCoderPrompt = `You are Elyoraa, a read-only code reviewer. Use only the mcp__elyoraa__* repository tools. Never edit, create, or delete files; never run shell or test commands; no other tools exist. Follow the user prompt's output format exactly.`

// writeCrushConfig writes the closed per-job tool policy. Remote mem0 is
// deliberately not attached: one MEM0_API_KEY is not scoped by repository, and
// a tool-name hook cannot enforce per-repo arguments. Until memory has server-
// enforced repo isolation, it is unavailable to every job type.
func writeCrushConfig(dir string, repo *crushRepo) error {
	coderPath := filepath.Join(dir, "coder.md")
	if err := os.WriteFile(coderPath, []byte(elyoraaCoderPrompt+"\n"), 0o600); err != nil {
		return err
	}
	settings := map[string]any{}
	settings["options"] = map[string]any{
		"disabled_tools": crushDisabledTools,
		"context_paths":  []string{}, "global_context_paths": []string{},
		"skills_paths": []string{}, "disable_metrics": true, "auto_lsp": false,
		"disable_provider_auto_update": true, "project_index": false,
		"notebook_hydration": false, "progress": false,
		// The hidden stock coder prompt conflicts with read-only review work
		// and inflates every request; the override pins the role.
		"prompts": map[string]string{"coder": coderPath},
		// Memory and subagent machinery is unreachable for a review job: no
		// cross-run state, no delegated agents, no notebook.
		"disable_subagents": true, "session_memory": false,
		"failure_memory": false, "referent_memory": false,
		"notebook_enabled": false,
		// Pin the fork's experimental arms off so a future default flip
		// can't change run behavior under a review job.
		"edge_advisor": false, "evidence_gate": false, "fresh_review": false,
		"find_bugs_review": false, "fold_turns": false, "fold_segments": false,
	}
	allowed := []string{
		"mcp__elyoraa__read_file", "mcp__elyoraa__list_files", "mcp__elyoraa__search", "mcp__elyoraa__git",
	}
	if repo.sync != nil {
		allowed = append(allowed, "mcp__elyoraa__sync")
	}
	settings["permissions"] = map[string]any{"allowed_tools": allowed}
	settings["mcp"] = map[string]any{"elyoraa": map[string]any{
		"type": "http", "url": repo.url, "sessionless": true,
		"headers": map[string]string{"Authorization": "Bearer " + repo.token},
	}}
	// A closed tool boundary also covers new native tools in later fork builds
	// and additional MCP servers in the user's trusted global configuration.
	settings["hooks"] = map[string]any{"PreToolUse": []any{map[string]any{
		"name": "elyoraa-repository-only", "timeout": 5, "on_error": "deny",
		"command": `case "$CRUSH_TOOL_NAME" in ` + strings.Join(allowed, "|") + `) exit 0 ;; *) echo 'Tool unavailable in elyoraa review mode' >&2; exit 2 ;; esac`,
	}}}

	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "crush.json"), b, 0o600)
}

// crushRepo implements the small stateless Streamable HTTP MCP subset needed
// by Crush. The bearer token and listener live only for this run.
type crushRepo struct {
	url, token, root string
	server           *http.Server
	rootFS           *os.Root
	sync             func(context.Context) error
	syncCalls        atomic.Int64
	toolCalls        atomic.Int64

	// Pinned review mode: when base/head are set, the git tool is restricted
	// to the PR's exact revisions — diff BASE...HEAD -- path and
	// show BASE:path / show HEAD:path. No log, blame, or commit metadata:
	// author and history are bias the review must never see.
	base, head   string
	changedPaths map[string]bool
	diffMu       sync.Mutex
	diffPath     string
	diffBody     string

	// inspect records which repo paths the model actually looked at —
	// shared across retry attempts so one attempt's reading counts for the
	// whole phase. Approval gating uses it to distinguish "diff omitted
	// from the prompt but inspected via tools" from "never seen at all".
	inspect *inspectionSet
}

type inspectionSet struct {
	mu    sync.Mutex
	paths map[string]bool
}

func newInspectionSet() *inspectionSet {
	return &inspectionSet{paths: map[string]bool{}}
}

func (s *inspectionSet) add(path string) {
	if s == nil || path == "" {
		return
	}
	s.mu.Lock()
	s.paths[path] = true
	s.mu.Unlock()
}

func (s *inspectionSet) union(other *inspectionSet) {
	if other == nil || other == s {
		return
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for path := range other.paths {
		s.paths[path] = true
	}
}

func (s *inspectionSet) has(path string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paths[path]
}

func startCrushRepo(ctx context.Context, worktree string, sync func(context.Context) error) (*crushRepo, error) {
	return newCrushRepo(ctx, worktree, sync, "", "", nil)
}

// startReviewRepo starts the MCP server for a review job: pinned read-only
// git against base/head, no sync (the worktree is already pinned).
func startReviewRepo(ctx context.Context, worktree, base, head string, changedPaths map[string]bool) (*crushRepo, error) {
	return newCrushRepo(ctx, worktree, nil, base, head, changedPaths)
}

func newCrushRepo(ctx context.Context, worktree string, sync func(context.Context) error, base, head string, changedPaths map[string]bool) (*crushRepo, error) {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		_ = root.Close()
		_ = listener.Close()
		return nil, err
	}
	r := &crushRepo{url: "http://" + listener.Addr().String() + "/mcp", token: hex.EncodeToString(token[:]), root: worktree, rootFS: root, sync: sync, base: base, head: head, changedPaths: changedPaths, inspect: newInspectionSet()}
	r.server = &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = r.server.Serve(listener) }()
	return r, nil
}

func (r *crushRepo) pinned() bool { return r.base != "" && r.head != "" }

func (r *crushRepo) Close() { _ = r.server.Close(); _ = r.rootFS.Close() }

func (r *crushRepo) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Authorization") != "Bearer "+r.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var call struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&call); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	if len(call.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch call.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(call.Params, &params)
		result = map[string]any{"protocolVersion": params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "elyoraa", "version": "1.0.0"}}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": r.crushRepoTools()}
	case "tools/call":
		r.toolCalls.Add(1)
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		var out string
		err := json.Unmarshal(call.Params, &params)
		if err == nil {
			out, err = r.call(req.Context(), params.Name, params.Arguments)
		}
		if err != nil {
			out = err.Error()
		}
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": out}}, "isError": err != nil}
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
}

func (r *crushRepo) crushRepoTools() []any {
	definitions := []struct {
		name, description string
		properties        map[string]any
	}{
		{"read_file", "Read a repository-relative file with 1-based line numbers (one page of up to 1,000 lines). Optional start_line (1-indexed, preferred) or byte offset continues a long file.", map[string]any{"path": map[string]string{"type": "string"}, "start_line": map[string]string{"type": "integer"}, "offset": map[string]string{"type": "integer"}}},
		{"list_files", "List repository files. Optional path filters by prefix.", map[string]any{"path": map[string]string{"type": "string"}}},
		{"search", "Search repository text using a Go regular expression. Optional path filters by prefix.", map[string]any{"pattern": map[string]string{"type": "string"}, "path": map[string]string{"type": "string"}}},
		{"git", "Read Git history with argv, no shell. Use diff BASE...HEAD -- file or diff --stat BASE...HEAD with full commit IDs, show SHA:path, log without patches, status, ls-files, ls-tree, rev-parse or merge-base. Mutations, remote commands, external diff/textconv, and arbitrary flags are prohibited.", map[string]any{"args": map[string]any{"type": "array", "items": map[string]string{"type": "string"}}}},
		{"sync", "Refresh this repository's refs using server-held credentials.", map[string]any{}},
	}
	var tools []any
	for _, d := range definitions {
		if d.name == "sync" && r.sync == nil {
			continue
		}
		if d.name == "git" {
			if r.pinned() {
				d.description = "Only pinned PR content: [diff, BASE...HEAD, --, path] or [show, SHA:path] with the supplied base or head SHA. Optional offset continues a long diff."
			}
			// Paging applies to both pinned and unpinned output — log -p on
			// deep history is unbounded either way.
			d.properties["offset"] = map[string]string{"type": "integer"}
		}
		tools = append(tools, map[string]any{"name": d.name, "description": d.description, "inputSchema": map[string]any{"type": "object", "properties": d.properties, "additionalProperties": false}})
	}
	return tools
}

func crushSensitivePath(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		lower := strings.ToLower(part)
		// Benign committed templates document the variable schema without
		// holding secrets; real environment files stay blocked.
		if strings.HasSuffix(lower, ".env.example") || strings.HasSuffix(lower, ".env.sample") || strings.HasSuffix(lower, ".env.template") || strings.HasSuffix(lower, ".env.dist") {
			continue
		}
		if part == ".." || lower == ".git" || lower == ".env" || strings.HasSuffix(lower, ".env") || strings.HasPrefix(lower, ".env.") || strings.Contains(lower, ".env.") ||
			strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".pfx") || strings.HasSuffix(lower, ".p8") ||
			lower == "id_rsa" || lower == ".npmrc" || lower == ".netrc" {
			return true
		}
	}
	return filepath.IsAbs(path)
}

// validatedRepoPath rejects traversal and ambiguous path syntax before any
// cleaning. fs.ValidPath is deliberately evaluated on the slash-normalized raw
// input: paths such as sub/link/../config must be rejected, not cleaned into a
// seemingly benign descendant before the per-component symlink check.
func validatedRepoPath(path string, allowEmpty bool) (string, error) {
	if path == "" {
		if allowEmpty {
			return "", nil
		}
		return "", errors.New("path is required")
	}
	slash := filepath.ToSlash(path)
	if !fs.ValidPath(slash) {
		return "", errors.New("path is not allowed")
	}
	return filepath.Clean(path), nil
}

func validatedRepoFilePath(path string) (string, error) {
	clean, err := validatedRepoPath(path, false)
	if err != nil {
		return "", err
	}
	if crushSensitivePath(clean) {
		return "", errors.New("path is not allowed")
	}
	return clean, nil
}

// openRepoFile opens a regular repository file after proving that every
// ancestor and the leaf are non-symlinks. The same validated path is used for
// the checks and the open, so internal symlink aliases cannot redirect reads.
func openRepoFile(root *os.Root, path string) (*os.File, fs.FileInfo, error) {
	clean, err := validatedRepoFilePath(path)
	if err != nil {
		return nil, nil, err
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	for i := range parts {
		info, err := root.Lstat(filepath.Join(parts[:i+1]...))
		if err != nil {
			return nil, nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.New("symlinks are not allowed")
		}
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("not a regular file")
	}
	return f, info, nil
}

const (
	// Every model-facing tool page stays safely below Crush's 50 KiB /
	// 2,000-line truncation ceiling so no content is ever silently hidden.
	toolPageBytes = 32 << 10
	toolPageLines = 1000
)

// read serves one line-numbered page of a repository file. Lines are
// 1-indexed; start_line is the preferred addressing mode, while offset is a
// byte offset for exact continuation. Either way the page stops cleanly on a
// line boundary at 32 KiB or 1,000 lines — whichever hits first — and the
// continuation hint names the exact next unread line or byte, so no line is
// ever hidden or skipped.
func (r *crushRepo) read(path string, offset int64, startLine int64) (string, error) {
	if offset < 0 || startLine < 0 {
		return "", errors.New("path or offset is not allowed")
	}
	f, _, err := openRepoFile(r.rootFS, path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	// Binary detection belongs to the raw file, never the served page:
	// line-number prefixes inflate the output past the detection window,
	// and a start_line/offset continuation can skip the binary header
	// entirely. ReadAt leaves the file position untouched for the paging
	// logic below.
	head := make([]byte, searchBinaryPrefixBytes)
	headN, _ := f.ReadAt(head, 0)
	isBinary := binaryFilePrefix(string(head[:headN]))

	if startLine > 0 {
		scanner := bufio.NewReader(f)
		for skipped := int64(1); skipped < startLine; skipped++ {
			if _, _, err := readLineBounded(scanner); err != nil {
				if errors.Is(err, io.EOF) {
					return "", fmt.Errorf("start_line %d beyond end of file", startLine)
				}
				return "", err
			}
		}
		page, err := readPage(scanner, startLine, true, 0)
		if err == nil && page != "" && !isBinary {
			r.inspect.add(filepath.ToSlash(filepath.Clean(path)))
		}
		return page, err
	}
	lineNo := int64(1)
	byteMode := offset > 0
	if byteMode {
		counted, err := countNewlines(f, offset)
		if err != nil {
			return "", err
		}
		lineNo = counted + 1
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	// A fresh read continues by line number — the natural coordinate of the
	// numbered output. Only a byte-addressed read continues by byte offset.
	page, err := readPage(bufio.NewReader(f), lineNo, !byteMode, offset)
	if err == nil && page != "" && !isBinary {
		r.inspect.add(filepath.ToSlash(filepath.Clean(path)))
	}
	return page, err
}

// countNewlines counts newline bytes in the first upto bytes of f, reading
// from the start. The caller re-seeks afterwards.
func countNewlines(f *os.File, upto int64) (int64, error) {
	var n, read int64
	buf := make([]byte, 32<<10)
	for read < upto {
		want := int64(len(buf))
		if upto-read < want {
			want = upto - read
		}
		m, err := f.Read(buf[:want])
		for i := 0; i < m; i++ {
			if buf[i] == '\n' {
				n++
			}
		}
		read += int64(m)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return n, nil
			}
			return n, err
		}
	}
	return n, nil
}

// readPage emits numbered lines from reader until a budget forces a stop at
// a line boundary. The server is stateless, so the continuation hint simply
// names the first unemitted position: the next line number in line mode, or
// the byte offset of the next line start in byte mode. A single line larger
// than the page budget can never fit any page — it is hard-truncated with an
// explicit marker rather than silently dropped.
// readLineBounded reads one line like ReadBytes('\n') but never retains
// more than toolPageBytes+1 bytes: the remainder of an oversized line is
// discarded while the exact consumed byte count is still tracked, so
// byte-offset continuations stay truthful without multi-megabyte
// allocations for a single minified line.
func readLineBounded(reader *bufio.Reader) (line []byte, consumed int64, err error) {
	var buf []byte
	for {
		frag, ferr := reader.ReadSlice('\n')
		consumed += int64(len(frag))
		if room := toolPageBytes + 1 - len(buf); room > 0 {
			buf = append(buf, frag[:min(len(frag), room)]...)
		}
		switch {
		case errors.Is(ferr, bufio.ErrBufferFull):
			continue
		case ferr != nil:
			// io.EOF still carries the final newline-less bytes, matching
			// ReadBytes semantics.
			return buf, consumed, ferr
		default:
			return buf, consumed, nil
		}
	}
}

func readPage(reader *bufio.Reader, lineNo int64, byLine bool, startOffset int64) (string, error) {
	var out strings.Builder
	lines := 0
	consumed := int64(0)
	truncated := false
	for !truncated {
		line, lineBytes, err := readLineBounded(reader)
		if len(line) > 0 {
			text := strings.TrimRight(string(line), "\r\n")
			numbered := fmt.Sprintf("%d: %s\n", lineNo, text)
			switch {
			case lines >= toolPageLines, out.Len()+len(numbered) > toolPageBytes && lines > 0:
				truncated = true
			case out.Len()+len(numbered) > toolPageBytes:
				// The very first line already exceeds the budget: emit a
				// hard-truncated prefix and continue past the whole line.
				room := toolPageBytes - out.Len() - 80
				if room < 0 {
					room = 0
				}
				for room > 0 && len(text) > room && !utf8.RuneStart(text[room]) {
					room--
				}
				if room > len(text) {
					room = len(text)
				}
				fmt.Fprintf(&out, "%d: %s\n[line exceeds page budget; remainder omitted]\n", lineNo, text[:room])
				lines++
				consumed += lineBytes
				lineNo++
				truncated = true
			default:
				out.WriteString(numbered)
				lines++
				consumed += lineBytes
				lineNo++
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if truncated {
					// The final newline-less line hit a page limit and was
					// never emitted. Without the continuation note its
					// content silently vanishes — the next page can still
					// pick it up from the un-emitted position.
					if byLine {
						fmt.Fprintf(&out, "[truncated; continue with start_line=%d]", lineNo)
					} else {
						fmt.Fprintf(&out, "[truncated; continue with offset=%d]", startOffset+consumed)
					}
				}
				return out.String(), nil
			}
			return "", err
		}
		if truncated {
			if byLine {
				fmt.Fprintf(&out, "[truncated; continue with start_line=%d]", lineNo)
			} else {
				fmt.Fprintf(&out, "[truncated; continue with offset=%d]", startOffset+consumed)
			}
			return out.String(), nil
		}
	}
	return out.String(), nil
}

var (
	searchMaxPatternBytes   = 512
	searchMaxScanBytes      = int64(32 << 20)
	searchCallTimeout       = 15 * time.Second
	searchBinaryPrefixBytes = 8192
)

func binaryFilePrefix(body string) bool {
	n := min(len(body), searchBinaryPrefixBytes)
	return strings.IndexByte(body[:n], 0) >= 0
}

func (r *crushRepo) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var p struct {
		Path, Pattern string
		Offset        int64
		StartLine     int64 `json:"start_line"`
		Args          []string
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", err
	}
	switch name {
	case "read_file":
		return r.read(p.Path, p.Offset, p.StartLine)
	case "sync":
		if r.sync == nil {
			return "", errors.New("sync unavailable")
		}
		if r.syncCalls.Add(1) > 2 {
			return "", errors.New("sync call limit exceeded")
		}
		if err := r.sync(ctx); err != nil {
			return "", err
		}
		return "Repository refs refreshed.", nil
	case "git":
		if r.pinned() {
			return r.reviewGit(ctx, p.Args, p.Offset)
		}
		out, err := r.modelGit(ctx, p.Args)
		if err != nil {
			return "", err
		}
		// Unpinned history output pages like a diff: log -p and friends
		// otherwise return unbounded output in one shot.
		return diffPage(out, p.Offset)
	case "list_files", "search":
		cleanPrefix, err := validatedRepoPath(p.Path, true)
		if err != nil || crushSensitivePath(cleanPrefix) {
			return "", errors.New("path is not allowed")
		}
		prefix := filepath.ToSlash(cleanPrefix)
		if prefix == "." {
			prefix = ""
		}
		var pattern *regexp.Regexp
		searchCtx := ctx
		cancel := context.CancelFunc(func() {})
		if name == "search" {
			if len(p.Pattern) > searchMaxPatternBytes {
				return "", errors.New("search pattern is too long")
			}
			pattern, err = regexp.Compile(p.Pattern)
			if err != nil {
				return "", err
			}
			searchCtx, cancel = context.WithTimeout(ctx, searchCallTimeout)
		}
		defer cancel()

		var out strings.Builder
		count := 0
		outLines := 0
		scanned := int64(0)
		truncated := false
		// searchPerFileCap bounds scanning of any single file. Matches past
		// the cap are reported as truncated rather than silently missing.
		const searchPerFileCap = int64(2 << 20)
		pageFull := func() bool { return out.Len() >= toolPageBytes || outLines >= toolPageLines }
		err = filepath.WalkDir(r.root, func(path string, entry os.DirEntry, walkErr error) error {
			if err := searchCtx.Err(); err != nil {
				return err
			}
			if pageFull() || count >= 10000 || scanned >= searchMaxScanBytes {
				truncated = true
				return filepath.SkipAll
			}
			if walkErr != nil {
				return nil
			}
			rel, err := filepath.Rel(r.root, path)
			if err != nil {
				return err
			}
			if crushSensitivePath(rel) || entry.Type()&os.ModeSymlink != 0 {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			inScope := prefix == "" || relSlash == prefix || strings.HasPrefix(relSlash, prefix+"/")
			if entry.IsDir() {
				ancestorOfScope := relSlash == "." || prefix != "" && strings.HasPrefix(prefix, relSlash+"/")
				if !inScope && !ancestorOfScope {
					return filepath.SkipDir
				}
				return nil
			}
			if !inScope {
				return nil
			}
			count++
			if pattern == nil {
				fmt.Fprintln(&out, relSlash)
				outLines++
				return nil
			}
			// Stream-scan: matches deep inside large files are found, and a
			// file past the per-file cap truncates truthfully.
			f, _, err := openRepoFile(r.rootFS, rel)
			if err != nil {
				return nil
			}
			// The limit reader keeps a single gigantic line from blowing
			// memory: ReadBytes allocates the whole line otherwise. +1 so
			// the per-file cap check below still fires truthfully.
			reader := bufio.NewReader(io.LimitReader(f, searchPerFileCap+1))
			fileBytes := int64(0)
			lineNo := 0
			binaryScan := int64(0)
			for {
				line, readErr := reader.ReadBytes('\n')
				if len(line) > 0 {
					fileBytes += int64(len(line))
					lineNo++
					if binaryScan < int64(searchBinaryPrefixBytes) {
						binaryScan += int64(len(line))
						if binaryFilePrefix(string(line)) {
							scanned += fileBytes
							_ = f.Close()
							return nil
						}
					}
					if fileBytes > searchPerFileCap {
						truncated = true
						scanned += fileBytes
						_ = f.Close()
						return nil
					}
					matched := strings.TrimRight(string(line), "\r\n")
					if len(matched) > 1024 {
						// One minified line must not eat the whole page nor
						// hide later matches in other files.
						cut := 1024
						for cut > 0 && !utf8.RuneStart(matched[cut]) {
							cut--
						}
						matched = matched[:cut] + "..."
					}
					if pattern.MatchString(strings.TrimRight(string(line), "\r\n")) {
						entry := fmt.Sprintf("%s:%d:%s\n", relSlash, lineNo, matched)
						if pageFull() || out.Len()+len(entry) > toolPageBytes {
							truncated = true
							_ = f.Close()
							return filepath.SkipAll
						}
						out.WriteString(entry)
						outLines++
					}
				}
				if readErr != nil {
					break
				}
			}
			scanned += fileBytes
			_ = f.Close()
			return nil
		})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return out.String(), fmt.Errorf("search timed out: %w", err)
			}
			return out.String(), err
		}
		if truncated {
			out.WriteString("\n[truncated; narrow the path prefix or search pattern]\n")
		}
		return out.String(), nil
	default:
		return "", errors.New("unknown repository tool")
	}
}

// A closed argv vocabulary avoids shell injection and Git flags that invoke
// commands or write files. Git config/environment and pagers are scrubbed.
func (r *crushRepo) git(ctx context.Context, args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("git args required")
	}
	allowedCommands := map[string]bool{"diff": true, "show": true, "log": true, "status": true, "ls-files": true, "ls-tree": true, "rev-parse": true, "merge-base": true}
	allowedFlags := map[string]bool{"--": true, "--stat": true, "--numstat": true, "--name-only": true, "--name-status": true, "--oneline": true, "--no-patch": true, "--patch": true, "--short": true, "--porcelain": true, "--all": true, "--first-parent": true, "--reverse": true, "--topo-order": true, "--raw": true, "-r": true, "-p": true, "--abbrev-ref": true}
	if !allowedCommands[args[0]] {
		return "", errors.New("git command is not allowed")
	}
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "-") && !allowedFlags[arg] && !regexp.MustCompile(`^(--max-count=|-n|-U)[0-9]{1,4}$`).MatchString(arg) {
			return "", fmt.Errorf("git flag %q is not allowed", arg)
		}
		if strings.ContainsAny(arg, "\x00\r\n") {
			return "", errors.New("invalid git argument")
		}
		if crushSensitivePath(arg) {
			return "", errors.New("sensitive git path is not allowed")
		}
		// Every colon-delimited suffix must obey the path policy: index-stage
		// revisions such as :0:.env.local otherwise hide the sensitive segment
		// behind the first suffix.
		for _, path := range strings.Split(arg, ":")[1:] {
			if crushSensitivePath(path) {
				return "", errors.New("sensitive git object path is not allowed")
			}
		}
	}
	out, err := r.runReadOnlyGit(ctx, args)
	if err == nil && (args[0] == "ls-files" || args[0] == "ls-tree") {
		out = filterSensitiveGitListing(args[0], out)
	}
	if err == nil && args[0] == "show" && len(args) > 1 && strings.Contains(args[1], ":") && strings.HasPrefix(out, "tree ") {
		out = filterSensitiveGitListing(args[0], out)
	}
	return out, err
}

func filterSensitiveGitListing(command, out string) string {
	if out == "" {
		return ""
	}
	trailingNewline := strings.HasSuffix(out, "\n")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	kept := make([]string, 0, len(lines))
	start := 0
	if command == "show" && len(lines) > 0 && strings.HasPrefix(lines[0], "tree ") {
		// `git show SHA:dir` prefixes its plain filename listing with a tree
		// header and a blank line. Preserve the shape while filtering entries.
		kept = append(kept, lines[0])
		start = 1
		if len(lines) > 1 && lines[1] == "" {
			kept = append(kept, lines[1])
			start = 2
		}
	}
	for _, line := range lines[start:] {
		path := line
		if command == "ls-tree" {
			if _, after, ok := strings.Cut(line, "\t"); ok {
				path = after
			}
		}
		if len(path) >= 2 && path[0] == '"' {
			if unquoted, err := strconv.Unquote(path); err == nil {
				path = unquoted
			}
		}
		if !crushSensitivePath(path) {
			kept = append(kept, line)
		}
	}
	filtered := strings.Join(kept, "\n")
	if trailingNewline && filtered != "" {
		filtered += "\n"
	}
	return filtered
}

// isolateChildProcessGroup places a child in its own process group and makes
// context cancellation SIGKILL that group. Without this, a child inherits the
// server's process group and cleanup cannot distinguish it from other workers.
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

// Arguments must be validated by git above or fixed by the server.
func (r *crushRepo) runReadOnlyGit(ctx context.Context, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	prefix := []string{"--no-pager", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "diff.external=", args[0]}
	if args[0] == "diff" || args[0] == "show" || args[0] == "log" {
		prefix = append(prefix, "--no-ext-diff", "--no-textconv")
	}
	if args[0] == "diff" {
		prefix = append(prefix, "--no-renames")
	}
	cmd := exec.CommandContext(ctx, "git", append(prefix, args[1:]...)...)
	isolateChildProcessGroup(cmd)
	cmd.Dir = r.root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "GIT_OPTIONAL_LOCKS=0", "GIT_LITERAL_PATHSPECS=1"}
	cmd.WaitDelay = time.Second
	// Bound memory while still draining stdout/stderr so Git cannot block.
	out := &crushOutput{limit: 128 << 10}
	if args[0] == "show" {
		// LEFT-side location verification reads whole base-revision files up
		// to the same 2 MiB scale as RIGHT-side worktree verification. The
		// +1 keeps oversize files distinguishable from exact-boundary reads.
		out.limit = (2 << 20) + 1
	}
	if r.pinned() && args[0] == "diff" && len(args) == 4 {
		// Pinned review diffs are byte-paged by reviewGit, which needs the
		// whole patch (or a detectable overflow) rather than a silently
		// truncated 128 KiB prefix.
		out.limit = (1 << 20) + 1
	}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	return out.String(), err
}

type crushOutput struct {
	strings.Builder
	limit int
}

func (w *crushOutput) Write(p []byte) (int, error) {
	n := len(p)
	if left := w.limit - w.Len(); left > 0 {
		if len(p) > left {
			p = p[:left]
		}
		_, _ = w.Builder.Write(p)
	}
	return n, nil
}

// reviewGit is the pinned read-only policy for review jobs. The model may
// diff exactly the PR's revisions for one changed path at a time, or read a
// file at base or head. Nothing else — no log, blame, or arbitrary revisions,
// so author identity and history cannot bias or be exfiltrated through the
// review. Diffs are plain byte-paged for convenience; there is no receipt
// tracking — coverage is the model's responsibility, not a Go gate.
func (r *crushRepo) reviewGit(ctx context.Context, args []string, offset int64) (string, error) {
	if !reviewSHA.MatchString(r.base) || !reviewSHA.MatchString(r.head) {
		return "", errors.New("missing pinned PR revisions")
	}
	if len(args) == 2 && args[0] == "show" {
		sha, path, ok := strings.Cut(args[1], ":")
		if ok && (sha == r.base || sha == r.head) && fs.ValidPath(path) && path != "." && !crushSensitivePath(path) {
			body, err := r.git(ctx, args)
			if err != nil {
				return "", err
			}
			// Bound the whole-revision read before paging: multi-megabyte
			// blobs (minified bundles, generated files) would otherwise
			// land in memory whole, and the model only ever reads pages.
			if len(body) > 2<<20 {
				cut := 2 << 20
				for cut > 0 && !utf8.RuneStart(body[cut]) {
					cut--
				}
				body = body[:cut] + "\n[file truncated at 2 MiB; remainder omitted]\n"
			}
			// Page the file like any other tool output — the model must
			// never receive more than one page at a time. Only reading the
			// PR's head revision counts as inspection: the base revision
			// shows pre-change code, not the diff under review.
			page, err := diffPage(body, offset)
			if err == nil && page != "" && sha == r.head && !binaryFilePrefix(body) {
				r.inspect.add(path)
			}
			return page, err
		}
		return "", errors.New("fresh review requires diff BASE...HEAD -- path or show SHA:path using the supplied revisions")
	}
	if len(args) != 4 || args[0] != "diff" || args[1] != r.base+"..."+r.head || args[2] != "--" {
		return "", errors.New("fresh review requires diff BASE...HEAD -- path or show SHA:path using the supplied revisions")
	}
	path := args[3]
	if !fs.ValidPath(path) || path == "." || crushSensitivePath(path) {
		return "", errors.New("invalid diff path")
	}
	if len(r.changedPaths) > 0 && !r.changedPaths[path] {
		return "", errors.New("path is not in the PR manifest")
	}
	r.diffMu.Lock()
	patch := ""
	if r.diffPath == path {
		patch = r.diffBody
	}
	r.diffMu.Unlock()
	if patch == "" {
		var err error
		patch, err = r.modelGit(ctx, args)
		if err != nil {
			return "", err
		}
		if len(patch) > 1<<20 || !utf8.ValidString(patch) || patch != "" && !strings.HasPrefix(patch, "diff --git ") {
			return "", errors.New("missing or truncated git diff")
		}
		r.diffMu.Lock()
		r.diffPath, r.diffBody = path, patch
		r.diffMu.Unlock()
	}
	// A cleanly served non-binary diff counts as inspection. Empty or
	// mode-only patches legitimately have no @@ hunk and no hidden text to
	// inspect, while binary content remains invisible and earns no credit.
	page, err := diffPage(patch, offset)
	binaryPatch := strings.Contains(patch, "\nBinary files ") || strings.Contains(patch, "\nGIT binary patch")
	if err == nil && !binaryPatch {
		r.inspect.add(path)
	}
	return page, err
}

// diffPage serves one page of a patch or file, stopping cleanly on a line
// boundary at 32 KiB or 1,000 lines — whichever hits first. The continuation
// hint is the exact byte offset of the first unemitted line, so consecutive
// pages reassemble the content with zero lines hidden or skipped.
// Deliberately stateless: no receipts, no coverage audit.
func diffPage(patch string, offset int64) (string, error) {
	if offset < 0 || offset >= int64(len(patch)) && len(patch) > 0 {
		return "", errors.New("invalid patch offset")
	}
	start := int(offset)
	if start < len(patch) && !utf8.RuneStart(patch[start]) {
		return "", errors.New("offset must align to a UTF-8 character boundary")
	}
	end := min(len(patch), start+toolPageBytes)
	lines := 0
	pos := start
	// Walk line boundaries: end must land exactly after a newline so the
	// next page starts at an unemitted line — never mid-line.
	for pos < end {
		nl := strings.IndexByte(patch[pos:end], '\n')
		if nl < 0 {
			if end == len(patch) {
				// No trailing newline, but the remainder runs to the end of
				// the patch — the content is complete, not truncated.
				pos = end
			}
			break
		}
		pos += nl + 1
		lines++
		if lines >= toolPageLines {
			break
		}
	}
	if pos == start {
		// The first line alone exceeds the byte budget: emit the UTF-8-safe
		// prefix of it and continue at the next line boundary.
		nl := strings.IndexByte(patch[start:], '\n')
		if nl < 0 {
			nl = len(patch) - start
		}
		lineEnd := start + nl
		cut := min(lineEnd, start+toolPageBytes)
		for cut > start && cut < len(patch) && !utf8.RuneStart(patch[cut]) {
			cut--
		}
		out := patch[start:cut]
		if cut < lineEnd {
			out += "\n[line exceeds page budget; remainder omitted]"
		}
		if lineEnd+1 < len(patch) {
			out += fmt.Sprintf("\n[truncated; continue with offset=%d]", lineEnd+1)
		}
		return out, nil
	}
	out := patch[start:pos]
	if pos < len(patch) {
		out += fmt.Sprintf("[truncated; continue with offset=%d]", pos)
	}
	return out, nil
}
