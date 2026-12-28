package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Project is an eligible repository managed through the admin console.
type Project struct {
	ID                 int64          `json:"id"`
	Owner              string         `json:"owner"`
	Repo               string         `json:"repo"`
	Enabled            bool           `json:"enabled"`
	PRReviewEnabled    bool           `json:"pr_review_enabled"`
	IssueReviewEnabled bool           `json:"issue_review_enabled"`
	InstallationID     int64          `json:"installation_id"`
	DefaultBranch      string         `json:"default_branch"`
	CloneStatus        string         `json:"clone_status"`
	CloneError         string         `json:"clone_error"`
	ModelOverride      string         `json:"model_override"`
	Settings           map[string]any `json:"settings"`
	AddedBy            string         `json:"added_by"`
	LastActivityAt     *time.Time     `json:"last_activity_at,omitempty"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// ProjectPatch is a partial policy update. Nil fields are left unchanged.
type ProjectPatch struct {
	Enabled            *bool           `json:"enabled,omitempty"`
	PRReviewEnabled    *bool           `json:"pr_review_enabled,omitempty"`
	IssueReviewEnabled *bool           `json:"issue_review_enabled,omitempty"`
	ModelOverride      *string         `json:"model_override,omitempty"`
	Settings           *map[string]any `json:"settings,omitempty"`
}

var (
	ErrProjectNotFound = errors.New("project not found")
	ErrInvalidProject  = errors.New("invalid project")
)

func normalizeProjectPart(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func validateProjectIdentity(owner, repo string) (string, string, error) {
	owner = normalizeProjectPart(owner)
	repo = normalizeProjectPart(repo)
	if owner == "" || repo == "" {
		return owner, repo, fmt.Errorf("%w: owner and repo are required", ErrInvalidProject)
	}
	return owner, repo, nil
}

func validateCloneStatus(status string) error {
	switch status {
	case "pending", "cloning", "ready", "failed":
		return nil
	default:
		return fmt.Errorf("%w: invalid clone status %q", ErrInvalidProject, status)
	}
}

const projectColumns = `id, owner, repo, enabled, pr_review_enabled, issue_review_enabled,
	installation_id, default_branch, clone_status, clone_error, model_override,
	settings, added_by, last_activity_at, created_at, updated_at`

func scanProject(row pgx.Row) (Project, error) {
	var p Project
	var lastActivity pgtype.Timestamptz
	err := row.Scan(&p.ID, &p.Owner, &p.Repo, &p.Enabled, &p.PRReviewEnabled, &p.IssueReviewEnabled,
		&p.InstallationID, &p.DefaultBranch, &p.CloneStatus, &p.CloneError, &p.ModelOverride,
		&p.Settings, &p.AddedBy, &lastActivity, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrProjectNotFound
	}
	if err != nil {
		return p, err
	}
	if lastActivity.Valid {
		t := lastActivity.Time
		p.LastActivityAt = &t
	}
	if p.Settings == nil {
		p.Settings = map[string]any{}
	}
	return p, nil
}

func normalizeProjectForWrite(p *Project) error {
	owner, repo, err := validateProjectIdentity(p.Owner, p.Repo)
	if err != nil {
		return err
	}
	p.Owner, p.Repo = owner, repo
	if p.CloneStatus == "" {
		p.CloneStatus = "pending"
	}
	if err := validateCloneStatus(p.CloneStatus); err != nil {
		return err
	}
	if p.Settings == nil {
		p.Settings = map[string]any{}
	}
	p.ModelOverride = strings.TrimSpace(p.ModelOverride)
	p.AddedBy = strings.TrimSpace(p.AddedBy)
	return nil
}

// ProjectStore persists managed repository projects.
type ProjectStore struct {
	pool *pgxpool.Pool
}

// NewProjectStore creates the store; nil pool callers must not use it.
func NewProjectStore(pool *pgxpool.Pool) *ProjectStore {
	return &ProjectStore{pool: pool}
}

// Upsert inserts a project or refreshes its clone metadata. Admin-managed
// policy fields are preserved on conflict; UpdatePolicy is the policy write path.
func (s *ProjectStore) Upsert(ctx context.Context, p Project) (Project, error) {
	if err := normalizeProjectForWrite(&p); err != nil {
		return Project{}, err
	}
	return scanProject(s.pool.QueryRow(ctx, `
		INSERT INTO projects (
			owner, repo, enabled, pr_review_enabled, issue_review_enabled,
			installation_id, default_branch, clone_status, clone_error,
			model_override, settings, added_by, last_activity_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (owner, repo) DO UPDATE SET
			installation_id = CASE WHEN EXCLUDED.installation_id <> 0 THEN EXCLUDED.installation_id ELSE projects.installation_id END,
			default_branch = CASE WHEN EXCLUDED.default_branch <> '' THEN EXCLUDED.default_branch ELSE projects.default_branch END,
			clone_status = EXCLUDED.clone_status,
			clone_error = EXCLUDED.clone_error,
			last_activity_at = GREATEST(projects.last_activity_at, EXCLUDED.last_activity_at),
			updated_at = now()
		RETURNING `+projectColumns,
		p.Owner, p.Repo, p.Enabled, p.PRReviewEnabled, p.IssueReviewEnabled,
		p.InstallationID, p.DefaultBranch, p.CloneStatus, p.CloneError,
		p.ModelOverride, p.Settings, p.AddedBy, nullableTime(p.LastActivityAt)))
}

// EnsureImported imports a startup-discovered repository without overwriting
// an existing admin-managed row.
func (s *ProjectStore) EnsureImported(ctx context.Context, owner, repo, cloneStatus, addedBy string) error {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return err
	}
	cloneStatus = strings.TrimSpace(cloneStatus)
	if cloneStatus == "" {
		cloneStatus = "pending"
	}
	if err := validateCloneStatus(cloneStatus); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO projects (owner, repo, clone_status, added_by)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (owner, repo) DO NOTHING`, owner, repo, cloneStatus, strings.TrimSpace(addedBy))
	return err
}

// Get returns one project by owner/repo slug parts.
func (s *ProjectStore) Get(ctx context.Context, owner, repo string) (Project, error) {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return Project{}, err
	}
	return scanProject(s.pool.QueryRow(ctx, `
		SELECT `+projectColumns+`
		FROM projects WHERE owner = $1 AND repo = $2`, owner, repo))
}

// GetByID returns one project by primary key.
func (s *ProjectStore) GetByID(ctx context.Context, id int64) (Project, error) {
	return scanProject(s.pool.QueryRow(ctx, `
		SELECT `+projectColumns+`
		FROM projects WHERE id = $1`, id))
}

// List returns projects ordered by owner and repository.
func (s *ProjectStore) List(ctx context.Context) ([]Project, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+projectColumns+`
		FROM projects ORDER BY owner, repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		var p Project
		var lastActivity pgtype.Timestamptz
		if err := rows.Scan(&p.ID, &p.Owner, &p.Repo, &p.Enabled, &p.PRReviewEnabled, &p.IssueReviewEnabled,
			&p.InstallationID, &p.DefaultBranch, &p.CloneStatus, &p.CloneError, &p.ModelOverride,
			&p.Settings, &p.AddedBy, &lastActivity, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		if lastActivity.Valid {
			t := lastActivity.Time
			p.LastActivityAt = &t
		}
		if p.Settings == nil {
			p.Settings = map[string]any{}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdatePolicy applies the non-nil fields in patch and returns the updated row.
func (s *ProjectStore) UpdatePolicy(ctx context.Context, owner, repo string, patch ProjectPatch) (Project, error) {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return Project{}, err
	}
	sets := []string{}
	args := []any{}
	add := func(column string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if patch.Enabled != nil {
		add("enabled", *patch.Enabled)
	}
	if patch.PRReviewEnabled != nil {
		add("pr_review_enabled", *patch.PRReviewEnabled)
	}
	if patch.IssueReviewEnabled != nil {
		add("issue_review_enabled", *patch.IssueReviewEnabled)
	}
	if patch.ModelOverride != nil {
		add("model_override", strings.TrimSpace(*patch.ModelOverride))
	}
	if patch.Settings != nil {
		settings := *patch.Settings
		if settings == nil {
			settings = map[string]any{}
		}
		add("settings", settings)
	}
	sets = append(sets, "updated_at = now()")
	args = append(args, owner, repo)
	query := fmt.Sprintf(`
		UPDATE projects
		SET %s
		WHERE owner = $%d AND repo = $%d
		RETURNING %s`, strings.Join(sets, ", "), len(args)-1, len(args), projectColumns)
	return scanProject(s.pool.QueryRow(ctx, query, args...))
}

// UpdateCloneState records clone progress. Empty defaultBranch and zero
// installationID mean "leave the existing value unchanged".
func (s *ProjectStore) UpdateCloneState(ctx context.Context, owner, repo, status, cloneErr, defaultBranch string, installationID int64) error {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return err
	}
	if err := validateCloneStatus(status); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE projects
		SET clone_status = $3,
			clone_error = $4,
			default_branch = CASE WHEN $5 <> '' THEN $5 ELSE default_branch END,
			installation_id = CASE WHEN $6 <> 0 THEN $6 ELSE installation_id END,
			updated_at = now()
		WHERE owner = $1 AND repo = $2`, owner, repo, status, cloneErr, defaultBranch, installationID)
	return err
}

// ResetInterruptedClones marks rows left in 'cloning' by a crashed process as
// failed so startup can retry them deliberately.
func (s *ProjectStore) ResetInterruptedClones(ctx context.Context, reason string) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE projects
		SET clone_status = 'failed', clone_error = $1, updated_at = now()
		WHERE clone_status = 'cloning'`, reason)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// TouchActivity advances last_activity_at monotonically.
func (s *ProjectStore) TouchActivity(ctx context.Context, owner, repo string, at time.Time) error {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE projects
		SET last_activity_at = GREATEST(COALESCE(last_activity_at, $3), $3)
		WHERE owner = $1 AND repo = $2`, owner, repo, at)
	return err
}

// Delete removes a project. Publication and agent-run audit rows are retained
// by their ON DELETE SET NULL foreign keys.
func (s *ProjectStore) Delete(ctx context.Context, owner, repo string) error {
	owner, repo, err := validateProjectIdentity(owner, repo)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE owner = $1 AND repo = $2`, owner, repo)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	return nil
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}
