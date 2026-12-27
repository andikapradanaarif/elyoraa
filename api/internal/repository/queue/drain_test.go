package queue

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
)

func TestMemoryBackendNextAfterClose(t *testing.T) {
	b := NewMemoryBackend(4)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// A closed backend must report exhaustion, not spin zero-value jobs.
	if _, ok := b.Next(context.Background()); ok {
		t.Fatal("Next on closed backend should return false")
	}
	// Double close must not panic.
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Put on a closed backend must be rejected, not panic on the channel.
	if b.Put(context.Background(), domain.Review{JobKey: "x"}) {
		t.Fatal("Put on closed backend should return false")
	}
}

func TestQueueStopDrainsInflight(t *testing.T) {
	var started, finished atomic.Bool
	release := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		started.Store(true)
		select {
		case <-release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		finished.Store(true)
		return 1, nil
	}), nil, NewMemoryBackend(8))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Start(ctx)

	if !q.Submit(ctx, domain.Review{JobKey: "a"}) {
		t.Fatal("submit before Stop should succeed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !started.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !started.Load() {
		t.Fatal("worker never picked the job")
	}

	// Submissions during drain are rejected.
	stopDone := make(chan struct{})
	go func() { q.Stop(context.Background()); close(stopDone) }()
	for i := 0; i < 20; i++ {
		time.Sleep(5 * time.Millisecond)
		if !q.Submit(ctx, domain.Review{JobKey: "b"}) {
			break
		}
		if i == 19 {
			t.Fatal("Submit during drain should be rejected")
		}
	}

	// Stop must wait for the in-flight job to finish.
	select {
	case <-stopDone:
		t.Fatal("Stop returned while a job was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after in-flight job finished")
	}
	if !finished.Load() {
		t.Fatal("in-flight job was not allowed to finish")
	}
}

// The Bolt tracker shares the backend's db handle — Stop must keep it open
// until workers finish, so an in-flight job's outcome still records.
func TestBoltStopPersistsInflightOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	release := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		<-release
		return 1, nil
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Start(ctx)

	job := domain.Review{JobKey: "o/r/1/abc", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}
	if !q.Submit(ctx, job) {
		t.Fatal("submit failed")
	}

	stopDone := make(chan struct{})
	go func() { q.Stop(context.Background()); close(stopDone) }()
	// Let the worker pick the job, then finish it mid-drain.
	time.Sleep(150 * time.Millisecond)
	close(release)
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not drain")
	}

	// Reopen the file — the in-flight completion must have been persisted.
	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	rec, ok := NewJobTracker(b2).Get(ctx, "o/r/1/abc")
	if !ok {
		t.Fatal("job record missing after reopen")
	}
	if rec.Status != JobStatusCompleted {
		t.Fatalf("status = %q, want completed", rec.Status)
	}
}

// Queued-but-unstarted jobs must stay in the Bolt file for the next boot.
func TestBoltStopLeavesQueuedJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}
	// No workers running — the job sits in the file.
	q := NewWithBackend(1, nil, nil, b)
	if !q.Submit(context.Background(), domain.Review{JobKey: "o/r/2/def"}) {
		t.Fatal("submit failed")
	}
	q.Stop(context.Background())

	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	j, ok := b2.Next(context.Background())
	if !ok || j.JobKey != "o/r/2/def" {
		t.Fatalf("queued job not persisted across stop: ok=%v job=%+v", ok, j)
	}
}

// After a drain timeout with a worker still running, Stop must NOT close the
// Bolt backend — the worker's terminal writes still need it. Start owns the
// final close once the root context cancellation unwinds the pool.
func TestBoltDrainTimeoutKeepsBackendOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	jobStarted := make(chan struct{})
	release := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		close(jobStarted)
		select {
		case <-release:
			return 1, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startDone := make(chan struct{})
	go func() { q.Start(ctx); close(startDone) }()

	if !q.Submit(ctx, domain.Review{JobKey: "o/r/1/abc", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}) {
		t.Fatal("submit failed")
	}
	<-jobStarted

	// Drain with a short timeout — the job is still blocked.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	q.Stop(drainCtx)
	drainCancel()

	// The backend must still be open: the worker hasn't finished.
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		t.Fatal("backend closed while a worker was still running")
	}

	// Cancelling the root context unwinds the worker; Start closes the
	// backend only after the pool exits.
	cancel()
	close(release)
	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not finish after cancellation")
	}
	b.mu.Lock()
	closed = b.closed
	b.mu.Unlock()
	if !closed {
		t.Fatal("backend not closed after workers exited")
	}
}

// Terminal outcome writes use a cancellation-proof bounded context: a job
// ending BECAUSE shutdown cancelled it must still record its outcome.
func TestTerminalWriteSurvivesRootCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	jobStarted := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		close(jobStarted)
		<-ctx.Done() // killed by shutdown
		return 0, ctx.Err()
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan struct{})
	go func() { q.Start(ctx); close(startDone) }()

	if !q.Submit(ctx, domain.Review{JobKey: "o/r/1/abc", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}) {
		t.Fatal("submit failed")
	}
	<-jobStarted

	// Kill the root context mid-job: Process returns its cancellation error,
	// and the terminal tracker write must land even though ctx is dead.
	cancel()
	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not finish")
	}

	// Reopen the file — the outcome must have been persisted.
	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	rec, ok := NewJobTracker(b2).Get(context.Background(), "o/r/1/abc")
	if !ok {
		t.Fatal("job record missing after reopen — terminal write was lost")
	}
	if rec.Status == JobStatusProcessing || rec.Status == JobStatusQueued {
		t.Fatalf("terminal status not recorded: %q", rec.Status)
	}
}

// Regression: the terminal-write budget must start at write time, not when
// the job starts — a job outliving the budget used to lose its outcome
// record and its MarkDone, so Postgres re-queued it after lease expiry.
func TestTerminalWritesSurviveJobOutlivingBudget(t *testing.T) {
	old := terminalWriteTimeout
	terminalWriteTimeout = 50 * time.Millisecond
	defer func() { terminalWriteTimeout = old }()

	dbPath := filepath.Join(t.TempDir(), "q.db")
	backend, err := OpenBoltDB(dbPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		time.Sleep(150 * time.Millisecond) // outlives the write budget
		return 1, nil
	}), nil, backend)
	tr := q.Tracker()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.Start(ctx); close(done) }()

	j := domain.Review{
		JobKey: "o/r/1/longjob",
		Owner:  "o", Repo: "r", PRNumber: 1,
		Type:       "review",
		HeadSHA:    "abc",
		EnqueuedAt: time.Now(),
	}
	if !q.Submit(ctx, j) {
		t.Fatal("submit failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := tr.Get(ctx, j.JobKey); ok && rec.Status == JobStatusCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec, ok := tr.Get(ctx, j.JobKey)
	if !ok || rec.Status != JobStatusCompleted {
		t.Fatalf("terminal write lost for job outliving the budget: %+v", rec)
	}
	cancel()
	<-done
}

// A job cancelled for its own reason during an otherwise graceful drain (for
// example supersession or a policy skip) is not an interrupted shutdown claim.
// The root worker context is still live, so MarkDone must remove the durable
// row instead of resurrecting that cancelled job on the next boot.
func TestDrainDoesNotPreserveIndependentCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	jobStarted := make(chan struct{})
	release := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		close(jobStarted)
		<-release
		return 0, ErrJobCancelled
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Start(ctx)
	job := domain.Review{JobKey: "o/r/1/independent-cancel", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}
	if !q.Submit(ctx, job) {
		t.Fatal("submit failed")
	}
	<-jobStarted

	stopDone := make(chan struct{})
	go func() { q.Stop(context.Background()); close(stopDone) }()
	deadline := time.Now().Add(2 * time.Second)
	for !q.stopping.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !q.stopping.Load() {
		t.Fatal("Stop did not enter draining state")
	}
	close(release)
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not drain independent cancellation")
	}

	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	claimCtx, claimCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	got, ok := b2.Next(claimCtx)
	claimCancel()
	if ok {
		t.Fatalf("independently cancelled job resurrected after drain: %+v", got)
	}
}

// A drain timeout must not delete the durable queue row for a worker that
// shutdown then cancels. Leaving it in inflight lets the next OpenBoltDB move
// it back to jobs instead of stranding the visible in-progress comment.
func TestBoltDrainTimeoutPreservesCancelledClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	jobStarted := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		close(jobStarted)
		<-ctx.Done()
		return 0, ErrJobCancelled
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan struct{})
	go func() { q.Start(ctx); close(startDone) }()
	job := domain.Review{JobKey: "o/r/1/preserve", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}
	if !q.Submit(ctx, job) {
		t.Fatal("submit failed")
	}
	<-jobStarted

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	q.Stop(drainCtx)
	drainCancel()
	cancel()
	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not finish after cancellation")
	}

	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	got, ok := b2.Next(context.Background())
	if !ok || got.JobKey != job.JobKey {
		t.Fatalf("cancelled in-flight job was not preserved for restart: ok=%v job=%+v", ok, got)
	}
}

// A shutdown-cancelled GitHub or git step usually returns a wrapped
// context.Canceled rather than ErrJobCancelled. During drain timeout that is
// still an interrupted claim and must survive for restart recovery.
func TestBoltDrainTimeoutPreservesWrappedCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	b, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("OpenBoltDB: %v", err)
	}

	jobStarted := make(chan struct{})
	q := NewWithBackend(1, ProcessorFunc(func(ctx context.Context, j domain.Review) (int, error) {
		close(jobStarted)
		<-ctx.Done()
		return 0, fmt.Errorf("fetch PR: %w", context.Canceled)
	}), nil, b)

	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan struct{})
	go func() { q.Start(ctx); close(startDone) }()
	job := domain.Review{JobKey: "o/r/1/wrapped-cancel", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}
	if !q.Submit(ctx, job) {
		t.Fatal("submit failed")
	}
	<-jobStarted

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	q.Stop(drainCtx)
	drainCancel()
	cancel()
	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not finish after cancellation")
	}

	b2, err := OpenBoltDB(path, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = b2.Close() }()
	got, ok := b2.Next(context.Background())
	if !ok || got.JobKey != job.JobKey {
		t.Fatalf("shutdown-cancelled job was not preserved for restart: ok=%v job=%+v", ok, got)
	}
}
