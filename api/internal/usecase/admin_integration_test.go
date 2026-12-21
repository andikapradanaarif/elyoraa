package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testAdminUsecase(t *testing.T, cfg *config.Config) (*AdminUsecase, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := migration.New(pool).Up(context.Background()); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewAdminUsecase(cfg, repository.NewAdminStore(pool), nil), pool
}

func uniqueAdminCaseEmail(prefix string) string {
	return fmt.Sprintf("%s-%d@example.com", prefix, time.Now().UnixNano())
}

func TestAdminInviteSetupPINLifecycle(t *testing.T) {
	uc, _ := testAdminUsecase(t, &config.Config{})
	ctx := context.Background()
	email := uniqueAdminCaseEmail("invite")

	m, setupToken, err := uc.Invite(ctx, " "+strings.ToUpper(email)+" ", "Owner@Example.com")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if m.Email != email {
		t.Fatalf("invite email = %q, want normalized %q", m.Email, email)
	}
	if len(setupToken) != 64 || m.PinHash != "" || m.SetupTokenHash == "" || m.SetupTokenExpiresAt == nil {
		t.Fatalf("invite did not create an unclaimed tokenized member: %+v token_len=%d", m, len(setupToken))
	}

	for _, badToken := range []string{"", "wrong-token"} {
		_, _, err := uc.SetupPIN(ctx, strings.ToUpper(email), badToken, "123456", "192.0.2.10")
		if !errors.Is(err, ErrInvalidSetupCredentials) {
			t.Fatalf("setup with token %q error = %v, want uniform invalid credentials", badToken, err)
		}
	}

	session, member, err := uc.SetupPIN(ctx, strings.ToUpper(email), setupToken, "123456", "192.0.2.10")
	if err != nil {
		t.Fatalf("valid setup: %v", err)
	}
	if session == "" || member.PinHash == "" || member.SetupTokenHash != "" || member.SetupTokenExpiresAt != nil {
		t.Fatalf("setup did not return a consumed pinned member: session=%q member=%+v", session, member)
	}

	if _, _, err := uc.SetupPIN(ctx, email, setupToken, "123456", "192.0.2.10"); !errors.Is(err, ErrInvalidSetupCredentials) {
		t.Fatalf("consumed token reuse error = %v, want uniform invalid credentials", err)
	}
	if _, _, err := uc.Invite(ctx, strings.ToUpper(email), "owner@example.com"); !errors.Is(err, repository.ErrMemberAlreadyActive) {
		t.Fatalf("re-invite after PIN setup error = %v, want ErrMemberAlreadyActive", err)
	}

	loginSession, loginMember, err := uc.Login(ctx, strings.ToUpper(email), "123456", "192.0.2.10")
	if err != nil {
		t.Fatalf("mixed-case login after setup: %v", err)
	}
	if loginSession == "" || loginMember.ID != member.ID {
		t.Fatal("mixed-case login did not resolve the same member")
	}
}

func TestAdminExpiredInviteTokenAndReinviteRotation(t *testing.T) {
	uc, pool := testAdminUsecase(t, &config.Config{})
	ctx := context.Background()
	email := uniqueAdminCaseEmail("expired")

	_, firstToken, err := uc.Invite(ctx, email, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE admin_members SET setup_token_expires_at = NOW() - interval '1 minute' WHERE lower(email) = lower($1)`, email); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uc.SetupPIN(ctx, email, firstToken, "123456", "192.0.2.11"); !errors.Is(err, ErrInvalidSetupCredentials) {
		t.Fatalf("expired token error = %v, want uniform invalid credentials", err)
	}

	_, secondToken, err := uc.Invite(ctx, strings.ToUpper(email), "owner@example.com")
	if err != nil {
		t.Fatalf("re-invite unclaimed member: %v", err)
	}
	if secondToken == firstToken {
		t.Fatal("re-invite did not rotate the setup token")
	}
	if _, _, err := uc.SetupPIN(ctx, email, firstToken, "123456", "192.0.2.11"); !errors.Is(err, ErrInvalidSetupCredentials) {
		t.Fatalf("rotated old token error = %v, want uniform invalid credentials", err)
	}
	_, member, err := uc.SetupPIN(ctx, email, secondToken, "123456", "192.0.2.11")
	if err != nil {
		t.Fatalf("rotated token setup: %v", err)
	}
	if member.PinHash == "" {
		t.Fatal("rotated token setup returned pin_set false")
	}
}

func TestAdminMasterBootstrapTokenFallbackAndLoginNormalization(t *testing.T) {
	master := uniqueAdminCaseEmail("master")
	uc, _ := testAdminUsecase(t, &config.Config{MasterAdminEmail: strings.ToUpper(master), AdminToken: "operator-bootstrap"})
	ctx := context.Background()
	if err := uc.store.EnsureMaster(ctx, strings.ToUpper(master)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := uc.SetupPIN(ctx, master, "wrong", "123456", "192.0.2.12"); !errors.Is(err, ErrInvalidSetupCredentials) {
		t.Fatalf("wrong bootstrap token error = %v, want uniform invalid credentials", err)
	}
	_, member, err := uc.SetupPIN(ctx, master, "operator-bootstrap", "123456", "192.0.2.12")
	if err != nil {
		t.Fatalf("master bootstrap setup: %v", err)
	}
	if member.PinHash == "" {
		t.Fatal("master setup returned pin_set false")
	}

	if _, _, err := uc.Login(ctx, strings.ToUpper(master), "000000", "192.0.2.12"); !errors.Is(err, ErrUnknownMember) {
		t.Fatalf("wrong pin error = %v, want ErrUnknownMember", err)
	}
	uc.throttle.mu.Lock()
	count := len(uc.throttle.failures[throttleEmailKey(master)])
	uc.throttle.mu.Unlock()
	if count != 1 {
		t.Fatalf("mixed-case login failure bucket count = %d, want 1", count)
	}
}

func TestAdminMixedCaseLoginAttemptsShareLockout(t *testing.T) {
	uc, _ := testAdminUsecase(t, &config.Config{})
	ctx := context.Background()
	email := uniqueAdminCaseEmail("lockout")
	_, setupToken, err := uc.Invite(ctx, email, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := uc.SetupPIN(ctx, email, setupToken, "123456", "192.0.2.30"); err != nil {
		t.Fatal(err)
	}

	variants := []string{email, strings.ToUpper(email), " " + email + " ", strings.ToUpper(email), email}
	for i, variant := range variants {
		_, _, err := uc.Login(ctx, variant, "000000", fmt.Sprintf("192.0.2.%d", 40+i))
		if !errors.Is(err, ErrUnknownMember) {
			t.Fatalf("wrong-pin attempt %d error = %v, want ErrUnknownMember", i+1, err)
		}
	}
	if _, _, err := uc.Login(ctx, strings.ToUpper(email), "123456", "192.0.2.99"); !errors.Is(err, ErrLoginLocked) {
		t.Fatalf("sixth mixed-case attempt error = %v, want ErrLoginLocked", err)
	}
}
