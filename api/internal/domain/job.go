package domain

import (
	"strings"
	"time"
)

// Review represents a PR review or issue analysis job.
type Review struct {
	ProposalID          string
	TriggerKind         string    // "issue_comment" | "pr_review_comment" | "pr_review" | "issue" | "" (auto)
	TriggerID           int64     // exact triggering comment/review/issue ID (target for reactions)
	TriggerReviewID     int64     // review ID when triggered by pull_request_review
	TriggerThreadRootID int64     // root comment ID for inline thread replies (may differ from TriggerID)
	TriggerCommentID    int64     // reply target ID (kept for existing ReplyInline callers)
	TriggerCreatedAt    time.Time // creation timestamp of triggering event when available
	TriggerEditedAt     time.Time // edit timestamp of triggering event when available
	AckState            string    // "" | "reaction" | "comment" | "deferred" (inline ack posts after durable queue admission) | "unavailable"
	AckReactionID       int64     // bot-owned reaction ID for optional cleanup (never removes others)
	AckAt               time.Time
	CheckRunID          int64
	CheckRunURL         string
	WebhookReceivedAt   time.Time
	JobKey              string
	DeliveryID          string
	ParentKey           string // JobKey of the respond job that dispatched this one, if any (audit trail)
	Owner               string
	Repo                string
	PRNumber            int
	HeadSHA             string
	OpeningRevision     bool // queued by the original pull_request.opened event
	BaseSHA             string
	InstallationID      int64
	Author              string
	Title               string
	Body                string
	Type                string // "review" (default), "issue", "split", "respond", or "gate"
	TriggerComment      string // the comment that triggered this job, if any
	TriggerAuthor       string // login of the user whose comment/review/issue triggered this job
	PriorBotReply       bool   // Earlier completed issue conversation at enqueue time.
	TriggerAssociation  string // webhook author_association of the trigger ("MEMBER", "NONE", …)
	RepoAvailable       bool   // whether the repo was cloned and available for analysis
	PendingCommentID    int64  // transient status comment: "queued…" at enqueue, "in progress…" on pickup
	SplitCreate         bool   // split job: a human accepted the proposal — emit create_issues
	Origin              string // Origin* constant: how this job's intent was established
	SizeEstMinutes      int    // estimated review effort at enqueue time
	SizeLines           int    // actual changed lines at enqueue
	SizeRate            int    // calibrated equivalent lines per minute at enqueue

	SizeOversize  bool     // enqueue-time verdict: estimate or file-cap exceeded budget
	BudgetMinutes int      // effective review budget at enqueue (repo config or global)
	PRLabels      []string // labels on the PR/issue at enqueue (skip-label check)
	IgnoredPaths  []string // repo-config path patterns excluded from refined sizing
	EnqueuedAt    time.Time
}

// RepoConfig is the per-repository `.elyoraa.yml` read from the default
// branch of the bare clone. Every field is optional; unset means the global
// config default applies. Read from the DEFAULT branch — never the PR head —
// so a hostile PR can't loosen its own review.
type RepoConfig struct {
	AutoApprove     bool     `yaml:"auto_approve"`
	BlockOnSeverity string   `yaml:"block_on_severity"`
	Instructions    string   `yaml:"instructions"`
	FocusPaths      []string `yaml:"focus_paths"`
	ConventionsFile string   `yaml:"conventions_file"`
	Enabled         *bool    `yaml:"enabled"`          // default true; false drops all jobs silently
	BudgetMinutes   int      `yaml:"budget_minutes"`   // override PR_REVIEW_BUDGET_MINUTES
	LinesPerMinute  int      `yaml:"lines_per_minute"` // override PR_LINES_PER_MINUTE (pre-calibration)
	IgnoredPaths    []string `yaml:"ignored_paths"`    // extra glob patterns excluded from sizing
	MentionRouter   string   `yaml:"mention_router"`   // "keywords" | "agent"
	SizeGateMode    string   `yaml:"size_gate_mode"`   // "deterministic" | "agent"
	SkipLabel       string   `yaml:"skip_label"`       // opt-out label, default "elyoraa:skip"
}

// Job origins, ordered by intent strength. Dedup uses the rank to decide
// same-key supersession: explicit human intent beats automated work, and
// automated work never supersedes.
const (
	// OriginAuto is automated work: PR-opened reviews, size-gate splits and
	// gate nominations. Empty Origin ranks the same.
	OriginAuto = "auto"
	// OriginMentionKeyword is intent inferred from a fuzzy keyword match in
	// a mention (keywords router mode).
	OriginMentionKeyword = "mention_keyword"
	// OriginDispatched is intent declared by the respond agent or an exact
	// slash command (/review, /split) — a deliberate instruction.
	OriginDispatched = "dispatched"
	// OriginAccepted is an explicit acceptance of an outstanding proposal
	// (acceptance keywords, /accept, or an agent-declared create). Strongest.
	OriginAccepted = "accepted"
)

// IntentRank returns the job's origin strength: auto(0) < mention_keyword(1)
// < dispatched(2) < accepted(3).
func (r *Review) IntentRank() int {
	switch r.Origin {
	case OriginAccepted:
		return 3
	case OriginDispatched:
		return 2
	case OriginMentionKeyword:
		return 1
	default:
		return 0
	}
}

// HasExplicitIntent reports whether a human deliberately chose this job's
// type (dispatched or accepted). Such jobs are never demoted by size
// re-measurement — the reason nexus#486 lost an acceptance.
func (r *Review) HasExplicitIntent() bool {
	return r.IntentRank() >= 2
}

// Comment is a single inline review comment.
// Optional structured fields support deterministic defect-identity matching,
// conservative location recovery, and defect-family regression tests while
// staying 100% backward compatible.
type Comment struct {
	// CheckpointID is a server-issued identifier when this comment originated
	// from (or confirms) one checkpoint. CheckpointIDs represents an explicit,
	// validated consolidation of several checkpoints into one root-cause finding.
	// Both are protocol metadata, not evidence: Go validates them against the
	// current attempt before trusting the reference.
	CheckpointID   string   `json:"checkpoint_id,omitempty"`
	CheckpointIDs  []string `json:"checkpoint_ids,omitempty"`
	RootCause      string   `json:"root_cause,omitempty"`
	Baseline       string   `json:"baseline,omitempty"`
	Verification   string   `json:"verification,omitempty"`
	Symbol         string   `json:"symbol,omitempty"`
	Category       string   `json:"category,omitempty"`
	Trigger        string   `json:"trigger,omitempty"`
	Consequence    string   `json:"consequence,omitempty"`
	Family         string   `json:"family,omitempty"`
	RegressionTest string   `json:"regression_test,omitempty"`
	Side           string   `json:"side,omitempty"`        // "RIGHT" (default) or "LEFT"
	StartLine      int      `json:"start_line,omitempty"`  // optional multi-line start
	EndLine        int      `json:"end_line,omitempty"`    // optional multi-line end
	CodeAnchor     string   `json:"code_anchor,omitempty"` // short source excerpt for deterministic relocation
	Path           string   `json:"path"`
	Line           int      `json:"line"`
	Severity       string   `json:"severity"`
	Body           string   `json:"body"`
}

func (c Comment) Markdown() string {
	if c.Verification == "" {
		return c.Body
	}
	text := c.Body
	if c.RootCause != "" {
		text += "\n\n**Cause** — " + c.RootCause
	}
	if c.Baseline != "" {
		text += "\n\n**Baseline or contract** — " + c.Baseline
	}
	text += "\n\n**Regression check** — " + c.Verification
	if c.RegressionTest != "" {
		text += "\n\n**Suggested regression test** — " + c.RegressionTest
	}
	return text
}

// FollowUp is an out-of-scope improvement suggested as a separate GitHub issue.
type FollowUp struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// ProposedIssue is a sub-issue the bot creates once a human accepts a
// proposed breakdown in an issue discussion.
type ProposedIssue struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"labels"`
}

// PriorFindingStatus records how a finding from the previous bot review
// fared when re-verified against the current diff.
type PriorFindingStatus struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Status   string `json:"status"`             // "fixed", "still_present", "dismissed", or "unclear"
	Evidence string `json:"evidence,omitempty"` // concise code evidence supporting the status
}

// Output is the parsed Crush review output.
type Output struct {
	// Named obligations can be discharged by scoped inspection. Other
	// uncertainties survive continuation until the review can verify them.
	OutstandingFiles  []string             `json:"-"`
	OutstandingPasses []string             `json:"-"`
	UnresolvedWork    bool                 `json:"-"`
	Partial           bool                 `json:"partial"`
	Summary           string               `json:"summary"`
	PassesCompleted   []string             `json:"passes_completed"`
	FilesReviewed     []string             `json:"files_reviewed"`
	HighSeveritySweep string               `json:"high_severity_sweep"`
	Comments          []Comment            `json:"comments"`
	FollowUps         []FollowUp           `json:"follow_ups"`
	PriorFindings     []PriorFindingStatus `json:"prior_findings_status"`
}

// IsIssue reports whether this is an issue analysis job (not a PR review).
func (r *Review) IsIssue() bool {
	return r.Type == "issue"
}

// IsSplit reports whether this is a split-proposal job for an oversize PR.
func (r *Review) IsSplit() bool {
	return r.Type == "split"
}

// IsReview reports whether this is a normal code-review job.
func (r *Review) IsReview() bool {
	return r.Type == "" || r.Type == "review"
}

// IsRespond reports whether this is a mention-routing (respond) job.
func (r *Review) IsRespond() bool {
	return r.Type == "respond"
}

// IsGate reports whether this is a size-triage (gate) job.
func (r *Review) IsGate() bool {
	return r.Type == "gate"
}

// IsPR reports whether this job is about a pull request rather than an issue.
func (r *Review) IsPR() bool {
	return r.HeadSHA != ""
}

// IsBot returns true if the author looks like a bot.
func (r *Review) IsBot() bool {
	if r.Author == "" {
		return false
	}
	lower := strings.ToLower(r.Author)
	return strings.HasSuffix(lower, "[bot]") ||
		lower == "dependabot" ||
		lower == "dependabot[bot]" ||
		strings.HasPrefix(lower, "github-actions")
}
