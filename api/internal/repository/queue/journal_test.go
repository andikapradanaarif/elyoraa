package queue

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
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
	for _, v := range []ReviewAttempt{{Repo: "o/r", Number: 1, Head: "same", Outcome: "timeout"}, {Repo: "o/r", Number: 1, Head: "same", Outcome: "approved"}, {Repo: "o/r", Number: 2}, {Repo: "other/r", Number: 1}} {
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
