package queue

import (
	"context"
	"encoding/json"
	"fmt"

	bolt "go.etcd.io/bbolt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
)

func testBackend(t *testing.T, b Backend) {
	t.Cleanup(func() { _ = b.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	j1 := domain.Review{JobKey: "1", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "a"}
	j2 := domain.Review{JobKey: "2", Owner: "o", Repo: "r", PRNumber: 2, HeadSHA: "b"}

	if !b.Put(ctx, j1) {
		t.Fatal("Put j1 failed")
	}
	if !b.Put(ctx, j2) {
		t.Fatal("Put j2 failed")
	}

	got1, ok := b.Next(ctx)
	if !ok {
		t.Fatal("Next failed")
	}
	if got1.JobKey != j1.JobKey {
		t.Fatalf("expected job %s, got %s", j1.JobKey, got1.JobKey)
	}

	got2, ok := b.Next(ctx)
	if !ok {
		t.Fatal("Next failed")
	}
	if got2.JobKey != j2.JobKey {
		t.Fatalf("expected job %s, got %s", j2.JobKey, got2.JobKey)
	}
	b.MarkDone(ctx, got1)
	b.MarkDone(ctx, got2)
}

func TestMemoryBackend(t *testing.T) {
	b := NewMemoryBackend(2)
	testBackend(t, b)
}

func TestBoltDBBackend(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenBoltDB(filepath.Join(dir, "queue.db"), 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	testBackend(t, b)

	// Re-open and verify persistence / recovery.
	_ = b.Close()
	b, err = OpenBoltDB(filepath.Join(dir, "queue.db"), 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Put a new job after reopen.
	j3 := domain.Review{JobKey: "3", Owner: "o", Repo: "r", PRNumber: 3, HeadSHA: "c"}
	if !b.Put(ctx, j3) {
		t.Fatal("Put j3 failed")
	}
	got, ok := b.Next(ctx)
	if !ok || got.JobKey != j3.JobKey {
		t.Fatalf("expected j3 after reopen, got %+v %v", got, ok)
	}
}

// A job claimed but never MarkDone'd (the process died mid-review) must be
// requeued when the file reopens — Bolt is single-process, so a leftover
// in-flight row always belongs to a dead run.
func TestBoltDBBackendInflightRequeue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	ctx := context.Background()

	j1 := domain.Review{JobKey: "o/r/1/a", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "a"}
	if !b.Put(ctx, j1) {
		t.Fatal("Put failed")
	}
	if _, ok := b.Next(ctx); !ok {
		t.Fatal("Next failed")
	}
	// Simulate the crash: close without MarkDone.
	if err := b.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()

	got, ok := b2.Next(ctx)
	if !ok || got.JobKey != j1.JobKey {
		t.Fatalf("in-flight job was not requeued: ok=%v job=%+v", ok, got)
	}

	// MarkDone removes the row for good — a third open must be empty.
	b2.MarkDone(ctx, got)
	if err := b2.Close(); err != nil {
		t.Fatalf("close2: %v", err)
	}
	b3, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	defer b3.Close()
	if b3.Len() != 0 {
		t.Fatalf("Len = %d, want 0 after MarkDone", b3.Len())
	}
	ctx2, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, ok := b3.Next(ctx2); ok {
		t.Fatal("queue should be empty after MarkDone")
	}
}

func TestBoltDBBackendMaxSize(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenBoltDB(filepath.Join(dir, "queue.db"), 1)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	if !b.Put(ctx, domain.Review{JobKey: "1"}) {
		t.Fatal("Put 1 failed")
	}
	if b.Put(ctx, domain.Review{JobKey: "2"}) {
		t.Fatal("Put 2 should have failed (queue full)")
	}
}

func TestBoltDBBackendCancel(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenBoltDB(filepath.Join(dir, "queue.db"), 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok := b.Next(ctx)
	if ok {
		t.Fatal("Next should return false on cancelled context")
	}
}

func TestQueueWithFileBackend(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenBoltDB(filepath.Join(dir, "queue.db"), 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	var processed []string
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		processed = append(processed, j.JobKey)
		return 1, nil
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.Start(ctx); close(done) }()

	q.Submit(ctx, domain.Review{JobKey: "a"})
	q.Submit(ctx, domain.Review{JobKey: "b"})

	// Give workers time to process, then shut down: cancel + Start's worker
	// drain makes the processed slice safe to read.
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done

	if len(processed) != 2 {
		t.Fatalf("expected 2 processed, got %d: %v", len(processed), processed)
	}
}

func TestMain(m *testing.M) {
	// Clean up any leftover test files in the temp dir.
	os.Exit(m.Run())
}

// The fast-worker race: Put lands before tracker.Enqueued, so a fast worker
// can complete the job before Enqueued runs. The late Enqueued must not
// regress the record back to queued.
func TestEnqueuedDoesNotRegressTerminalRecord(t *testing.T) {
	t.Parallel()
	m := NewMemoryJobTracker(10)
	j := domain.Review{JobKey: "o/r/1/a", Owner: "o", Repo: "r", PRNumber: 1,
		DeliveryID: "d1", EnqueuedAt: time.Now()}

	// Fast worker writes first (simulating the race interleaving).
	m.Started(context.Background(), j)
	m.Completed(context.Background(), j, 1)
	// The late Submit-side Enqueued must be a no-op.
	m.Enqueued(context.Background(), j)

	rec, ok := m.Get(context.Background(), j.JobKey)
	if !ok {
		t.Fatal("record missing")
	}
	if rec.Status != JobStatusCompleted {
		t.Fatalf("Enqueued regressed terminal record to %q", rec.Status)
	}
}

// A genuine re-enqueue — manual retry — carries a refreshed EnqueuedAt and
// must reset the terminal record even for the same delivery id.
func TestEnqueuedAllowsRetryWithNewerTimestamp(t *testing.T) {
	t.Parallel()
	m := NewMemoryJobTracker(10)
	j := domain.Review{JobKey: "o/r/1/a", Owner: "o", Repo: "r", PRNumber: 1,
		DeliveryID: "d1", EnqueuedAt: time.Now().Add(-time.Hour)}
	m.Enqueued(context.Background(), j)
	m.Started(context.Background(), j)
	m.Failed(context.Background(), j, 1, context.DeadlineExceeded)

	// RetryJob refreshes EnqueuedAt before resubmitting.
	j.EnqueuedAt = time.Now()
	m.Enqueued(context.Background(), j)
	rec, _ := m.Get(context.Background(), j.JobKey)
	if rec.Status != JobStatusQueued {
		t.Fatalf("retry did not reset record: %q", rec.Status)
	}
}

// Multiple workers must drain multiple concurrently-queued jobs without
// serializing behind sleeping workers — the capacity-1 wake channel used to
// drop signals once a claim consumed them.
func TestBoltMultiWorkerWakeup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	defer func() { _ = b.Close() }()

	const jobs = 4
	done := make(chan string, jobs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Two workers consume directly from the backend.
	for w := 0; w < 2; w++ {
		go func() {
			for {
				j, ok := b.Next(ctx)
				if !ok {
					return
				}
				done <- j.JobKey
				b.MarkDone(ctx, j)
			}
		}()
	}

	for i := 0; i < jobs; i++ {
		if !b.Put(ctx, domain.Review{JobKey: fmt.Sprintf("o/r/1/%c", 'a'+i), Owner: "o", Repo: "r", PRNumber: 1}) {
			t.Fatal("put failed")
		}
	}

	got := make(map[string]bool)
	timeout := time.After(5 * time.Second)
	for len(got) < jobs {
		select {
		case k := <-done:
			got[k] = true
		case <-timeout:
			t.Fatalf("only %d/%d jobs drained — workers slept behind a non-empty queue", len(got), jobs)
		}
	}
}

// A corrupt row must be skipped, not spin head-of-queue forever.
func TestBoltPoisonRowSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	defer func() { _ = b.Close() }()

	// Inject a corrupt row directly at the head.
	if err := b.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(jobsBucket)).Put([]byte("00000000000000000000"), []byte("{not json"))
	}); err != nil {
		t.Fatal(err)
	}
	good := domain.Review{JobKey: "o/r/1/ok", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "ok"}
	if !b.Put(context.Background(), good) {
		t.Fatal("put failed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, ok := b.Next(ctx)
	if !ok {
		t.Fatal("worker never got past the poison row")
	}
	if j.JobKey != good.JobKey {
		t.Fatalf("got %q, want the valid job behind the poison row", j.JobKey)
	}
	// The poison row is gone — a second Next must not trip over it again.
	if b.Len() != 0 {
		t.Fatalf("queue len = %d, poison row or duplicate remains", b.Len())
	}
}

// Regression for the in-cursor delete bug: Cursor.Delete doesn't decrement
// the cursor index, so the next Next() used to skip the row right after the
// poison one — stranding it or running jobs out of FIFO order. Reopening
// the database means notEmpty carries no pre-buffered signal, so a stalled
// first row would deadlock the claim.
func TestBoltPoisonRowPreservesOrderAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	ctx := context.Background()

	good1 := domain.Review{JobKey: "o/r/1/first", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "one"}
	good2 := domain.Review{JobKey: "o/r/1/second", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "two"}
	// Write [poison, good1, good2] directly at keys 0/1/2 — Put starts its
	// counter at 0, so injecting through Put would collide with the poison key.
	g1, _ := json.Marshal(good1)
	g2, _ := json.Marshal(good2)
	if err := b.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket([]byte(jobsBucket))
		for _, row := range []struct{ k, v []byte }{
			{[]byte("00000000000000000000"), []byte("{corrupt")},
			{[]byte("00000000000000000001"), g1},
			{[]byte("00000000000000000002"), g2},
		} {
			if err := bkt.Put(row.k, row.v); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: nothing has signalled notEmpty on this instance.
	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()

	nctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	j1, ok := b2.Next(nctx)
	if !ok {
		t.Fatal("first claim stalled — row after poison was skipped")
	}
	if j1.JobKey != good1.JobKey {
		t.Fatalf("first claim = %q, want %q (FIFO order broken)", j1.JobKey, good1.JobKey)
	}
	j2, ok := b2.Next(nctx)
	if !ok {
		t.Fatal("second claim stalled")
	}
	if j2.JobKey != good2.JobKey {
		t.Fatalf("second claim = %q, want %q", j2.JobKey, good2.JobKey)
	}
	if b2.Len() != 0 {
		t.Fatalf("queue len = %d after both claims", b2.Len())
	}
}
