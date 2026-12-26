package queue

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// notifyChannel wakes blocked Next calls when a job lands.
const notifyChannel = "elyoraa_jobs"

// PostgresBackend is a multi-instance-safe queue on PostgreSQL. Workers
// claim rows with FOR UPDATE SKIP LOCKED and hold a lease while processing;
// a crashed worker's row returns to 'queued' when the lease expires, so a
// replica dying mid-review re-runs the job instead of losing it. LISTEN on
// notifyChannel gives prompt wakeups; a periodic poll is the fallback.
type PostgresBackend struct {
	lanes    bool
	pool     *pgxpool.Pool
	instance string
	lease    time.Duration
	poll     time.Duration

	wake         chan struct{}
	stopCh       chan struct{}
	stopping     atomic.Bool
	closed       atomic.Bool
	listenCancel context.CancelFunc
	wg           sync.WaitGroup
}

// NewPostgresBackend creates a queue backend. lease should exceed the
// longest possible job runtime (lease expiry re-queues the job while it may
// still be running); instance identifies this replica for claim ownership.
func NewPostgresBackend(pool *pgxpool.Pool, instance string, lease time.Duration) *PostgresBackend {
	if lease <= 0 {
		lease = 20 * time.Minute
	}
	listenCtx, listenCancel := context.WithCancel(context.Background())
	b := &PostgresBackend{
		pool:         pool,
		instance:     instance,
		lease:        lease,
		poll:         2 * time.Second,
		wake:         make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
		listenCancel: listenCancel,
	}
	b.wg.Add(1)
	go b.listen(listenCtx)
	return b
}

// Put inserts or refreshes a queued row. An existing row for the same key —
// stale, running, or finished-but-undeleted — is reset to queued so the job
// runs again with its newest payload.
func (b *PostgresBackend) Put(ctx context.Context, j domain.Review) bool {
	if b.stopping.Load() || b.closed.Load() {
		return false
	}
	payload, err := json.Marshal(j)
	if err != nil {
		slog.Error("queue put: marshal", "job", j.JobKey, "error", err)
		return false
	}
	_, err = b.pool.Exec(ctx, `
		INSERT INTO job_queue (job_key, payload, status, enqueued_at)
		VALUES ($1, $2, 'queued', now())
		ON CONFLICT (job_key) DO UPDATE SET
			payload = EXCLUDED.payload, status = 'queued',
			locked_by = NULL, lease_until = NULL, enqueued_at = now()`,
		j.JobKey, payload)
	if err != nil {
		slog.Error("queue put", "job", j.JobKey, "error", err)
		return false
	}
	// Wake a Next waiter on every replica cheaply; delivery failure is
	// harmless — the poll fallback covers it.
	_, _ = b.pool.Exec(ctx, "SELECT pg_notify($1, '')", notifyChannel)
	return true
}

// Next claims the oldest queued job. It re-queues expired leases first so a
// crashed sibling's work resurfaces promptly.
func (b *PostgresBackend) enableLanes() { b.lanes = true }
func (b *PostgresBackend) nextRespond(ctx context.Context) (domain.Review, bool) {
	return b.next(ctx, true)
}
func (b *PostgresBackend) Next(ctx context.Context) (domain.Review, bool) { return b.next(ctx, false) }
func (b *PostgresBackend) next(ctx context.Context, respond bool) (domain.Review, bool) {
	for {
		if b.stopping.Load() || b.closed.Load() {
			return domain.Review{}, false
		}
		b.requeueExpiredLeases(ctx)
		if j, ok := b.claim(ctx, respond); ok {
			return j, true
		}
		select {
		case <-ctx.Done():
			return domain.Review{}, false
		case <-b.stopCh:
			return domain.Review{}, false
		case <-b.wake:
		case <-time.After(b.poll):
		}
	}
}

func (b *PostgresBackend) claim(ctx context.Context, respond bool) (domain.Review, bool) {
	var jobKey string
	var payload []byte
	err := b.pool.QueryRow(ctx, `
		UPDATE job_queue
		SET status = 'running', locked_by = $1,
		    lease_until = now() + $2 * interval '1 second'
		WHERE job_key = (
			SELECT job_key FROM job_queue
			WHERE status = 'queued' AND (NOT $3::boolean OR (COALESCE(payload->>'Type','')='respond')=$4::boolean)
 ORDER BY enqueued_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING job_key, payload`, b.instance, b.lease.Seconds(), b.lanes, respond).Scan(&jobKey, &payload)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Error("queue claim", "error", err)
		}
		return domain.Review{}, false
	}
	var j domain.Review
	if err := json.Unmarshal(payload, &j); err != nil {
		// A corrupt row at head-of-queue must not spin forever: the lease
		// would expire, the row requeue, and every worker loop on it
		// indefinitely. Delete it — the payload is unrecoverable anyway.
		slog.Error("queue claim: dropping poison row", "job_key", jobKey, "error", err)
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, derr := b.pool.Exec(dctx,
			`DELETE FROM job_queue WHERE job_key = $1 AND locked_by = $2`, jobKey, b.instance)
		dcancel()
		if derr != nil {
			slog.Error("queue claim: poison row delete", "job_key", jobKey, "error", derr)
		}
		return domain.Review{}, false
	}
	return j, true
}

func (b *PostgresBackend) requeueExpiredLeases(ctx context.Context) {
	if _, err := b.pool.Exec(ctx, `
		UPDATE job_queue
		SET status = 'queued', locked_by = NULL, lease_until = NULL
		WHERE status = 'running' AND lease_until < now()`); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("queue lease sweep", "error", err)
	}
}

// MarkDone deletes the claimed row. The locked_by guard prevents a stale
// worker (whose lease expired and was re-claimed by another replica) from
// deleting the new owner's row.
func (b *PostgresBackend) MarkDone(ctx context.Context, j domain.Review) {
	if _, err := b.pool.Exec(ctx,
		`DELETE FROM job_queue WHERE job_key = $1 AND locked_by = $2 AND COALESCE(payload->>'DeliveryID','')=$3`,
		j.JobKey, b.instance, j.DeliveryID); err != nil {
		slog.Error("queue mark done", "job", j.JobKey, "error", err)
	}
}

// Len returns the number of queued (unclaimed) jobs.
func (b *PostgresBackend) Len() int {
	var n int
	if err := b.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM job_queue WHERE status = 'queued'`).Scan(&n); err != nil {
		return 0
	}
	return n
}

// SignalStop rejects new work and wakes Next waiters without releasing the
// pool — the shared PostgresJobTracker keeps recording outcomes during the
// drain.
func (b *PostgresBackend) SignalStop() {
	if b.stopping.CompareAndSwap(false, true) {
		close(b.stopCh)
	}
}

// Close stops the LISTEN goroutine. The pool is shared and closed by main.
func (b *PostgresBackend) Close() error {
	if b.closed.CompareAndSwap(false, true) {
		b.SignalStop()
		b.listenCancel()
		b.wg.Wait()
	}
	return nil
}

// listen holds a dedicated connection on the notify channel and fans
// notifications into the wake channel so workers don't poll constantly.
func (b *PostgresBackend) listen(ctx context.Context) {
	defer b.wg.Done()
	for {
		if b.closed.Load() {
			return
		}
		conn, err := b.pool.Acquire(ctx)
		if err != nil {
			if !sleepOrStop(b.stopCh, 5*time.Second) {
				return
			}
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
			conn.Release()
			if !sleepOrStop(b.stopCh, 5*time.Second) {
				return
			}
			continue
		}
		for {
			_, err := conn.Conn().WaitForNotification(ctx)
			if err != nil {
				conn.Release()
				break
			}
			select {
			case b.wake <- struct{}{}:
			default:
			}
		}
		if b.closed.Load() {
			return
		}
		if !sleepOrStop(b.stopCh, time.Second) {
			return
		}
	}
}

func sleepOrStop(stop <-chan struct{}, d time.Duration) bool {
	select {
	case <-stop:
		return false
	case <-time.After(d):
		return true
	}
}

// PostgresJobTracker records job outcomes in job_records — the same table
// every replica writes, so /jobs, calibration, and retries are global.
type PostgresJobTracker struct {
	pool     *pgxpool.Pool
	instance string
}

// NewPostgresJobTracker creates the tracker. Migrations must have run.
func NewPostgresJobTracker(pool *pgxpool.Pool, instance string) *PostgresJobTracker {
	return &PostgresJobTracker{pool: pool, instance: instance}
}

func marshalJob(j domain.Review) []byte {
	b, err := json.Marshal(j)
	if err != nil {
		return nil
	}
	return b
}

// upsert inserts a skeleton record when one doesn't exist (a queue row can
// outlive its record if a replica died between Put and Enqueued), then
// applies the lifecycle mutation as a separate guarded UPDATE in the same
// transaction. The mutation must apply to fresh rows too — a fast worker's
// Started can be the very first write for a key, and the old upsert's
// ON CONFLICT DO UPDATE never fired on the insert path, silently dropping
// the transition. Mutation args are numbered from $4 on the enqueue path
// ($3 is the incoming EnqueuedAt used by the regression guard) and from $3
// on all other paths ($1 key, $2 delivery, $3 incoming enqueue time, so
// those mutation args likewise start at $4).
func (t *PostgresJobTracker) upsert(ctx context.Context, j domain.Review, enqueue bool, set string, args ...any) {
	payload := marshalJob(j)
	tx, err := t.pool.Begin(ctx)
	if err != nil {
		slog.Error("job tracker upsert: begin", "job", j.JobKey, "error", err)
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	enqueuedAt := j.EnqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now()
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO job_records (job_key, delivery_id, job_type, owner, repo, pr_number,
			status, job, enqueued_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'queued', $7, $8, now())
		ON CONFLICT (job_key) DO NOTHING`,
		j.JobKey, j.DeliveryID, j.Type, j.Owner, j.Repo, j.PRNumber, payload, enqueuedAt); err != nil {
		slog.Error("job tracker upsert: skeleton insert", "job", j.JobKey, "error", err)
		return
	}

	q := `UPDATE job_records SET ` + set + ` WHERE job_key = $1`
	var full []any
	if enqueue {
		// Enqueue regression guard — the Submit/fast-worker race: Put lands
		// before tracker.Enqueued runs, so a fast worker can move the record
		// to processing/terminal first, and this late Enqueued must not drag
		// it back to queued. A genuine re-enqueue (manual retry, new webhook)
		// carries a strictly newer EnqueuedAt and always passes.
		q += ` AND NOT (
			status <> 'queued'
			AND ($2::text = '' OR COALESCE(delivery_id, '') IN ('', $2))
			AND $3::timestamptz <= COALESCE(NULLIF(job->>'EnqueuedAt', '')::timestamptz, '-infinity'::timestamptz)
		)`
		full = append([]any{j.JobKey, j.DeliveryID, j.EnqueuedAt}, args...)
	} else {
		// Lifecycle writes normally stay within their delivery. The one
		// exception is the Submit/fast-worker race for a replacement delivery:
		// Started can arrive before Enqueued has advanced the row, and its
		// newer enqueue timestamp proves it is the current lifecycle. Older
		// terminal writes still fail this ordering and cannot overwrite it.
		q += ` AND (
			($2::text = '' OR COALESCE(delivery_id, '') IN ('', $2))
			OR $3::timestamptz > COALESCE(NULLIF(job->>'EnqueuedAt', '')::timestamptz, '-infinity'::timestamptz)
		)`
		full = append([]any{j.JobKey, j.DeliveryID, j.EnqueuedAt}, args...)
	}
	if _, err := tx.Exec(ctx, q, full...); err != nil {
		slog.Error("job tracker upsert: update", "job", j.JobKey, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Error("job tracker upsert: commit", "job", j.JobKey, "error", err)
	}
}

func (t *PostgresJobTracker) Enqueued(ctx context.Context, j domain.Review) {
	enqueuedAt := j.EnqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now()
	}
	// Propagate into the marshalled payload — job->>'EnqueuedAt' feeds the
	// regression guard's comparison and must match the column value.
	j.EnqueuedAt = enqueuedAt
	t.upsert(ctx, j, true, `delivery_id = $4, job_type = $5,
		status = 'queued', error = NULL, attempts = 0, job = $6,
        refined_lines = NULL, attempt_seconds = NULL, actions = NULL,
		enqueued_at = $7, started_at = NULL, finished_at = NULL, updated_at = now()`,
		j.DeliveryID, j.Type, marshalJob(j), enqueuedAt)
}

func (t *PostgresJobTracker) Started(ctx context.Context, j domain.Review) {
	enqueuedAt := j.EnqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now()
		j.EnqueuedAt = enqueuedAt
	}
	t.upsert(ctx, j, false, `status = '`+JobStatusProcessing+`', error = NULL, attempts = 0,
		refined_lines = NULL, attempt_seconds = NULL, actions = NULL,
		started_at = now(), finished_at = NULL, instance = $4, delivery_id = $5,
		job_type = $6, job = $7, enqueued_at = $8, updated_at = now()`,
		t.instance, j.DeliveryID, j.Type, marshalJob(j), enqueuedAt)
}

func (t *PostgresJobTracker) Completed(ctx context.Context, j domain.Review, attempts int) {
	t.upsert(ctx, j, false, `status = '`+JobStatusCompleted+`', error = NULL, attempts = $4,
		finished_at = now(), updated_at = now()`, attempts)
}

func (t *PostgresJobTracker) Cancelled(ctx context.Context, j domain.Review, attempts int) {
	t.upsert(ctx, j, false, `status = '`+JobStatusCancelled+`', attempts = $4,
		finished_at = now(), updated_at = now()`, attempts)
}

func (t *PostgresJobTracker) Failed(ctx context.Context, j domain.Review, attempts int, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	t.upsert(ctx, j, false, `status = '`+JobStatusFailed+`', error = $4, attempts = $5,
		finished_at = now(), updated_at = now()`, msg, attempts)
}

func (t *PostgresJobTracker) Annotate(ctx context.Context, key string, a JobAnnotation) {
	// One guarded update keeps the phase and stored retry payload together.
	var actions []byte
	if len(a.Actions) > 0 {
		actions, _ = json.Marshal(a.Actions)
	}
	if _, err := t.pool.Exec(ctx, `UPDATE job_records SET
        actions = COALESCE($3::jsonb,actions),
        job_type=COALESCE(NULLIF($4::text,''),job_type),
        job=job || jsonb_strip_nulls(jsonb_build_object('Type',NULLIF($4::text,''))),
        updated_at = now()
        WHERE job_key = $1 AND ($2::text = '' OR COALESCE(delivery_id,'') IN ('',$2))`,
		key, a.DeliveryID, actions, a.Type); err != nil {
		slog.Error("job tracker annotate", "job", key, "error", err)
	}
}

type scanRow interface{ Scan(dest ...any) error }

func (t *PostgresJobTracker) scanRecord(row scanRow) (JobRecord, bool) {
	var r JobRecord
	var job []byte
	var startedAt, finishedAt, enqueuedAt *time.Time
	var errMsg, deliveryID, jobType, instance *string
	var actions []byte
	err := row.Scan(&r.JobKey, &deliveryID, &jobType, &r.Owner, &r.Repo, &r.PRNumber,
		&r.Status, &errMsg, &r.Attempts, &actions,
		&job, &instance, &enqueuedAt, &startedAt, &finishedAt, &r.UpdatedAt)
	if err != nil {
		return JobRecord{}, false
	}
	if deliveryID != nil {
		r.DeliveryID = *deliveryID
	}
	if jobType != nil {
		r.Type = *jobType
	}
	if errMsg != nil {
		r.Error = *errMsg
	}
	if len(actions) > 0 {
		_ = json.Unmarshal(actions, &r.Actions)
	}
	if enqueuedAt != nil {
		r.EnqueuedAt = *enqueuedAt
	}
	r.StartedAt, r.FinishedAt = startedAt, finishedAt
	if startedAt != nil && finishedAt != nil {
		r.DurationSeconds = int64(finishedAt.Sub(*startedAt).Seconds())
	}
	if len(job) > 0 {
		_ = json.Unmarshal(job, &r.Job)
	}
	return r, true
}

const recordCols = `job_key, delivery_id, job_type, owner, repo, pr_number,
	status, error, attempts, actions,
	job, instance, enqueued_at, started_at, finished_at, updated_at`

func (t *PostgresJobTracker) List(ctx context.Context) []JobRecord {
	return t.ListFiltered(ctx, JobFilter{})
}

// ListFiltered pushes the filter into SQL — filtering in Go after LIMIT 500
// silently dropped older matching records once the table grew past the cap.
func (t *PostgresJobTracker) ListFiltered(ctx context.Context, f JobFilter) []JobRecord {
	rows, err := t.pool.Query(ctx, `
		SELECT `+recordCols+` FROM job_records
		WHERE ($1::text = '' OR status = $1)
		  AND ($2::text = '' OR COALESCE(NULLIF(job_type, ''), 'review') = COALESCE(NULLIF($2::text, ''), 'review'))
		  AND ($3::text = '' OR owner || '/' || repo = $3)
		  AND ($4::int = 0 OR pr_number = $4)
		ORDER BY updated_at DESC LIMIT 500`, f.Status, f.Type, f.Repo, f.PR)
	if err != nil {
		slog.Error("job tracker list", "error", err)
		return nil
	}
	defer rows.Close()
	var out []JobRecord
	for rows.Next() {
		if r, ok := t.scanRecord(rows); ok {
			out = append(out, r)
		}
	}
	return out
}

func (t *PostgresJobTracker) Get(ctx context.Context, key string) (JobRecord, bool) {
	return t.scanRecord(t.pool.QueryRow(ctx, `
		SELECT `+recordCols+` FROM job_records WHERE job_key = $1`, key))
}

// StuckProcessing returns 'processing'/'queued' records with no live queue
// row — the only records safe to fail at startup. A record whose queue row
// still exists is owned by some replica (running now, or re-queued when its
// lease expires) and must be left alone.
func (t *PostgresJobTracker) StuckProcessing(ctx context.Context) []JobRecord {
	rows, err := t.pool.Query(ctx, `
		SELECT `+recordCols+` FROM job_records r
		WHERE r.status IN ($1, $2)
		  AND NOT EXISTS (SELECT 1 FROM job_queue q WHERE q.job_key = r.job_key)`,
		JobStatusProcessing, JobStatusQueued)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []JobRecord
	for rows.Next() {
		if r, ok := t.scanRecord(rows); ok {
			out = append(out, r)
		}
	}
	return out
}

// AllowMention serializes the count and reservation across replicas. Use
// database time after taking the lock so clock skew cannot free slots.
func (b *PostgresBackend) AllowMention(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 7))", key); err != nil {
		return false, err
	}
	var cutoff time.Time
	if err = tx.QueryRow(ctx, "SELECT clock_timestamp() - $1::bigint * interval '1 microsecond'", window.Microseconds()).Scan(&cutoff); err != nil {
		return false, err
	}
	// Bound cleanup per request, including inactive buckets.
	if _, err = tx.Exec(ctx, `DELETE FROM mention_hits WHERE ctid IN
        (SELECT ctid FROM mention_hits WHERE hit_at < $1 ORDER BY hit_at LIMIT 100 FOR UPDATE SKIP LOCKED)`, cutoff); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO mention_hits(bucket)
        SELECT $1::text WHERE (SELECT count(*) FROM mention_hits WHERE bucket=$1 AND hit_at >= $2) < $3`, key, cutoff, limit)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, tx.Commit(ctx)
}
