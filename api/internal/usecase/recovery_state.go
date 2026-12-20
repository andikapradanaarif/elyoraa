package usecase

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Recovery can change its own ledgers while the model is running. Only the
// coordinator can commit that state, after evaluation and cancellation checks.
func (p *reviewProgress) stageRecovery(obj recoveryObjective) (*reviewProgress, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stage := &reviewProgress{
		base: p.base, head: p.head, patches: p.patches, renames: p.renames,
		offsets: maps.Clone(p.offsets), patchIDs: maps.Clone(p.patchIDs),
		completedPatches: maps.Clone(p.completedPatches),
		paths:            maps.Clone(p.paths), comments: cloneComments(p.comments),
		checkpoints:   make(map[string]*checkpointRecord, len(p.checkpoints)),
		checkpointSeq: p.checkpointSeq, observation: p.observation, retractions: p.retractions,
		recoveryKind: obj.Kind, recoveryCheckpointIDs: make(map[string]bool),
	}
	for _, id := range obj.CheckpointIDs {
		stage.recoveryCheckpointIDs[id] = true
	}
	for id, rec := range p.checkpoints {
		copy := cloneCheckpointRecord(*rec)
		stage.checkpoints[id] = &copy
	}
	return stage, p.generation
}

func (p *reviewProgress) finishRecovery(ctx context.Context, stage *reviewProgress, generation uint64, accepted bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	stage.mu.Lock()
	defer stage.mu.Unlock()
	if ctx.Err() != nil || p.generation != generation || p.head != stage.head || p.base != stage.base {
		return false
	}
	p.generation++
	if accepted {
		p.offsets, p.patchIDs = maps.Clone(stage.offsets), maps.Clone(stage.patchIDs)
		p.completedPatches = maps.Clone(stage.completedPatches)
		p.paths = maps.Clone(stage.paths)
		p.retractions = stage.retractions
	}
	for id, rec := range stage.checkpoints {
		if !accepted && p.checkpoints[id] != nil {
			continue
		}
		copy := cloneCheckpointRecord(*rec)
		if !accepted {
			// New observations survive failed transactions as unresolved
			// leads. A retraction inside the same failed session has no effect.
			copy.Comment = copy.Original
			copy.State = checkpointUnresolved
		}
		p.checkpoints[id] = &copy
	}
	p.checkpointSeq = stage.checkpointSeq
	p.rebuildActiveCommentsLocked()
	return true
}

func (p *reviewProgress) includeUnconfirmed(out *domain.Output) {
	for _, rec := range p.checkpointLedger() {
		if rec.active() && !containsComment(out.Comments, rec.Comment) {
			out.Comments = append(out.Comments, rec.Comment)
		}
	}
}

// Location corrections can move a finding. Its substantive fields stay fixed.
func sameFindingContent(a, b domain.Comment) bool {
	a.Line, b.Line = 0, 0
	a.Side, b.Side = "", ""
	a.StartLine, b.StartLine = 0, 0
	a.EndLine, b.EndLine = 0, 0
	a.CodeAnchor, b.CodeAnchor = "", ""
	return sameComment(a, b)
}

func (p *reviewProgress) sessionNeedsPatch(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, pending := p.sessionOffsets[path]
	return pending
}

func scopedFindings(out *domain.Output, ledger []checkpointRecord, obj recoveryObjective) []domain.Comment {
	if out == nil || obj.continuation() || obj.Kind == "structured_output" {
		return nil
	}
	var scoped []domain.Comment
	for i, c := range out.Comments {
		if slices.Contains(obj.FindingIndices, i) || obj.Kind == "checkpoint" &&
			slices.ContainsFunc(ledger, func(rec checkpointRecord) bool {
				return slices.Contains(obj.CheckpointIDs, rec.ID) && (slices.Contains(checkpointRefs(c), rec.ID) || sameComment(c, rec.Comment))
			}) {
			scoped = append(scoped, c)
		}
	}
	return scoped
}

// The wire format remains compatible with existing Crush review fixtures.
// Only fields authorized by the objective are merged into authoritative state.
func mergeRecoveryOutput(base, delta *domain.Output, ledger []checkpointRecord, pr *github.PRInfo, obj recoveryObjective) (*domain.Output, error) {
	if delta.Comments == nil {
		return nil, errors.New("missing comments array")
	}
	if obj.Kind == "structured_output" {
		return delta, nil
	}
	out := cloneOutput(base)
	out.UnresolvedWork = out.UnresolvedWork || delta.UnresolvedWork
	out.OutstandingFiles = unionStrings(out.OutstandingFiles, delta.OutstandingFiles)
	out.OutstandingPasses = unionStrings(out.OutstandingPasses, delta.OutstandingPasses)
	if out.Comments == nil {
		out.Comments = []domain.Comment{}
	}
	if obj.continuation() {
		for _, path := range delta.FilesReviewed {
			if !slices.Contains(base.FilesReviewed, path) && !slices.Contains(obj.MissingFiles, path) {
				return nil, fmt.Errorf("recovery claimed file outside coverage scope: %s", path)
			}
		}
		for _, pass := range delta.PassesCompleted {
			if !slices.Contains(base.PassesCompleted, pass) && !slices.Contains(obj.MissingPasses, pass) {
				return nil, fmt.Errorf("recovery claimed pass outside coverage scope: %s", pass)
			}
		}
		out.FilesReviewed = unionStrings(base.FilesReviewed, delta.FilesReviewed)
		out.PassesCompleted = unionStrings(base.PassesCompleted, delta.PassesCompleted)
		out.OutstandingFiles = unionStrings(delta.OutstandingFiles, slices.DeleteFunc(out.OutstandingFiles, func(path string) bool {
			return slices.Contains(obj.MissingFiles, path) && slices.Contains(delta.FilesReviewed, path)
		}))
		out.OutstandingPasses = unionStrings(delta.OutstandingPasses, slices.DeleteFunc(out.OutstandingPasses, func(pass string) bool {
			return slices.Contains(obj.MissingPasses, pass) && slices.Contains(delta.PassesCompleted, pass)
		}))
		out.Partial = delta.Partial
		out.Summary = appendAssessment(base.Summary, delta.Summary)
		if obj.SweepNeeded && strings.TrimSpace(delta.HighSeveritySweep) != "" {
			out.HighSeveritySweep = delta.HighSeveritySweep
		}
		for _, c := range delta.Comments {
			if containsComment(out.Comments, c) {
				continue
			}
			if !slices.Contains(obj.InspectionPaths, c.Path) && !slices.Contains(obj.MissingFiles, c.Path) {
				return nil, fmt.Errorf("new finding at %s outside continuation scope", c.Path)
			}
			if !slices.ContainsFunc(pr.Files, func(f *github.FileInfo) bool { return f.Path == c.Path }) {
				return nil, fmt.Errorf("new finding at %s outside manifest", c.Path)
			}
			out.Comments = append(out.Comments, c)
		}
		return out, nil
	}
	if delta.Partial {
		return nil, errors.New("partial adjudication cannot replace a review")
	}
	scope := scopedFindings(base, ledger, obj)
	if obj.Kind == "location" {
		renames := buildRenameMap(pr.Files)
		used := make(map[int]bool)
		for _, i := range obj.FindingIndices {
			original := base.Comments[i]
			idx := -1
			for j, c := range delta.Comments {
				a, b := original, c
				a.Path, b.Path = canonicalPath(a.Path, renames), canonicalPath(b.Path, renames)
				if !used[j] && sameFindingContent(a, b) {
					if idx >= 0 {
						return nil, errors.New("ambiguous location correction")
					}
					idx = j
				}
			}
			if idx < 0 {
				return nil, errors.New("location correction changed or omitted a finding")
			}
			used[idx] = true
			c := delta.Comments[idx]
			original.Path, original.Line, original.Side = c.Path, c.Line, c.Side
			original.StartLine, original.EndLine, original.CodeAnchor = c.StartLine, c.EndLine, c.CodeAnchor
			out.Comments[i] = original
		}
		for i, c := range delta.Comments {
			if !used[i] && !containsComment(base.Comments, c) {
				return nil, errors.New("location correction added unrelated finding")
			}
		}
		return out, nil
	}
	out.Comments = slices.DeleteFunc(out.Comments, func(c domain.Comment) bool { return containsComment(scope, c) })
	renames := buildRenameMap(pr.Files)
	for _, c := range delta.Comments {
		if containsComment(out.Comments, c) {
			continue
		}
		if !slices.ContainsFunc(scope, func(prev domain.Comment) bool { return explicitReferencePlausible(prev, c, renames) }) &&
			!(obj.Kind == "checkpoint" && slices.ContainsFunc(ledger, func(rec checkpointRecord) bool {
				return slices.Contains(obj.CheckpointIDs, rec.ID) && explicitReferencePlausible(rec.Comment, c, renames)
			})) {
			return nil, fmt.Errorf("recovery attempted to change an unrelated finding at %s:%d", c.Path, c.Line)
		}
		out.Comments = append(out.Comments, c)
	}
	if out.Summary == "" {
		out.Summary = delta.Summary
	}
	return out, nil
}

func (p *reviewProgress) partialSnapshot(out *domain.Output) *domain.Output {
	if out == nil {
		out = p.snapshot()
		if out == nil {
			return nil
		}
	}
	copy := cloneOutput(out)
	copy.Partial = true
	copy.FilesReviewed = slices.DeleteFunc(copy.FilesReviewed, func(path string) bool {
		return slices.Contains(copy.OutstandingFiles, path)
	})
	p.includeUnconfirmed(copy)
	p.unseen(copy)
	return copy
}

func appendAssessment(previous, continuation string) string {
	if previous == "" {
		return continuation
	}
	if continuation == "" || previous == continuation {
		return previous
	}
	return previous + "\n\nContinuation: " + continuation
}

func dedupeExactFindings(comments []domain.Comment) []domain.Comment {
	if comments == nil {
		return nil
	}
	out := make([]domain.Comment, 0, len(comments))
	for _, c := range comments {
		if len(checkpointRefs(c)) != 0 || !containsComment(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func (p *reviewProgress) sameManifest(pr *github.PRInfo) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionID == 0 || len(p.paths) != len(pr.Files) {
		return false
	}
	seen := make(map[string]bool, len(pr.Files))
	for _, f := range pr.Files {
		if f == nil || f.Path == "" || seen[f.Path] {
			return false
		}
		if _, ok := p.paths[f.Path]; !ok {
			return false
		}
		seen[f.Path] = true
	}
	return true
}

// Preserve independently reportable blockers from a rejected continuation as
// leads. They may appear in a partial report and still need adjudication.
func (p *reviewProgress) retainContinuationLeads(base, response *domain.Output, obj recoveryObjective) {
	if response == nil || !obj.continuation() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	active := 0
	for _, rec := range p.checkpoints {
		if rec.active() {
			active++
		}
	}
	for _, c := range response.Comments {
		if active >= 30 || len(p.checkpoints) >= maxCheckpointRecords {
			break
		}
		if checkpointSeverityRank(c.Severity) < 2 || findingSemantics(c) != "" ||
			!slices.Contains(obj.MissingFiles, c.Path) || containsComment(base.Comments, c) || containsComment(p.comments, c) {
			continue
		}
		if _, pending := p.sessionOffsets[c.Path]; pending || p.patchPendingLocked(c.Path) {
			continue
		}
		c.CheckpointID, c.CheckpointIDs = "", nil
		p.checkpointSeq++
		id := fmt.Sprintf("cp_%04d", p.checkpointSeq)
		now := time.Now()
		p.checkpoints[id] = &checkpointRecord{ID: id, Original: c, Comment: c, State: checkpointUnresolved, CreatedAt: now, UpdatedAt: now}
		p.comments = append(p.comments, c)
		active++
	}
}

func (p *reviewProgress) validateInspectionEvidence(base, delta *domain.Output, obj recoveryObjective) error {
	if !obj.continuation() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	claimsPass := slices.ContainsFunc(obj.MissingPasses, func(pass string) bool {
		return slices.Contains(delta.PassesCompleted, pass)
	})
	claimsSweep := obj.SweepNeeded && strings.TrimSpace(delta.HighSeveritySweep) != ""
	if claimsPass || claimsSweep {
		if len(obj.InspectionPaths) == 0 {
			return errors.New("substantive audit completion has no reviewable diff scope")
		}
		for _, path := range obj.InspectionPaths {
			if !p.sessionDelivered[path] {
				return fmt.Errorf("substantive audit completion lacks current-session diff for %s", path)
			}
		}
	}
	for _, path := range base.OutstandingFiles {
		if slices.Contains(obj.MissingFiles, path) && slices.Contains(delta.FilesReviewed, path) && !p.sessionDelivered[path] {
			return fmt.Errorf("explicitly outstanding file %s lacks current-session diff", path)
		}
	}
	return nil
}
