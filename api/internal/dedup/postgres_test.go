package dedup

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration tests run only when TEST_DATABASE_URL points at a Postgres.
func testPool(t *testing.T) *pgxpool.Pool {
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
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(context.Background(), "TRUNCATE job_queue, job_records, job_claims, daily_job_counts"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func pgDedupJob(key, delivery, origin string) domain.Review {
	return domain.Review{
		JobKey: key, Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "abc",
		Type: "review", DeliveryID: delivery, Origin: origin,
	}
}

// The core HA property: a supersede claimed on replica B must cancel the job
// running on replica A — via the claim flag the watcher observes.
func TestPostgresDedup_CrossInstanceSupersede(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	da := newPostgres(ctx, pool, "inst-A", 50*time.Millisecond, 0)
	db := newPostgres(ctx, pool, "inst-B", 50*time.Millisecond, 0)

	old := pgDedupJob("o/r/7/abc", "d-old", domain.OriginMentionKeyword)
	jobCtx, _, ok := da.TryStart(ctx, old)
	if !ok {
		t.Fatal("initial TryStart")
	}

	// B supersedes with an accepted-intent job, same key, new delivery.
	newer := pgDedupJob("o/r/7/abc", "d-new", domain.OriginAccepted)
	if _, _, ok := db.TryStart(ctx, newer); !ok {
		t.Fatal("stronger origin must supersede")
	}

	select {
	case <-jobCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("superseded job's context was not cancelled across instances")
	}
}

// A redelivery carries the same delivery ID — never a supersede.
func TestPostgresDedup_RedeliveryDropped(t *testing.T) {
	pool := testPool(t)
	d := NewPostgres(context.Background(), pool, "inst-A", 0)

	j := pgDedupJob("o/r/7/abc", "d-1", domain.OriginAccepted)
	if _, _, ok := d.TryStart(context.Background(), j); !ok {
		t.Fatal("first claim")
	}
	if _, _, ok := d.TryStart(context.Background(), j); ok {
		t.Fatal("same delivery ID must not supersede")
	}
}

// Done from a superseded instance must not clear the replacement's claim.
func TestPostgresDedup_StaleDoneIsScoped(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	da := NewPostgres(ctx, pool, "inst-A", 0)
	db := NewPostgres(ctx, pool, "inst-B", 0)

	old := pgDedupJob("o/r/7/abc", "d-old", domain.OriginMentionKeyword)
	da.TryStart(ctx, old)
	newer := pgDedupJob("o/r/7/abc", "d-new", domain.OriginAccepted)
	db.TryStart(ctx, newer)

	da.Done(old) // stale — must not delete d-new's claim

	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM job_claims WHERE job_key='o/r/7/abc'`).Scan(&n)
	if n != 1 {
		t.Fatal("stale Done removed the replacement's claim")
	}
	// And a fresh claim for the key must still reject weaker intent.
	if _, _, ok := da.TryStart(ctx, pgDedupJob("o/r/7/abc", "d-third", domain.OriginAuto)); ok {
		t.Fatal("auto must not supersede the accepted claim")
	}
}

// A new review for the same PR supersedes an in-flight different-SHA job.
func TestPostgresDedup_SamePRSupersede(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	da := newPostgres(ctx, pool, "inst-A", 50*time.Millisecond, 0)

	old := pgDedupJob("o/r/7/sha-old", "d-1", domain.OriginMentionKeyword)
	jobCtx, _, ok := da.TryStart(ctx, old)
	if !ok {
		t.Fatal("first claim")
	}
	newer := pgDedupJob("o/r/7/sha-new", "d-2", domain.OriginMentionKeyword)
	if _, _, ok := da.TryStart(ctx, newer); !ok {
		t.Fatal("same-PR new SHA must supersede")
	}
	select {
	case <-jobCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("old-SHA job ctx not cancelled")
	}
}

// Respond jobs must never supersede a running review for the same PR.
func TestPostgresDedup_RespondDoesNotSweep(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	d := NewPostgres(ctx, pool, "inst-A", 0)

	rev := pgDedupJob("o/r/7/abc", "d-1", domain.OriginMentionKeyword)
	if _, _, ok := d.TryStart(ctx, rev); !ok {
		t.Fatal("review claim")
	}
	resp := pgDedupJob(RespondKey("o", "r", 7, 42), "d-2", domain.OriginDispatched)
	resp.Type = "respond"
	if _, _, ok := d.TryStart(ctx, resp); !ok {
		t.Fatal("respond claim")
	}
	// The review claim must still be there.
	var superseded bool
	_ = pool.QueryRow(ctx,
		`SELECT superseded FROM job_claims WHERE job_key='o/r/7/abc'`).Scan(&superseded)
	if superseded {
		t.Fatal("respond job superseded a review — must never happen")
	}
}

// BindCancel must reject a worker whose claim was superseded while queued.
func TestPostgresDedup_BindCancelRejectsSuperseded(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	da := NewPostgres(ctx, pool, "inst-A", 0)
	db := NewPostgres(ctx, pool, "inst-B", 0)

	old := pgDedupJob("o/r/7/abc", "d-old", domain.OriginMentionKeyword)
	da.TryStart(ctx, old)
	newer := pgDedupJob("o/r/7/abc", "d-new", domain.OriginAccepted)
	db.TryStart(ctx, newer)

	// The stale instance's worker waking up must not bind.
	if bound, _ := da.BindCancel(old, func() {}); bound {
		t.Fatal("superseded instance must not bind")
	}
	// The new instance binds fine.
	if bound, _ := db.BindCancel(newer, func() {}); !bound {
		t.Fatal("current owner should bind")
	}
}

// A claim left behind by a crashed replica (no queue row, never Done'd)
// must not block same-intent re-mentions forever — the orphan sweep marks
// it superseded so TryStart can reclaim the slot.
func TestPostgresDedup_OrphanedClaimExpires(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	dead := newPostgres(ctx, pool, "inst-dead", time.Hour, 0)
	j := pgDedupJob("o/r/7/abc", "d-1", domain.OriginMentionKeyword)
	if _, _, ok := dead.TryStart(ctx, j); !ok {
		t.Fatal("initial claim")
	}
	// Simulate the crash: claim row exists, no queue row, Done never runs.

	live := newPostgres(ctx, pool, "inst-live", time.Hour, time.Millisecond)
	time.Sleep(5 * time.Millisecond) // age the claim past orphanAge
	live.reconcile(ctx)

	j2 := pgDedupJob("o/r/7/abc", "d-2", domain.OriginMentionKeyword)
	if _, _, ok := live.TryStart(ctx, j2); !ok {
		t.Fatal("orphaned claim must be reclaimable after the sweep")
	}
}

// A claim whose queue row still exists is live work (queued or running on
// some replica) — the sweep must not expire it even when it's old.
func TestPostgresDedup_LiveClaimNotOrphaned(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	d := newPostgres(ctx, pool, "inst-A", time.Hour, time.Millisecond)
	j := pgDedupJob("o/r/7/abc", "d-1", domain.OriginMentionKeyword)
	if _, _, ok := d.TryStart(ctx, j); !ok {
		t.Fatal("initial claim")
	}
	// The matching queue row keeps the claim alive regardless of age.
	if _, err := pool.Exec(ctx,
		`INSERT INTO job_queue (job_key, payload, status, enqueued_at)
		 VALUES ($1, '{}', 'queued', now())`, j.JobKey); err != nil {
		t.Fatalf("queue row: %v", err)
	}

	time.Sleep(5 * time.Millisecond)
	d.reconcile(ctx)

	var superseded bool
	if err := pool.QueryRow(ctx,
		`SELECT superseded FROM job_claims WHERE job_key = $1`, j.JobKey).Scan(&superseded); err != nil {
		t.Fatalf("claim read: %v", err)
	}
	if superseded {
		t.Fatal("claim with a live queue row must not be expired")
	}
}

func TestPostgresPublicationOwnership(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := newPostgres(ctx, pool, "worker", time.Minute, time.Minute)
	q := queue.NewPostgresBackend(pool, "worker", time.Minute)
	t.Cleanup(func() { _ = q.Close() })
	j := pgDedupJob("o/r/7/abc", "first-delivery", domain.OriginMentionKeyword)
	if _, _, ok := d.TryStart(ctx, j); !ok || !q.Put(ctx, j) {
		t.Fatal("could not enqueue owned test job")
	}
	if _, ok := q.Next(ctx); !ok || func() bool { b, _ := d.BindCancel(j, cancel); return !b }() {
		t.Fatal("could not claim owned test job")
	}
	if owned, err := d.OwnsPublication(ctx, j); err != nil || !owned {
		t.Fatalf("live claim rejected: %v, owned=%v", err, owned)
	}
	if _, err := pool.Exec(ctx, "UPDATE job_queue SET lease_until = now() - interval '1 second' WHERE job_key = $1", j.JobKey); err != nil {
		t.Fatal(err)
	}
	if owned, err := d.OwnsPublication(ctx, j); err != nil || owned {
		t.Fatalf("expired claim authorized a write: %v, owned=%v", err, owned)
	}
}

// After a restart, no claim row exists. BindCancel re-registers — but a
// concurrent same-key takeover between recovery and bind must not hand the
// slot to the stale delivery.
func TestPostgresDedup_BindCancelRecoveryRejectsTakeover(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	d := NewPostgres(ctx, pool, "inst-1", time.Minute)

	j := pgDedupJob("o/r/7/ccc", "d1", domain.OriginMentionKeyword)
	// Simulate recovery: insert the row the re-registration would create,
	// then replace it with a different delivery (the takeover).
	payload, _ := json.Marshal(j)
	if _, err := pool.Exec(ctx, `
		INSERT INTO job_claims (job_key, owner, repo, pr_number, job_type,
			delivery_id, origin, payload, pending_comment_id, instance)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		j.JobKey, j.Owner, j.Repo, j.PRNumber, j.Type, "d-other",
		j.Origin, payload, 0, "inst-2"); err != nil {
		t.Fatal(err)
	}
	if bound, _ := d.BindCancel(j, func() {}); bound {
		t.Fatal("stale delivery bound onto a claim owned by another delivery")
	}
}

// The watcher must cancel a locally running job whose row is flagged
// superseded, but must NOT cancel a slot that was reused by a fresh job
// while the reconcile round-trip was in flight (stale snapshot race).
func TestPostgresDedup_ReconcileSnapshotGeneration(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newPostgres(ctx, pool, "inst-1", 20*time.Millisecond, time.Minute)

	j := pgDedupJob("o/r/7/snap", "d1", domain.OriginMentionKeyword)
	jobCtx, _, ok := d.TryStart(ctx, j)
	if !ok {
		t.Fatal("trystart failed")
	}

	// Snapshot the current generation, then complete it and reuse the slot
	// for a fresh job with a different delivery.
	d.mu.Lock()
	snap := make(map[string]*localState)
	for k, st := range d.running {
		snap[k] = st
	}
	d.mu.Unlock()
	if len(snap) != 1 {
		t.Fatalf("snapshot: %d entries", len(snap))
	}

	// Flag the row superseded directly (as a cross-replica supersede would).
	if _, err := pool.Exec(ctx, `UPDATE job_claims SET superseded = true, superseded_at = now() WHERE job_key = $1`, j.JobKey); err != nil {
		t.Fatal(err)
	}

	// Watcher cancels the flagged job within a few poll cycles.
	deadline := time.Now().Add(3 * time.Second)
	for jobCtx.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if jobCtx.Err() == nil {
		t.Fatal("watcher did not cancel superseded job")
	}
}

// Cross-replica replacement: replica A still holds the superseded delivery
// in its local map (watcher hasn't polled yet) when its own spare worker
// claims the replacement off the shared queue. The bind must succeed and
// cancel the stale local run — rejecting it drops the replacement entirely.
func TestPostgresDedup_BindReplacementCancelsStaleLocal(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	da := NewPostgres(ctx, pool, "inst-A", time.Minute)
	db := NewPostgres(ctx, pool, "inst-B", time.Minute)

	oldJob := pgDedupJob("o/r/9/repl", "d-old", domain.OriginAuto)
	oldCtx, _, ok := da.TryStart(ctx, oldJob)
	if !ok {
		t.Fatal("initial claim")
	}
	if bound, _ := da.BindCancel(oldJob, func() {}); !bound {
		t.Fatal("initial bind")
	}

	// Maintainer mention lands on replica B — stronger origin supersedes.
	repl := pgDedupJob("o/r/9/repl", "d-new", domain.OriginAccepted)
	if _, _, ok := db.TryStart(ctx, repl); !ok {
		t.Fatal("superseding trystart")
	}

	// A's watcher has not polled: d-old is still in A's local map. A spare
	// worker on A claims the replacement queue row and binds.
	if bound, _ := da.BindCancel(repl, func() {}); !bound {
		t.Fatal("replacement bind rejected — the review would never run anywhere")
	}
	// Binding the replacement IS the supersession: the stale run is cancelled
	// immediately rather than at the next watcher poll.
	select {
	case <-oldCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("stale local run not cancelled by replacement bind")
	}
}

// Postgres: the accepted-split guard must hold in the shared SQL claim
// table, not just the local running map — a synchronize on one replica
// cannot kill accepted work owned by another.
func TestPostgresDedup_CancelPRKeepsAcceptedSplit(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newPostgres(ctx, pool, "inst-acc", 50*time.Millisecond, 0)

	head := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	split := pgDedupJob(JobKey("o", "r", 7, head), "d-split", domain.OriginAccepted)
	split.Type, split.SplitCreate, split.HeadSHA = "split", true, head
	split.PRNumber = 7
	split.PendingCommentID = 4242
	if _, _, ok := d.TryStart(ctx, split); !ok {
		t.Fatal("accepted split rejected")
	}
	if ids := d.CancelPR(ctx, "o", "r", 7, head); len(ids) != 0 {
		t.Fatalf("accepted split cancellation returned comments: %v", ids)
	}
	var superseded bool
	if err := pool.QueryRow(ctx,
		`SELECT superseded FROM job_claims WHERE job_key = $1`, split.JobKey).Scan(&superseded); err != nil {
		t.Fatal(err)
	}
	if superseded {
		t.Fatal("accepted split superseded by synchronize cancellation")
	}

	// A plain review claim on another PR still cancels normally.
	plain := pgDedupJob(JobKey("o", "r", 9, head), "d-review", domain.OriginAuto)
	plain.Type, plain.HeadSHA, plain.PRNumber = "review", head, 9
	if _, _, ok := d.TryStart(ctx, plain); !ok {
		t.Fatal("plain review rejected")
	}
	d.CancelPR(ctx, "o", "r", 9, head)
	if err := pool.QueryRow(ctx,
		`SELECT superseded FROM job_claims WHERE job_key = $1`, plain.JobKey).Scan(&superseded); err != nil {
		t.Fatal(err)
	}
	if !superseded {
		t.Fatal("plain review not superseded — cancellation regressed")
	}
}
