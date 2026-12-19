package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AdminMember is a web console account. PinHash is empty until the member
// completes first-login PIN setup.
type AdminMember struct {
	ID         int64
	Email      string
	PinHash    string
	Role       string // "admin" (master) or "member"
	InvitedBy  string
	CreatedAt  time.Time
}

var ErrMemberNotFound = errors.New("member not found")

// AdminStore persists console members and sessions.
type AdminStore struct {
	pool *pgxpool.Pool
}

// NewAdminStore creates the store; nil pool callers must not use it.
func NewAdminStore(pool *pgxpool.Pool) *AdminStore {
	return &AdminStore{pool: pool}
}

// EnsureMaster upserts the master admin row so the env-configured email can
// always complete first-login PIN setup. An existing row keeps its PIN.
func (s *AdminStore) EnsureMaster(ctx context.Context, email string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO admin_members (email, role) VALUES ($1, 'admin')
		ON CONFLICT (email) DO UPDATE SET role = 'admin'`, email)
	return err
}

func (s *AdminStore) MemberByEmail(ctx context.Context, email string) (AdminMember, error) {
	var m AdminMember
	err := s.pool.QueryRow(ctx, `
		SELECT id, email, coalesce(pin_hash,''), role, coalesce(invited_by,''), created_at
		FROM admin_members WHERE lower(email) = lower($1)`, email).
		Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrMemberNotFound
	}
	return m, err
}

func (s *AdminStore) MemberByID(ctx context.Context, id int64) (AdminMember, error) {
	var m AdminMember
	err := s.pool.QueryRow(ctx, `
		SELECT id, email, coalesce(pin_hash,''), role, coalesce(invited_by,''), created_at
		FROM admin_members WHERE id = $1`, id).
		Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrMemberNotFound
	}
	return m, err
}

func (s *AdminStore) ListMembers(ctx context.Context) ([]AdminMember, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, email, coalesce(pin_hash,''), role, coalesce(invited_by,''), created_at
		FROM admin_members ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminMember{}
	for rows.Next() {
		var m AdminMember
		if err := rows.Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *AdminStore) CreateMember(ctx context.Context, email, invitedBy string) (AdminMember, error) {
	var m AdminMember
	err := s.pool.QueryRow(ctx, `
		INSERT INTO admin_members (email, role, invited_by) VALUES ($1, 'member', $2)
		ON CONFLICT (email) DO NOTHING
		RETURNING id, email, role, created_at`, email, invitedBy).
		Scan(&m.ID, &m.Email, &m.Role, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Conflict — already exists.
		return s.MemberByEmail(ctx, email)
	}
	return m, err
}

// SetPin writes the PIN hash only when none is set yet, so a completed
// first-login setup can never be repeated by someone else. Reports whether
// the write happened.
func (s *AdminStore) SetPin(ctx context.Context, memberID int64, pinHash string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE admin_members SET pin_hash = $1 WHERE id = $2 AND pin_hash IS NULL`, pinHash, memberID)
	return tag.RowsAffected() == 1, err
}

func (s *AdminStore) DeleteMember(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM admin_members WHERE id = $1 AND role != 'admin'`, id)
	return err
}

// CreateSession stores the hash of an opaque session token.
func (s *AdminStore) CreateSession(ctx context.Context, tokenHash string, memberID int64, ttl time.Duration) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO admin_sessions (token_hash, member_id, expires_at) VALUES ($1, $2, NOW() + $3::interval)`,
		tokenHash, memberID, ttl)
	return err
}

// SessionMember resolves a token hash to its member when unexpired.
func (s *AdminStore) SessionMember(ctx context.Context, tokenHash string) (AdminMember, error) {
	var m AdminMember
	err := s.pool.QueryRow(ctx, `
		SELECT m.id, m.email, coalesce(m.pin_hash,''), m.role, coalesce(m.invited_by,''), m.created_at
		FROM admin_sessions s JOIN admin_members m ON m.id = s.member_id
		WHERE s.token_hash = $1 AND s.expires_at > NOW()`, tokenHash).
		Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrMemberNotFound
	}
	return m, err
}

func (s *AdminStore) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// SweepSessions drops expired rows; cheap enough to run on login.
func (s *AdminStore) SweepSessions(ctx context.Context) {
	_, _ = s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE expires_at <= NOW()`)
}
