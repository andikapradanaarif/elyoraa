package usecase

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Explicit location-resolution outcomes separating semantic validity from
// GitHub inline-comment publishability.
const (
	locExactInline             = "exact_inline"
	locVerifiedRelocatedInline = "verified_relocated_inline"
	locVerifiedSummaryOnly     = "verified_summary_only"
	locUnresolved              = "unresolved_location"
	locInvalidPath             = "invalid_path"
)

type resolvedFinding struct {
	Original     domain.Comment
	Resolved     domain.Comment
	Result       string // loc* constant
	Method       string // "exact" | "unique_code_anchor" | "missing_patch" | "verified_file_bounds" | "worktree_anchor" | ""
	Diagnostic   queue.LocationDiag
	ReasonDetail string
}

type locationPlan struct {
	Inline     []domain.Comment
	Summary    []domain.Comment
	Unresolved []resolvedFinding
	All        []resolvedFinding
}

func (lp *locationPlan) verifiedFindings() []domain.Comment {
	out := make([]domain.Comment, 0, len(lp.Inline)+len(lp.Summary))
	out = append(out, lp.Inline...)
	out = append(out, lp.Summary...)
	return out
}

func (lp *locationPlan) diagnostics() []queue.LocationDiag {
	if len(lp.All) == 0 {
		return nil
	}
	out := make([]queue.LocationDiag, 0, len(lp.All))
	for _, r := range lp.All {
		if r.Result == locExactInline {
			continue // keep persisted diagnostics focused on non-exact resolutions
		}
		out = append(out, r.Diagnostic)
	}
	return out
}

// resolveReviewLocations validates semantic fields separately from inline
// publishability and executes the conservative deterministic recovery pipeline:
//  1. Exact manifest + diff side/line validation -> exact_inline.
//  2. Unique exact normalized CodeAnchor inside the file's diff hunks -> verified_relocated_inline.
//  3. Verified line/anchor in the pinned head or base source outside an
//     inline hunk -> verified_summary_only.
//  4. Unknown/protected path -> invalid_path.
//  5. Out-of-bounds line or contradicting CodeAnchor -> unresolved_location.
func resolveReviewLocations(ctx context.Context, pr *github.PRInfo, worktree string, comments []domain.Comment) locationPlan {
	var plan locationPlan
	if pr == nil {
		return plan
	}
	byPath := make(map[string]*github.FileInfo, len(pr.Files))
	renames := buildRenameMap(pr.Files)
	for _, f := range pr.Files {
		byPath[f.Path] = f
	}
	sideLines, sideLineHunks := github.BuildSideLineSetWithHunks(pr.Files)

	for _, c := range comments {
		rf := resolvedFinding{
			Original: c,
			Resolved: c,
			Diagnostic: queue.LocationDiag{
				OriginalPath: c.Path,
				OriginalLine: c.Line,
			},
		}
		// A rename-and-replace chain is ambiguous: only use the rename map
		// when the reported path is absent, and only for one hop. A current
		// file with the reported name always wins over stale rename metadata.
		canon := canonicalPathForManifest(c.Path, byPath, renames)
		f, ok := byPath[canon]
		if !ok && !crushSensitivePath(canon) {
			// A finding on a file the PR does not touch can still be a real
			// defect the PR causes — an unchanged caller broken by a changed
			// callee. Verify the line and anchor against the pinned worktree:
			// genuine caller breakage publishes summary-only, unverifiable
			// claims stay unresolved. Never inline: unchanged files have no
			// diff position.
			// The anchor is mandatory here: verifySourceLine treats an
			// empty anchor as vacuously true, so without one any in-range
			// line number on any file would "verify" without the file's
			// content ever being checked.
			if side := strings.ToUpper(strings.TrimSpace(c.Side)); (side == "" || side == "RIGHT") && strings.TrimSpace(c.CodeAnchor) != "" {
				if _, verified := verifyWorktreeLine(worktree, canon, c.Line, c.CodeAnchor); verified {
					rf.Result, rf.Method = locVerifiedSummaryOnly, "unchanged_file_verified"
					rf.Resolved.Path = canon
					rf.Resolved.Side = "RIGHT"
					rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
					rf.Diagnostic.Result, rf.Diagnostic.Method = "summary_only", "unchanged_file_verified"
					plan.Summary = append(plan.Summary, rf.Resolved)
					plan.All = append(plan.All, rf)
					continue
				}
			}
		}
		if !ok || crushSensitivePath(canon) || (f != nil && protectedPatch(f)) {
			rf.Result = locInvalidPath
			rf.ReasonDetail = fmt.Sprintf("path %q is not a reviewable file in the current PR manifest", c.Path)
			rf.Diagnostic.Result = "invalid_path"
			plan.Unresolved = append(plan.Unresolved, rf)
			plan.All = append(plan.All, rf)
			continue
		}
		rf.Resolved.Path = canon
		side := strings.ToUpper(strings.TrimSpace(c.Side))
		if side != "LEFT" {
			side = "RIGHT"
		}
		rf.Resolved.Side = side

		// Stage 1: Exact inline validation. If the model also supplied a
		// code_anchor, confirm it does not contradict the line inside the hunk.
		exactKey := github.SideLineKey{Path: canon, Side: side, Line: c.Line}
		if hunkText, valid := sideLines[exactKey]; valid && startRangeValid(sideLines, canon, side, c.StartLine, c.Line, sideLineHunks) {
			anchor := strings.TrimSpace(c.CodeAnchor)
			anchorOK := true
			if anchor != "" {
				normLine := normalizeCodeLine(hunkText)
				normAnchor := normalizeCodeLine(anchor)
				anchorOK = normLine == normAnchor || strings.Contains(normLine, normAnchor)
			}
			if anchorOK {
				rf.Result = locExactInline
				rf.Method = "exact"
				rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
				rf.Diagnostic.Result, rf.Diagnostic.Method = "exact", "exact"
				plan.Inline = append(plan.Inline, rf.Resolved)
				plan.All = append(plan.All, rf)
				continue
			}
		}

		// Stage 2: Unique exact normalized code_anchor inside this file's hunks.
		if anchor := strings.TrimSpace(c.CodeAnchor); len(anchor) >= 8 {
			if line, unique := findUniqueDiffAnchor(sideLines, canon, side, anchor); unique {
				rf.Result = locVerifiedRelocatedInline
				rf.Method = "unique_code_anchor"
				rf.Resolved.Line = line
				rf.Resolved.StartLine = 0
				rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, line
				rf.Diagnostic.Result, rf.Diagnostic.Method = "relocated", "unique_code_anchor"
				plan.Inline = append(plan.Inline, rf.Resolved)
				plan.All = append(plan.All, rf)
				continue
			}
		}

		// A changed path alone is not a verified location. Read the pinned
		// source for summary-only findings, including API-omitted patches.
		lineCount, verified := 0, false
		method := "worktree_verified"
		if side == "RIGHT" && f.Status != "deleted" && f.Status != "removed" {
			lineCount, verified = verifyWorktreeLine(worktree, canon, c.Line, c.CodeAnchor)
			if strings.TrimSpace(c.CodeAnchor) != "" {
				method = "worktree_anchor"
			}
		} else if side == "LEFT" && worktree != "" {
			baseSHA := pr.BaseSHA
			if reviewSHA.MatchString(pr.MergeBaseSHA) {
				baseSHA = pr.MergeBaseSHA
			}
			if reviewSHA.MatchString(baseSHA) {
				path := canon
				if f.PreviousPath != "" {
					path = f.PreviousPath
				}
				repo := crushRepo{root: worktree}
				if source, err := repo.modelGit(ctx, []string{"show", baseSHA + ":" + path}); err == nil && len(source) <= 2<<20 {
					lineCount, verified = verifySourceLine(source, c.Line, c.CodeAnchor)
				}
			}
			method = "base_source"
		}
		if verified {
			rf.Result, rf.Method = locVerifiedSummaryOnly, method
			rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
			rf.Diagnostic.Result, rf.Diagnostic.Method = "summary_only", method
			plan.Summary = append(plan.Summary, rf.Resolved)
			plan.All = append(plan.All, rf)
			continue
		}
		if lineCount > 0 {
			rf.Result = locUnresolved
			if c.Line > lineCount {
				rf.ReasonDetail = fmt.Sprintf("reported line %d exceeds file length (%d lines)", c.Line, lineCount)
			} else {
				rf.ReasonDetail = fmt.Sprintf("code_anchor did not match line %d in %s", c.Line, canon)
			}
			rf.Diagnostic.Result = "unresolved"
			plan.Unresolved = append(plan.Unresolved, rf)
			plan.All = append(plan.All, rf)
			continue
		}

		// Stage 5: Unresolved — never attach to an unrelated line or silently drop.
		rf.Result = locUnresolved
		rf.ReasonDetail = fmt.Sprintf("reported location %s:%d (%s) could not be verified on the current diff", canon, c.Line, side)
		rf.Diagnostic.Result = "unresolved"
		plan.Unresolved = append(plan.Unresolved, rf)
		plan.All = append(plan.All, rf)
	}
	return plan
}

func startRangeValid(sideLines map[github.SideLineKey]string, path, side string, startLine, endLine int, hunkMaps ...map[github.SideLineKey]int) bool {
	if startLine <= 0 {
		return true
	}
	if startLine >= endLine {
		return false
	}
	startKey := github.SideLineKey{Path: path, Side: side, Line: startLine}
	endKey := github.SideLineKey{Path: path, Side: side, Line: endLine}
	if _, ok := sideLines[startKey]; !ok {
		return false
	}
	if _, ok := sideLines[endKey]; !ok {
		return false
	}
	if len(hunkMaps) > 0 && hunkMaps[0] != nil {
		startHunk, startOK := hunkMaps[0][startKey]
		endHunk, endOK := hunkMaps[0][endKey]
		return startOK && endOK && startHunk == endHunk
	}
	// Compatibility fallback for direct unit tests that only have the legacy
	// line set: require continuous coverage so a range cannot jump across a
	// normal inter-hunk gap.
	for line := startLine + 1; line < endLine; line++ {
		if _, ok := sideLines[github.SideLineKey{Path: path, Side: side, Line: line}]; !ok {
			return false
		}
	}
	return true
}

func findUniqueDiffAnchor(sideLines map[github.SideLineKey]string, path, side, anchor string) (int, bool) {
	normAnchor := normalizeCodeLine(anchor)
	if len(normAnchor) < 8 {
		return 0, false
	}
	match := 0
	found := false
	for k, text := range sideLines {
		if k.Path != path || k.Side != side {
			continue
		}
		if normalizeCodeLine(text) == normAnchor {
			if found {
				return 0, false // ambiguous — multiple identical lines
			}
			match = k.Line
			found = true
		}
	}
	return match, found
}

func normalizeCodeLine(s string) string {
	return strings.Join(strings.Fields(strings.TrimSuffix(s, "\r")), " ")
}

// verifyWorktreeLine checks a HEAD-side line number against the actual file in
// worktree (no symlinks, rooted via os.OpenRoot). Returns (totalLines, verified).
// If the file cannot be read, returns (0, false).
func verifyWorktreeLine(worktree, relPath string, line int, codeAnchor string) (int, bool) {
	if worktree == "" || line <= 0 {
		return 0, false
	}
	if _, err := validatedRepoFilePath(relPath); err != nil {
		return 0, false
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return 0, false
	}
	defer func() { _ = root.Close() }()
	f, info, err := openRepoFile(root, relPath)
	if err != nil || info.Size() > 2<<20 {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return 0, false
	}
	return verifySourceLine(string(data), line, codeAnchor)
}

func verifySourceLine(source string, line int, codeAnchor string) (int, bool) {
	lines := strings.Split(source, "\n")
	// Avoid counting a trailing empty element caused by a final newline.
	total := len(lines)
	if total > 0 && lines[total-1] == "" {
		total--
	}
	if line < 1 || line > total {
		return total, false
	}
	anchor := strings.TrimSpace(codeAnchor)
	if anchor == "" {
		return total, true
	}
	normAnchor := normalizeCodeLine(anchor)
	if normalizeCodeLine(lines[line-1]) == normAnchor || strings.Contains(normalizeCodeLine(lines[line-1]), normAnchor) {
		return total, true
	}
	return total, false
}

// formatSummaryFindings renders verified findings that could not be attached
// inline into the formal review body without fabricating inline positions.
func formatSummaryFindings(summaryOnly []domain.Comment) string {
	if len(summaryOnly) == 0 {
		return ""
	}
	// Blockers first: when the body budget forces a choice, the findings
	// most dangerous to lose are the ones that survive. Stable so equal
	// severities keep discovery order. (severityRank: high=3 … low=1.)
	ranked := append([]domain.Comment(nil), summaryOnly...)
	slices.SortStableFunc(ranked, func(a, b domain.Comment) int {
		return severityRank(b.Severity) - severityRank(a.Severity)
	})
	var b strings.Builder
	b.WriteString("\n\n### Additional verified findings (outside inline diff context)\n")
	for _, c := range ranked {
		b.WriteString(formatSummaryFinding(c))
	}
	b.WriteString("\n" + github.SummaryFindingsEndMarker)
	return b.String()
}

func formatSummaryFinding(c domain.Comment) string {
	var b strings.Builder
	title := c.RootCause
	if title == "" {
		title = c.Path
	}
	// The parser recognizes finding headers at line starts; a multi-line root
	// cause must not split or hide the header.
	title = strings.Join(strings.Fields(title), " ")
	fmt.Fprintf(&b, "\n**%s** — %s\n\nFile: `%s`", strings.ToUpper(c.Severity), title, c.Path)
	if c.Line > 0 {
		fmt.Fprintf(&b, " (reported line %d; not inline-anchored)", c.Line)
	}
	fmt.Fprintf(&b, "\n\n%s\n", c.Markdown())
	return b.String()
}

// checkFindingSemantics validates the minimal finding schema independently of
// inline diff-line availability: valid severity, anchored path/line, and a
// non-empty explanation. Richer fields (root cause, verification) sharpen the
// published review but never gate it.
func checkFindingSemantics(review *domain.Output) string {
	for _, c := range review.Comments {
		if reason := findingSemantics(c); reason != "" {
			return reason
		}
	}
	return ""
}

func findingSemantics(c domain.Comment) string {
	if !slices.Contains([]string{"high", "medium", "low"}, c.Severity) || strings.TrimSpace(c.Path) == "" || c.Line <= 0 || strings.TrimSpace(c.Body) == "" {
		return "A finding lacked a valid location, severity, or explanation."
	}
	return ""
}
