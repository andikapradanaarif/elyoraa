package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry holds a small set of Prometheus-compatible counters.
type Registry struct {
	mu               sync.RWMutex
	queueDepth       int64
	queueDepthFunc   atomic.Pointer[func() int]
	activeReviews    int64
	reviewsTotal     uint64
	reviewErrors     uint64
	droppedJobs      uint64
	durationSum      float64
	durationCount    uint64
	ackDurationSum   float64
	ackDurationCount uint64
	// labeled maps metric name → "k=v,k=v" label set → count. Used for
	// elyoraa_jobs_total{job_type,outcome}, elyoraa_respond_actions_total
	// {action}, and elyoraa_gate_verdicts_total{verdict}.
	labeled map[string]map[string]uint64
}

func New() *Registry {
	return &Registry{}
}

// SetQueueDepthFunc wires live backend depth reporting. Once set, the gauge
// reads the backend directly instead of the process-local inc/dec counter,
// which drifts negative across restarts (jobs persisted in Bolt/Postgres are
// invisible to a fresh counter) and means nothing with multiple replicas.
func (r *Registry) SetQueueDepthFunc(f func() int) {
	r.queueDepthFunc.Store(&f)
}

func (r *Registry) IncQueueDepth() {
	atomic.AddInt64(&r.queueDepth, 1)
}

func (r *Registry) DecQueueDepth() {
	atomic.AddInt64(&r.queueDepth, -1)
}

func (r *Registry) IncActiveReviews() {
	atomic.AddInt64(&r.activeReviews, 1)
}

func (r *Registry) DecActiveReviews() {
	atomic.AddInt64(&r.activeReviews, -1)
}

func (r *Registry) IncReviewTotal() {
	atomic.AddUint64(&r.reviewsTotal, 1)
}

func (r *Registry) IncReviewErrors() {
	atomic.AddUint64(&r.reviewErrors, 1)
}

func (r *Registry) IncDroppedJobs() {
	atomic.AddUint64(&r.droppedJobs, 1)
}

func (r *Registry) RecordDuration(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.durationSum += d.Seconds()
	r.durationCount++
}

// IncJobOutcome records a terminal job outcome by type:
// elyoraa_jobs_total{job_type="review",outcome="completed"}.
func (r *Registry) IncJobOutcome(jobType, outcome string) {
	r.incLabeled("elyoraa_jobs_total", "job_type", jobType, "outcome", outcome)
}

// IncRespondAction records a respond-agent declared action:
// elyoraa_respond_actions_total{action="request_review"}.
func (r *Registry) IncRespondAction(action string) {
	switch action {
	case "request_review", "request_split", "request_issue_analysis", "create_issues":
	default:
		action = "unknown"
	}
	r.incLabeled("elyoraa_respond_actions_total", "action", action)
}

// IncGateVerdict records a gate triage verdict:
// elyoraa_gate_verdicts_total{verdict="review"}.
func (r *Registry) IncGateVerdict(verdict string) {
	r.incLabeled("elyoraa_gate_verdicts_total", "verdict", verdict)
}

// IncReaction records a reaction left on one of the bot's comments:
// elyoraa_reactions_total{reaction="+1",action="created"}.
func (r *Registry) IncReaction(reaction, action string) {
	if reaction == "" {
		reaction = "unknown"
	}
	if action == "" {
		action = "unknown"
	}
	r.incLabeled("elyoraa_reactions_total", "reaction", reaction, "action", action)
}

func (r *Registry) incLabeled(name string, kv ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labeled == nil {
		r.labeled = make(map[string]map[string]uint64)
	}
	set := r.labeled[name]
	if set == nil {
		set = make(map[string]uint64)
		r.labeled[name] = set
	}
	pairs := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		pairs = append(pairs, fmt.Sprintf(`%s=%q`, kv[i], kv[i+1]))
	}
	set[strings.Join(pairs, ",")]++
}

func (r *Registry) Handler(w http.ResponseWriter, _ *http.Request) {
	qd := atomic.LoadInt64(&r.queueDepth)
	if f := r.queueDepthFunc.Load(); f != nil {
		qd = int64((*f)())
	}
	ar := atomic.LoadInt64(&r.activeReviews)
	rt := atomic.LoadUint64(&r.reviewsTotal)
	err := atomic.LoadUint64(&r.reviewErrors)
	dj := atomic.LoadUint64(&r.droppedJobs)

	r.mu.RLock()
	sum := r.durationSum
	count := r.durationCount
	ackSum := r.ackDurationSum
	ackCount := r.ackDurationCount
	r.mu.RUnlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintln(w, "# HELP elyoraa_queue_depth Current number of jobs in the queue")
	fmt.Fprintln(w, "# TYPE elyoraa_queue_depth gauge")
	fmt.Fprintf(w, "elyoraa_queue_depth %d\n", qd)

	fmt.Fprintln(w, "# HELP elyoraa_active_reviews Number of reviews currently running")
	fmt.Fprintln(w, "# TYPE elyoraa_active_reviews gauge")
	fmt.Fprintf(w, "elyoraa_active_reviews %d\n", ar)

	fmt.Fprintln(w, "# HELP elyoraa_reviews_total Total number of reviews attempted")
	fmt.Fprintln(w, "# TYPE elyoraa_reviews_total counter")
	fmt.Fprintf(w, "elyoraa_reviews_total %d\n", rt)

	fmt.Fprintln(w, "# HELP elyoraa_review_errors_total Total number of review errors")
	fmt.Fprintln(w, "# TYPE elyoraa_review_errors_total counter")
	fmt.Fprintf(w, "elyoraa_review_errors_total %d\n", err)

	fmt.Fprintln(w, "# HELP elyoraa_dropped_jobs_total Total number of jobs dropped due to full queue")
	fmt.Fprintln(w, "# TYPE elyoraa_dropped_jobs_total counter")
	fmt.Fprintf(w, "elyoraa_dropped_jobs_total %d\n", dj)

	fmt.Fprintln(w, "# HELP elyoraa_review_duration_seconds_sum Sum of review durations in seconds")
	fmt.Fprintln(w, "# TYPE elyoraa_review_duration_seconds_sum counter")
	fmt.Fprintf(w, "elyoraa_review_duration_seconds_sum %g\n", sum)

	fmt.Fprintln(w, "# HELP elyoraa_review_duration_seconds_count Count of review durations")
	fmt.Fprintln(w, "# TYPE elyoraa_review_duration_seconds_count counter")
	fmt.Fprintf(w, "elyoraa_review_duration_seconds_count %d\n", count)

	if ackCount > 0 {
		_, _ = fmt.Fprintln(w, "# HELP elyoraa_mention_acknowledgement_duration_seconds_sum Sum of mention acknowledgement latency in seconds")
		_, _ = fmt.Fprintln(w, "# TYPE elyoraa_mention_acknowledgement_duration_seconds_sum counter")
		_, _ = fmt.Fprintf(w, "elyoraa_mention_acknowledgement_duration_seconds_sum %g\n", ackSum)
		_, _ = fmt.Fprintln(w, "# HELP elyoraa_mention_acknowledgement_duration_seconds_count Count of mention acknowledgement latencies")
		_, _ = fmt.Fprintln(w, "# TYPE elyoraa_mention_acknowledgement_duration_seconds_count counter")
		_, _ = fmt.Fprintf(w, "elyoraa_mention_acknowledgement_duration_seconds_count %d\n", ackCount)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.labeled))
	for name := range r.labeled {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		set := r.labeled[name]
		keys := make([]string, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintf(w, "# TYPE %s counter\n", name)
		for _, k := range keys {
			if k == "" {
				_, _ = fmt.Fprintf(w, "%s %d\n", name, set[k])
				continue
			}
			fmt.Fprintf(w, "%s{%s} %d\n", name, k, set[k])
		}
	}
}

// IncReviewOutcome uses only server-defined outcome labels.
func (r *Registry) IncReviewOutcome(outcome string) {
	r.incLabeled("elyoraa_review_attempts_total", "outcome", outcome)
}

// IncTimeoutCategory records a closed-vocabulary timeout/failure category.
func (r *Registry) IncTimeoutCategory(category string) {
	switch category {
	case "model_timeout", "attempt_timeout", "budget_exhausted", "provider_error",
		"tool_timeout", "prep_timeout", "evidence_failure", "manifest_truncation",
		"cancelled", "superseded", "shutdown", "publication_failed", "malformed_output":
	default:
		category = "other"
	}
	r.incLabeled("elyoraa_review_timeout_total", "category", category)
}

// IncCheckpointRetraction counts valid explicit checkpoint retractions.
func (r *Registry) IncCheckpointRetraction() {
	r.incLabeled("elyoraa_checkpoint_retractions_total")
}

// IncRecheckStatus records post-discovery reconciliation statuses.
func (r *Registry) IncRecheckStatus(status string) {
	switch status {
	case "fixed", "still_present", "unclear", "dismissed":
	default:
		status = "unclear"
	}
	r.incLabeled("elyoraa_recheck_findings_total", "status", status)
}

// IncLifecycleState records post-discovery defect lifecycle counts.
func (r *Registry) IncLifecycleState(state string) {
	switch state {
	case "newly_reported", "still_present", "fixed", "regressed",
		"newly_introduced", "previously_missed", "dismissed", "unclear":
	default:
		state = "unclear"
	}
	r.incLabeled("elyoraa_defect_lifecycle_total", "state", state)
}

// IncSplitEvent records split proposal lifecycle events.
func (r *Registry) IncSplitEvent(event string) {
	switch event {
	case "recommended", "accepted", "rejected_stale":
	default:
		event = "other"
	}
	r.incLabeled("elyoraa_split_proposals_total", "event", event)
}

// IncGrowthAdvisory counts PR growth advisories emitted.
func (r *Registry) IncGrowthAdvisory() {
	r.incLabeled("elyoraa_growth_advisories_total")
}

// IncReviewTokens adds reported token usage by bounded kind (input|output|cached).
func (r *Registry) IncReviewTokens(kind string, n int64) {
	if n <= 0 {
		return
	}
	switch kind {
	case "input", "output", "cached":
	default:
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labeled == nil {
		r.labeled = make(map[string]map[string]uint64)
	}
	set := r.labeled["elyoraa_review_tokens_total"]
	if set == nil {
		set = make(map[string]uint64)
		r.labeled["elyoraa_review_tokens_total"] = set
	}
	set[fmt.Sprintf(`kind=%q`, kind)] += uint64(n)
}

// IncMentionAck records lightweight acknowledgement attempts by method.
func (r *Registry) IncMentionAck(method string) {
	switch method {
	case "reaction", "comment", "check", "unavailable":
	default:
		method = "unavailable"
	}
	r.incLabeled("elyoraa_mention_acknowledgements_total", "method", method)
}

// IncMentionAckFailure records failed acknowledgement attempts by method.
func (r *Registry) IncMentionAckFailure(method string) {
	switch method {
	case "reaction", "comment", "check", "unavailable":
	default:
		method = "unavailable"
	}
	r.incLabeled("elyoraa_mention_acknowledgement_failures_total", "method", method)
}

// RecordMentionAckDuration tracks total acknowledgement latency seconds.
func (r *Registry) RecordMentionAckDuration(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labeled == nil {
		r.labeled = make(map[string]map[string]uint64)
	}
	r.ackDurationSum += d.Seconds()
	r.ackDurationCount++
}

// IncMentionOutcome records human-triggered mention outcomes.
func (r *Registry) IncMentionOutcome(outcome string) {
	switch outcome {
	case "accepted", "duplicate", "rate_limited", "capped", "draft", "closed", "queue_full", "unauthorized", "failed":
	default:
		outcome = "failed"
	}
	r.incLabeled("elyoraa_mention_outcomes_total", "outcome", outcome)
}

// IncCheckUpdate records Check Run updates by lifecycle status.
func (r *Registry) IncCheckUpdate(status string) {
	switch status {
	case "queued", "in_progress", "completed", "cancelled", "action_required", "neutral":
	default:
		status = "other"
	}
	r.incLabeled("elyoraa_check_updates_total", "status", status)
}

// IncCheckUpdateFailure records failed Check Run API updates by status.
func (r *Registry) IncCheckUpdateFailure(status string) {
	switch status {
	case "queued", "in_progress", "completed", "cancelled", "action_required", "neutral":
	default:
		status = "other"
	}
	r.incLabeled("elyoraa_check_update_failures_total", "status", status)
}

// IncLocationValidation records finding location classification results.
func (r *Registry) IncLocationValidation(result string) {
	switch result {
	case "exact", "relocated", "file_level", "summary_only", "unresolved", "invalid_path", "stale":
	default:
		result = "unresolved"
	}
	r.incLabeled("elyoraa_review_location_validation_total", "result", result)
}

// IncLocationRecovery records deterministic relocation attempts by result.
func (r *Registry) IncLocationRecovery(result string) {
	switch result {
	case "relocated", "summary_only", "unresolved", "invalid_path":
	default:
		result = "unresolved"
	}
	r.incLabeled("elyoraa_review_location_recovery_total", "result", result)
}

// IncPublicationAttempt records CreateReview publication attempts by mode.
func (r *Registry) IncPublicationAttempt(mode string) {
	switch mode {
	case "inline", "summary_fallback", "reconcile", "prewrite_reconcile":
	default:
		mode = "other"
	}
	r.incLabeled("elyoraa_review_publication_attempts_total", "mode", mode)
}

// IncPublicationFailure records CreateReview failures by bounded category.
func (r *Registry) IncPublicationFailure(category string) {
	switch category {
	case "invalid_location", "stale_revision", "permission", "auth", "rate_limit", "uncertain", "malformed", "other":
	default:
		category = "other"
	}
	r.incLabeled("elyoraa_review_publication_failures_total", "category", category)
}

// IncSummaryFinding counts verified findings published in the review body.
func (r *Registry) IncSummaryFinding() {
	r.incLabeled("elyoraa_review_summary_findings_total")
}

// IncReviewRecovery records bounded targeted recovery passes by objective and result.
func (r *Registry) IncReviewRecovery(kind, result string) {
	switch kind {
	case "structured_output", "checkpoint", "evidence", "coverage", "semantic", "location", "provider":
	default:
		kind = "other"
	}
	switch result {
	case "success", "progress", "failed", "skipped":
	default:
		result = "failed"
	}
	r.incLabeled("elyoraa_review_recovery_total", "kind", kind, "result", result)
}

// IncReviewPartial counts partial/incomplete reviews by bounded category.
func (r *Registry) IncReviewPartial(category string) {
	switch category {
	case "budget", "provider", "structured_output", "evidence", "coverage", "checkpoint", "semantic", "location", "publication", "cancelled", "superseded":
	default:
		category = "other"
	}
	r.incLabeled("elyoraa_review_partial_total", "category", category)
}
