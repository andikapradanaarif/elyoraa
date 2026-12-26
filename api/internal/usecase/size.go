package usecase

import (
	"path"

	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"

	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// prSize keeps actual churn separate from the effort used for routing.
// Effort is expressed in equivalent lines of ordinary, contiguous code.
type prSize struct {
	Files          int
	Additions      int
	Deletions      int
	GeneratedFiles int
	BinaryFiles    int
	Truncated      bool // file list hit MAX_CHANGED_FILES — real size is larger
	EstMinutes     int
	Effort         int
}

// estimatePRSize computes review-effort stats from the fetched PR info.
// linesPerMin <= 0 falls back to a sane default.
func estimatePRSize(info *github.PRInfo, linesPerMin int) prSize {
	return estimatePRSizeWith(info, linesPerMin, nil)
}

// estimatePRSizeWith additionally honors a repo-level generated matcher —
// the .gitattributes linguist flags — when the caller has the worktree.
// When gen is supplied, it is the single exclusion authority so explicit
// .gitattributes negation (-linguist-generated) can override path heuristics.
func estimatePRSizeWith(info *github.PRInfo, linesPerMin int, gen func(string) bool) prSize {
	if linesPerMin <= 0 {
		linesPerMin = 100
	}
	s := prSize{Files: len(info.Files), Truncated: info.FilesTruncated}
	seenPatches := make(map[string]bool)
	for _, f := range info.Files {
		excluded := false
		if gen != nil {
			excluded = gen(f.Path)
		} else {
			excluded = isGeneratedPath(f.Path)
		}
		if excluded {
			s.GeneratedFiles++
			continue
		}
		if isBinaryFile(f) {
			s.BinaryFiles++
		}
		s.Additions += f.Additions
		s.Deletions += f.Deletions
		effort := fileEffort(f)
		// Identical short replacements (including surrounding context) still
		// require a check at each site, but only one full analysis of the edit.
		if f.Patch != "" && f.Additions > 0 && f.Deletions > 0 && f.Additions+f.Deletions <= 10 {
			if seenPatches[f.Patch] {
				effort = min(effort, 20)
			}
			seenPatches[f.Patch] = true
		}
		s.Effort += effort
	}
	// Ceiling division: any partial minute still costs a minute.
	s.EstMinutes = (s.Effort + linesPerMin - 1) / linesPerMin
	return s
}

// isBinaryFile detects likely binary assets (e.g. PNG, WebP, ICO, fonts,
// archives) lacking a text patch so prompts and split messages can treat them
// explicitly instead of listing them as missing text diffs.
func isBinaryFile(f *github.FileInfo) bool {
	if f == nil {
		return false
	}
	if f.Binary {
		return true
	}
	if f.Patch != "" {
		return false
	}
	switch strings.ToLower(path.Ext(f.Path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".bmp", ".avif", ".tiff",
		".pdf", ".zip", ".tar", ".gz", ".wasm", ".woff", ".woff2", ".ttf", ".otf",
		".mp3", ".mp4", ".mov", ".sqlite", ".db":
		return true
	}
	return false
}

// A small file still takes context to review. Cap the surcharge per file
// so webhook counters can cheaply rule out an over-budget result.
const maxFileOverhead = 40

func fileEffort(f *github.FileInfo) int {
	lines := f.Additions + f.Deletions
	if f.Status == "renamed" && lines == 0 {
		return 10
	}
	switch strings.ToLower(path.Ext(f.Path)) {
	case ".md", ".markdown", ".rst":
		// Avoid discounting embedded code examples and executable documentation.
		if f.Patch != "" && !strings.Contains(f.Patch, "```") && !strings.Contains(f.Patch, "~~~") && !strings.Contains(f.Patch, ".. code") {
			return max(10, (lines+2)/3)
		}
	}
	// Count only hunk headers, never @@ in changed source or context.
	extra := strings.Count(f.Patch, "\n@@ ")
	return max(maxFileOverhead, lines+min(maxFileOverhead, 10*extra))
}

func (s prSize) mayExceedBudget(rate, budget int) bool {
	return budget > 0 && (s.Truncated || s.Additions+s.Deletions+s.Files*maxFileOverhead > rate*budget)
}

// tooBig reports whether the estimated review effort exceeds the budget.
// A truncated file list always counts as too big — the true size is unknown
// and already past the fetch cap.
func (s prSize) tooBig(budgetMin int) bool {
	if budgetMin <= 0 {
		return false
	}
	return s.EstMinutes > budgetMin || s.Truncated
}

// estimateFromCounts computes a coarse estimate from the size counters GitHub
// embeds in webhook payloads (no per-file data, so generated files are
// included). changedFiles > maxFiles marks the estimate as truncated — a
// file list that large can't be fully fetched or reviewed anyway.
func estimateFromCounts(additions, deletions, changedFiles, linesPerMin, maxFiles int) prSize {
	if linesPerMin <= 0 {
		linesPerMin = 100
	}
	lines := additions + deletions
	return prSize{
		Files:      changedFiles,
		Effort:     lines,
		Additions:  additions,
		Deletions:  deletions,
		Truncated:  maxFiles > 0 && changedFiles > maxFiles,
		EstMinutes: (lines + linesPerMin - 1) / linesPerMin,
	}
}

// Preserve the calibrated rate across the queue. Older jobs only have
// raw lines and rounded minutes, so retain their original rescaling.
func refinedEstimate(info *github.PRInfo, j *domain.Review, fallbackLinesPerMin int, gen func(string) bool) prSize {
	if j.SizeRate > 0 {
		return estimatePRSizeWith(info, j.SizeRate, gen)
	}
	s := estimatePRSizeWith(info, fallbackLinesPerMin, gen)
	lines := s.Additions + s.Deletions
	if j.SizeLines > 0 && j.SizeEstMinutes > 0 {
		s.EstMinutes = (j.SizeEstMinutes*lines + j.SizeLines - 1) / j.SizeLines
	}
	return s
}

// Calibration constants for the empirical review rate.
const (
	calibrationWindow  = 30 // recent completed reviews to sample
	calibrationMinJobs = 5  // fewer samples than this → use the configured rate
	calibrationMinRate = 30 // lines/min sanity floor (very slow reviewer)
	calibrationMaxRate = 400
)

// gitattrMatcher parses a repo's .gitattributes for linguist-generated /
// linguist-vendored marks — GitHub's own classification signal. It catches
// generated code the path heuristics miss (e.g. contract/openapi.yaml).
// Returns nil when no marks exist.
func gitattrMatcher(data []byte) func(string) bool {
	decide := gitattrDecision(data)
	if decide == nil {
		return nil
	}
	return func(p string) bool {
		excluded, _ := decide(p)
		return excluded
	}
}

// gitattrDecision evaluates .gitattributes linguist-generated / linguist-vendored
// rules with last-rule-wins semantics, returning (excluded, explicit). When
// explicit is true, a matching rule explicitly set or negated the attribute, so
// callers can honor overrides like `*.gen.go -linguist-generated`.
func gitattrDecision(data []byte) func(string) (excluded bool, explicit bool) {
	type rule struct {
		pattern           string
		vendored, enabled bool
	}
	var rules []rule
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], "!") {
			continue
		}
		for _, attr := range fields[1:] {
			name, _, _ := strings.Cut(strings.TrimLeft(attr, "-!"), "=")
			if name != "linguist-generated" && name != "linguist-vendored" {
				continue
			}
			rules = append(rules, rule{fields[0], name == "linguist-vendored", attr == name || attr == name+"=true"})
		}
	}
	if len(rules) == 0 {
		return nil
	}
	return func(p string) (bool, bool) {
		var generated, vendored bool
		var sawGen, sawVend bool
		for _, r := range rules {
			if !gitattrMatch(r.pattern, p) {
				continue
			}
			if r.vendored {
				vendored, sawVend = r.enabled, true
			} else {
				generated, sawGen = r.enabled, true
			}
		}
		if !sawGen && !sawVend {
			return false, false
		}
		return generated || vendored, true
	}
}

// gitattrMatch matches a .gitattributes pattern (gitignore-style globs) to a
// repo-relative path. Patterns without a slash match any basename; patterns
// with a slash match the full path, where `**` spans zero or more segments.
func gitattrMatch(pattern, p string) bool {
	if !strings.Contains(pattern, "/") {
		ok, _ := path.Match(pattern, path.Base(p))
		return ok
	}
	return matchSegments(strings.Split(strings.TrimPrefix(pattern, "/"), "/"), strings.Split(p, "/"))
}

func matchSegments(pat, segs []string) bool {
	if len(pat) == 0 {
		return len(segs) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(segs); i++ {
			if matchSegments(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], segs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], segs[1:])
}

func isGeneratedPath(p string) bool {
	dir, name := path.Split(strings.ToLower(p))
	for part := range strings.SplitSeq(dir, "/") {
		switch part {
		case "vendor", "node_modules", "dist", "third_party", "generated", "__generated__":
			return true
		}
	}
	switch name {
	case "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "package.resolved", "go.sum", "go.work.sum", "bun.lockb", ".terraform.lock.hcl":
		return true
	}
	for _, suffix := range []string{".lock", ".min.js", ".min.css", ".snap"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return strings.Contains(name, ".pb.") || strings.Contains(name, ".gen.") || strings.Contains(name, "_generated.")
}

// oversizeAction is what to do with a PR that exceeds the review-time
// budget, based on the comment that triggered the job.
type oversizeAction int

const (
	// oversizePropose posts a split proposal instead of a review.
	oversizePropose oversizeAction = iota
	// oversizeReview bypasses the gate: the trigger explicitly asked for a review.
	oversizeReview
	// oversizeCreate accepts a previous split proposal: create the issues.
	oversizeCreate
)

// oversizeReviewKeywords let a human force a full review of an oversize PR.
// Includes the rereview keywords — an explicit rereview request is an
// explicit review request.
var oversizeReviewKeywords = []string{
	"anyway",
	"force review",
	"force a review",
	"full review",
	"review regardless",
	"skip the split",
	"rereview",
	"re-review",
	"review again",
	"recheck",
	"check again",
}

// oversizeCreateKeywords signal a human accepted the split proposal and
// wants the breakdown filed as issues.
var oversizeCreateKeywords = []string{
	"create issue",
	"create the issue",
	"create them",
	"file issue",
	"file them",
	"make issue",
	"make them",
	"break it down",
	"split it",
	"split into",
	"go ahead",
	"into issues",
}

// classifyOversize picks the action for an oversize PR. An explicit
// review request wins over acceptance keywords ("don't split it, review
// anyway" contains both "split it" and "anyway" — the human wants a review).
func classifyOversize(triggerComment string) oversizeAction {
	body := strings.ToLower(stripNonActionableMarkdown(triggerComment))
	for _, kw := range oversizeReviewKeywords {
		if strings.Contains(body, kw) {
			return oversizeReview
		}
	}
	for _, kw := range oversizeCreateKeywords {
		if containsUnnegated(body, kw) {
			return oversizeCreate
		}
	}
	// "Breakdown" is also the noun naming the proposal itself, so the bare
	// noun is not consent. Require an affirmative or an explicit acceptance
	// phrase around it — and never honor a negated one.
	if affirmativeBreakdown(body) {
		return oversizeCreate
	}
	return oversizePropose
}

func containsUnnegated(body, kw string) bool {
	offset := 0
	for {
		idx := strings.Index(body[offset:], kw)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		if !keywordNegated(body, pos) {
			return true
		}
		offset = pos + len(kw)
	}
}

func keywordNegated(body string, pos int) bool {
	start := max(0, pos-48)
	prefix := body[start:pos]
	if cut := strings.LastIndexAny(prefix, "\n.!?;"); cut >= 0 {
		prefix = prefix[cut+1:]
	}
	for _, neg := range []string{"don't", "do not", "dont", "never", "not "} {
		if strings.Contains(prefix, neg) {
			return true
		}
	}
	return false
}

func affirmativeBreakdown(body string) bool {
	if !containsUnnegated(body, "breakdown") {
		return false
	}
	for _, phrase := range []string{
		"use this breakdown", "use the breakdown",
		"accept this breakdown", "accept the breakdown",
		"like this breakdown", "like the breakdown",
		"breakdown please", "go with the breakdown", "go with this breakdown",
	} {
		if strings.Contains(body, phrase) && !keywordNegated(body, strings.Index(body, phrase)) {
			return true
		}
	}
	fields := strings.FieldsFunc(body, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == '.' || r == '!' || r == ':'
	})
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "yes", "yep", "yeah", "lgtm", "approved", "accept":
		return true
	}
	return false
}

func manifestLimit(limit int) int { return max(300, limit) }

// An incomplete raw manifest is always unsafe. Only a complete one can
// establish how many files actually need review. The configurable file limit
// is a deterministic-mode gate only: it must never be conflated with true
// GitHub API manifest truncation, so agent mode leaves FilesTruncated
// untouched and lets the cohesion triage judge a complete manifest.
func applyFileLimit(pr *github.PRInfo, s *prSize, limit int, deterministic bool) {
	if !pr.FilesTruncated {
		pr.ReviewableFiles = s.Files - s.GeneratedFiles
		if deterministic && limit > 0 && pr.ReviewableFiles > limit {
			pr.FilesTruncated = true
			s.Truncated = true
		}
	}
}

// trivialPR is the zero-cost fast path: a tiny PR cannot meaningfully mix
// topics, so the cohesion gate would only add latency and model cost. The
// bounds are deliberately conservative — generated files and lines never
// count toward them, and raw webhook counters (which include generated
// churn) can only overestimate, never underestimate.
func trivialPR(s prSize) bool {
	nonGeneratedFiles := s.Files - s.GeneratedFiles
	return !s.Truncated && nonGeneratedFiles <= 2 && s.Additions+s.Deletions <= 50
}

// extremeChurn is the hard ceiling past which even the cohesion gate cannot
// rescue a PR: effort already excludes generated files and discounts
// repeated mechanical edits, so anything still beyond 5x the budget is far
// past a single review with no mechanical excuse left.
func extremeChurn(s prSize, budget int) bool {
	return budget > 0 && s.EstMinutes > 5*budget
}
