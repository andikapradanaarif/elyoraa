package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// One pinned review execution. Recovery uses a private copy for each invocation.
type reviewProgress struct {
	intent                  string
	guidelines              string
	totalCalls, retractions int
	cachedPath, cachedDiff  string
	observation             *queue.ReviewAttempt // written by the runner only
	check                   *checkController     // coalesced in-progress Check Run updates
	startedAt               time.Time
	base, head              string
	patches                 map[string]string // omitted PR patches, indexed by exact manifest path
	offsets                 map[string]int    // outstanding review-wide receipts, removed at EOF
	sessionOffsets          map[string]int    // contiguous delivery in this invocation
	sessionDelivered        map[string]bool   // completed delivery in this invocation
	completedPatches        map[string]bool
	patchIDs                map[string][32]byte // fixes content identity across pages
	generation              uint64
	sessionID               uint64
	renames                 map[string]string
	recoveryKind            string
	recoveryCheckpointIDs   map[string]bool
	witnessed               map[string]string
	mu                      sync.Mutex
	paths                   map[string]bool
	comments                []domain.Comment
	checkpoints             map[string]*checkpointRecord
	checkpointSeq           int
	deadline                time.Time
	calls                   int
	recoveryTargets         map[string]bool // non-nil only for a bounded continuation run
	recoveryTrustedPatches  map[string]bool // omitted patches already evidenced before recovery
	telemetryBaseTries      int
	telemetryBaseModelMS    int64
}

func newReviewProgress(pr *github.PRInfo) *reviewProgress {
	p := &reviewProgress{paths: map[string]bool{}, checkpoints: map[string]*checkpointRecord{}, base: pr.BaseSHA, head: pr.HeadSHA, renames: buildRenameMap(pr.Files)}
	for _, f := range pr.Files {
		p.paths[f.Path] = false
	}
	return p
}

func (p *reviewProgress) start(deadline time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	p.sessionID++
	p.offsets = make(map[string]int, len(p.patches))
	p.sessionOffsets = p.offsets
	p.patchIDs = make(map[string][32]byte)
	p.completedPatches = make(map[string]bool, len(p.patches))
	p.witnessed = nil
	for path := range p.patches {
		p.offsets[path] = 0
	}
	p.recoveryTargets = nil
	p.recoveryTrustedPatches = nil
	p.deadline = deadline
	p.calls = 0
}

// A new model must read a targeted patch from byte zero. Review-wide
// obligations and completed receipts survive the change of model process.
func (p *reviewProgress) startTargeted(deadline time.Time, targets []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	p.sessionID++
	p.recoveryTargets = make(map[string]bool, len(targets))
	p.sessionOffsets = make(map[string]int)
	p.sessionDelivered = make(map[string]bool)
	if p.patchIDs == nil {
		p.patchIDs = make(map[string][32]byte)
	}
	if p.completedPatches == nil {
		p.completedPatches = make(map[string]bool)
	}
	p.witnessed = nil
	for _, path := range targets {
		p.recoveryTargets[path] = true
		if _, omitted := p.patches[path]; omitted {
			p.sessionOffsets[path] = 0
		}
	}
	p.recoveryTrustedPatches = make(map[string]bool)
	for path := range p.patches {
		if p.completedPatches[path] {
			p.recoveryTrustedPatches[path] = true
		}
	}
	p.deadline = deadline
	p.calls = 0
}

func (p *reviewProgress) setRecoveryTargets(targets []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recoveryTargets = make(map[string]bool, len(targets))
	for _, path := range targets {
		p.recoveryTargets[path] = true
	}
}

func (p *reviewProgress) clearRecoveryTargets() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recoveryTargets = nil
	p.recoveryTrustedPatches = nil
	p.sessionOffsets = nil
	p.deadline = time.Time{}
	p.generation++
	p.sessionID++
}

// Seal the tool session before the coordinator reads its candidate state.
// Preserve receipt offsets for validation while rejecting in-flight writes
// that arrive after the model process exits.
func (p *reviewProgress) sealToolSession() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessionID++
	p.deadline = time.Time{}
	p.witnessed = nil
}

func (p *reviewProgress) recoveryTargetSnapshot() ([]string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recoveryTargets == nil {
		return nil, false
	}
	out := make([]string, 0, len(p.recoveryTargets))
	for path := range p.recoveryTargets {
		out = append(out, path)
	}
	slices.Sort(out)
	return out, true
}

func (p *reviewProgress) setTelemetryBase(tries int, modelMS int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.telemetryBaseTries = tries
	p.telemetryBaseModelMS = modelMS
}

func (p *reviewProgress) telemetryBase() (int, int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.telemetryBaseTries, p.telemetryBaseModelMS
}

func (p *reviewProgress) toolCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalCalls
}

func (p *reviewProgress) pendingPatchPaths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.offsets))
	for path := range p.patches {
		if p.patchPendingLocked(path) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// Keep the clock separate from repository content in the MCP response.
// Reports current-run evidence progress only — never prior rounds or judgments.
func (p *reviewProgress) reminder() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++

	left := time.Until(p.deadline)
	totalFiles := len(p.paths)
	checkpointed := 0
	for _, done := range p.paths {
		if done {
			checkpointed++
		}
	}
	awaiting := len(p.offsets)
	remBytes := 0
	for path, next := range p.offsets {
		if patch := p.patches[path]; len(patch) > next {
			remBytes += len(patch) - next
		}
	}
	if left <= 30*time.Second {
		if awaiting > 0 {
			return fmt.Sprintf("Review time nearly exhausted (%d/%d files checkpointed, %d still awaiting patch delivery). Return final JSON now, marked partial if incomplete.", checkpointed, totalFiles, awaiting)
		}
		return "Review time nearly exhausted. Return final JSON now, marked partial if incomplete."
	}
	if p.calls%5 == 0 {
		if awaiting > 0 {
			return fmt.Sprintf("%d seconds left before finalization. %d/%d files checkpointed; %d awaiting patch delivery (%d KiB known remaining). Checkpoint completed work and prioritize unseen files before continuing.", int(left.Seconds()), checkpointed, totalFiles, awaiting, (remBytes+1023)/1024)
		}
		return fmt.Sprintf("%d seconds left. %d/%d files checkpointed. Checkpoint completed work before continuing.", int(left.Seconds()), checkpointed, totalFiles)
	}
	return ""
}

const (
	maxCheckpointRecords = 60
	maxCheckpointEvents  = 16
)

func (p *reviewProgress) save(raw json.RawMessage) (string, error) {
	if len(raw) > 64<<10 {
		return "", errors.New("checkpoint update too large")
	}
	if err := uniqueReviewJSON(raw); err != nil {
		return "", errors.New("invalid checkpoint JSON")
	}
	var delta struct {
		domain.Output
		Retract *struct {
			CheckpointID string `json:"checkpoint_id"`
			Path         string `json:"path"`
			Line         int    `json:"line"`
			Body         string `json:"body"`
			Rationale    string `json:"rationale"`
			Evidence     string `json:"evidence"`
		} `json:"retract"`
	}
	if err := json.Unmarshal(raw, &delta); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Until(p.deadline) <= 0 {
		return "", errors.New("attempt expired")
	}
	if x := delta.Retract; x != nil {
		reason := strings.TrimSpace(x.Rationale)
		if len(reason) < 20 || len(reason) > 1200 || len(delta.FilesReviewed)+len(delta.Comments) != 0 {
			return "", errors.New("send one retraction with a specific disproof rationale (20-1200 bytes)")
		}
		var rec *checkpointRecord
		if id := strings.TrimSpace(x.CheckpointID); id != "" {
			candidate, ok := p.checkpoints[id]
			if !ok || !candidate.active() {
				return "", errors.New("no active checkpoint with that checkpoint_id")
			}
			rec = candidate
		} else {
			for _, candidate := range p.checkpoints {
				c := candidate.Comment
				if candidate.active() && c.Path == x.Path && c.Line == x.Line && c.Body == x.Body {
					if rec != nil {
						return "", errors.New("ambiguous checkpoint; use checkpoint_id")
					}
					rec = candidate
				}
			}
			if rec == nil {
				return "", errors.New("no matching saved finding")
			}
		}
		if p.recoveryKind != "" && (p.recoveryKind != "checkpoint" || !p.recoveryCheckpointIDs[rec.ID]) {
			return "", errors.New("checkpoint is outside the adjudication scope")
		}
		if len(rec.History) >= maxCheckpointEvents-2 {
			return "", errors.New("checkpoint mutation limit reached")
		}
		if !p.hasDisproofWitness(rec.Comment.Path, rec.Original.Path, x.Evidence) {
			return "", errors.New("retraction requires a concrete excerpt delivered from the pinned head")
		}
		p.generation++
		rec.State = checkpointRetracted
		rec.UpdatedAt = time.Now()
		rec.History = append(rec.History, checkpointEvent{At: rec.UpdatedAt, State: checkpointRetracted, Rationale: reason})
		p.rebuildActiveCommentsLocked()
		p.retractions++
		return checkpointToolResponse("retracted", nil, "Retracted the disproven finding. Continue the independent review."), nil
	}
	if len(delta.FilesReviewed)+len(delta.Comments) == 0 {
		return "", errors.New("empty checkpoint")
	}
	for _, path := range delta.FilesReviewed {
		if _, ok := p.paths[path]; !ok {
			return "", errors.New("unknown changed file")
		}
		if p.patchPendingLocked(path) {
			return "", errors.New("retrieve the complete scoped diff before checkpointing this path")
		}
		if _, pending := p.sessionOffsets[path]; pending {
			return "", errors.New("targeted patch must be delivered in this session")
		}
		if p.recoveryTargets != nil {
			if _, omitted := p.patches[path]; omitted && !p.recoveryTargets[path] && !p.recoveryTrustedPatches[path] {
				return "", errors.New("path is outside the bounded recovery scope and lacks prior complete patch evidence")
			}
		}
	}
	activeCount := 0
	for _, rec := range p.checkpoints {
		if rec.active() {
			activeCount++
		}
	}
	var newComments []domain.Comment
	for _, c := range delta.Comments {
		if c.CheckpointID == "" && len(c.CheckpointIDs) > 0 {
			return "", errors.New("checkpoint_ids is final-answer protocol metadata, not valid for saving a checkpoint")
		}
		if strings.TrimSpace(c.CheckpointID) == "" && !containsComment(p.comments, c) && !containsComment(newComments, c) {
			newComments = append(newComments, c)
		}
	}
	if activeCount+len(newComments) > 30 || len(p.checkpoints)+len(newComments) > maxCheckpointRecords {
		return "", errors.New("checkpoint limit reached")
	}
	updated := make(map[string]bool)
	for _, c := range delta.Comments {
		if _, ok := p.paths[canonicalPath(c.Path, p.renames)]; !ok || crushSensitivePath(c.Path) || c.Line < 1 || strings.TrimSpace(c.Body) == "" || len(c.Body)+len(c.Verification)+len(c.RootCause)+len(c.Baseline) > 1200 || len(c.Trigger)+len(c.Consequence)+len(c.Symbol)+len(c.Category)+len(c.Family)+len(c.RegressionTest)+len(c.CodeAnchor)+len(c.Side) > 1200 || len(c.CheckpointID) > 24 || len(c.CheckpointIDs) > 0 || !slices.Contains([]string{"high", "medium", "low"}, c.Severity) {
			return "", errors.New("invalid checkpoint comment")
		}
		if id := strings.TrimSpace(c.CheckpointID); id != "" {
			rec, ok := p.checkpoints[id]
			if !ok || !rec.active() {
				return "", errors.New("unknown or inactive checkpoint_id")
			}
			if updated[id] {
				return "", errors.New("duplicate checkpoint update")
			}
			updated[id] = true
			if p.recoveryKind != "" && (p.recoveryKind != "checkpoint" || !p.recoveryCheckpointIDs[id]) {
				return "", errors.New("checkpoint is outside the adjudication scope")
			}
			if c.Severity == rec.Comment.Severity && sameCheckpointContent(rec.Comment, mergeCheckpointComment(c, rec.Comment)) {
				continue
			}
			if len(rec.History) >= maxCheckpointEvents-2 {
				return "", errors.New("checkpoint mutation limit reached")
			}
			if checkpointSeverityRank(c.Severity) < checkpointSeverityRank(rec.Comment.Severity) ||
				!checkpointRefinement(rec.Comment, c, p.renames) ||
				!checkpointRefinement(rec.Original, c, p.renames) {
				return "", errors.New("checkpoint update changes defect identity or lowers severity")
			}
		}
	}
	p.generation++
	for _, path := range delta.FilesReviewed {
		p.paths[path] = true
	}
	issued := make([]checkpointIssued, 0, len(delta.Comments))
	now := time.Now()
	for _, c := range delta.Comments {
		c.CheckpointIDs = nil
		// Re-sending byte-identical content without the ID is treated as an
		// idempotent retry of the same write, not as a second finding.
		if strings.TrimSpace(c.CheckpointID) == "" {
			duplicate := ""
			for _, rec := range p.checkpoints {
				if rec.active() && sameCheckpointContent(rec.Comment, c) {
					duplicate = rec.ID
					break
				}
			}
			if duplicate != "" {
				issued = append(issued, checkpointIssued{CheckpointID: duplicate, Path: c.Path, Line: c.Line})
				continue
			}
		}
		if id := strings.TrimSpace(c.CheckpointID); id != "" {
			rec := p.checkpoints[id]
			c.CheckpointID = ""
			c = mergeCheckpointComment(c, rec.Comment)
			if sameCheckpointContent(rec.Comment, c) {
				issued = append(issued, checkpointIssued{CheckpointID: rec.ID, Path: c.Path, Line: c.Line})
				continue
			}
			rec.Comment = c
			rec.State = checkpointUpdated
			rec.UpdatedAt = now
			rec.History = append(rec.History, checkpointEvent{At: now, State: checkpointUpdated, Rationale: "refined checkpoint"})
			issued = append(issued, checkpointIssued{CheckpointID: rec.ID, Path: c.Path, Line: c.Line, Updated: true})
			continue
		}
		p.checkpointSeq++
		id := fmt.Sprintf("cp_%04d", p.checkpointSeq)
		c.CheckpointID = ""
		p.checkpoints[id] = &checkpointRecord{
			ID:        id,
			Comment:   c,
			Original:  c,
			State:     checkpointSaved,
			CreatedAt: now,
			UpdatedAt: now,
			History:   []checkpointEvent{{At: now, State: checkpointSaved}},
		}
		issued = append(issued, checkpointIssued{CheckpointID: id, Path: c.Path, Line: c.Line})
	}
	p.rebuildActiveCommentsLocked()
	p.calls = 0
	done := 0
	for _, ok := range p.paths {
		if ok {
			done++
		}
	}
	total := len(p.paths)
	check := p.check
	started := p.startedAt
	p.mu.Unlock()
	if check != nil && !started.IsZero() {
		check.progress(done, total, time.Since(started))
	}
	p.mu.Lock()
	return checkpointToolResponse("saved", issued, fmt.Sprintf("Saved. %d seconds left. Finish now if close to the limit.", int(time.Until(p.deadline).Seconds()))), nil
}

type checkpointIssued struct {
	CheckpointID string `json:"checkpoint_id"`
	Path         string `json:"path"`
	Line         int    `json:"line"`
	Updated      bool   `json:"updated,omitempty"`
}

func checkpointToolResponse(status string, findings []checkpointIssued, message string) string {
	payload := map[string]any{"status": status, "message": message}
	if findings != nil {
		payload["findings"] = findings
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return message
	}
	return string(raw)
}

func sameCheckpointContent(a, b domain.Comment) bool {
	a.CheckpointID, b.CheckpointID = "", ""
	a.CheckpointIDs, b.CheckpointIDs = nil, nil
	return sameComment(a, b)
}

// noteCheckpointDispositions records validated reconciliation outcomes in the
// canonical in-memory ledger. Confirmed/consolidated checkpoints stop blocking
// completion but remain retractable and can be reopened by a later MCP update.
func (p *reviewProgress) noteCheckpointDispositions(dispositions map[string]checkpointState) {
	if len(dispositions) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	ids := make([]string, 0, len(dispositions))
	for id := range dispositions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		state := dispositions[id]
		rec, ok := p.checkpoints[id]
		if !ok || rec.State == checkpointRetracted {
			continue
		}
		switch state {
		case checkpointConfirmed, checkpointConsolidated, checkpointUnresolved:
			if rec.State == state || len(rec.History) >= maxCheckpointEvents {
				continue
			}
			p.generation++
			rec.State = state
			rec.UpdatedAt = now
			rec.History = append(rec.History, checkpointEvent{At: now, State: state})
		}
	}
}

func (p *reviewProgress) rebuildActiveCommentsLocked() {
	p.comments = p.comments[:0]
	ids := make([]string, 0, len(p.checkpoints))
	for id := range p.checkpoints {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		rec := p.checkpoints[id]
		if rec.active() {
			p.comments = append(p.comments, rec.Comment)
		}
	}
}

func (p *reviewProgress) snapshot() *domain.Output {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := &domain.Output{Comments: cloneComments(p.comments)}
	for path, done := range p.paths {
		if done {
			out.FilesReviewed = append(out.FilesReviewed, path)
		}
	}
	if len(out.FilesReviewed)+len(out.Comments) == 0 {
		return nil
	}
	return out
}

func cloneComments(in []domain.Comment) []domain.Comment {
	out := slices.Clone(in)
	for i := range out {
		out[i].CheckpointIDs = slices.Clone(in[i].CheckpointIDs)
	}
	return out
}

func (p *reviewProgress) checkpointLedger() []checkpointRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]checkpointRecord, 0, len(p.checkpoints))
	for _, rec := range p.checkpoints {
		out = append(out, cloneCheckpointRecord(*rec))
	}
	slices.SortFunc(out, func(a, b checkpointRecord) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func fullCoverage(pr *github.PRInfo, review *domain.Output) bool {
	if pr.FilesTruncated || len(pr.Files) == 0 || review.Partial || outstandingReviewWork(review) {
		return false
	}
	for _, f := range pr.Files {
		if !slices.Contains(review.FilesReviewed, f.Path) {
			return false
		}
	}
	for _, pass := range requiredReviewPasses {
		if !slices.Contains(review.PassesCompleted, pass) {
			return false
		}
	}
	return true
}

// Keep partial results outside the GitHub review history so they cannot
// displace the last complete review or change its verdict.
func (r *ReviewUsecase) postPartial(ctx context.Context, j domain.Review, worktree string, pr *github.PRInfo, out *domain.Output, reason string) error {
	return r.postPartialForCategory(ctx, j, worktree, pr, out, reason, "evidence", nil)
}

func (r *ReviewUsecase) postPartialForCategory(ctx context.Context, j domain.Review, worktree string, pr *github.PRInfo, out *domain.Output, reason, category string, unresolved []resolvedFinding) error {
	if r.metrics != nil {
		r.metrics.IncReviewPartial(category)
	}
	var body string
	switch category {
	case "location":
		body = locationPartialBody(pr, out, unresolved, reason)
	case "provider":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nRetry with `@%s /review` once the model provider is available.", r.cfg.BotHandle)
	case "checkpoint":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nThe checkpointed leads above remain unconfirmed. Retry with `@%s /review` if this appears transient; splitting is not required solely for a checkpoint conflict.", r.cfg.BotHandle)
	case "structured_output":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nThe reviewer produced unusable structured output, so no verdict was published. Retry with `@%s /review` if this appears transient; no PR split is needed solely for this application-level failure.", r.cfg.BotHandle)
	case "semantic":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nThe output failed consistency validation, so no verdict was published. Retry with `@%s /review` if this appears transient.", r.cfg.BotHandle)
	case "evidence":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nSome required diff evidence remained incomplete, so no verdict was published. Retry with `@%s /review`; if the same paths repeatedly cannot be inspected because the change is too large, reply `@%s /split` for a coherent breakdown.", r.cfg.BotHandle, r.cfg.BotHandle) + r.stackHint(ctx, worktree, &j, pr)
	case "coverage":
		body = partialBody(pr, out, reason) + fmt.Sprintf("\n\nValidated coverage remained incomplete, so no verdict was published. Retry with `@%s /review`; if repeated reviews genuinely exceed the size/time budget, reply `@%s /split` for a coherent breakdown.", r.cfg.BotHandle, r.cfg.BotHandle) + r.stackHint(ctx, worktree, &j, pr)
	case "budget":
		body = partialBody(pr, out, reason) + "\n\n" + r.splitSuggestion() + r.stackHint(ctx, worktree, &j, pr)
	default:
		body = partialBody(pr, out, reason) + "\n\n" + r.splitSuggestion() + r.stackHint(ctx, worktree, &j, pr)
	}
	if err := r.verifyTarget(ctx, &j, pr); err != nil {
		return err
	}
	err := r.postIncomplete(ctx, j, body, "partial review posted. "+reason)
	var noVerdict *incompleteReviewError
	if errors.As(err, &noVerdict) {
		noVerdict.partialCategory = category
	}
	return err
}

func locationPartialBody(pr *github.PRInfo, out *domain.Output, unresolved []resolvedFinding, reason string) string {
	var b strings.Builder
	done := 0
	for _, f := range pr.Files {
		if slices.Contains(out.FilesReviewed, f.Path) {
			done++
		}
	}
	fmt.Fprintf(&b, "### Review completed with a publication limitation\n\nI examined %d of %d listed files, but could not verify a valid location for every finding: %s\n", done, len(pr.Files), reason)
	if len(unresolved) > 0 {
		b.WriteString("\n**Unresolved finding locations**\n")
		for _, u := range unresolved {
			fmt.Fprintf(&b, "- **%s** `%s:%d` — %s\n", strings.ToUpper(u.Original.Severity), u.Original.Path, u.Original.Line, u.ReasonDetail)
		}
	}
	for _, c := range out.Comments {
		if b.Len()+len(c.Markdown())+len(c.Path) > 55000 {
			b.WriteString("\n\nAdditional findings omitted for length.")
			break
		}
		fmt.Fprintf(&b, "\n\n- **%s** `%s`", strings.ToUpper(c.Severity), c.Path)
		if c.Line > 0 {
			fmt.Fprintf(&b, ":%d", c.Line)
		}
		fmt.Fprintf(&b, " — %s", c.Markdown())
	}
	b.WriteString("\n\nNo approval was submitted because one or more finding locations could not be verified.")
	return b.String()
}

func (r *ReviewUsecase) splitSuggestion() string {
	return fmt.Sprintf("Reply `@%s /split` for a proposed breakdown. For a stacked PR, check that the base is the intended parent branch before retrying.", r.cfg.BotHandle)
}

func (r *ReviewUsecase) incompleteManifestBody(pr *github.PRInfo) string {
	return r.incompleteManifestBodyWith(pr, 0)
}

func (r *ReviewUsecase) incompleteManifestBodyWith(pr *github.PRInfo, binaryFiles int) string {
	if !pr.FilesTruncated {
		return ""
	}
	reason := "GitHub returned an incomplete changed-file list."
	if pr.ReviewableFiles > r.cfg.MaxChangedFiles && r.cfg.MaxChangedFiles > 0 {
		binaryNote := ""
		if binaryFiles > 0 {
			binaryNote = fmt.Sprintf(" (%d binary/zero-text-patch assets)", binaryFiles)
		}
		reason = fmt.Sprintf("This PR changes %d files%s. The server limit is %d. A full review requires a smaller diff or MAX_CHANGED_FILES of at least %d.", pr.ReviewableFiles, binaryNote, r.cfg.MaxChangedFiles, pr.ReviewableFiles)
	}
	return "**Review skipped — no verdict.** " + reason + "\n\n" + r.splitSuggestion()
}

func (r *ReviewUsecase) postIncomplete(ctx context.Context, j domain.Review, body, reason string) error {
	err := r.publishResult(ctx, j, body)
	if errors.Is(err, queue.ErrJobCancelled) {
		return err
	}
	if err != nil {
		r.markFailed(ctx, j, "post incomplete review")
		return fmt.Errorf("post incomplete review: %w", err)
	}
	r.markFailed(ctx, j, reason)
	return &incompleteReviewError{reason: reason}
}

type incompleteReviewError struct {
	reason          string
	partialCategory string
}

func (e *incompleteReviewError) Error() string { return "no verdict: " + e.reason }

// A proposal becomes actionable only after GitHub acknowledges the write.
func (r *ReviewUsecase) publishResult(ctx context.Context, j domain.Review, body string) error {
	if ctx.Err() == context.Canceled {
		return queue.ErrJobCancelled
	}
	parent := ctx
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// A model-deadline expiry must not also erase the final user-visible
		// write. Give only the bounded GitHub publication a fresh timeout; an
		// actual cancellation (supersession/shutdown) still stops the write.
		parent = context.WithoutCancel(ctx)
	}
	writeCtx, cancel := context.WithTimeout(parent, r.cfg.CommentTimeout)
	defer cancel()
	if j.TriggerCommentID != 0 && j.IsRespond() {
		return r.gh.ReplyInline(writeCtx, j, body)
	}
	if j.PendingCommentID != 0 {
		return r.gh.EditComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PendingCommentID, body)
	}
	_, err := r.gh.PostPendingComment(writeCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber, body)
	return err
}

func partialBody(pr *github.PRInfo, out *domain.Output, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Partial review — no verdict.** %s\n", reason)
	var done, left []string
	for _, f := range pr.Files {
		if slices.Contains(out.FilesReviewed, f.Path) {
			done = append(done, f.Path)
		} else {
			left = append(left, f.Path)
		}
	}
	fmt.Fprintf(&b, "\nReviewed %d of %d listed files.", len(done), len(pr.Files))
	if pr.FilesTruncated {
		b.WriteString(" The file list was truncated.")
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"Reviewed", done}, {"Remaining", left}} {
		if len(group.paths) > 0 {
			fmt.Fprintf(&b, "\n%s (up to 10 shown): %q", group.name, group.paths[:min(10, len(group.paths))])
		}
	}
	for _, c := range out.Comments {
		if b.Len()+len(c.Markdown())+len(c.Path) > 55000 {
			b.WriteString("\n\nAdditional findings omitted for length.")
			break
		}
		fmt.Fprintf(&b, "\n\n- **%s** `%s:%d` — %s", c.Severity, c.Path, c.Line, c.Markdown())
	}
	return b.String()
}
