package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
)

// ErrJobCancelled is returned by a Processor when a job was superseded or
// otherwise cancelled mid-flight. It is not a failure.
var ErrJobCancelled = errors.New("job cancelled")

// Processor handles a single review job. It returns the number of attempts
// used so far (for jobs with internal retries) and an error, if any.
type Processor interface {
	Process(ctx context.Context, job domain.Review) (attempts int, err error)
}

// ProcessorFunc adapts a function to Processor.
type ProcessorFunc func(ctx context.Context, job domain.Review) (int, error)

func (f ProcessorFunc) Process(ctx context.Context, job domain.Review) (int, error) {
	return f(ctx, job)
}

// Queue dispatches review jobs to a pool of workers backed by a Backend.
type Queue struct {
	backend   Backend
	workers   int
	responds  int
	processor Processor
	metrics   *metrics.Registry
	tracker   JobTracker
	journal   *Journal
	stopping  atomic.Bool
	wg        sync.WaitGroup
}

// New creates a queue with an in-memory backend.
func New(workers int, p Processor, m *metrics.Registry, capacity int) *Queue {
	return NewWithBackend(workers, p, m, NewMemoryBackend(capacity))
}

// NewWithBackend creates a queue with the supplied backend.
func NewWithBackend(workers int, p Processor, m *metrics.Registry, b Backend) *Queue {
	if m != nil {
		// Report live backend depth: the inc/dec counter drifts negative
		// across restarts (persisted jobs are invisible to a fresh counter)
		// and means nothing with multiple replicas.
		m.SetQueueDepthFunc(b.Len)
	}
	return &Queue{
		backend:   b,
		workers:   workers,
		processor: p,
		metrics:   m,
		tracker:   NewJobTracker(b),
		journal:   NewJournal(b),
	}
}

// Tracker returns the job outcome tracker backing this queue.
func (q *Queue) Tracker() JobTracker {
	return q.tracker
}

// Submit enqueues a job. Returns false if the queue is full, draining, and
// the job is dropped.
func (q *Queue) Submit(ctx context.Context, j domain.Review) bool {
	if q.stopping.Load() {
		if q.metrics != nil {
			q.metrics.IncDroppedJobs()
		}
		return false
	}
	// Stamp the enqueue time once, before Put: the queue payload a fast
	// worker reads back, the tracker's regression guard, and the record's
	// enqueued_at column must all agree on the same non-zero timestamp —
	// a worker's Started upsert re-marshals whatever the payload carried.
	if j.EnqueuedAt.IsZero() {
		j.EnqueuedAt = time.Now()
	}
	if !q.backend.Put(ctx, j) {
		if q.metrics != nil {
			q.metrics.IncDroppedJobs()
		}
		return false
	}
	if q.tracker != nil {
		q.tracker.Enqueued(ctx, j)
	}
	if q.metrics != nil {
		q.metrics.IncQueueDepth()
	}
	slog.Info("job enqueued",
		"job", j.JobKey,
		"delivery", j.DeliveryID,
		"owner", j.Owner,
		"repo", j.Repo,
		"pr", j.PRNumber,
		"type", j.Type,
	)
	return true
}

// SetRespondWorkers reserves workers for interactive jobs. Gate jobs stay
// in the review pool because they can transition into full reviews.
func (q *Queue) SetRespondWorkers(n int) {
	if n <= 0 {
		return
	}
	if b, ok := q.backend.(laneBackend); ok {
		b.enableLanes()
		q.responds = n
	}
}

type laneBackend interface {
	enableLanes()
	nextRespond(context.Context) (domain.Review, bool)
}

// Start launches the worker pool. It blocks until the context is cancelled,
// waits for workers to unwind, then releases the backend.
func (q *Queue) Start(ctx context.Context) {
	for i := 0; i < q.workers+q.responds; i++ {
		q.wg.Add(1)
		go q.worker(ctx, i)
	}
	<-ctx.Done()
	// Workers share ctx with us — they unwind on cancellation. Wait so their
	// final tracker writes land before shared resources (Bolt) close.
	q.wg.Wait()
	_ = q.backend.Close()
}

// Stop gracefully drains the pool: new submissions are rejected and the
// backend stops handing out jobs (queued jobs persist on the Bolt backend
// for the next boot), then it waits for in-flight jobs — and so workers —
// to finish until ctx expires, keeping shared handles (e.g. the Bolt tracker)
// alive so outcomes still record. The backend is fully closed last. The
// caller should still cancel the Start context afterwards to kill anything
// that outlived the drain.
func (q *Queue) Stop(ctx context.Context) {
	q.stopping.Store(true)
	if s, ok := q.backend.(StoppableBackend); ok {
		s.SignalStop()
	} else {
		_ = q.backend.Close()
	}
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-ctx.Done():
		// Workers are still running — closing the backend here (BoltDB
		// above all) would yank the shared handle out from under their
		// terminal writes. Start owns the final Close: after the caller
		// cancels the root context the workers unwind, wg.Wait in Start
		// completes, and only then does the backend close.
		slog.Warn("queue drain timed out; in-flight jobs will be cancelled")
		return
	case <-done:
		slog.Info("queue drained")
	}
	_ = q.backend.Close()
}

func (q *Queue) worker(ctx context.Context, id int) {
	defer q.wg.Done()
	next := q.backend.Next
	if id >= q.workers {
		next = q.backend.(laneBackend).nextRespond
	}
	for {
		j, ok := next(ctx)
		if !ok {
			return
		}
		if q.metrics != nil {
			q.metrics.DecQueueDepth()
			q.metrics.IncActiveReviews()
		}
		if q.tracker != nil {
			q.tracker.Started(ctx, j)
		}

		log := slog.With(
			"worker", id,
			"job", j.JobKey,
			"delivery", j.DeliveryID,
			"owner", j.Owner,
			"repo", j.Repo,
			"pr", j.PRNumber,
			"type", j.Type,
		)

		jobType := j.Type
		if jobType == "" {
			jobType = "review"
		}

		func() {
			preserveClaimOnDrain := false
			// Terminal bookkeeping must outlive the job context: shutdown
			// cancels the root context while workers unwind, and a Postgres
			// or Bolt write armed with that cancelled context would silently
			// drop the outcome — the exact records ReconcileStuckJobs and
			// operators depend on. The budget is created fresh at each write:
			// a 5s deadline armed before Process runs would expire during any
			// real job. Bounded so a hung database can't pin the worker forever.
			terminal := func(fn func(context.Context)) {
				tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), terminalWriteTimeout)
				defer tcancel()
				fn(tctx)
			}
			defer func() {
				if r := recover(); r != nil {
					if q.tracker != nil {
						terminal(func(tctx context.Context) {
							q.tracker.Failed(tctx, j, 0, fmt.Errorf("panic: %v", r))
						})
					}
					log.Error("worker panic recovered", "panic", fmt.Sprintf("%v", r))
					if q.metrics != nil {
						q.metrics.IncReviewErrors()
						q.metrics.IncJobOutcome(jobType, "failed")
					}
				}
				if q.metrics != nil {
					q.metrics.DecActiveReviews()
				}
				if !preserveClaimOnDrain {
					terminal(func(tctx context.Context) { q.backend.MarkDone(tctx, j) })
				}
			}()

			attempts, err := q.processor.Process(ctx, j)
			switch {
			case err == nil:
				if q.tracker != nil {
					terminal(func(tctx context.Context) { q.tracker.Completed(tctx, j, attempts) })
				}
				if q.metrics != nil {
					q.metrics.IncJobOutcome(jobType, "completed")
				}
				log.Info("job completed", "attempts", attempts)
			case errors.Is(err, ErrJobCancelled) || (q.stopping.Load() && ctx.Err() != nil):
				// Shutdown cancelled this worker before the drain finished. Deleting
				// the durable row here would strand its visible "in progress" comment;
				// leave the row claimed so the backend's restart/lease recovery runs it.
				preserveClaimOnDrain = q.stopping.Load() && ctx.Err() != nil
				if q.tracker != nil {
					terminal(func(tctx context.Context) { q.tracker.Cancelled(tctx, j, attempts) })
				}
				if q.metrics != nil {
					q.metrics.IncJobOutcome(jobType, "cancelled")
				}
				log.Info("job cancelled", "attempts", attempts)
			default:
				if q.tracker != nil {
					terminal(func(tctx context.Context) { q.tracker.Failed(tctx, j, attempts, err) })
				}
				if q.metrics != nil {
					q.metrics.IncJobOutcome(jobType, "failed")
				}
				log.Error("job failed", "attempts", attempts, "error", err)
				if q.metrics != nil {
					q.metrics.IncReviewErrors()
				}
			}
		}()
	}
}

// terminalWriteTimeout bounds each terminal bookkeeping write. It is a var
// so tests can shrink it — the regression it guards against (the budget
// being armed before the job runs rather than at write time) only shows
// when jobs outlive it.
var terminalWriteTimeout = 5 * time.Second

// MentionLimiter is available when replicas share a queue.
type MentionLimiter interface {
	AllowMention(context.Context, string, int, time.Duration) (bool, error)
}

func (q *Queue) MentionLimiter() MentionLimiter {
	l, _ := q.backend.(MentionLimiter)
	return l
}
