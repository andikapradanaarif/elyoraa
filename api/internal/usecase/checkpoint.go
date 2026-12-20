package usecase

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Checkpoint states are server-owned lifecycle labels. Every active record
// needs a valid disposition in the review being published.
type checkpointState string

const (
	checkpointSaved        checkpointState = "saved"
	checkpointUpdated      checkpointState = "updated"
	checkpointConfirmed    checkpointState = "confirmed"
	checkpointConsolidated checkpointState = "consolidated"
	checkpointRetracted    checkpointState = "retracted"
	checkpointUnresolved   checkpointState = "unresolved"
)

type checkpointEvent struct {
	At        time.Time       `json:"at"`
	State     checkpointState `json:"state"`
	Rationale string          `json:"rationale,omitempty"`
}

// checkpointRecord is the server-owned record for one MCP checkpoint. The
// comment contains the current refined wording; history is deliberately small
// and never includes provider reasoning or transcript material.
type checkpointRecord struct {
	ID        string            `json:"id"`
	Original  domain.Comment    `json:"original"`
	Comment   domain.Comment    `json:"comment"`
	State     checkpointState   `json:"state"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	History   []checkpointEvent `json:"history,omitempty"`
}

func (r checkpointRecord) active() bool {
	// Active means the lead still exists in the current attempt and may be
	// updated or retracted. Confirmed/consolidated leads are not retracted, but
	// they no longer block completion unless a later update reopens them.
	return r.State != checkpointRetracted
}

func (r checkpointRecord) blocking() bool {
	return r.active()
}

func cloneCheckpointRecord(r checkpointRecord) checkpointRecord {
	out := r
	out.History = slices.Clone(r.History)
	out.Comment.CheckpointIDs = slices.Clone(r.Comment.CheckpointIDs)
	out.Original.CheckpointIDs = slices.Clone(r.Original.CheckpointIDs)
	return out
}

func checkpointRefs(c domain.Comment) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range append([]string{c.CheckpointID}, c.CheckpointIDs...) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func checkpointSeverityRank(s string) int {
	switch s {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

// mergeCheckpointComment preserves the final finding as the user-facing wording
// while conservatively carrying forward stronger evidence and never silently
// lowering severity during consolidation.
func mergeCheckpointComment(final, checkpoint domain.Comment) domain.Comment {
	out := final
	if checkpointSeverityRank(checkpoint.Severity) > checkpointSeverityRank(out.Severity) {
		out.Severity = checkpoint.Severity
	}
	if out.Verification == "" {
		out.Verification = checkpoint.Verification
	}
	if out.RegressionTest == "" {
		out.RegressionTest = checkpoint.RegressionTest
	}
	if out.RootCause == "" {
		out.RootCause = checkpoint.RootCause
	}
	if out.Baseline == "" {
		out.Baseline = checkpoint.Baseline
	}
	if out.Symbol == "" {
		out.Symbol = checkpoint.Symbol
	}
	if out.Category == "" {
		out.Category = checkpoint.Category
	}
	if out.Trigger == "" {
		out.Trigger = checkpoint.Trigger
	}
	if out.Consequence == "" {
		out.Consequence = checkpoint.Consequence
	}
	if out.Family == "" {
		out.Family = checkpoint.Family
	}
	if out.CodeAnchor == "" {
		out.CodeAnchor = checkpoint.CodeAnchor
	}
	if out.Side == "" {
		out.Side = checkpoint.Side
	}
	if out.StartLine == 0 {
		out.StartLine = checkpoint.StartLine
	}
	if out.EndLine == 0 {
		out.EndLine = checkpoint.EndLine
	}
	return out
}

// checkpointReconciliation is the deterministic result of comparing final
// findings with the current attempt's active checkpoint ledger.
type checkpointReconciliation struct {
	Matches         map[string]int
	Dispositions    map[string]checkpointState
	Unresolved      []checkpointRecord
	Invalid         []string
	ExplicitMatches int
	ImplicitMatches int
}

func (cr checkpointReconciliation) reason() string {
	if len(cr.Invalid) > 0 {
		return "The final answer used an invalid checkpoint reference. Treat the affected leads as unconfirmed."
	}
	if len(cr.Unresolved) > 0 {
		return "The final answer omitted one or more unretracted blocking checkpoints. Treat these leads as unconfirmed."
	}
	return ""
}

// reconcileCheckpoints validates explicit server-issued references first and
// then falls back to conservative deterministic identity matching for backward
// compatibility with model output that predates checkpoint IDs.
func reconcileCheckpoints(review *domain.Output, records []checkpointRecord, files []*github.FileInfo) checkpointReconciliation {
	result := checkpointReconciliation{Matches: map[string]int{}, Dispositions: map[string]checkpointState{}}
	if review == nil {
		return result
	}
	renames := buildRenameMap(files)
	byID := make(map[string]checkpointRecord, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
		if rec.State == checkpointRetracted {
			result.Dispositions[rec.ID] = checkpointRetracted
		}
	}

	// Validate explicit references. Invalid references are stripped immediately
	// so untrusted protocol metadata can never reach publication.
	claimed := map[string]int{}
	tainted := map[int]bool{}
	for i := range review.Comments {
		refs := checkpointRefs(review.Comments[i])
		provided := len(review.Comments[i].CheckpointIDs)
		if review.Comments[i].CheckpointID != "" {
			provided++
		}
		if provided != len(refs) {
			result.Invalid = append(result.Invalid, "duplicate or empty checkpoint reference")
			review.Comments[i].CheckpointID, review.Comments[i].CheckpointIDs = "", nil
			tainted[i] = true
			continue
		}
		if len(refs) == 0 {
			continue
		}
		valid := make([]string, 0, len(refs))
		for _, id := range refs {
			rec, ok := byID[id]
			if !ok || !rec.active() {
				result.Invalid = append(result.Invalid, fmt.Sprintf("unknown or inactive checkpoint %q", id))
				tainted[i] = true
				continue
			}
			if prior, dup := claimed[id]; dup && prior != i {
				result.Invalid = append(result.Invalid, fmt.Sprintf("checkpoint %q claimed by multiple final findings", id))
				tainted[i] = true
				continue
			}
			if !explicitReferencePlausible(rec.Comment, review.Comments[i], renames) {
				result.Invalid = append(result.Invalid, fmt.Sprintf("checkpoint %q does not plausibly match its final finding", id))
				tainted[i] = true
				continue
			}
			if slices.ContainsFunc(valid, func(other string) bool {
				return !explicitReferencePlausible(byID[other].Comment, rec.Comment, renames) ||
					!compatibleConsolidationEvidence(byID[other].Comment, rec.Comment)
			}) {
				result.Invalid = append(result.Invalid, "checkpoint consolidation contains distinct or ambiguous defects")
				tainted[i] = true
				continue
			}
			if len(refs) > 1 && !compatibleConsolidationEvidence(rec.Comment, review.Comments[i]) {
				result.Invalid = append(result.Invalid, "checkpoint consolidation would discard distinct evidence")
				tainted[i] = true
				continue
			}
			claimed[id] = i
			valid = append(valid, id)
		}
		review.Comments[i].CheckpointID = ""
		review.Comments[i].CheckpointIDs = nil
		if len(valid) == 1 {
			review.Comments[i].CheckpointID = valid[0]
		} else if len(valid) > 1 {
			review.Comments[i].CheckpointIDs = valid
		}
		for _, id := range valid {
			rec := byID[id]
			review.Comments[i] = mergeCheckpointComment(review.Comments[i], rec.Comment)
			// mergeCheckpointComment intentionally preserves finding content but
			// must not overwrite the validated protocol metadata just assigned.
			if len(valid) == 1 {
				review.Comments[i].CheckpointID = valid[0]
			} else {
				review.Comments[i].CheckpointIDs = valid
			}
			result.Matches[id] = i
			if len(valid) > 1 {
				result.Dispositions[id] = checkpointConsolidated
			} else {
				result.Dispositions[id] = checkpointConfirmed
			}
			result.ExplicitMatches++
		}
	}

	// Deterministic backward-compatible matching for checkpoints the model did
	// not explicitly reference. Ambiguity remains unresolved rather than being
	// collapsed merely because merging would improve completion.
	finalIDs := make([]DefectIdentity, len(review.Comments))
	for i, c := range review.Comments {
		finalIDs[i] = defectIDFromComment("", 0, c)
	}
	for _, rec := range records {
		if !rec.blocking() {
			continue
		}
		if _, ok := result.Matches[rec.ID]; ok {
			continue
		}
		candidateIDs := make([]DefectIdentity, 0, len(finalIDs))
		candidateIndex := make([]int, 0, len(finalIDs))
		for i := range review.Comments {
			if tainted[i] || len(checkpointRefs(review.Comments[i])) > 0 {
				continue // invalid/explicit protocol use is resolved by recovery, not silent fallback
			}
			candidateIDs = append(candidateIDs, finalIDs[i])
			candidateIndex = append(candidateIndex, i)
		}
		idx, conf := findBestDefectMatch(defectIDFromComment("", 0, rec.Comment), candidateIDs, renames)
		if idx >= 0 && (conf == matchExact || conf == matchStrong) && explicitReferencePlausible(rec.Comment, review.Comments[candidateIndex[idx]], renames) {
			finalIndex := candidateIndex[idx]
			review.Comments[finalIndex] = mergeCheckpointComment(review.Comments[finalIndex], rec.Comment)
			review.Comments[finalIndex].CheckpointID = rec.ID
			result.Matches[rec.ID] = finalIndex
			result.Dispositions[rec.ID] = checkpointConfirmed
			result.ImplicitMatches++
			continue
		}
		// Exact legacy comments are equivalent even when optional structured
		// identity fields were absent or rewritten by an older prompt version.
		for i, fc := range review.Comments {
			if !tainted[i] && len(checkpointRefs(fc)) == 0 && sameLegacyCheckpoint(fc, rec.Comment) {
				review.Comments[i].CheckpointID = rec.ID
				result.Matches[rec.ID] = i
				result.Dispositions[rec.ID] = checkpointConfirmed
				result.ImplicitMatches++
				break
			}
		}
		if _, ok := result.Matches[rec.ID]; !ok {
			result.Dispositions[rec.ID] = checkpointUnresolved
			result.Unresolved = append(result.Unresolved, rec)
		}
	}
	return result
}

// explicitReferencePlausible rejects references that are visibly unrelated
// without demanding exact wording: the reference itself is meaningful current-
// attempt evidence, but not permission to attach arbitrary checkpoint IDs.
func explicitReferencePlausible(checkpoint, final domain.Comment, renames map[string]string) bool {
	if canonicalPath(checkpoint.Path, renames) != canonicalPath(final.Path, renames) {
		return false
	}
	if checkpoint.Symbol != "" && final.Symbol != "" && !strings.EqualFold(checkpoint.Symbol, final.Symbol) {
		return false
	}
	if sameComment(checkpoint, final) || sameFindingContent(checkpoint, final) {
		return true
	}
	conf := matchDefects(defectIDFromComment("", 0, checkpoint), defectIDFromComment("", 0, final), renames)
	return conf == matchExact || conf == matchStrong
}

// In a many-to-one merge, distinct regression conditions or evidence
// should remain separate findings unless they can both be carried forward.
func compatibleConsolidationEvidence(a, b domain.Comment) bool {
	return !conflictingField(normalizeCause(a.Baseline), normalizeCause(b.Baseline)) &&
		!conflictingField(normalizeCause(a.Verification), normalizeCause(b.Verification)) &&
		!conflictingField(normalizeCause(a.RegressionTest), normalizeCause(b.RegressionTest))
}

// Replacing an observation needs corroboration beyond the reused ID and
// root-cause label. A fully specified unchanged trigger/consequence can
// corroborate a rewrite even when the prose has little overlap.
func checkpointRefinement(original, candidate domain.Comment, renames map[string]string) bool {
	if !explicitReferencePlausible(original, candidate, renames) {
		return false
	}
	if normalizeCause(original.Body) == normalizeCause(candidate.Body) {
		return true
	}
	a, b := extractTokens(original.Body), extractTokens(candidate.Body)
	if tokenIntersection(a, b) >= 2 && tokenContainment(a, b) >= 0.5 {
		return true
	}
	return original.Trigger != "" && original.Consequence != "" &&
		normalizeCause(original.Trigger) == normalizeCause(candidate.Trigger) &&
		normalizeCause(original.Consequence) == normalizeCause(candidate.Consequence)
}

func sameLegacyCheckpoint(a, b domain.Comment) bool {
	a.CheckpointID, b.CheckpointID = "", ""
	a.CheckpointIDs, b.CheckpointIDs = nil, nil
	return sameComment(a, b)
}

func sameComment(a, b domain.Comment) bool {
	// Checkpoint references are attempt protocol metadata, not finding content.
	// They must not defeat exact-content deduplication.
	a.CheckpointID, b.CheckpointID = "", ""
	a.CheckpointIDs, b.CheckpointIDs = nil, nil
	return reflect.DeepEqual(a, b)
}

func containsComment(comments []domain.Comment, target domain.Comment) bool {
	return slices.ContainsFunc(comments, func(c domain.Comment) bool { return sameComment(c, target) })
}

// applyCheckpointReconciliation mutates review into a conservative terminal
// state. Unresolved checkpoints are appended as unconfirmed leads;
// they never disappear merely because the final answer omitted them.
func applyCheckpointReconciliation(review *domain.Output, records []checkpointRecord, files []*github.FileInfo) (checkpointReconciliation, string) {
	rec := reconcileCheckpoints(review, records, files)
	active := make([]checkpointRecord, 0, len(records))
	for _, r := range records {
		if r.active() {
			active = append(active, r)
		}
	}
	if len(review.Comments) == 0 && len(active) > 0 {
		for _, r := range active {
			review.Comments = append(review.Comments, r.Comment)
		}
		return rec, "The final answer omitted all checkpointed findings. Treat these leads as unconfirmed."
	}
	if reason := rec.reason(); reason != "" {
		for _, r := range rec.Unresolved {
			review.Comments = append(review.Comments, r.Comment)
		}
		return rec, reason
	}
	return rec, ""
}

func checkpointRecordsFromOutput(saved *domain.Output) []checkpointRecord {
	if saved == nil {
		return nil
	}
	out := make([]checkpointRecord, 0, len(saved.Comments))
	for i, c := range saved.Comments {
		id := c.CheckpointID
		if id == "" {
			id = fmt.Sprintf("legacy_%03d", i+1)
		}
		out = append(out, checkpointRecord{ID: id, Comment: c, State: checkpointSaved})
	}
	return out
}
