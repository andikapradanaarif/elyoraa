package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrAuditNotFound = errors.New("audit record not found")

// PublishedFinding is one finding exactly as published in a PR review.
type PublishedFinding struct {
	RootCause      string `json:"root_cause,omitempty"`
	Baseline       string `json:"baseline,omitempty"`
	Verification   string `json:"verification,omitempty"`
	Symbol         string `json:"symbol,omitempty"`
	Category       string `json:"category,omitempty"`
	Trigger        string `json:"trigger,omitempty"`
	Consequence    string `json:"consequence,omitempty"`
	Family         string `json:"family,omitempty"`
	RegressionTest string `json:"regression_test,omitempty"`
	Side           string `json:"side,omitempty"`
	StartLine      int    `json:"start_line,omitempty"`
	EndLine        int    `json:"end_line,omitempty"`
	CodeAnchor     string `json:"code_anchor,omitempty"`
	Path           string `json:"path"`
	Line           int    `json:"line"`
	Severity       string `json:"severity"`
	Body           string `json:"body"`
}

// PublishedIssue is one GitHub issue created as part of a publication.
type PublishedIssue struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Title  string `json:"title"`
}

// Publication is one immutable record of a review or comment posted to GitHub.
type Publication struct {
	ID               int64              `json:"id"`
	ProjectID        *int64             `json:"project_id,omitempty"`
	Owner            string             `json:"owner"`
	Repo             string             `json:"repo"`
	SubjectType      string             `json:"subject_type"`
	SubjectNumber    int                `json:"subject_number"`
	SubjectTitle     string             `json:"subject_title"`
	HeadSHA          string             `json:"head_sha"`
	BaseSHA          string             `json:"base_sha"`
	JobKey           string             `json:"job_key"`
	DeliveryID       string             `json:"delivery_id"`
	JobType          string             `json:"job_type"`
	TriggerKind      string             `json:"trigger_kind"`
	TriggerAuthor    string             `json:"trigger_author"`
	Verdict          string             `json:"verdict"`
	EvidenceComplete *bool              `json:"evidence_complete,omitempty"`
	RecheckState     string             `json:"recheck_state"`
	Body             string             `json:"body"`
	Findings         []PublishedFinding `json:"findings,omitempty"`
	FindingsCount    int                `json:"findings_count"`
	BlockingCount    int                `json:"blocking_count"`
	CreatedIssues    []PublishedIssue   `json:"created_issues,omitempty"`
	GitHubKind       string             `json:"github_kind"`
	GitHubID         int64              `json:"github_id"`
	GitHubURL        string             `json:"github_url"`
	PublishedAt      time.Time          `json:"published_at"`
}

// PublicationFilter bounds publication history queries. Repo is an
// owner/repo slug; empty fields are not filtered.
type PublicationFilter struct {
	Repo          string
	SubjectType   string
	SubjectNumber int
	Verdict       string
	Limit         int
	Offset        int
}

// AgentRun is one immutable LLM session record.
type AgentRun struct {
	ID               int64      `json:"id"`
	ProjectID        *int64     `json:"project_id,omitempty"`
	PublicationID    *int64     `json:"publication_id,omitempty"`
	Owner            string     `json:"owner"`
	Repo             string     `json:"repo"`
	SubjectType      string     `json:"subject_type"`
	SubjectNumber    int        `json:"subject_number"`
	SubjectTitle     string     `json:"subject_title"`
	HeadSHA          string     `json:"head_sha"`
	BaseSHA          string     `json:"base_sha"`
	JobKey           string     `json:"job_key"`
	DeliveryID       string     `json:"delivery_id"`
	TriggerKind      string     `json:"trigger_kind"`
	TriggerAuthor    string     `json:"trigger_author"`
	JobType          string     `json:"job_type"`
	Phase            string     `json:"phase"`
	Attempt          int        `json:"attempt"`
	Runner           string     `json:"runner"`
	Provider         string     `json:"provider"`
	RequestedModel   string     `json:"requested_model"`
	ResolvedModel    string     `json:"resolved_model"`
	Status           string     `json:"status"`
	Error            string     `json:"error"`
	Turns            int        `json:"turns"`
	ToolCalls        int        `json:"tool_calls"`
	Repaired         bool       `json:"repaired"`
	InputTokens      int64      `json:"input_tokens"`
	OutputTokens     int64      `json:"output_tokens"`
	CachedTokens     int64      `json:"cached_tokens"`
	CacheWriteTokens int64      `json:"cache_write_tokens"`
	DurationMS       int64      `json:"duration_ms"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

// AgentRunFinish carries the terminal metrics for a run.
type AgentRunFinish struct {
	Status           string
	Error            string
	Turns            int
	ToolCalls        int
	Repaired         bool
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	DurationMS       int64
	ResolvedModel    string
	FinishedAt       time.Time
}

// AgentRunFilter bounds agent-run history queries. Repo is an owner/repo
// slug; empty fields are not filtered.
type AgentRunFilter struct {
	Repo          string
	SubjectType   string
	SubjectNumber int
	JobKey        string
	Status        string
	Phase         string
	Limit         int
	Offset        int
}

// AgentMessage is one ordered, redacted conversation or tool-trace row.
type AgentMessage struct {
	ID           int64           `json:"id"`
	RunID        int64           `json:"run_id"`
	Seq          int             `json:"seq"`
	Turn         int             `json:"turn"`
	Role         string          `json:"role"`
	Content      string          `json:"content"`
	ContentBytes int             `json:"content_bytes"`
	Truncated    bool            `json:"truncated"`
	ToolCalls    json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID   string          `json:"tool_call_id"`
	ToolName     string          `json:"tool_name"`
	ToolArgs     json.RawMessage `json:"tool_args,omitempty"`
	ToolError    bool            `json:"tool_error"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	CachedTokens int64           `json:"cached_tokens"`
	LatencyMS    int64           `json:"latency_ms"`
	StopReason   string          `json:"stop_reason"`
	CreatedAt    time.Time       `json:"created_at"`
}

// AuditStore persists immutable publication and agent execution audit data.
type AuditStore interface {
	CreateRun(ctx context.Context, run AgentRun) (int64, error)
	FinishRun(ctx context.Context, id int64, fin AgentRunFinish) error
	AppendMessage(ctx context.Context, msg AgentMessage) error
	ListRuns(ctx context.Context, f AgentRunFilter) ([]AgentRun, error)
	GetRun(ctx context.Context, id int64) (AgentRun, error)
	ListRunMessages(ctx context.Context, runID int64) ([]AgentMessage, error)
	CreatePublication(ctx context.Context, pub Publication) (int64, error)
	LinkRunsToPublication(ctx context.Context, jobKey, deliveryID string, pubID int64) error
	ListPublications(ctx context.Context, f PublicationFilter) ([]Publication, error)
	GetPublication(ctx context.Context, id int64) (Publication, error)
	ListPublicationRuns(ctx context.Context, pubID int64) ([]AgentRun, error)
	PruneMessagesOlderThan(ctx context.Context, cutoff time.Time) (int64, error)
}

// PostgresAuditStore is a PostgreSQL-backed AuditStore.
type PostgresAuditStore struct {
	pool *pgxpool.Pool
}

type noOpAuditStore struct{}

func (noOpAuditStore) CreateRun(context.Context, AgentRun) (int64, error) { return 0, nil }
func (noOpAuditStore) FinishRun(context.Context, int64, AgentRunFinish) error {
	return nil
}
func (noOpAuditStore) AppendMessage(context.Context, AgentMessage) error { return nil }
func (noOpAuditStore) ListRuns(context.Context, AgentRunFilter) ([]AgentRun, error) {
	return nil, nil
}
func (noOpAuditStore) GetRun(context.Context, int64) (AgentRun, error) {
	return AgentRun{}, ErrAuditNotFound
}
func (noOpAuditStore) ListRunMessages(context.Context, int64) ([]AgentMessage, error) {
	return nil, nil
}
func (noOpAuditStore) CreatePublication(context.Context, Publication) (int64, error) {
	return 0, nil
}
func (noOpAuditStore) LinkRunsToPublication(context.Context, string, string, int64) error {
	return nil
}
func (noOpAuditStore) ListPublications(context.Context, PublicationFilter) ([]Publication, error) {
	return nil, nil
}
func (noOpAuditStore) GetPublication(context.Context, int64) (Publication, error) {
	return Publication{}, ErrAuditNotFound
}
func (noOpAuditStore) ListPublicationRuns(context.Context, int64) ([]AgentRun, error) {
	return nil, nil
}
func (noOpAuditStore) PruneMessagesOlderThan(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// NewAuditStore returns a PostgreSQL store when a pool is available. When
// pool is nil, it returns a safe no-op store so the service can run without a database.
func NewAuditStore(pool *pgxpool.Pool) AuditStore {
	if pool == nil {
		return noOpAuditStore{}
	}
	return &PostgresAuditStore{pool: pool}
}

type scanRow interface {
	Scan(dest ...any) error
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableBool(v *bool) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableRawJSON(v json.RawMessage) any {
	if len(v) == 0 {
		return nil
	}
	return v
}

func nullableSliceJSON[T any](v []T) any {
	if v == nil {
		return nil
	}
	return v
}

func normalizeRepoSlug(slug string) string {
	slug = strings.ToLower(strings.TrimSpace(slug))
	parts := strings.Split(slug, "/")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, "/")
}

func normalizeFilterToken(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func splitRepoFilter(slug string) (owner, repo string, valid bool) {
	slug = normalizeRepoSlug(slug)
	if slug == "" {
		return "", "", true
	}
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func boundedLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	return min(limit, 200)
}

func boundedOffset(offset int) int {
	return max(offset, 0)
}

const publicationColumns = `id, project_id, owner, repo, subject_type, subject_number,
	subject_title, head_sha, base_sha, job_key, delivery_id, job_type, trigger_kind,
	trigger_author, verdict, evidence_complete, recheck_state, body, findings,
	findings_count, blocking_count, created_issues, github_kind, github_id, github_url,
	published_at`

func scanPublication(row scanRow) (Publication, error) {
	var p Publication
	var projectID pgtype.Int8
	var evidenceComplete pgtype.Bool
	err := row.Scan(&p.ID, &projectID, &p.Owner, &p.Repo, &p.SubjectType, &p.SubjectNumber,
		&p.SubjectTitle, &p.HeadSHA, &p.BaseSHA, &p.JobKey, &p.DeliveryID, &p.JobType, &p.TriggerKind,
		&p.TriggerAuthor, &p.Verdict, &evidenceComplete, &p.RecheckState, &p.Body, &p.Findings,
		&p.FindingsCount, &p.BlockingCount, &p.CreatedIssues, &p.GitHubKind, &p.GitHubID, &p.GitHubURL,
		&p.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrAuditNotFound
	}
	if err != nil {
		return p, err
	}
	if projectID.Valid {
		v := projectID.Int64
		p.ProjectID = &v
	}
	if evidenceComplete.Valid {
		v := evidenceComplete.Bool
		p.EvidenceComplete = &v
	}
	return p, nil
}

const agentRunColumns = `id, project_id, publication_id, owner, repo, subject_type,
	subject_number, subject_title, head_sha, base_sha, job_key, delivery_id, trigger_kind,
	trigger_author, job_type, phase, attempt, runner, provider, requested_model, resolved_model,
	status, error, turns, tool_calls, repaired, input_tokens, output_tokens, cached_tokens,
	cache_write_tokens, duration_ms, started_at, finished_at`

func scanAgentRun(row scanRow) (AgentRun, error) {
	var r AgentRun
	var projectID pgtype.Int8
	var publicationID pgtype.Int8
	var finishedAt pgtype.Timestamptz
	err := row.Scan(&r.ID, &projectID, &publicationID, &r.Owner, &r.Repo, &r.SubjectType,
		&r.SubjectNumber, &r.SubjectTitle, &r.HeadSHA, &r.BaseSHA, &r.JobKey, &r.DeliveryID, &r.TriggerKind,
		&r.TriggerAuthor, &r.JobType, &r.Phase, &r.Attempt, &r.Runner, &r.Provider, &r.RequestedModel, &r.ResolvedModel,
		&r.Status, &r.Error, &r.Turns, &r.ToolCalls, &r.Repaired, &r.InputTokens, &r.OutputTokens, &r.CachedTokens,
		&r.CacheWriteTokens, &r.DurationMS, &r.StartedAt, &finishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrAuditNotFound
	}
	if err != nil {
		return r, err
	}
	if projectID.Valid {
		v := projectID.Int64
		r.ProjectID = &v
	}
	if publicationID.Valid {
		v := publicationID.Int64
		r.PublicationID = &v
	}
	if finishedAt.Valid {
		t := finishedAt.Time
		r.FinishedAt = &t
	}
	return r, nil
}

const agentMessageColumns = `id, run_id, seq, turn, role, content, content_bytes,
	truncated, tool_calls, tool_call_id, tool_name, tool_args, tool_error, input_tokens,
	output_tokens, cached_tokens, latency_ms, stop_reason, created_at`

func scanAgentMessage(row scanRow) (AgentMessage, error) {
	var m AgentMessage
	err := row.Scan(&m.ID, &m.RunID, &m.Seq, &m.Turn, &m.Role, &m.Content, &m.ContentBytes,
		&m.Truncated, &m.ToolCalls, &m.ToolCallID, &m.ToolName, &m.ToolArgs, &m.ToolError, &m.InputTokens,
		&m.OutputTokens, &m.CachedTokens, &m.LatencyMS, &m.StopReason, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrAuditNotFound
	}
	return m, err
}

// CreateRun inserts one LLM session row and returns its id.
func (s *PostgresAuditStore) CreateRun(ctx context.Context, run AgentRun) (int64, error) {
	if s.pool == nil {
		return 0, nil
	}
	run.Owner = normalizeProjectPart(run.Owner)
	run.Repo = normalizeProjectPart(run.Repo)
	run.SubjectType = normalizeFilterToken(run.SubjectType)
	run.Phase = normalizeFilterToken(run.Phase)
	run.Status = normalizeFilterToken(run.Status)
	if run.Status == "" {
		run.Status = "running"
	}
	if run.Attempt <= 0 {
		run.Attempt = 1
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now()
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agent_runs (
			project_id, publication_id, owner, repo, subject_type, subject_number,
			subject_title, head_sha, base_sha, job_key, delivery_id, trigger_kind,
			trigger_author, job_type, phase, attempt, runner, provider, requested_model,
			resolved_model, status, error, turns, tool_calls, repaired, input_tokens,
			output_tokens, cached_tokens, cache_write_tokens, duration_ms, started_at, finished_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24,
			$25, $26, $27, $28, $29, $30, $31, $32
		) RETURNING id`,
		nullableInt64(run.ProjectID), nullableInt64(run.PublicationID), run.Owner, run.Repo, run.SubjectType, run.SubjectNumber,
		run.SubjectTitle, run.HeadSHA, run.BaseSHA, run.JobKey, run.DeliveryID, run.TriggerKind,
		run.TriggerAuthor, run.JobType, run.Phase, run.Attempt, run.Runner, run.Provider, run.RequestedModel,
		run.ResolvedModel, run.Status, run.Error, run.Turns, run.ToolCalls, run.Repaired, run.InputTokens,
		run.OutputTokens, run.CachedTokens, run.CacheWriteTokens, run.DurationMS, run.StartedAt, nullableTime(run.FinishedAt)).Scan(&id)
	return id, err
}

// FinishRun records terminal status and usage metrics for a run.
func (s *PostgresAuditStore) FinishRun(ctx context.Context, id int64, fin AgentRunFinish) error {
	if s.pool == nil {
		return nil
	}
	fin.Status = normalizeFilterToken(fin.Status)
	if fin.FinishedAt.IsZero() {
		fin.FinishedAt = time.Now()
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET status = $2,
			error = $3,
			turns = $4,
			tool_calls = $5,
			repaired = $6,
			input_tokens = $7,
			output_tokens = $8,
			cached_tokens = $9,
			cache_write_tokens = $10,
			duration_ms = $11,
			resolved_model = $12,
			finished_at = $13
		WHERE id = $1`,
		id, fin.Status, fin.Error, fin.Turns, fin.ToolCalls, fin.Repaired,
		fin.InputTokens, fin.OutputTokens, fin.CachedTokens, fin.CacheWriteTokens,
		fin.DurationMS, fin.ResolvedModel, fin.FinishedAt)
	return err
}

// AppendMessage appends one turn or tool trace row. Replaying the same seq is
// idempotent so crash recovery cannot duplicate the visible conversation.
func (s *PostgresAuditStore) AppendMessage(ctx context.Context, msg AgentMessage) error {
	if s.pool == nil {
		return nil
	}
	msg.Role = normalizeFilterToken(msg.Role)
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO agent_messages (
			run_id, seq, turn, role, content, content_bytes, truncated, tool_calls,
			tool_call_id, tool_name, tool_args, tool_error, input_tokens, output_tokens,
			cached_tokens, latency_ms, stop_reason, created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18
		) ON CONFLICT (run_id, seq) DO NOTHING`,
		msg.RunID, msg.Seq, msg.Turn, msg.Role, msg.Content, msg.ContentBytes, msg.Truncated,
		nullableRawJSON(msg.ToolCalls), msg.ToolCallID, msg.ToolName, nullableRawJSON(msg.ToolArgs), msg.ToolError,
		msg.InputTokens, msg.OutputTokens, msg.CachedTokens, msg.LatencyMS, msg.StopReason, msg.CreatedAt)
	return err
}

// ListRuns returns newest-first runs matching the filter.
func (s *PostgresAuditStore) ListRuns(ctx context.Context, f AgentRunFilter) ([]AgentRun, error) {
	if s.pool == nil {
		return nil, nil
	}
	repoOwner, repoName, repoValid := splitRepoFilter(f.Repo)
	if !repoValid {
		return []AgentRun{}, nil
	}
	where := []string{}
	args := []any{}
	add := func(column string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if repoOwner != "" {
		add("owner", repoOwner)
		add("repo", repoName)
	}
	if subjectType := normalizeFilterToken(f.SubjectType); subjectType != "" {
		add("subject_type", subjectType)
	}
	if f.SubjectNumber != 0 {
		add("subject_number", f.SubjectNumber)
	}
	if jobKey := strings.TrimSpace(f.JobKey); jobKey != "" {
		add("job_key", jobKey)
	}
	if status := normalizeFilterToken(f.Status); status != "" {
		add("status", status)
	}
	if phase := normalizeFilterToken(f.Phase); phase != "" {
		add("phase", phase)
	}
	whereSQL := "TRUE"
	if len(where) > 0 {
		whereSQL = strings.Join(where, " AND ")
	}
	limitPos := len(args) + 1
	offsetPos := len(args) + 2
	args = append(args, boundedLimit(f.Limit), boundedOffset(f.Offset))
	query := fmt.Sprintf(`
		SELECT %s
		FROM agent_runs
		WHERE %s
		ORDER BY started_at DESC, id DESC
		LIMIT $%d OFFSET $%d`, agentRunColumns, whereSQL, limitPos, offsetPos)
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentRun{}
	for rows.Next() {
		r, err := scanAgentRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRun returns one run by id.
func (s *PostgresAuditStore) GetRun(ctx context.Context, id int64) (AgentRun, error) {
	if s.pool == nil {
		return AgentRun{}, ErrAuditNotFound
	}
	return scanAgentRun(s.pool.QueryRow(ctx, `
		SELECT `+agentRunColumns+`
		FROM agent_runs WHERE id = $1`, id))
}

// ListRunMessages returns a run's conversation ordered by insertion sequence.
func (s *PostgresAuditStore) ListRunMessages(ctx context.Context, runID int64) ([]AgentMessage, error) {
	if s.pool == nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+agentMessageColumns+`
		FROM agent_messages WHERE run_id = $1
		ORDER BY seq ASC, id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentMessage{}
	for rows.Next() {
		m, err := scanAgentMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CreatePublication inserts one immutable GitHub publication row.
func (s *PostgresAuditStore) CreatePublication(ctx context.Context, pub Publication) (int64, error) {
	if s.pool == nil {
		return 0, nil
	}
	pub.Owner = normalizeProjectPart(pub.Owner)
	pub.Repo = normalizeProjectPart(pub.Repo)
	pub.SubjectType = normalizeFilterToken(pub.SubjectType)
	pub.Verdict = normalizeFilterToken(pub.Verdict)
	pub.GitHubKind = normalizeFilterToken(pub.GitHubKind)
	if pub.PublishedAt.IsZero() {
		pub.PublishedAt = time.Now()
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO publications (
			project_id, owner, repo, subject_type, subject_number, subject_title,
			head_sha, base_sha, job_key, delivery_id, job_type, trigger_kind,
			trigger_author, verdict, evidence_complete, recheck_state, body, findings,
			findings_count, blocking_count, created_issues, github_kind, github_id,
			github_url, published_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25
		) RETURNING id`,
		nullableInt64(pub.ProjectID), pub.Owner, pub.Repo, pub.SubjectType, pub.SubjectNumber, pub.SubjectTitle,
		pub.HeadSHA, pub.BaseSHA, pub.JobKey, pub.DeliveryID, pub.JobType, pub.TriggerKind,
		pub.TriggerAuthor, pub.Verdict, nullableBool(pub.EvidenceComplete), pub.RecheckState, pub.Body,
		nullableSliceJSON(pub.Findings), pub.FindingsCount, pub.BlockingCount, nullableSliceJSON(pub.CreatedIssues),
		pub.GitHubKind, pub.GitHubID, pub.GitHubURL, pub.PublishedAt).Scan(&id)
	return id, err
}

// LinkRunsToPublication links the as-yet-unlinked runs belonging to this job
// and delivery to the publication they produced.
func (s *PostgresAuditStore) LinkRunsToPublication(ctx context.Context, jobKey, deliveryID string, pubID int64) error {
	if s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET publication_id = $3
		WHERE job_key = $1
		  AND delivery_id = $2
		  AND publication_id IS NULL`, jobKey, deliveryID, pubID)
	return err
}

// ListPublications returns newest-first publications matching the filter.
func (s *PostgresAuditStore) ListPublications(ctx context.Context, f PublicationFilter) ([]Publication, error) {
	if s.pool == nil {
		return nil, nil
	}
	repoOwner, repoName, repoValid := splitRepoFilter(f.Repo)
	if !repoValid {
		return []Publication{}, nil
	}
	where := []string{}
	args := []any{}
	add := func(column string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if repoOwner != "" {
		add("owner", repoOwner)
		add("repo", repoName)
	}
	if subjectType := normalizeFilterToken(f.SubjectType); subjectType != "" {
		add("subject_type", subjectType)
	}
	if f.SubjectNumber != 0 {
		add("subject_number", f.SubjectNumber)
	}
	if verdict := normalizeFilterToken(f.Verdict); verdict != "" {
		add("verdict", verdict)
	}
	whereSQL := "TRUE"
	if len(where) > 0 {
		whereSQL = strings.Join(where, " AND ")
	}
	limitPos := len(args) + 1
	offsetPos := len(args) + 2
	args = append(args, boundedLimit(f.Limit), boundedOffset(f.Offset))
	query := fmt.Sprintf(`
		SELECT %s
		FROM publications
		WHERE %s
		ORDER BY published_at DESC, id DESC
		LIMIT $%d OFFSET $%d`, publicationColumns, whereSQL, limitPos, offsetPos)
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Publication{}
	for rows.Next() {
		p, err := scanPublication(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPublication returns one publication by id.
func (s *PostgresAuditStore) GetPublication(ctx context.Context, id int64) (Publication, error) {
	if s.pool == nil {
		return Publication{}, ErrAuditNotFound
	}
	return scanPublication(s.pool.QueryRow(ctx, `
		SELECT `+publicationColumns+`
		FROM publications WHERE id = $1`, id))
}

// ListPublicationRuns returns runs linked to one publication in execution order.
func (s *PostgresAuditStore) ListPublicationRuns(ctx context.Context, pubID int64) ([]AgentRun, error) {
	if s.pool == nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+agentRunColumns+`
		FROM agent_runs WHERE publication_id = $1
		ORDER BY started_at ASC, id ASC`, pubID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentRun{}
	for rows.Next() {
		r, err := scanAgentRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneMessagesOlderThan deletes detailed conversation rows while preserving
// aggregate run and publication history.
func (s *PostgresAuditStore) PruneMessagesOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	if s.pool == nil {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM agent_messages WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
