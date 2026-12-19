package usecase

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
)

var (
	ErrUnknownMember   = errors.New("unknown email or wrong pin")
	ErrPINSetupNeeded  = errors.New("pin setup required")
	ErrPINAlreadySet   = errors.New("pin already set")
	ErrLoginLocked     = errors.New("too many failed attempts, try again later")
	ErrInvalidPIN      = errors.New("pin must be exactly 6 digits")
	errCloneInProgress = errors.New("clone already in progress")
)

var pinShape = regexp.MustCompile(`^[0-9]{6}$`)

const (
	sessionTTL   = 7 * 24 * time.Hour
	pbkdf2Rounds = 210_000 // OWASP recommendation for PBKDF2-SHA256
	maxFailures  = 5
	lockoutWindow = 15 * time.Minute
)

func hashPIN(pin, saltHex string) string {
	salt, _ := hex.DecodeString(saltHex)
	key, _ := pbkdf2.Key(sha256.New, pin, salt, pbkdf2Rounds, 32)
	return hex.EncodeToString(key)
}

// loginThrottle bounds PIN guessing per email in memory — the PIN space is
// small by design, so online guessing is the real attack.
type loginThrottle struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func (t *loginThrottle) locked(email string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := time.Now().Add(-lockoutWindow)
	kept := t.failures[email][:0]
	for _, at := range t.failures[email] {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	t.failures[email] = kept
	return len(kept) >= maxFailures
}

func (t *loginThrottle) fail(email string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failures[email] = append(t.failures[email], time.Now())
}

func (t *loginThrottle) reset(email string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, email)
}

// AdminUsecase backs the web console: member auth, invites, project
// registration, and read models for jobs/activity.
type AdminUsecase struct {
	cfg       *config.Config
	store     *repository.AdminStore
	throttle  *loginThrottle
	registrar *ProjectRegistrar
}

// NewAdminUsecase creates the console usecase.
func NewAdminUsecase(cfg *config.Config, store *repository.AdminStore, registrar *ProjectRegistrar) *AdminUsecase {
	return &AdminUsecase{cfg: cfg, store: store, throttle: &loginThrottle{failures: map[string][]time.Time{}}, registrar: registrar}
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newSalt() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// storePINHash combines salt+hash in one column value: salt$hash.
func storePINHash(pin string) string {
	salt := newSalt()
	return salt + "$" + hashPIN(pin, salt)
}

func verifyPIN(pin, stored string) bool {
	parts := splitOnce(stored, '$')
	if parts[1] == "" {
		return false
	}
	got := hashPIN(pin, parts[0])
	return subtle.ConstantTimeCompare([]byte(got), []byte(parts[1])) == 1
}

func splitOnce(s string, sep byte) [2]string {
	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			return [2]string{s[:i], s[i+1:]}
		}
	}
	return [2]string{s, ""}
}

// Login verifies email+PIN and opens a session. Members who never set a PIN
// get ErrPINSetupNeeded so the console can switch to the setup flow.
func (u *AdminUsecase) Login(ctx context.Context, email, pin string) (string, repository.AdminMember, error) {
	var zero repository.AdminMember
	if u.throttle.locked(email) {
		return "", zero, ErrLoginLocked
	}
	m, err := u.store.MemberByEmail(ctx, email)
	if err != nil {
		u.throttle.fail(email)
		return "", zero, ErrUnknownMember
	}
	if m.PinHash == "" {
		return "", zero, ErrPINSetupNeeded
	}
	if !verifyPIN(pin, m.PinHash) {
		u.throttle.fail(email)
		return "", zero, ErrUnknownMember
	}
	u.throttle.reset(email)
	return u.openSession(ctx, m)
}

// SetupPIN completes first-login setup: the member row must already exist
// (master from env, or invited) and have no PIN yet — the window closes
// permanently once set.
func (u *AdminUsecase) SetupPIN(ctx context.Context, email, pin string) (string, repository.AdminMember, error) {
	var zero repository.AdminMember
	if !pinShape.MatchString(pin) {
		return "", zero, ErrInvalidPIN
	}
	m, err := u.store.MemberByEmail(ctx, email)
	if err != nil {
		return "", zero, ErrUnknownMember
	}
	if m.PinHash != "" {
		return "", zero, ErrPINAlreadySet
	}
	ok, err := u.store.SetPin(ctx, m.ID, storePINHash(pin))
	if err != nil {
		return "", zero, err
	}
	if !ok {
		return "", zero, ErrPINAlreadySet
	}
	u.throttle.reset(email)
	return u.openSession(ctx, m)
}

func (u *AdminUsecase) openSession(ctx context.Context, m repository.AdminMember) (string, repository.AdminMember, error) {
	token, err := randomToken()
	if err != nil {
		return "", m, err
	}
	if err := u.store.CreateSession(ctx, tokenHash(token), m.ID, sessionTTL); err != nil {
		return "", m, err
	}
	u.store.SweepSessions(ctx)
	return token, m, nil
}

// Authenticate resolves a bearer token to its member.
func (u *AdminUsecase) Authenticate(ctx context.Context, token string) (repository.AdminMember, error) {
	if token == "" {
		return repository.AdminMember{}, ErrUnknownMember
	}
	return u.store.SessionMember(ctx, tokenHash(token))
}

// Logout revokes the session.
func (u *AdminUsecase) Logout(ctx context.Context, token string) error {
	return u.store.DeleteSession(ctx, tokenHash(token))
}

// Members lists all console accounts.
func (u *AdminUsecase) Members(ctx context.Context) ([]repository.AdminMember, error) {
	return u.store.ListMembers(ctx)
}

var emailShape = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// Invite creates a member row with no PIN — the invitee sets it on first
// login, exactly like the master admin bootstrap.
func (u *AdminUsecase) Invite(ctx context.Context, email, invitedBy string) (repository.AdminMember, error) {
	if !emailShape.MatchString(email) {
		return repository.AdminMember{}, fmt.Errorf("invalid email")
	}
	return u.store.CreateMember(ctx, email, invitedBy)
}

// RemoveMember deletes a non-admin member.
func (u *AdminUsecase) RemoveMember(ctx context.Context, id int64) error {
	return u.store.DeleteMember(ctx, id)
}

