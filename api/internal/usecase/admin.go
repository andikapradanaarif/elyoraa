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
	ErrUnknownMember           = errors.New("unknown email or wrong pin")
	ErrInvalidSetupCredentials = errors.New("invalid setup credentials")
	ErrLoginLocked             = errors.New("too many failed attempts, try again later")
	ErrInvalidPIN              = errors.New("pin must be exactly 6 digits")
	ErrInvalidRepository       = errors.New("invalid repository")
	ErrCloneInProgress         = errors.New("clone already in progress")
	ErrTooManyConcurrentClones = errors.New("too many concurrent clones")
)

var pinShape = regexp.MustCompile(`^[0-9]{6}$`)

const (
	sessionTTL         = 7 * 24 * time.Hour
	setupTokenTTL      = 24 * time.Hour
	pbkdf2Rounds       = 210_000 // OWASP recommendation for PBKDF2-SHA256
	maxEmailFailures   = 5
	maxIPFailures      = 30
	lockoutWindow      = 15 * time.Minute
	maxThrottleEntries = 4096
)

func hashPIN(pin, saltHex string) string {
	salt, _ := hex.DecodeString(saltHex)
	key, _ := pbkdf2.Key(sha256.New, pin, salt, pbkdf2Rounds, 32)
	return hex.EncodeToString(key)
}

// loginThrottle bounds credential guessing per email and per client IP in
// memory — the PIN space is small by design, so online guessing is the real
// attack. Keys are normalized, expired empty entries are dropped, and the map
// is capped so random email sprays cannot grow memory without bound.
type loginThrottle struct {
	mu         sync.Mutex
	failures   map[string][]time.Time
	maxEntries int
	now        func() time.Time
}

func newLoginThrottle() *loginThrottle {
	return &loginThrottle{failures: map[string][]time.Time{}, maxEntries: maxThrottleEntries, now: time.Now}
}

func normalizeThrottleKey(key string) string {
	return repository.NormalizeAdminEmail(key)
}

func throttleEmailKey(email string) string {
	email = normalizeThrottleKey(email)
	if email == "" {
		return ""
	}
	return "email:" + email
}

func throttleIPKey(ip string) string {
	ip = normalizeThrottleKey(ip)
	if ip == "" {
		return ""
	}
	return "ip:" + ip
}

func (t *loginThrottle) pruneLocked(key string, cutoff time.Time) []time.Time {
	kept := t.failures[key][:0]
	for _, at := range t.failures[key] {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		delete(t.failures, key)
		return nil
	}
	t.failures[key] = kept
	return kept
}

func (t *loginThrottle) lockedKey(key string, limit int, now time.Time) bool {
	if key == "" {
		return false
	}
	cutoff := now.Add(-lockoutWindow)
	return len(t.pruneLocked(key, cutoff)) >= limit
}

func (t *loginThrottle) locked(email, ip string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	return t.lockedKey(throttleEmailKey(email), maxEmailFailures, now) ||
		t.lockedKey(throttleIPKey(ip), maxIPFailures, now)
}

func newestFailure(at []time.Time) time.Time {
	newest := time.Time{}
	for _, v := range at {
		if v.After(newest) {
			newest = v
		}
	}
	return newest
}

func (t *loginThrottle) evictOldestLocked() {
	oldestKey := ""
	oldest := time.Time{}
	for key, at := range t.failures {
		if len(at) == 0 {
			delete(t.failures, key)
			continue
		}
		newest := newestFailure(at)
		if oldestKey == "" || newest.Before(oldest) {
			oldestKey, oldest = key, newest
		}
	}
	if oldestKey != "" {
		delete(t.failures, oldestKey)
	}
}

func (t *loginThrottle) failKeyLocked(key string, now time.Time) {
	if key == "" {
		return
	}
	limit := t.maxEntries
	if limit <= 0 {
		limit = maxThrottleEntries
	}
	if _, exists := t.failures[key]; !exists {
		for len(t.failures) >= limit {
			before := len(t.failures)
			t.evictOldestLocked()
			if len(t.failures) == before {
				break
			}
		}
		if len(t.failures) >= limit {
			return
		}
	}
	t.pruneLocked(key, now.Add(-lockoutWindow))
	t.failures[key] = append(t.failures[key], now)
}

func (t *loginThrottle) fail(email, ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.failKeyLocked(throttleEmailKey(email), now)
	t.failKeyLocked(throttleIPKey(ip), now)
}

func (t *loginThrottle) reset(email string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, throttleEmailKey(email))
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
	return &AdminUsecase{cfg: cfg, store: store, throttle: newLoginThrottle(), registrar: registrar}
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

var dummyPINHash = storePINHash("000000")

// Login verifies email+PIN and opens a session. Unknown emails, unclaimed
// accounts, and wrong PINs all perform the same PBKDF2 work and return the
// same error so the endpoint does not enumerate account state.
func (u *AdminUsecase) Login(ctx context.Context, email, pin, ip string) (string, repository.AdminMember, error) {
	var zero repository.AdminMember
	email = repository.NormalizeAdminEmail(email)
	if u.throttle.locked(email, ip) {
		return "", zero, ErrLoginLocked
	}
	m, err := u.store.MemberByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, repository.ErrMemberNotFound) {
			verifyPIN(pin, dummyPINHash)
			u.throttle.fail(email, ip)
			return "", zero, ErrUnknownMember
		}
		return "", zero, err
	}
	if m.PinHash == "" {
		verifyPIN(pin, dummyPINHash)
		u.throttle.fail(email, ip)
		return "", zero, ErrUnknownMember
	}
	if !verifyPIN(pin, m.PinHash) {
		u.throttle.fail(email, ip)
		return "", zero, ErrUnknownMember
	}
	u.throttle.reset(email)
	return u.openSession(ctx, m)
}

func constantTimeTokenEqual(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	gotSum := sha256.Sum256([]byte(got))
	wantSum := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) == 1
}

type setupCredentialKind int

const (
	setupCredentialInvalid setupCredentialKind = iota
	setupCredentialInvite
	setupCredentialMasterBootstrap
)

func (u *AdminUsecase) setupCredential(m repository.AdminMember, setupToken string) setupCredentialKind {
	if setupToken == "" {
		return setupCredentialInvalid
	}
	masterEmail := ""
	if u.cfg != nil {
		masterEmail = repository.NormalizeAdminEmail(u.cfg.MasterAdminEmail)
	}
	if m.Role == "admin" && masterEmail != "" && m.Email == masterEmail {
		expected := ""
		if u.cfg != nil {
			expected = u.cfg.AdminBootstrapToken
			if expected == "" {
				expected = u.cfg.AdminToken
			}
		}
		if constantTimeTokenEqual(setupToken, expected) {
			return setupCredentialMasterBootstrap
		}
	}
	if m.SetupTokenHash == "" || m.SetupTokenExpiresAt == nil || !m.SetupTokenExpiresAt.After(time.Now()) {
		return setupCredentialInvalid
	}
	got := tokenHash(setupToken)
	if subtle.ConstantTimeCompare([]byte(got), []byte(m.SetupTokenHash)) == 1 {
		return setupCredentialInvite
	}
	return setupCredentialInvalid
}

// SetupPIN completes first-login setup with a one-time invite token — or the
// operator bootstrap token for the unclaimed master account. Unknown email,
// wrong/expired token, reuse, and an already-set PIN all return the same
// error so the endpoint does not enumerate account state.
func (u *AdminUsecase) SetupPIN(ctx context.Context, email, setupToken, pin, ip string) (string, repository.AdminMember, error) {
	var zero repository.AdminMember
	email = repository.NormalizeAdminEmail(email)
	if u.throttle.locked(email, ip) {
		return "", zero, ErrLoginLocked
	}
	if !pinShape.MatchString(pin) {
		return "", zero, ErrInvalidPIN
	}
	m, err := u.store.MemberByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, repository.ErrMemberNotFound) {
			u.throttle.fail(email, ip)
			return "", zero, ErrInvalidSetupCredentials
		}
		return "", zero, err
	}
	credential := u.setupCredential(m, setupToken)
	if m.PinHash != "" || credential == setupCredentialInvalid {
		u.throttle.fail(email, ip)
		return "", zero, ErrInvalidSetupCredentials
	}
	pinHash := storePINHash(pin)
	requireSetupToken := credential == setupCredentialInvite
	setupTokenHash := ""
	if requireSetupToken {
		setupTokenHash = tokenHash(setupToken)
	}
	ok, err := u.store.SetPin(ctx, m.ID, pinHash, setupTokenHash, requireSetupToken)
	if err != nil {
		return "", zero, err
	}
	if !ok {
		u.throttle.fail(email, ip)
		return "", zero, ErrInvalidSetupCredentials
	}
	u.throttle.reset(email)
	m.PinHash = pinHash
	m.SetupTokenHash = ""
	m.SetupTokenExpiresAt = nil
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

// Invite creates or re-invites an unclaimed member and returns the one-time
// setup token exactly once to the master admin. Re-inviting rotates the
// token; accounts that already set a PIN cannot be reset through this path.
func (u *AdminUsecase) Invite(ctx context.Context, email, invitedBy string) (repository.AdminMember, string, error) {
	email = repository.NormalizeAdminEmail(email)
	if !emailShape.MatchString(email) {
		return repository.AdminMember{}, "", fmt.Errorf("invalid email")
	}
	setupToken, err := randomToken()
	if err != nil {
		return repository.AdminMember{}, "", err
	}
	m, err := u.store.CreateMember(ctx, email, invitedBy, tokenHash(setupToken), setupTokenTTL)
	if err != nil {
		return repository.AdminMember{}, "", err
	}
	return m, setupToken, nil
}

// RemoveMember deletes a non-admin member.
func (u *AdminUsecase) RemoveMember(ctx context.Context, id int64) error {
	return u.store.DeleteMember(ctx, id)
}
