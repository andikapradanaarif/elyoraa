package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testAdminPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

func uniqueAdminEmail(prefix string) string {
	return fmt.Sprintf("%s-%d@example.com", prefix, time.Now().UnixNano())
}

func TestAdminStoreEmailNormalizationAndCaseInsensitiveUniqueness(t *testing.T) {
	pool := testAdminPool(t)
	store := NewAdminStore(pool)
	ctx := context.Background()
	base := uniqueAdminEmail("case")

	if err := store.EnsureMaster(ctx, "  "+strings.ToUpper(base)); err != nil {
		t.Fatalf("EnsureMaster: %v", err)
	}
	m, err := store.MemberByEmail(ctx, base)
	if err != nil {
		t.Fatalf("MemberByEmail: %v", err)
	}
	if m.Email != base {
		t.Fatalf("stored email = %q, want normalized %q", m.Email, base)
	}
	if m.Role != "admin" {
		t.Fatalf("master role = %q", m.Role)
	}

	for _, duplicate := range []string{base, strings.ToUpper(base), " " + base + " "} {
		_, err := pool.Exec(ctx, `INSERT INTO admin_members (email, role) VALUES ($1, 'member')`, duplicate)
		if err == nil {
			t.Fatalf("duplicate/non-normalized email %q was accepted", duplicate)
		}
	}
}

func TestAdminStoreDeleteMemberReportsProtectedAndMissingRows(t *testing.T) {
	pool := testAdminPool(t)
	store := NewAdminStore(pool)
	ctx := context.Background()
	adminEmail := uniqueAdminEmail("protected-admin")
	memberEmail := uniqueAdminEmail("delete-member")

	if err := store.EnsureMaster(ctx, adminEmail); err != nil {
		t.Fatal(err)
	}
	admin, err := store.MemberByEmail(ctx, adminEmail)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMember(ctx, admin.ID); !errors.Is(err, ErrMemberProtected) {
		t.Fatalf("delete admin error = %v, want ErrMemberProtected", err)
	}
	if err := store.DeleteMember(ctx, 987654321); !errors.Is(err, ErrMemberNotFound) {
		t.Fatalf("delete missing error = %v, want ErrMemberNotFound", err)
	}

	member, err := store.CreateMember(ctx, memberEmail, adminEmail, "setup-hash", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMember(ctx, member.ID); err != nil {
		t.Fatalf("delete ordinary member: %v", err)
	}
	if err := store.DeleteMember(ctx, member.ID); !errors.Is(err, ErrMemberNotFound) {
		t.Fatalf("second delete error = %v, want ErrMemberNotFound", err)
	}
}
