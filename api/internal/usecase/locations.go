package usecase

import (
	"fmt"
	"os"
	"path/filepath"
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
//  3. Verified changed file with missing patch OR verified in-bounds HEAD file
//     location (never fabricating an inline line!) -> verified_summary_only.
//  4. Unknown/protected path -> invalid_path.
//  5. Out-of-bounds line or contradicting CodeAnchor -> unresolved_location.
func resolveReviewLocations(pr *github.PRInfo, worktree string, comments []domain.Comment) locationPlan {
	var plan locationPlan
	if pr == nil {
		return plan
	}
	byPath := make(map[string]*github.FileInfo, len(pr.Files))
	renames := buildRenameMap(pr.Files)
	for _, f := range pr.Files {
		byPath[f.Path] = f
	}
	sideLines := github.BuildSideLineSet(pr.Files)

	for _, c := range comments {
		rf := resolvedFinding{
			Original: c,
			Resolved: c,
			Diagnostic: queue.LocationDiag{
				OriginalPath: c.Path,
				OriginalLine: c.Line,
			},
		}
		canon := canonicalPath(c.Path, renames)
		f, ok := byPath[canon]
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
		if hunkText, valid := sideLines[exactKey]; valid && startRangeValid(sideLines, canon, side, c.StartLine, c.Line) {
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

		// Stage 3: Summary-only fallback for verified changed files.
		if f.Patch == "" {
			rf.Result = locVerifiedSummaryOnly
			rf.Method = "missing_patch"
			rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
			rf.Diagnostic.Result, rf.Diagnostic.Method = "summary_only", "missing_patch"
			plan.Summary = append(plan.Summary, rf.Resolved)
			plan.All = append(plan.All, rf)
			continue
		}

		if side == "RIGHT" && worktree != "" && c.Line > 0 {
			if lineCount, ok := verifyWorktreeLine(worktree, canon, c.Line, c.CodeAnchor); ok {
				rf.Result = locVerifiedSummaryOnly
				rf.Method = "worktree_verified"
				if strings.TrimSpace(c.CodeAnchor) != "" {
					rf.Method = "worktree_anchor"
				}
				rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
				rf.Diagnostic.Result, rf.Diagnostic.Method = "summary_only", rf.Method
				_ = lineCount
				plan.Summary = append(plan.Summary, rf.Resolved)
				plan.All = append(plan.All, rf)
				continue
			} else if lineCount > 0 {
				// File exists and either line is out of bounds or anchor contradicted it.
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
		}

		// Without a worktree to verify line bounds (e.g. unit test or deleted file
		// on RIGHT side): allow summary_only ONLY when file is genuinely modified
		// in manifest, side is RIGHT, and no code_anchor contradicts; otherwise mark unresolved.
		if side == "RIGHT" && f.Status != "deleted" && c.Line > 0 && strings.TrimSpace(c.CodeAnchor) == "" {
			rf.Result = locVerifiedSummaryOnly
			rf.Method = "manifest_file_outside_hunk"
			rf.Diagnostic.ResolvedPath, rf.Diagnostic.ResolvedLine = canon, c.Line
			rf.Diagnostic.Result, rf.Diagnostic.Method = "summary_only", "manifest_file_outside_hunk"
			plan.Summary = append(plan.Summary, rf.Resolved)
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

func startRangeValid(sideLines map[github.SideLineKey]string, path, side string, startLine, endLine int) bool {
	if startLine <= 0 {
		return true
	}
	if startLine >= endLine {
		return false
	}
	_, ok := sideLines[github.SideLineKey{Path: path, Side: side, Line: startLine}]
	return ok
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
	if worktree == "" || crushSensitivePath(relPath) || line <= 0 {
		return 0, false
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return 0, false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(filepath.FromSlash(relPath))
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 2<<20 {
		return 0, false
	}
	data, err := root.ReadFile(filepath.FromSlash(relPath))
	if err != nil {
		return 0, false
	}
	lines := strings.Split(string(data), "\n")
	// Avoid counting a trailing empty element caused by a final newline.
	total := len(lines)
	if total > 0 && lines[total-1] == "" {
		total--
	}
	if line > total {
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
	var b strings.Builder
	b.WriteString("\n\n### Additional verified findings (outside inline diff context)\n")
	for _, c := range summaryOnly {
		title := c.RootCause
		if title == "" {
			title = c.Path
		}
		fmt.Fprintf(&b, "\n**%s** — %s\n\nFile: `%s`", strings.ToUpper(c.Severity), title, c.Path)
		if c.Line > 0 {
			fmt.Fprintf(&b, " (reported line %d; not inline-anchored)", c.Line)
		}
		fmt.Fprintf(&b, "\n\n%s\n", c.Markdown())
	}
	return b.String()
}

// checkFindingSemantics validates semantic completeness independently of
// inline diff-line availability.
func checkFindingSemantics(review *domain.Output) string {
	if strings.TrimSpace(review.HighSeveritySweep) == "" || strings.TrimSpace(review.Summary) == "" {
		return "The assessment or high-impact check was missing."
	}
	seen := make(map[string]bool)
	unique := make([]domain.Comment, 0, len(review.Comments))
	for _, c := range review.Comments {
		if !slices.Contains([]string{"high", "medium", "low"}, c.Severity) || strings.TrimSpace(c.Path) == "" || c.Line <= 0 || strings.TrimSpace(c.Body) == "" || strings.TrimSpace(c.Verification) == "" {
			return "A finding lacked a valid location, severity, explanation or regression check."
		}
		if strings.TrimSpace(c.RootCause) == "" || strings.TrimSpace(c.Baseline) == "" {
			return "A finding lacked a root cause or comparison with the base revision."
		}
		if len(c.CodeAnchor) > 240 {
			c.CodeAnchor = c.CodeAnchor[:240]
		}
		dedupKey := fingerprint(c.Path, c.Side, fmt.Sprintf("%d", c.Line), normalizeCause(c.RootCause), c.Body)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		unique = append(unique, c)
	}
	review.Comments = unique
	return ""
}
