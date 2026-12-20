package usecase

import (
	"regexp"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// MatchConfidence classifies deterministic defect identity matching.
// Ambiguous matches MUST remain separate until validated.
type MatchConfidence string

const (
	matchExact         MatchConfidence = "exact"
	matchStrong        MatchConfidence = "strong_candidate"
	matchAmbiguous     MatchConfidence = "ambiguous"
	matchContradictory MatchConfidence = "contradictory"
	matchUnmatched     MatchConfidence = "unmatched"
)

// LifecycleState records post-discovery observation/classification labels.
// These states are NEVER visible to fresh discovery.
const (
	lifecycleNewlyReported    = "newly_reported"
	lifecycleStillPresent     = "still_present"
	lifecycleFixed            = "fixed"
	lifecycleRegressed        = "regressed"
	lifecycleNewlyIntroduced  = "newly_introduced"
	lifecyclePreviouslyMissed = "previously_missed"
	lifecycleDismissed        = "dismissed"
	lifecycleUnclear          = "unclear"
)

// DefectIdentity captures structured deterministic fields for matching defects
// across wording edits, line movement, and file renames without embeddings.
type DefectIdentity struct {
	Repo        string
	PRNumber    int
	Path        string
	Symbol      string
	Category    string
	Invariant   string
	Trigger     string
	Consequence string
	Proposition string
	Line        int
	Tokens      map[string]bool
}

var identTokenRe = regexp.MustCompile(`[a-z0-9_]{3,}`)
var causeMarkerRe = regexp.MustCompile(`(?m)\*\*Cause\*\*\s+[—-]\s+(.+)$`)

var identStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "when": true, "then": true, "into": true, "not": true, "but": true,
	"are": true, "was": true, "were": true, "has": true, "have": true, "had": true,
	"can": true, "could": true, "will": true, "would": true, "should": true, "may": true,
	"after": true, "before": true, "while": true, "without": true, "because": true,
	"only": true, "also": true, "still": true, "does": true, "did": true, "been": true,
	"trigger": true, "impact": true, "minimal": true, "fix": true, "line": true,
	"high": true, "medium": true, "low": true, "regression": true, "check": true,
}

func normalizeCause(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func extractTokens(parts ...string) map[string]bool {
	out := make(map[string]bool)
	for _, p := range parts {
		for _, tok := range identTokenRe.FindAllString(strings.ToLower(p), -1) {
			if identStopWords[tok] {
				continue
			}
			out[tok] = true
		}
	}
	return out
}

func tokenJaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := tokenIntersection(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func tokenIntersection(a, b map[string]bool) int {
	inter := 0
	for k := range a {
		if b[k] {
			inter++
		}
	}
	return inter
}

// tokenContainment captures refinement where one version adds evidence while
// retaining most of the other version's vocabulary. Jaccard alone undercounts
// that common checkpoint rewrite when one write-up is intentionally concise.
func tokenContainment(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	return float64(tokenIntersection(a, b)) / float64(min(len(a), len(b)))
}

// strongSharedTokens are long or identifier-like words: migration names,
// column names, function-shaped symbols and protocol constants. Requiring
// several of them prevents generic shared prose from collapsing distinct
// defects that happen to occupy the same line.
func strongSharedTokens(a, b map[string]bool) int {
	count := 0
	for tok := range a {
		if !b[tok] {
			continue
		}
		if len(tok) >= 10 || strings.Contains(tok, "_") {
			count++
		}
	}
	return count
}

func buildRenameMap(files []*github.FileInfo) map[string]string {
	m := make(map[string]string)
	for _, f := range files {
		if f.PreviousPath != "" && f.PreviousPath != f.Path {
			m[f.PreviousPath] = f.Path
		}
	}
	return m
}

func canonicalPath(p string, renames map[string]string) string {
	if len(renames) == 0 {
		return p
	}
	seen := 0
	for seen < 8 {
		next, ok := renames[p]
		if !ok || next == p {
			return p
		}
		p = next
		seen++
	}
	return p
}

func defectIDFromComment(repo string, pr int, c domain.Comment) DefectIdentity {
	inv := normalizeCause(c.RootCause)
	sym := strings.ToLower(strings.TrimSpace(c.Symbol))
	cat := strings.ToLower(strings.TrimSpace(c.Category))
	return DefectIdentity{
		Repo:        repo,
		PRNumber:    pr,
		Path:        c.Path,
		Symbol:      sym,
		Category:    cat,
		Invariant:   inv,
		Trigger:     normalizeCause(c.Trigger),
		Consequence: normalizeCause(c.Consequence),
		Proposition: normalizeCause(c.Body),
		Line:        c.Line,
		Tokens:      extractTokens(c.RootCause, c.Symbol, c.Trigger, c.Consequence, c.Body),
	}
}

func defectIDFromPrior(repo string, pr int, pf github.PriorFinding) DefectIdentity {
	inv := ""
	if m := causeMarkerRe.FindStringSubmatch(pf.Body); m != nil {
		inv = normalizeCause(m[1])
	}
	return DefectIdentity{
		Repo:      repo,
		PRNumber:  pr,
		Path:      pf.Path,
		Invariant: inv,
		Line:      pf.Line,
		Tokens:    extractTokens(inv, pf.Body),
	}
}

func propositionForPolarity(id DefectIdentity) string {
	if id.Invariant != "" {
		return id.Invariant
	}
	return id.Trigger
}

func hasExplicitNegation(s string) bool {
	s = " " + normalizeCause(s) + " "
	for _, marker := range []string{" not ", " cannot ", " can't ", " won't ", " never "} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// polarityConflict is deliberately narrow: it only vetoes strong matches when
// one normalized proposition contains an explicit modal/verbal negation and
// the other does not. It does not infer positive sentiment from absence of a
// marker; it merely prevents the clearest opposite-meaning collapse.
func polarityConflict(a, b DefectIdentity) bool {
	pa, pb := propositionForPolarity(a), propositionForPolarity(b)
	if pa == "" || pb == "" {
		return false
	}
	return hasExplicitNegation(pa) != hasExplicitNegation(pb)
}

// matchDefects compares two structured defect identities. It NEVER matches
// solely on file path, line number, keyword, or severity.
func directionConflict(a, b string) bool {
	a, b = " "+a+" ", " "+b+" "
	for _, pair := range [][2]string{
		{" before ", " after "}, {" less than ", " greater than "},
		{" allow ", " deny "}, {" signed ", " unsigned "},
		{" debit ", " credit "}, {" committed ", " rolled back "},
		{" retry occurs ", " retry never occurs "},
	} {
		first, second := pair[0], pair[1]
		aFirst, aSecond := strings.Contains(a, first), strings.Contains(a, second)
		bFirst, bSecond := strings.Contains(b, first), strings.Contains(b, second)
		if aFirst != aSecond && bFirst != bSecond && aFirst != bFirst {
			return true
		}
	}
	return false
}

func conflictingField(a, b string) bool {
	return a != "" && b != "" && a != b
}

func matchDefects(a, b DefectIdentity, renames map[string]string) MatchConfidence {
	if a.Repo != "" && b.Repo != "" && a.Repo != b.Repo {
		return matchUnmatched
	}
	if a.PRNumber != 0 && b.PRNumber != 0 && a.PRNumber != b.PRNumber {
		return matchUnmatched
	}
	pa, pb := canonicalPath(a.Path, renames), canonicalPath(b.Path, renames)
	if pa == "" || pb == "" || pa != pb {
		return matchUnmatched
	}
	if polarityConflict(a, b) || directionConflict(a.Proposition, b.Proposition) ||
		conflictingField(a.Symbol, b.Symbol) ||
		conflictingField(a.Category, b.Category) ||
		conflictingField(a.Trigger, b.Trigger) ||
		conflictingField(a.Consequence, b.Consequence) {
		return matchContradictory
	}
	if a.Invariant != "" && a.Invariant == b.Invariant {
		return matchExact
	}
	invOverlap := 0.0
	if a.Invariant != "" && b.Invariant != "" {
		invOverlap = tokenJaccard(extractTokens(a.Invariant), extractTokens(b.Invariant))
	}
	tokOverlap := tokenJaccard(a.Tokens, b.Tokens)

	// Same symbol plus substantial invariant or body overlap handles rewording
	// and line movement within the same function/method.
	if a.Symbol != "" && b.Symbol != "" && a.Symbol == b.Symbol {
		if invOverlap >= 0.45 || tokOverlap >= 0.45 {
			return matchStrong
		}
		return matchAmbiguous
	}
	if invOverlap >= 0.60 {
		return matchStrong
	}
	containment := tokenContainment(a.Tokens, b.Tokens)
	sharedStrong := strongSharedTokens(a.Tokens, b.Tokens)
	// A checkpoint often starts concise and is then refined with much more
	// evidence. Containment plus multiple identifier-like tokens recognizes
	// that rewrite while still requiring semantic substance beyond path/line.
	if containment >= 0.72 && sharedStrong >= 3 && a.Line != 0 && a.Line == b.Line {
		return matchStrong
	}
	if a.Line != 0 && a.Line == b.Line && tokOverlap >= 0.50 && sharedStrong >= 2 {
		return matchStrong
	}
	if tokOverlap >= 0.60 && sharedStrong >= 2 {
		return matchStrong
	}
	if a.Invariant == "" || b.Invariant == "" {
		if tokOverlap >= 0.55 {
			return matchStrong
		}
		if tokOverlap >= 0.30 {
			return matchAmbiguous
		}
	}
	if invOverlap >= 0.30 || tokOverlap >= 0.35 {
		return matchAmbiguous
	}
	return matchUnmatched
}

// findBestDefectMatch returns a unique match (exact or strong_candidate).
// Ties at strong_candidate downgrade to ambiguous so distinct defects are
// never silently collapsed.
func findBestDefectMatch(target DefectIdentity, candidates []DefectIdentity, renames map[string]string) (int, MatchConfidence) {
	bestIdx := -1
	bestConf := matchUnmatched
	tied := false
	for i, c := range candidates {
		conf := matchDefects(target, c, renames)
		switch conf {
		case matchExact:
			if bestConf == matchExact {
				return -1, matchAmbiguous
			}
			bestIdx, bestConf, tied = i, matchExact, false
		case matchStrong:
			if bestConf == matchExact {
				continue
			}
			if bestConf == matchStrong {
				tied = true
				continue
			}
			bestIdx, bestConf, tied = i, matchStrong, false
		case matchAmbiguous:
			if bestConf == matchUnmatched {
				bestConf = matchAmbiguous
			}
		}
	}
	if tied {
		return -1, matchAmbiguous
	}
	return bestIdx, bestConf
}

// classifyLifecycle runs strictly post-discovery to summarize lifecycle
// observations and detect independently rediscovered dismissed findings
// without ever suppressing fresh evidence.
func classifyLifecycle(repo string, pr int, files []*github.FileInfo, fresh []domain.Comment, prev *github.PreviousReview, priorStatuses []domain.PriorFindingStatus) (counts map[string]int, rediscoveredDismissed []int) {
	counts = make(map[string]int)
	renames := buildRenameMap(files)

	// Track explicit verification statuses from reconciliation.
	for _, pf := range priorStatuses {
		switch pf.Status {
		case lifecycleFixed:
			counts[lifecycleFixed]++
		case lifecycleStillPresent:
			counts[lifecycleStillPresent]++
		case lifecycleDismissed:
			counts[lifecycleDismissed]++
		default:
			counts[lifecycleUnclear]++
		}
	}

	if prev == nil {
		if len(fresh) > 0 {
			counts[lifecycleNewlyReported] += len(fresh)
		}
		return counts, nil
	}

	// Build candidate lists from prior findings, older findings, and dismissals.
	priorIDs := make([]DefectIdentity, 0, len(prev.Findings))
	for _, pf := range prev.Findings {
		priorIDs = append(priorIDs, defectIDFromPrior(repo, pr, pf))
	}
	olderIDs := make([]DefectIdentity, 0, len(prev.Older))
	for _, pf := range prev.Older {
		olderIDs = append(olderIDs, defectIDFromPrior(repo, pr, pf))
	}
	dismissedIDs := make([]DefectIdentity, 0, len(prev.Dismissed))
	for _, pf := range prev.Dismissed {
		dismissedIDs = append(dismissedIDs, defectIDFromPrior(repo, pr, pf))
	}

	for i, c := range fresh {
		id := defectIDFromComment(repo, pr, c)
		// Check dismissed history first strictly for transparency notes (never suppression).
		if idx, conf := findBestDefectMatch(id, dismissedIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) {
			rediscoveredDismissed = append(rediscoveredDismissed, i)
			counts[lifecycleDismissed]++
			counts[lifecycleNewlyReported]++
			continue
		}
		// Match against latest prior review; if matched and reconciled fixed -> regressed,
		// otherwise still_present.
		if idx, conf := findBestDefectMatch(id, priorIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) {
			if idx < len(priorStatuses) && priorStatuses[idx].Status == lifecycleFixed {
				counts[lifecycleRegressed]++
			}
			continue
		}
		// Without verified revision-ancestry evidence proving when the defect
		// was introduced, record as observation ("newly_reported") rather than
		// fabricating "previously_missed" or "newly_introduced".
		if idx, conf := findBestDefectMatch(id, olderIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) {
			counts[lifecycleRegressed]++
			continue
		}
		counts[lifecycleNewlyReported]++
	}
	return counts, rediscoveredDismissed
}
