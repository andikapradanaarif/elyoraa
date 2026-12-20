package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Recovery breadth limits keep continuation local. They are deliberately
// small fixed safety bounds rather than model-controlled parameters: beyond
// them a "recovery" would really be a second broad review.
const (
	recoveryMaxMissingFiles = 10
	recoveryMaxMissingItems = 12
)

// recoveryBudget is shared across every recovery kind in one job. The time
// budget is a combined model/validation budget, not a per-pass entitlement:
// a slow first continuation necessarily leaves less time for the second.
type recoveryBudget struct {
	attempts int
	timeLeft time.Duration
}

func newRecoveryBudget(attempts int, timeout time.Duration) *recoveryBudget {
	return &recoveryBudget{attempts: attempts, timeLeft: timeout}
}

// recoveryObjective is the complete, bounded scope of one continuation pass.
// All fields are machine-generated; none are model self-descriptions.
type recoveryObjective struct {
	Kind             string
	Reason           string
	MissingFiles     []string
	MissingPasses    []string
	PendingPatches   []string
	CheckpointIDs    []string
	ValidationError  string
	MalformedExcerpt string
	FindingIndices   []int
	Guidelines       string
	ManifestPaths    []string
	InspectionPaths  []string
	SweepNeeded      bool
}

func cloneOutput(in *domain.Output) *domain.Output {
	if in == nil {
		return &domain.Output{Comments: []domain.Comment{}}
	}
	out := *in
	out.PassesCompleted = slices.Clone(in.PassesCompleted)
	out.FilesReviewed = slices.Clone(in.FilesReviewed)
	out.OutstandingFiles = slices.Clone(in.OutstandingFiles)
	out.OutstandingPasses = slices.Clone(in.OutstandingPasses)
	out.Comments = cloneComments(in.Comments)
	out.FollowUps = slices.Clone(in.FollowUps)
	out.PriorFindings = slices.Clone(in.PriorFindings)
	return &out
}

func unionStrings(groups ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, group := range groups {
		for _, v := range group {
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	slices.Sort(out)
	return out
}

func intersectStrings(a, b []string) []string {
	allowed := make(map[string]bool, len(b))
	for _, v := range b {
		allowed[v] = true
	}
	out := make([]string, 0, min(len(a), len(b)))
	for _, v := range a {
		if allowed[v] {
			out = append(out, v)
		}
	}
	return out
}

func clipRecoveryText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max < 64 {
		return s[:max]
	}
	return s[:max-40] + "\n...[truncated by recovery coordinator]"
}

func recoveryTerminalNote(observation *queue.ReviewAttempt, kind string) string {
	if observation == nil {
		return ""
	}
	for i := len(observation.RecoveryEvents) - 1; i >= 0; i-- {
		event := observation.RecoveryEvents[i]
		if kind != "" && event.Kind != kind {
			continue
		}
		switch event.Result {
		case "failed", "skipped":
			switch event.Detail {
			case "recovery_disabled":
				return " Optional model recovery is disabled for this review."
			case "budget_exhausted":
				return " The shared recovery budget was exhausted."
			case "insufficient_time", "deadline_before_invocation", "deadline_before_commit":
				return " Too little time remained to complete recovery within its deadline."
			case "uncertain_original_output":
				return " The original response contained uncertain finding content that formatting could not safely resolve."
			case "objective_too_broad":
				return " The missing inspection scope exceeded the local-repair limit."
			case "inspection_scope_unavailable":
				return " No reviewable diff was available for the missing substantive audit."
			case "unspecified_incomplete_work":
				return " The coordinator could not identify additional bounded work for the remaining uncertainty."
			case "stale_target":
				return " The PR revision changed before recovery could run."
			case "target_unverified":
				return " The current PR revision could not be verified before recovery."
			case "no_targeted_progress":
				return " The recovery pass made no measurable progress on the outstanding work."
			case "inspection_evidence_missing", "patch_evidence_missing":
				return " Recovery did not retrieve all evidence required for its completion claim."
			default:
				return " Bounded recovery could not validate a complete result."
			}
		default:
			return ""
		}
	}
	return ""
}

func humanRecoveryKind(kind string) string {
	switch kind {
	case "structured_output":
		return "structured-output"
	case "checkpoint":
		return "checkpoint-reconciliation"
	case "evidence", "coverage", "provider":
		return "evidence-continuation"
	case "semantic", "location":
		return "finding-location"
	default:
		return "targeted"
	}
}

// renderRecoveryPrompt keeps all recovery facts in delimited data sections and
// labels them untrusted. The prompt never asks the model to decide the verdict.
func (r *ReviewUsecase) renderRecoveryPrompt(j *domain.Review, review *domain.Output, ledger []checkpointRecord, obj recoveryObjective) (string, error) {
	currentReview := &domain.Output{}
	if !obj.continuation() && obj.Kind != "structured_output" {
		currentReview.Comments = scopedFindings(review, ledger, obj)
	}
	if obj.Kind == "structured_output" {
		extracted := salvageReview(obj.MalformedExcerpt)
		currentReview = cloneOutput(&extracted.Output)
	}
	current, err := json.MarshalIndent(currentReview, "", "  ")
	if err != nil {
		return "", err
	}
	type ledgerEntry struct {
		ID           string `json:"checkpoint_id"`
		State        string `json:"state"`
		Path         string `json:"path"`
		Line         int    `json:"line"`
		Severity     string `json:"severity"`
		RootCause    string `json:"root_cause,omitempty"`
		Trigger      string `json:"trigger,omitempty"`
		Consequence  string `json:"consequence,omitempty"`
		Body         string `json:"body"`
		Verification string `json:"verification,omitempty"`
	}
	entries := make([]ledgerEntry, 0, len(ledger))
	for _, rec := range ledger {
		if !rec.active() || obj.Kind != "checkpoint" || !slices.Contains(obj.CheckpointIDs, rec.ID) {
			continue
		}
		c := rec.Comment
		entries = append(entries, ledgerEntry{
			ID: rec.ID, State: string(rec.State), Path: c.Path, Line: c.Line, Severity: c.Severity,
			RootCause: c.RootCause, Trigger: c.Trigger, Consequence: c.Consequence,
			Body: c.Body, Verification: c.Verification,
		})
	}
	ledgerJSON, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return "", err
	}
	data := map[string]any{
		"RepoKey":          fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"Title":            j.Title,
		"Body":             clipRecoveryText(j.Body, 8000),
		"Guidelines":       clipRecoveryText(obj.Guidelines, 8000),
		"ManifestPaths":    obj.ManifestPaths,
		"BaseSHA":          j.BaseSHA,
		"HeadSHA":          j.HeadSHA,
		"Kind":             obj.Kind,
		"Reason":           obj.Reason,
		"MissingFiles":     obj.MissingFiles,
		"MissingPasses":    obj.MissingPasses,
		"SweepNeeded":      obj.SweepNeeded,
		"InspectionPaths":  obj.InspectionPaths,
		"PendingPatches":   obj.PendingPatches,
		"CheckpointIDs":    obj.CheckpointIDs,
		"ValidationError":  obj.ValidationError,
		"MalformedExcerpt": clipRecoveryText(obj.MalformedExcerpt, 24000),
		"CurrentOutput":    clipRecoveryText(string(current), 40000),
		"CheckpointLedger": clipRecoveryText(string(ledgerJSON), 30000),
	}
	tmpl, err := templateParseRecovery(r.cfg.PromptsDir)
	if err != nil {
		return "", err
	}
	var buf strings.Builder
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// templateParseRecovery is isolated so tests can replace the prompts directory
// exactly as production does.
func templateParseRecovery(dir string) (interface{ Execute(ioWriter, any) error }, error) {
	return parseRecoveryTemplate(dir)
}

type ioWriter interface{ Write([]byte) (int, error) }

// attemptReviewRecovery runs one validation-driven continuation pass. It never
// extends the enclosing context deadline and never retries the targeted pass
// internally; the caller owns the small cross-objective recovery budget.
func (r *ReviewUsecase) attemptReviewRecovery(
	ctx context.Context,
	j *domain.Review,
	worktree string,
	prInfo *github.PRInfo,
	progress *reviewProgress,
	base *domain.Output,
	obj recoveryObjective,
	budget *recoveryBudget,
	observation *queue.ReviewAttempt,
) (*domain.Output, error) {
	received, validated := false, false
	if observation != nil {
		startEvents, startCalls := len(observation.RecoveryEvents), observation.RecoveryModelCalls
		defer func() {
			if len(observation.RecoveryEvents) > startEvents {
				event := &observation.RecoveryEvents[startEvents]
				event.InvocationAttempted = observation.RecoveryModelCalls > startCalls
				event.CandidateReceived, event.CandidateValidated = received, validated
			}
		}()
	}
	if r.cfg.ReviewRecoveryAttempts <= 0 {
		r.recordRecovery(observation, obj.Kind, "skipped", "recovery_disabled", 0)
		return nil, errors.New("optional recovery disabled")
	}
	if budget == nil || budget.attempts <= 0 || budget.timeLeft <= 0 {
		r.recordRecovery(observation, obj.Kind, "skipped", "budget_exhausted", 0)
		return nil, errors.New("recovery budget exhausted")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 20*time.Second {
		r.recordRecovery(observation, obj.Kind, "skipped", "insufficient_time", 0)
		return nil, errors.New("insufficient time for bounded recovery")
	}
	if obj.Kind == "structured_output" && !salvageReview(obj.MalformedExcerpt).Complete {
		r.recordRecovery(observation, obj.Kind, "skipped", "uncertain_original_output", 0)
		return nil, errors.New("original response does not contain an unambiguous, closed finding array")
	}
	started := time.Now()
	defer func() { budget.timeLeft -= time.Since(started) }()
	limit := budget.timeLeft
	switch obj.Kind {
	case "structured_output", "location":
		limit = min(limit, time.Minute)
	case "checkpoint", "semantic":
		limit = min(limit, 90*time.Second)
	}
	recCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if r.gh != nil {
		current, err := r.gh.GetPRMetadata(recCtx, j.InstallationID, j.Owner, j.Repo, j.PRNumber)
		if err != nil {
			r.recordRecovery(observation, obj.Kind, "skipped", "target_unverified", time.Since(started).Milliseconds())
			return nil, fmt.Errorf("verify PR revision before recovery: %w", err)
		}
		if !sameReviewTarget(prInfo, current) {
			r.recordRecovery(observation, obj.Kind, "skipped", "stale_target", time.Since(started).Milliseconds())
			return nil, queue.ErrJobCancelled
		}
	}
	if progress == nil {
		return nil, errors.New("missing recovery state")
	}
	stage, generation := progress.stageRecovery(obj)
	ledgerBefore := stage.checkpointLedger()
	obj.Guidelines = progress.guidelines
	targets := unionStrings(obj.MissingFiles, obj.PendingPatches)
	reload := make(map[string]string)
	if obj.continuation() {
		auditNeeded := obj.SweepNeeded || len(obj.MissingPasses) > 0
		for _, file := range prInfo.Files {
			obj.ManifestPaths = append(obj.ManifestPaths, file.Path)
			if omitFilePatch(prInfo, file) || isBinaryFile(file) ||
				(file.Patch == "" && file.Additions+file.Deletions == 0) {
				continue
			}
			if auditNeeded {
				obj.InspectionPaths = append(obj.InspectionPaths, file.Path)
			}
			if auditNeeded || slices.Contains(obj.MissingFiles, file.Path) {
				reload[file.Path] = file.Patch
				obj.PendingPatches = unionStrings(obj.PendingPatches, []string{file.Path})
			}
		}
		if auditNeeded && len(obj.InspectionPaths) == 0 && len(obj.MissingFiles) == 0 {
			r.recordRecovery(observation, obj.Kind, "skipped", "inspection_scope_unavailable", time.Since(started).Milliseconds())
			return nil, errors.New("substantive inspection has no reviewable diff scope")
		}
		if len(unionStrings(targets, obj.InspectionPaths)) > recoveryMaxMissingFiles {
			r.recordRecovery(observation, obj.Kind, "skipped", "objective_too_broad", time.Since(started).Milliseconds())
			return nil, errors.New("substantive inspection exceeds the bounded recovery scope")
		}
		targets = unionStrings(targets, obj.PendingPatches)
	}
	for _, c := range scopedFindings(base, ledgerBefore, obj) {
		if _, omitted := progress.patches[c.Path]; omitted {
			targets = unionStrings(targets, []string{c.Path})
			obj.PendingPatches = unionStrings(obj.PendingPatches, []string{c.Path})
		}
	}
	if obj.continuation() && !obj.SweepNeeded && len(obj.MissingFiles)+len(obj.MissingPasses) == 0 && (base.Partial || outstandingReviewWork(base)) {
		r.recordRecovery(observation, obj.Kind, "skipped", "unspecified_incomplete_work", 0)
		return nil, errors.New("partial review provided no bounded outstanding work to complete")
	}
	prompt, err := r.renderRecoveryPrompt(j, base, ledgerBefore, obj)
	if err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", "render_prompt", time.Since(started).Milliseconds())
		return nil, err
	}
	if len(reload) > 0 {
		stage.patches = maps.Clone(stage.patches)
		if stage.patches == nil {
			stage.patches = make(map[string]string)
		}
		maps.Copy(stage.patches, reload)
	}
	committed := false
	var response *domain.Output
	defer func() {
		if !committed {
			stage.retainContinuationLeads(base, response, obj)
			progress.finishRecovery(ctx, stage, generation, false)
		}
	}()
	if observation != nil {
		stage.observation = observation
		stage.setTelemetryBase(observation.Tries, observation.ModelMS)
	}
	stage.setRecoveryTargets(targets)
	status := fmt.Sprintf("Review validation incomplete; running bounded %s recovery (%d/%d).", humanRecoveryKind(obj.Kind), r.cfg.ReviewRecoveryAttempts-budget.attempts+1, r.cfg.ReviewRecoveryAttempts)
	r.updatePending(recCtx, j, status)
	if progress.check != nil && recCtx.Err() == nil {
		progress.check.startWithContext(recCtx, status)
	}
	if err := recCtx.Err(); err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", "deadline_before_invocation", time.Since(started).Milliseconds())
		return nil, err
	}
	budget.attempts--
	beforeInput, beforeOutput, beforeCached, beforeUsageReports := int64(0), int64(0), int64(0), 0
	if observation != nil {
		beforeInput, beforeOutput, beforeCached, beforeUsageReports = observation.InputTokens, observation.OutputTokens, observation.CachedTokens, observation.UsageReports
	}
	out, _, _, runErr := r.runCrushWithProgress(recCtx, j, worktree, prompt, validateRecoveryOutput, stage)
	received = strings.TrimSpace(out) != ""
	if observation != nil {
		if delta := observation.InputTokens - beforeInput; delta > 0 {
			observation.RecoveryInputTokens += delta
		}
		if delta := observation.OutputTokens - beforeOutput; delta > 0 {
			observation.RecoveryOutputTokens += delta
		}
		if delta := observation.CachedTokens - beforeCached; delta > 0 {
			observation.RecoveryCachedTokens += delta
		}
		if delta := observation.UsageReports - beforeUsageReports; delta > 0 {
			observation.RecoveryUsageReports += delta
		}
	}
	if observation != nil {
		observation.RecoveryToolCalls += stage.toolCallCount()
	}
	if runErr != nil {
		if received && obj.continuation() {
			if parsed, err := parseReviewOutput(out); err == nil {
				response = parsed
			} else {
				extracted := salvageReview(out)
				response = &extracted.Output
			}
		}
		r.recordRecovery(observation, obj.Kind, "failed", crushErrorReason(runErr), time.Since(started).Milliseconds())
		return nil, runErr
	}
	candidate, err := parseReviewOutput(out)
	if err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", "parse_output", time.Since(started).Milliseconds())
		return nil, err
	}
	// A continuation may not claim a targeted omitted patch while receipt bytes
	// are still outstanding; this is the same machine-checked evidence rule as
	// the fresh review, not model self-attestation.
	response = cloneOutput(candidate)
	if err := stage.validateInspectionEvidence(base, candidate, obj); err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", "inspection_evidence_missing", time.Since(started).Milliseconds())
		return nil, err
	}
	pendingNow := stage.pendingPatchPaths()
	if obj.continuation() {
		for _, c := range candidate.Comments {
			if !containsComment(base.Comments, c) && stage.sessionNeedsPatch(c.Path) {
				r.recordRecovery(observation, obj.Kind, "failed", "patch_evidence_missing", time.Since(started).Milliseconds())
				return nil, fmt.Errorf("reported finding at %s without complete patch evidence in this session", c.Path)
			}
		}
	}
	for _, path := range targets {
		if stage.sessionNeedsPatch(path) && (slices.Contains(candidate.FilesReviewed, path) ||
			slices.ContainsFunc(candidate.Comments, func(c domain.Comment) bool { return c.Path == path && !containsComment(base.Comments, c) })) {
			err := fmt.Errorf("claimed %s without complete patch evidence", path)
			r.recordRecovery(observation, obj.Kind, "failed", "patch_evidence_missing", time.Since(started).Milliseconds())
			return nil, err
		}
	}
	ledgerAfter := stage.checkpointLedger()
	candidate, err = mergeRecoveryOutput(base, candidate, ledgerBefore, prInfo, obj)
	if err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", recoveryValidationDetail(err), time.Since(started).Milliseconds())
		return nil, err
	}
	// Validate raw formatting changes before checkpoint enrichment.
	if obj.Kind == "structured_output" {
		if err := validateStructuredRepairEvidence(base, candidate, ledgerBefore, obj.MalformedExcerpt); err != nil {
			r.recordRecovery(observation, obj.Kind, "failed", "uncertain_original_output", time.Since(started).Milliseconds())
			return nil, err
		}
	}
	reconciliation, checkpointReason := applyCheckpointReconciliation(candidate, ledgerAfter, prInfo.Files)
	stage.noteCheckpointDispositions(reconciliation.Dispositions)
	if checkpointReason != "" {
		r.recordRecovery(observation, obj.Kind, "failed", "checkpoint_unresolved", time.Since(started).Milliseconds())
		return nil, errors.New(checkpointReason)
	}
	validatedObjective := obj
	if obj.Kind == "structured_output" {
		validatedObjective.Kind = "formatted" // raw bytes were already checked before enrichment
	}
	if err := validateRecoveryCandidate(base, candidate, ledgerBefore, ledgerAfter, prInfo.Files, validatedObjective); err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", recoveryValidationDetail(err), time.Since(started).Milliseconds())
		return nil, err
	}
	if obj.Kind == "location" {
		resolvedBefore := len(resolveReviewLocations(recCtx, prInfo, worktree, base.Comments).Unresolved)
		resolvedAfter := len(resolveReviewLocations(recCtx, prInfo, worktree, candidate.Comments).Unresolved)
		if resolvedAfter >= resolvedBefore {
			r.recordRecovery(observation, obj.Kind, "failed", "no_targeted_progress", time.Since(started).Milliseconds())
			return nil, errors.New("location recovery resolved no unsafe locations")
		}
	}
	if obj.Kind == "checkpoint" && len(candidate.Comments) < len(base.Comments) &&
		slices.ContainsFunc(ledgerAfter, func(rec checkpointRecord) bool {
			return rec.State == checkpointRetracted && slices.ContainsFunc(ledgerBefore, func(previous checkpointRecord) bool {
				return previous.ID == rec.ID && previous.active()
			})
		}) {
		candidate.Summary = "Checkpoint adjudication resolved earlier findings. Current findings, if any, are listed separately."
	}
	validated = true
	if err := recCtx.Err(); err != nil {
		r.recordRecovery(observation, obj.Kind, "failed", "deadline_before_commit", time.Since(started).Milliseconds())
		return nil, err
	}
	if !progress.finishRecovery(recCtx, stage, generation, true) {
		r.recordRecovery(observation, obj.Kind, "failed", "stale_recovery_session", time.Since(started).Milliseconds())
		return nil, queue.ErrJobCancelled
	}
	committed = true
	// Prior-findings statuses are server-validated metadata from the reconcile
	// pass. A recovery model may preserve wording, but may not rewrite history.
	candidate.PriorFindings = slices.Clone(base.PriorFindings)
	if observation != nil {
		if obj.continuation() {
			for _, c := range dedupeExactFindings(response.Comments) {
				if !containsComment(base.Comments, c) {
					observation.RecoveredFindings++
				}
			}
		}
	}
	result := "success"
	if candidate.Partial || obj.continuation() && (!fullCoverage(prInfo, candidate) || len(pendingNow) > 0) {
		result = "progress"
	}
	r.recordRecovery(observation, obj.Kind, result, "", time.Since(started).Milliseconds())
	return candidate, nil
}

// recoveryValidationDetail is deliberately categorical. Validation errors can
// contain repository paths or finding text; those belong in logs/outputs for
// the active operator flow, never in compact recovery telemetry.
func recoveryValidationDetail(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "erased prior file evidence"):
		return "prior_file_evidence_erased"
	case strings.Contains(msg, "erased prior pass evidence"):
		return "prior_pass_evidence_erased"
	case strings.Contains(msg, "completed none of the targeted"):
		return "no_targeted_progress"
	case strings.Contains(msg, "remained partial despite"):
		return "coverage_still_partial"
	case strings.Contains(msg, "required file coverage"):
		return "file_coverage_missing"
	case strings.Contains(msg, "required pass coverage"):
		return "pass_coverage_missing"
	case strings.Contains(msg, "invented"):
		return "invented_evidence"
	case strings.Contains(msg, "silently dropped"):
		return "finding_silently_dropped"
	case strings.Contains(msg, "lowered severity"):
		return "severity_lowered"
	case strings.Contains(msg, "unrelated finding"):
		return "scope_expansion"
	case strings.Contains(msg, "missing comments array"), strings.Contains(msg, "empty recovery output"):
		return "invalid_structure"
	case strings.Contains(msg, "finding limit"):
		return "finding_limit_exceeded"
	default:
		return "semantic_validation"
	}
}

func (r *ReviewUsecase) recordRecovery(observation *queue.ReviewAttempt, kind, result, detail string, ms int64) {
	if observation != nil {
		if result != "skipped" {
			observation.RecoveryAttempts++
		}
		if result == "success" {
			observation.RecoverySuccesses++
		}
		if result == "progress" {
			observation.RecoveryProgress++
		}
		observation.RecoveryEvents = append(observation.RecoveryEvents, queue.RecoveryEvent{Kind: kind, Result: result, Detail: detail, ElapsedMS: ms})
	}
	if r.metrics != nil {
		r.metrics.IncReviewRecovery(kind, result)
	}
}

func validateRecoveryCandidate(original, candidate *domain.Output, before, after []checkpointRecord, files []*github.FileInfo, obj recoveryObjective) error {
	if candidate == nil {
		return errors.New("empty recovery output")
	}
	if candidate.Comments == nil {
		return errors.New("missing comments array")
	}
	if len(candidate.Comments) > 40 {
		return errors.New("recovery expanded beyond the finding limit")
	}
	if reason := checkFindingSemantics(candidate); reason != "" {
		if obj.Kind == "semantic" || obj.Kind == "location" || obj.Kind == "structured_output" || obj.Kind == "formatted" ||
			slices.ContainsFunc(candidate.Comments, func(c domain.Comment) bool {
				return findingSemantics(c) != "" && !containsComment(original.Comments, c)
			}) {
			return errors.New(reason)
		}
	}
	// Recovery is append-only for audit evidence. A validator may correct a
	// finding's explanation or location, but it may not erase truthful progress
	// merely to make a later continuation look necessary.
	for _, path := range original.FilesReviewed {
		if !slices.Contains(candidate.FilesReviewed, path) {
			return fmt.Errorf("recovery erased prior file evidence for %s", path)
		}
	}
	for _, pass := range original.PassesCompleted {
		if !slices.Contains(candidate.PassesCompleted, pass) {
			return fmt.Errorf("recovery erased prior pass evidence for %s", pass)
		}
	}

	continuation := obj.continuation()
	if !continuation && obj.Kind != "structured_output" && candidate.Partial != original.Partial {
		return errors.New("adjudication cannot change review completeness")
	}
	if obj.Kind != "structured_output" && obj.Kind != "formatted" && !obj.SweepNeeded &&
		original.HighSeveritySweep != candidate.HighSeveritySweep {
		return errors.New("recovery changed the high-severity sweep outside an inspection objective")
	}
	if strings.TrimSpace(original.Summary) != "" && strings.TrimSpace(candidate.Summary) == "" ||
		strings.TrimSpace(original.HighSeveritySweep) != "" && strings.TrimSpace(candidate.HighSeveritySweep) == "" {
		return errors.New("recovery erased the assessment or high-impact check")
	}
	completedTargets := 0
	for _, path := range obj.MissingFiles {
		if slices.Contains(candidate.FilesReviewed, path) && !slices.Contains(candidate.OutstandingFiles, path) {
			completedTargets++
		}
	}
	for _, pass := range obj.MissingPasses {
		if slices.Contains(candidate.PassesCompleted, pass) && !slices.Contains(candidate.OutstandingPasses, pass) {
			completedTargets++
		}
	}
	totalTargets := len(obj.MissingFiles) + len(obj.MissingPasses)
	if obj.SweepNeeded {
		totalTargets++
		if strings.TrimSpace(candidate.HighSeveritySweep) != "" {
			completedTargets++
		}
	}
	if continuation && totalTargets > 0 {
		// A continuation may legitimately complete only part of a large local
		// objective; the outer coordinator can spend another bounded pass when
		// this one made measurable progress. It may not consume budget while
		// returning the same evidence unchanged.
		if completedTargets == 0 {
			return errors.New("recovery completed none of the targeted missing evidence")
		}
	}
	if continuation && candidate.Partial && completedTargets == totalTargets && totalTargets > 0 {
		return errors.New("coverage recovery remained partial despite completing the targeted evidence")
	}
	if !continuation {
		for _, path := range obj.MissingFiles {
			if !slices.Contains(candidate.FilesReviewed, path) {
				return fmt.Errorf("required file coverage still missing for %s", path)
			}
		}
		for _, pass := range obj.MissingPasses {
			if !slices.Contains(candidate.PassesCompleted, pass) {
				return fmt.Errorf("required pass coverage still missing for %s", pass)
			}
		}
	}

	renames := buildRenameMap(files)
	if obj.Kind == "structured_output" {
		if err := validateStructuredRepairEvidence(original, candidate, before, obj.MalformedExcerpt); err != nil {
			return err
		}
	}

	candidateIDs := make([]DefectIdentity, 0, len(candidate.Comments))
	for _, c := range candidate.Comments {
		candidateIDs = append(candidateIDs, defectIDFromComment("", 0, c))
	}
	// Fail closed on silent loss: every finding present before recovery must
	// either survive as an exact/strong deterministic match or be an active
	// checkpoint explicitly retracted through the checkpoint protocol. Even a
	// non-blocking low-severity finding is evidence and may not be discarded
	// merely to make completion easier.
	usedCandidates := make(map[int][]domain.Comment)
	usedRetractions := make(map[string]bool)
	for _, orig := range original.Comments {
		origID := defectIDFromComment("", 0, orig)
		idx := slices.IndexFunc(candidate.Comments, func(c domain.Comment) bool { return sameComment(orig, c) })
		if idx < 0 {
			idx, _ = findBestDefectMatch(origID, candidateIDs, renames)
		}
		if idx >= 0 {
			if previous := usedCandidates[idx]; len(previous) != 0 &&
				!validatedConsolidation(candidate.Comments[idx], append(previous, orig), before, renames) {
				return fmt.Errorf("recovery matched multiple originals to the same finding at %s:%d", orig.Path, orig.Line)
			}
			usedCandidates[idx] = append(usedCandidates[idx], orig)
			if checkpointSeverityRank(candidate.Comments[idx].Severity) < checkpointSeverityRank(orig.Severity) {
				return fmt.Errorf("recovery lowered severity of finding at %s:%d", orig.Path, orig.Line)
			}
			continue
		}
		if useCheckpointRetraction(orig, before, after, usedRetractions) {
			continue
		}
		return fmt.Errorf("recovery silently dropped finding at %s:%d", orig.Path, orig.Line)
	}

	// Outside evidence-continuation objectives, do not let recovery broaden the
	// review with unrelated new blockers. Checkpoint confirmations are safe only
	// when they refer to server-owned leads that existed before this recovery
	// pass; a checkpoint created during the pass cannot authorize its own scope.
	if obj.Kind != "evidence" && obj.Kind != "coverage" && obj.Kind != "provider" && obj.Kind != "structured_output" && obj.Kind != "formatted" {
		originalIDs := make([]DefectIdentity, 0, len(original.Comments))
		for _, c := range original.Comments {
			originalIDs = append(originalIDs, defectIDFromComment("", 0, c))
		}
		activeIDs := make([]DefectIdentity, 0, len(before))
		for _, rec := range before {
			if rec.active() {
				activeIDs = append(activeIDs, defectIDFromComment("", 0, rec.Comment))
			}
		}
		for _, c := range candidate.Comments {
			id := defectIDFromComment("", 0, c)
			if idx, conf := findBestDefectMatch(id, originalIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) {
				continue
			}
			if idx, conf := findBestDefectMatch(id, activeIDs, renames); idx >= 0 && (conf == matchExact || conf == matchStrong) {
				continue
			}
			return fmt.Errorf("recovery added unrelated finding at %s:%d", c.Path, c.Line)
		}
	}
	return nil
}

var requiredReviewPasses = []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}

func missingCoverage(pr *github.PRInfo, review *domain.Output) (files, passes []string) {
	if review == nil {
		return nil, nil
	}
	for _, f := range pr.Files {
		if !slices.Contains(review.FilesReviewed, f.Path) || slices.Contains(review.OutstandingFiles, f.Path) {
			files = append(files, f.Path)
		}
	}
	for _, pass := range requiredReviewPasses {
		if !slices.Contains(review.PassesCompleted, pass) || slices.Contains(review.OutstandingPasses, pass) {
			passes = append(passes, pass)
		}
	}
	return files, passes
}

func (obj recoveryObjective) continuation() bool {
	return obj.Kind == "evidence" || obj.Kind == "coverage" || obj.Kind == "provider"
}

func useCheckpointRetraction(orig domain.Comment, before, after []checkpointRecord, used map[string]bool) bool {
	for _, rec := range before {
		// A retraction may remove only the checkpoint's own observation.
		// A separately reported finding requires its own adjudication.
		if used[rec.ID] || !rec.active() || !sameComment(orig, rec.Comment) {
			continue
		}
		if slices.ContainsFunc(after, func(now checkpointRecord) bool {
			return now.ID == rec.ID && now.State == checkpointRetracted
		}) {
			used[rec.ID] = true
			return true
		}
	}
	return false
}

func validatedConsolidation(final domain.Comment, originals []domain.Comment, ledger []checkpointRecord, renames map[string]string) bool {
	refs := checkpointRefs(final)
	if len(refs) < len(originals) {
		return false
	}
	matched := make(map[string]bool, len(originals))
	for i, c := range originals {
		for _, prev := range originals[:i] {
			if !explicitReferencePlausible(prev, c, renames) || !compatibleConsolidationEvidence(prev, c) {
				return false
			}
		}
		if !compatibleConsolidationEvidence(c, final) {
			return false
		}
		var id string
		for _, rec := range ledger {
			if rec.active() && !matched[rec.ID] && slices.Contains(refs, rec.ID) &&
				(sameComment(c, rec.Comment) || slices.Contains(checkpointRefs(c), rec.ID) && explicitReferencePlausible(rec.Comment, c, renames)) {
				if id != "" {
					return false
				}
				id = rec.ID
			}
		}
		if id == "" {
			return false
		}
		matched[id] = true
	}
	return true
}
