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

// AdminMember is a web console account. PinHash is empty until the member
// completes PIN setup. Setup token fields are verification material only —
// handlers never serialize them.
type AdminMember struct {
	ID                  int64
	Email               string
	PinHash             string
	Role                string // "admin" (master) or "member"
	InvitedBy           string
	CreatedAt           time.Time
	SetupTokenHash      string
	SetupTokenExpiresAt *time.Time
}

var (
	ErrMemberNotFound      = errors.New("member not found")
	ErrMemberAlreadyActive = errors.New("member already has a pin")
	ErrMemberProtected     = errors.New("admin member cannot be deleted")
)

// NormalizeAdminEmail is the canonical console identity form. Every store
// boundary normalizes as defense in depth even when callers already did.
func NormalizeAdminEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

const adminMemberColumns = `id, email, coalesce(pin_hash,''), role, coalesce(invited_by,''), created_at, coalesce(setup_token_hash,''), setup_token_expires_at`

func scanAdminMember(row pgx.Row) (AdminMember, error) {
	var m AdminMember
	var expires pgtype.Timestamptz
	err := row.Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt, &m.SetupTokenHash, &expires)
	if expires.Valid {
		t := expires.Time
		m.SetupTokenExpiresAt = &t
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrMemberNotFound
	}
	return m, err
}

// AdminStore persists console members and sessions.
type AdminStore struct {
	pool *pgxpool.Pool
}

// NewAdminStore creates the store; nil pool callers must not use it.
func NewAdminStore(pool *pgxpool.Pool) *AdminStore {
	return &AdminStore{pool: pool}
}

// EnsureMaster upserts the master admin row so the env-configured email can
// complete first-login PIN setup with the operator bootstrap token. An
// existing row keeps its PIN.
func (s *AdminStore) EnsureMaster(ctx context.Context, email string) error {
	email = NormalizeAdminEmail(email)
	if email == "" {
		return fmt.Errorf("master admin email is empty")
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO admin_members (email, role) VALUES ($1, 'admin')
		ON CONFLICT (lower(email)) DO UPDATE SET role = 'admin'`, email)
	return err
}

func (s *AdminStore) MemberByEmail(ctx context.Context, email string) (AdminMember, error) {
	email = NormalizeAdminEmail(email)
	return scanAdminMember(s.pool.QueryRow(ctx, `
		SELECT `+adminMemberColumns+`
		FROM admin_members WHERE lower(email) = lower($1)`, email))
}

func (s *AdminStore) MemberByID(ctx context.Context, id int64) (AdminMember, error) {
	return scanAdminMember(s.pool.QueryRow(ctx, `
		SELECT `+adminMemberColumns+`
		FROM admin_members WHERE id = $1`, id))
}

func (s *AdminStore) ListMembers(ctx context.Context) ([]AdminMember, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+adminMemberColumns+`
		FROM admin_members ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminMember{}
	for rows.Next() {
		var m AdminMember
		var expires pgtype.Timestamptz
		if err := rows.Scan(&m.ID, &m.Email, &m.PinHash, &m.Role, &m.InvitedBy, &m.CreatedAt, &m.SetupTokenHash, &expires); err != nil {
			return nil, err
		}
		if expires.Valid {
			t := expires.Time
			m.SetupTokenExpiresAt = &t
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CreateMember inserts an invited member with a one-time setup token. When
// the unclaimed member already exists, the invite acts as a re-invite and
// rotates the setup token. Claimed accounts and admin rows cannot be reset
// through this path.
func (s *AdminStore) CreateMember(ctx context.Context, email, invitedBy, setupTokenHash string, setupTTL time.Duration) (AdminMember, error) {
	email = NormalizeAdminEmail(email)
	invitedBy = NormalizeAdminEmail(invitedBy)
	m, err := scanAdminMember(s.pool.QueryRow(ctx, `
		INSERT INTO admin_members (email, role, invited_by, setup_token_hash, setup_token_expires_at)
		VALUES ($1, 'member', $2, NULLIF($3, ''), NOW() + $4::interval)
		ON CONFLICT (lower(email)) DO NOTHING
		RETURNING `+adminMemberColumns, email, invitedBy, setupTokenHash, setupTTL))
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, ErrMemberNotFound) {
		return m, err
	}

	m, err = scanAdminMember(s.pool.QueryRow(ctx, `
		UPDATE admin_members
		SET setup_token_hash = NULLIF($2, ''), setup_token_expires_at = NOW() + $3::interval
		WHERE lower(email) = lower($1) AND pin_hash IS NULL AND role != 'admin'
		RETURNING `+adminMemberColumns, email, setupTokenHash, setupTTL))
	if errors.Is(err, ErrMemberNotFound) {
		return m, ErrMemberAlreadyActive
	}
	return m, err
}

// SetPin writes the PIN hash only when none is set yet and consumes the
// one-time setup token in the same atomic update. When requireSetupToken is
// true, the current database token must still match setupTokenHash and be
// unexpired at write time; this closes the rotation/expiry race between
// credential verification and PIN insertion. Master bootstrap setup uses
// requireSetupToken=false because its credential comes from server config.
// Reports whether the write happened.
func (s *AdminStore) SetPin(ctx context.Context, memberID int64, pinHash, setupTokenHash string, requireSetupToken bool) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE admin_members
		SET pin_hash = $1, setup_token_hash = NULL, setup_token_expires_at = NULL
		WHERE id = $2 AND pin_hash IS NULL
		  AND (
		      $4::bool = false
		      OR (setup_token_hash = $3 AND setup_token_hash <> '' AND setup_token_expires_at > NOW())
		  )`, pinHash, memberID, setupTokenHash, requireSetupToken)
	return tag.RowsAffected() == 1, err
}

func (s *AdminStore) DeleteMember(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM admin_members WHERE id = $1 AND role != 'admin'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var role string
	err = s.pool.QueryRow(ctx, `SELECT role FROM admin_members WHERE id = $1`, id).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMemberNotFound
	}
	if err != nil {
		return err
	}
	return ErrMemberProtected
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
	return scanAdminMember(s.pool.QueryRow(ctx, `
		SELECT m.id, m.email, coalesce(m.pin_hash,''), m.role, coalesce(m.invited_by,''), m.created_at, coalesce(m.setup_token_hash,''), m.setup_token_expires_at
		FROM admin_sessions s JOIN admin_members m ON m.id = s.member_id
		WHERE s.token_hash = $1 AND s.expires_at > NOW()`, tokenHash))
}

func (s *AdminStore) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// SweepSessions drops expired rows; cheap enough to run on login.
func (s *AdminStore) SweepSessions(ctx context.Context) {
	_, _ = s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE expires_at <= NOW()`)
}
