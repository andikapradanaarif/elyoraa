package dedup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresDedup is the multi-replica dedup: in-flight claims live in
// job_claims so any instance can evaluate supersession. Cancellation can't
// cross processes, so it travels through the row: a superseded claim is
// flagged (or replaced), and the owning replica's watcher — polling the
// claims it holds — cancels the matching local job contexts.
//
// Advisory locks serialize the claim decision per PR across replicas, so
// two webhooks landing on different replicas can't both claim.
type PostgresDedup struct {
	pool      *pgxpool.Pool
	instance  string
	poll      time.Duration
	orphanAge time.Duration

	mu      sync.Mutex
	running map[string]*localState
}

type localState struct {
	job     domain.Review
	cancels []context.CancelFunc
}

// NewPostgres creates the Postgres dedup. ctx bounds the watcher goroutine.
// orphanAge is how old a claim with no queue row must be before reconcile
// expires it — pass the queue lease; <=0 uses a safe default.
func NewPostgres(ctx context.Context, pool *pgxpool.Pool, instance string, orphanAge time.Duration) *PostgresDedup {
	return newPostgres(ctx, pool, instance, time.Second, orphanAge)
}

func newPostgres(ctx context.Context, pool *pgxpool.Pool, instance string, poll, orphanAge time.Duration) *PostgresDedup {
	if orphanAge <= 0 {
		orphanAge = time.Hour
	}
	d := &PostgresDedup{
		pool:      pool,
		instance:  instance,
		poll:      poll,
		orphanAge: orphanAge,
		running:   make(map[string]*localState),
	}
	go d.watch(ctx)
	return d
}

// TryStart registers a claim, superseding weaker in-flight intent for the
// same key and any in-flight job for the same PR (non-respond). Mirrors the
// in-memory Dedup semantics; the origin table decides same-key supersession.
func (d *PostgresDedup) TryStart(parent context.Context, j domain.Review) (context.Context, *domain.Review, bool) {
	prKey := fmt.Sprintf("%s/%s/%d", j.Owner, j.Repo, j.PRNumber)

	// The SQL transaction is bounded independently of the caller: an
	// unresponsive database must never hang admission forever, while the
	// returned job context still derives from the caller's parent.
	sqlCtx, release := dbTimeout()
	defer release()

	tx, err := d.pool.Begin(sqlCtx)
	if err != nil {
		slog.Error("dedup trystart: begin", "error", err)
		return nil, nil, false
	}
	defer tx.Rollback(context.Background())

	// Serialize claim decisions for this PR (respond jobs have their own
	// keyspace — a mention must never cancel a running review).
	lockKey := prKey
	if j.IsRespond() {
		lockKey = j.JobKey
	}
	if _, err := tx.Exec(sqlCtx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockKey); err != nil {
		return nil, nil, false
	}

	var payload []byte
	var cur domain.Review
	var curSuperseded bool
	scanErr := tx.QueryRow(sqlCtx,
		`SELECT payload, superseded FROM job_claims WHERE job_key = $1 FOR UPDATE`, j.JobKey).
		Scan(&payload, &curSuperseded)
	if scanErr == nil && !curSuperseded {
		// A superseded row is a corpse awaiting cleanup — always reclaimable.
		// Live claims go through the origin table.
		if err := json.Unmarshal(payload, &cur); err != nil || !canSupersede(&cur, &j) {
			return nil, nil, false
		}
	}
	if scanErr == nil && j.PendingCommentID == 0 {
		if err := json.Unmarshal(payload, &cur); err == nil {
			j.PendingCommentID = cur.PendingCommentID
		}
	}
	if scanErr != nil && !errors.Is(scanErr, pgx.ErrNoRows) {
		slog.Error("dedup trystart: claim read", "error", scanErr)
		return nil, nil, false
	}

	// Same-PR takeover: mark every other in-flight claim superseded. The
	// pending comment hands off from whichever claim has one.
	var supersededKeys []string
	if !j.IsRespond() {
		// Respond claims carry owner/repo/pr too but live outside the review
		// keyspace (the in-memory version's prKey+"/" prefix never matches
		// "respond/...") — the NOT LIKE keeps them out of the sweep.
		if j.PendingCommentID == 0 {
			var pcID *int64
			_ = tx.QueryRow(sqlCtx, `
				SELECT pending_comment_id FROM job_claims
				WHERE owner = $1 AND repo = $2 AND pr_number = $3
				  AND job_key <> $4 AND job_key NOT LIKE 'respond/%'
				  AND NOT superseded AND pending_comment_id > 0
				LIMIT 1`, j.Owner, j.Repo, j.PRNumber, j.JobKey).Scan(&pcID)
			if pcID != nil {
				j.PendingCommentID = *pcID
			}
		}
		rows, err := tx.Query(sqlCtx, `
			UPDATE job_claims SET superseded = true, superseded_at = now()
			WHERE owner = $1 AND repo = $2 AND pr_number = $3
			  AND job_key <> $4 AND job_key NOT LIKE 'respond/%' AND NOT superseded
			RETURNING job_key`, j.Owner, j.Repo, j.PRNumber, j.JobKey)
		if err != nil {
			slog.Error("dedup trystart: supersede", "error", err)
			return nil, nil, false
		}
		for rows.Next() {
			var k string
			if rows.Scan(&k) == nil {
				supersededKeys = append(supersededKeys, k)
			}
		}
		rows.Close()
	}

	payload, _ = json.Marshal(j)
	if _, err := tx.Exec(sqlCtx, `
		INSERT INTO job_claims (job_key, owner, repo, pr_number, job_type, delivery_id,
			origin, payload, pending_comment_id, instance, superseded, claimed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,false,now())
		ON CONFLICT (job_key) DO UPDATE SET
			payload = EXCLUDED.payload, job_type = EXCLUDED.job_type,
			delivery_id = EXCLUDED.delivery_id, origin = EXCLUDED.origin,
			pending_comment_id = EXCLUDED.pending_comment_id,
			instance = EXCLUDED.instance, superseded = false,
			superseded_at = NULL, claimed_at = now()`,
		j.JobKey, j.Owner, j.Repo, j.PRNumber, j.Type, j.DeliveryID,
		j.Origin, payload, j.PendingCommentID, d.instance); err != nil {
		slog.Error("dedup trystart: claim write", "error", err)
		return nil, nil, false
	}
	if err := tx.Commit(sqlCtx); err != nil {
		slog.Error("dedup trystart: commit", "error", err)
		return nil, nil, false
	}

	// Fast-path local cancels — a same-process supersede shouldn't wait for
	// the watcher. The watcher covers cross-replica claims.
	d.mu.Lock()
	for _, k := range supersededKeys {
		if st, ok := d.running[k]; ok {
			for _, c := range st.cancels {
				c()
			}
			delete(d.running, k)
		}
	}
	if st, ok := d.running[j.JobKey]; ok && st.job.DeliveryID != j.DeliveryID {
		for _, c := range st.cancels {
			c()
		}
		delete(d.running, j.JobKey)
	}

	ctx, cancel := context.WithCancel(parent)
	d.running[j.JobKey] = &localState{job: j, cancels: []context.CancelFunc{cancel}}
	d.mu.Unlock()
	return ctx, &j, true
}

// dbTimeout bounds every dedup query: cancellation bookkeeping must never
// hang a worker forever on an unresponsive database, and unbounded
// context.Background() calls did exactly that.
func dbTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// BindCancel attaches a cancel func so a later replacement can terminate the
// in-flight job. Returns false when the claim is gone, flagged superseded,
// or owned by a different delivery — i.e. this instance lost its slot while
// queued. The read, the ownership transfer, and the superseded check happen
// in one transaction: a superseding TryStart committing between separate
// statements must not leave this instance believing it still owns the slot.
func (d *PostgresDedup) BindCancel(j domain.Review, cancel context.CancelFunc) (bool, error) {
	// The claim check is a database round-trip: a transient outage must
	// never collapse into "superseded" and silently kill a healthy job.
	// Retry briefly, then surface the error so the worker fails loudly.
	var owned bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			<-time.After([2]time.Duration{250 * time.Millisecond, time.Second}[attempt-1])
		}
		owned, err = d.bindCancelClaim(j)
		if err == nil {
			break
		}
	}
	if err != nil {
		return false, err
	}
	if !owned {
		return false, nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.running[j.JobKey]
	if ok && st.job.DeliveryID != "" && j.DeliveryID != "" && st.job.DeliveryID != j.DeliveryID {
		// The database just verified j's claim row is the live, un-superseded
		// owner of this key — a TryStart for any newer delivery would have
		// superseded it. A locally running DIFFERENT delivery is therefore a
		// superseded predecessor whose watcher cancellation simply hasn't
		// landed yet (the poll trails the cross-replica supersede). Rejecting
		// here would drop the replacement entirely: the worker releases the
		// claim, MarkDone removes its queue row, and the replacement never
		// runs anywhere. Bind the replacement and cancel the stale run now —
		// that IS supersession, just ahead of the watcher.
		for _, fn := range st.cancels {
			fn()
		}
		st = &localState{job: j}
		d.running[j.JobKey] = st
	}
	if !ok {
		st = &localState{job: j}
		d.running[j.JobKey] = st
	}
	st.cancels = append(st.cancels, cancel)
	return true, nil
}

// bindCancelClaim performs the transactional claim verification. (false,
// nil) means the claim is genuinely superseded or owned by another
// delivery; any database failure is an error, never a supersession signal.
func (d *PostgresDedup) bindCancelClaim(j domain.Review) (bool, error) {
	ctx, release := dbTimeout()
	defer release()

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var deliveryID string
	var superseded bool
	scanErr := tx.QueryRow(ctx,
		`SELECT delivery_id, superseded FROM job_claims WHERE job_key = $1 FOR UPDATE`,
		j.JobKey).Scan(&deliveryID, &superseded)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		// Job recovered from the queue after a restart — no claim row
		// survives (or the owner crashed). Re-register so a future
		// supersede still finds it. RowsAffected matters here too: a
		// concurrent TryStart committing between the SELECT and this INSERT
		// owns the row now — binding anyway would attach this stale worker's
		// cancel funcs to a slot owned by a different delivery.
		payload, _ := json.Marshal(j)
		tag, err := tx.Exec(ctx, `
			INSERT INTO job_claims (job_key, owner, repo, pr_number, job_type,
				delivery_id, origin, payload, pending_comment_id, instance)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (job_key) DO NOTHING`,
			j.JobKey, j.Owner, j.Repo, j.PRNumber, j.Type, j.DeliveryID,
			j.Origin, payload, j.PendingCommentID, d.instance)
		if err != nil {
			return false, fmt.Errorf("re-register: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil
		}
	case scanErr != nil:
		return false, fmt.Errorf("read: %w", scanErr)
	case superseded || (deliveryID != "" && j.DeliveryID != "" && deliveryID != j.DeliveryID):
		return false, nil
	default:
		// The worker binding is the process that runs the job — take claim
		// ownership so THIS replica's watcher sees supersede flags for it.
		// (The TryStart replica only held the claim across the enqueue
		// window.) RowsAffected matters: if the row stopped matching between
		// the read and the write, the slot is no longer ours.
		tag, err := tx.Exec(ctx, `
			UPDATE job_claims SET instance = $2
			WHERE job_key = $1 AND NOT superseded
			  AND (delivery_id = '' OR $3 = '' OR delivery_id = $3)`,
			j.JobKey, d.instance, j.DeliveryID)
		if err != nil {
			return false, fmt.Errorf("claim ownership: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// CancelPR supersedes every in-flight non-respond claim for the PR whose
// head is stale after a push. The watcher propagates the cancellation to
// whichever replica owns each claim; claims on this replica are cancelled
// immediately. Respond jobs are untouched — a mid-run mention answer is
// still useful — and no new review is enqueued: pushes never auto-review.
func (d *PostgresDedup) CancelPR(_ context.Context, owner, repo string, prNumber int, headSHA string) []int64 {
	key := JobKey(owner, repo, prNumber, headSHA)
	queryCtx, release := dbTimeout()
	// Only the exact superseded head is cancelled: synchronize events can
	// arrive out of order, and cancelling by inequality used to let a late
	// push event kill a NEWER commit's in-flight review.
	rows, err := d.pool.Query(queryCtx, `
		UPDATE job_claims SET superseded = true, superseded_at = now()
		WHERE job_key = $1 AND NOT superseded
		  AND origin <> 'accepted'
		  AND NOT (job_type = 'split' AND COALESCE((payload->>'SplitCreate')::boolean, false))
		RETURNING pending_comment_id`, key)
	var ids []int64
	if err != nil {
		slog.Error("dedup cancelpr: supersede", "error", err)
	} else {
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil && id != 0 {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	release()

	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.running[key]; ok && !st.job.IsRespond() &&
		st.job.Origin != domain.OriginAccepted && (!st.job.IsSplit() || !st.job.SplitCreate) {
		for _, c := range st.cancels {
			c()
		}
		if st.job.PendingCommentID != 0 && !slices.Contains(ids, st.job.PendingCommentID) {
			ids = append(ids, st.job.PendingCommentID)
		}
		delete(d.running, key)
	}
	return ids
}

// Done releases the claim. A superseded instance must not clear the
// replacement's claim, so the delete is scoped to the stored delivery (or
// empty-delivery claims, matching the in-memory rules).
func (d *PostgresDedup) Done(j domain.Review) {
	ctx, release := dbTimeout()
	if _, err := d.pool.Exec(ctx, `
		DELETE FROM job_claims
		WHERE job_key = $1 AND (delivery_id = '' OR $2 = '' OR delivery_id = $2)`,
		j.JobKey, j.DeliveryID); err != nil {
		slog.Error("dedup done: claim delete", "job", j.JobKey, "error", err)
	}
	release()

	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.running[j.JobKey]; ok {
		if st.job.DeliveryID == "" || j.DeliveryID == "" || st.job.DeliveryID == j.DeliveryID {
			for _, c := range st.cancels {
				c()
			}
			delete(d.running, j.JobKey)
		}
	}
}

// Active returns this instance's in-flight job count.
func (d *PostgresDedup) Active() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.running)
}

// UpdateJob mutates the stored payload of an in-flight claim so same-key
// supersede rules see the current type (e.g. a gate verdict turned the job
// into a review).
func (d *PostgresDedup) UpdateJob(key string, mutate func(*domain.Review)) {
	ctx, release := dbTimeout()
	defer release()

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(context.Background())

	var payload []byte
	if err := tx.QueryRow(ctx,
		`SELECT payload FROM job_claims WHERE job_key = $1 FOR UPDATE`, key).Scan(&payload); err != nil {
		return
	}
	var j domain.Review
	if err := json.Unmarshal(payload, &j); err != nil {
		return
	}
	mutate(&j)
	payload, _ = json.Marshal(j)
	if _, err := tx.Exec(ctx, `
		UPDATE job_claims SET payload = $2, job_type = $3, delivery_id = $4,
			origin = $5, pending_comment_id = $6
		WHERE job_key = $1`,
		key, payload, j.Type, j.DeliveryID, j.Origin, j.PendingCommentID); err != nil {
		slog.Error("dedup updatejob: write", "job", key, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Error("dedup updatejob: commit", "job", key, "error", err)
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	// The local slot may have been taken over by a different delivery while
	// the transaction ran — overwriting its state would corrupt same-key
	// supersession checks.
	if st, ok := d.running[key]; ok {
		if st.job.DeliveryID == "" || j.DeliveryID == "" || st.job.DeliveryID == j.DeliveryID {
			st.job = j
		}
	}
}

// watch polls this instance's claims and cancels local jobs whose claim was
// superseded, replaced (same key, different delivery), or deleted. Also
// sweeps superseded rows their (possibly dead) owners never cleaned up.
func (d *PostgresDedup) watch(ctx context.Context) {
	ticker := time.NewTicker(d.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.reconcile(ctx)
		}
	}
}

// reconcile polls this instance's claims and cancels local jobs whose claim
// was superseded, replaced, or deleted. The stale-snapshot race is the core
// hazard: a job can finish and its slot be reused by a fresh delivery while
// the Postgres round-trip is in flight. Cancellation must therefore compare
// generation identity, not just keys — so the snapshot captures the state
// pointer itself, and only entries still pointing at the SAME state are
// cancelled. No SQL runs while d.mu is held: a slow network round-trip
// would otherwise block every BindCancel/Done/UpdateJob in the process.
func (d *PostgresDedup) reconcile(ctx context.Context) {
	// Snapshot under the mutex — pointer identity is the generation.
	d.mu.Lock()
	snap := make(map[string]*localState, len(d.running))
	for key, st := range d.running {
		snap[key] = st
	}
	d.mu.Unlock()

	type claimRow struct {
		key        string
		deliveryID string
		superseded bool
	}
	// pgx streams rows — the query context must stay live until the iterator
	// is fully consumed and closed, or the read truncates silently and the
	// lost-claim check below cancels jobs that still own their claims. Any
	// iteration failure makes the claims map non-authoritative: skip the
	// cancellation pass entirely rather than guess.
	qctx, release := dbTimeout()
	rows, err := d.pool.Query(qctx,
		`SELECT job_key, delivery_id, superseded FROM job_claims WHERE instance = $1`,
		d.instance)
	if err != nil {
		release()
		return
	}
	claims := make(map[string]claimRow)
	iterOK := true
	for rows.Next() {
		var c claimRow
		if err := rows.Scan(&c.key, &c.deliveryID, &c.superseded); err != nil {
			iterOK = false
			break
		}
		claims[c.key] = c
	}
	if rows.Err() != nil {
		iterOK = false
	}
	rows.Close()
	release()
	if !iterOK {
		return
	}

	// Decide cancellations against the snapshot, then re-lock and apply
	// only where the slot still holds the SAME state generation.
	type doomedState struct {
		key       string
		st        *localState
		supersede bool
	}
	var doomed []doomedState
	d.mu.Lock()
	for key, st := range snap {
		cur, ok := d.running[key]
		if !ok || cur != st {
			continue // slot finished or was reused — not ours to cancel
		}
		c, ok := claims[key]
		lost := !ok || c.superseded ||
			(c.deliveryID != "" && st.job.DeliveryID != "" && c.deliveryID != st.job.DeliveryID)
		if !lost {
			continue
		}
		delete(d.running, key)
		doomed = append(doomed, doomedState{key, st, ok && c.superseded})
	}
	d.mu.Unlock()

	// Cancels close contexts — non-blocking — but run them outside the
	// mutex anyway so job teardown can never interleave with lock order.
	for _, d2 := range doomed {
		for _, cancel := range d2.st.cancels {
			cancel()
		}
		if d2.supersede {
			// We observed the flag — clean up our own claim row.
			dctx, drelease := dbTimeout()
			_, _ = d.pool.Exec(dctx,
				`DELETE FROM job_claims WHERE job_key = $1 AND superseded`, d2.key)
			drelease()
		}
	}

	// A live claim with no queue row is orphaned — the owner died between
	// TryStart and Submit, or the row was otherwise lost. While it sits
	// there it drops every weaker-or-equal re-mention as a "duplicate", so
	// expire it once it's clearly too old to be mid-enqueue. Marking
	// superseded (not deleting) lets TryStart reclaim the slot; the sweep
	// below removes the corpse.
	sctx, srelease := dbTimeout()
	if _, err := d.pool.Exec(sctx, `
		UPDATE job_claims c SET superseded = true, superseded_at = now()
		WHERE NOT c.superseded
		  AND c.claimed_at < now() - $1 * interval '1 second'
		  AND NOT EXISTS (SELECT 1 FROM job_queue q WHERE q.job_key = c.job_key)`,
		d.orphanAge.Seconds()); err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("dedup reconcile: orphan claim sweep", "error", err)
	}
	srelease()

	// Owners that crashed leave superseded rows behind; bound them.
	cctx, crelease := dbTimeout()
	_, _ = d.pool.Exec(cctx, `
		DELETE FROM job_claims
		WHERE superseded AND superseded_at < now() - interval '10 minutes'`)
	crelease()
}

// OwnsPublication checks the live lease and supersession flag synchronously.
// The polling watcher is sufficient for cancellation during review, while a
// non-idempotent submission needs a current ownership check.
func (d *PostgresDedup) OwnsPublication(ctx context.Context, j domain.Review) (bool, error) {
	var owned bool
	err := d.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM job_claims c JOIN job_queue q USING (job_key)
			WHERE c.job_key = $1 AND c.instance = $2 AND c.delivery_id = $3
			  AND NOT c.superseded AND q.locked_by = $2
			  AND q.status = 'running' AND q.lease_until > clock_timestamp()
			  AND COALESCE(q.payload->>'DeliveryID', '') = $3
		)`, j.JobKey, d.instance, j.DeliveryID).Scan(&owned)
	return owned, err
}
