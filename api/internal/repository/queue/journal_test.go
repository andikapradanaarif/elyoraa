package queue

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
)

func checkJournal(t *testing.T, j *Journal) {
	t.Helper()
	ctx := t.Context()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, won, err := j.Reserve(ctx, "id", "")
			if err != nil {
				t.Error(err)
			}
			if won {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claim winners %d", wins.Load())
	}
	if err := j.Confirm(ctx, "id", "url"); err != nil {
		t.Fatal(err)
	}
	if err := j.Confirm(ctx, "id", "wrong"); err == nil {
		t.Fatal("overwritten confirmation")
	}
	for _, v := range []ReviewAttempt{{Repo: "o/r", Number: 1, Head: "same", Outcome: "timeout"}, {Repo: "o/r", Number: 1, Head: "same", Outcome: "approved", RecoveryAttempts: 2, RecoverySuccesses: 1, RecoveryModelCalls: 2, RecoveryInputTokens: 30, RecoveryOutputTokens: 12, RecoveryCachedTokens: 4, RecoveryUsageReports: 2, RecoveryToolCalls: 5, CheckpointConflicts: 1, CheckpointResolved: 2, RecoveryEvents: []RecoveryEvent{{Kind: "checkpoint", Result: "failed", Detail: "checkpoint_unresolved", ElapsedMS: 10}, {Kind: "checkpoint", Result: "success", ElapsedMS: 20}}}, {Repo: "o/r", Number: 2}, {Repo: "other/r", Number: 1}} {
		if err := j.Record(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	checkReplay(t, j)
}
func checkReplay(t *testing.T, j *Journal) {
	t.Helper()
	value, won, err := j.Reserve(t.Context(), "id", "")
	if won || err != nil || value != "url" {
		t.Fatalf("replay %s %v %v", value, won, err)
	}
	rows, err := j.Recent(t.Context(), "o/r", 1, 10)
	if err != nil || len(rows) != 2 || rows[0].Outcome != "approved" || rows[1].Outcome != "timeout" {
		t.Fatalf("rows %+v %v", rows, err)
	}
	if rows[0].RecoveryAttempts != 2 || rows[0].RecoverySuccesses != 1 || rows[0].RecoveryModelCalls != 2 || rows[0].RecoveryInputTokens != 30 || rows[0].RecoveryOutputTokens != 12 || rows[0].RecoveryCachedTokens != 4 || rows[0].RecoveryUsageReports != 2 || rows[0].RecoveryToolCalls != 5 || rows[0].CheckpointConflicts != 1 || rows[0].CheckpointResolved != 2 || len(rows[0].RecoveryEvents) != 2 || rows[0].RecoveryEvents[1].Result != "success" {
		t.Fatalf("recovery telemetry did not round-trip: %+v", rows[0])
	}
}

func checkPendingCAS(t *testing.T, j *Journal) {
	t.Helper()
	ctx := t.Context()
	if _, won, err := j.Reserve(ctx, "pending-op", "pending:first:9999999999"); err != nil || !won {
		t.Fatalf("reserve pending: won=%v err=%v", won, err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			won, err := j.CompareAndSwapPending(ctx, "pending-op", "pending:first:9999999999", "pending:second:9999999999")
			if err != nil {
				t.Error(err)
			}
			if won {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("CAS winners %d", wins.Load())
	}
	if err := j.Confirm(ctx, "pending-op", "https://example.com/issue/1"); err != nil {
		t.Fatal(err)
	}
	if err := j.Confirm(ctx, "pending-op", "https://example.com/issue/2"); err == nil {
		t.Fatal("conflicting confirmation accepted")
	}
}

func TestJournalPendingCAS(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkPendingCAS(t, NewJournal(nil)) })
	t.Run("bolt", func(t *testing.T) {
		b, err := OpenBoltDB(filepath.Join(t.TempDir(), "queue.db"), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = b.Close() }()
		checkPendingCAS(t, NewJournal(b))
	})
	t.Run("postgres", func(t *testing.T) {
		pool := testPool(t)
		if _, err := pool.Exec(t.Context(), "TRUNCATE issue_operations"); err != nil {
			t.Fatal(err)
		}
		checkPendingCAS(t, &Journal{pool: pool})
	})
}

func TestJournal(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkJournal(t, NewJournal(nil)) })
	t.Run("bolt", func(t *testing.T) {
		name := filepath.Join(t.TempDir(), "queue.db")
		b, err := OpenBoltDB(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		checkJournal(t, NewJournal(b))
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		b, err = OpenBoltDB(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		checkReplay(t, NewJournal(b))
	})
	t.Run("postgres", func(t *testing.T) {
		pool := testPool(t)
		if _, err := pool.Exec(t.Context(), "TRUNCATE review_attempts,issue_operations"); err != nil {
			t.Fatal(err)
		}
		checkJournal(t, &Journal{pool: pool})
		checkReplay(t, &Journal{pool: pool})
	})
}

func TestBoltDoneOnlyRemovesItsOwnDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	db, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := domain.Review{JobKey: "same", DeliveryID: "a"}
	b := a
	b.DeliveryID = "b"
	for _, j := range []domain.Review{a, b} {
		if !db.Put(ctx, j) {
			t.Fatal("put failed")
		}
		if _, ok := db.Next(ctx); !ok {
			t.Fatal("claim failed")
		}
	}
	db.MarkDone(ctx, a)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenBoltDB(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if j, ok := db.Next(ctx); !ok || j.DeliveryID != "b" {
		t.Fatalf("recovered %v %v", j, ok)
	}
}

func TestSharedMentionLimit(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, "TRUNCATE mention_hits"); err != nil {
		t.Fatal(err)
	}
	a, b := NewPostgresBackend(pool, "a", time.Minute), NewPostgresBackend(pool, "b", time.Minute)
	defer a.Close()
	defer b.Close()
	var wg sync.WaitGroup
	var wins atomic.Int32
	for i := range 12 {
		worker := []*PostgresBackend{a, b}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := worker.AllowMention(ctx, "user@repo", 3, time.Hour)
			if err != nil {
				t.Error(err)
			} else if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 3 {
		t.Fatalf("accepted %d mentions", wins.Load())
	}
	if _, err := pool.Exec(ctx, "UPDATE mention_hits SET hit_at=now()-interval '2 hours'"); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.AllowMention(ctx, "user@repo", 3, time.Hour); err != nil || !ok {
		t.Fatalf("expired: %v %v", ok, err)
	}
}

func TestProposalAndInteractiveLanes(t *testing.T) {
	for _, kind := range []string{"memory", "file", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var b Backend
			switch kind {
			case "memory":
				b = NewMemoryBackend(5)
			case "file":
				db, err := OpenBoltDB(filepath.Join(t.TempDir(), "q"), 10)
				if err != nil {
					t.Fatal(err)
				}
				b = db
			case "postgres":
				pool := testPool(t)
				if _, err := pool.Exec(ctx, "TRUNCATE split_proposals"); err != nil {
					t.Fatal(err)
				}
				b = NewPostgresBackend(pool, "lane", time.Minute)
			}
			defer b.Close()
			q := NewWithBackend(1, nil, nil, b)
			q.SetRespondWorkers(1)
			if !q.Submit(ctx, domain.Review{JobKey: "o/r/1/head", Type: "review"}) || !q.Submit(ctx, domain.Review{JobKey: "respond/o/r/1/3", Type: "respond"}) {
				t.Fatal("enqueue")
			}
			if j, ok := b.(laneBackend).nextRespond(ctx); !ok || !j.IsRespond() {
				t.Fatal("interactive worker claimed review")
			}
			if j, ok := b.Next(ctx); !ok || !j.IsReview() {
				t.Fatal("review worker blocked")
			}
			p := Proposal{ID: "v1", Status: "open", Head: "head", Base: "base", Issues: []domain.ProposedIssue{{Title: "visible"}}}
			store := q.Journal()
			if err := store.ReplaceProposal(ctx, "o/r#1", Proposal{}, p); err != nil {
				t.Fatal(err)
			}
			next := p
			next.Status = "accepted"
			if err := store.ReplaceProposal(ctx, "o/r#1", p, next); err != nil {
				t.Fatal(err)
			}
			if err := store.ReplaceProposal(ctx, "o/r#1", p, next); err != ErrProposalChanged {
				t.Fatal("stale update", err)
			}
			got, err := store.Proposal(ctx, "o/r#1")
			if err != nil || got.Status != "accepted" || got.Issues[0].Title != "visible" {
				t.Fatal(err)
			}
		})
	}
}

// A confirmed non-creation (4xx) must free the reserved operation key so a
// corrected retry is not deadlocked; the reservation alone must not confirm.
func TestJournalReleaseFreesRejectedReservation(t *testing.T) {
	for _, journal := range []*Journal{NewJournal(nil)} {
		ctx := t.Context()
		if _, won, err := journal.Reserve(ctx, "op", ""); err != nil || !won {
			t.Fatalf("initial reserve: won=%v err=%v", won, err)
		}
		if err := journal.Release(ctx, "op"); err != nil {
			t.Fatal(err)
		}
		if _, won, err := journal.Reserve(ctx, "op", ""); err != nil || !won {
			t.Fatalf("reserve after release: won=%v err=%v", won, err)
		}
		// Confirming after release+reserve still wins exactly once, and a
		// later release must never clear the confirmed URL.
		if err := journal.Confirm(ctx, "op", "url"); err != nil {
			t.Fatal(err)
		}
		if err := journal.Release(ctx, "op"); err != nil {
			t.Fatal(err)
		}
		value, won, err := journal.Reserve(ctx, "op", "")
		if err != nil || won || value != "url" {
			t.Fatalf("confirmed operation cleared by release: value=%q won=%v err=%v", value, won, err)
		}
	}
}
