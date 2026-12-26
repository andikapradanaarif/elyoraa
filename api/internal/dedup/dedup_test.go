package dedup

import (
	"context"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
)

func TestDedup(t *testing.T) {
	d := New()
	j1 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: JobKey("o", "r", 1, "abc123")}

	ctx1, _, ok := d.TryStart(context.Background(), j1)
	if !ok {
		t.Fatalf("first TryStart should succeed")
	}

	_, _, ok = d.TryStart(context.Background(), j1)
	if ok {
		t.Fatalf("duplicate TryStart should fail")
	}

	j2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "def456", JobKey: JobKey("o", "r", 1, "def456"), PendingCommentID: 42}
	_, got, ok := d.TryStart(context.Background(), j2)
	if !ok {
		t.Fatalf("replacement TryStart should succeed")
	}
	if got.PendingCommentID != 42 {
		t.Fatalf("new job should keep its own pending comment")
	}
	if d.Active() != 1 {
		t.Fatalf("expected 1 active, got %d", d.Active())
	}

	// The previous job context should be cancelled.
	select {
	case <-ctx1.Done():
		// ok
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("replacement should cancel previous job context")
	}

	d.Done(*got)
	if d.Active() != 0 {
		t.Fatalf("expected 0 active after Done, got %d", d.Active())
	}
}

// TestCanSupersedeTable pins the origin-strength supersession rule: a job
// supersedes the in-flight job on its key iff its origin ranks
// stronger-or-equal and the delivery ID differs. Automated work (auto)
// never supersedes.
func TestCanSupersedeTable(t *testing.T) {
	mk := func(typ, origin, delivery string) *domain.Review {
		return &domain.Review{Type: typ, Origin: origin, DeliveryID: delivery}
	}
	cases := []struct {
		name string
		cur  *domain.Review
		n    *domain.Review
		want bool
	}{
		// Redelivery: same delivery ID is a duplicate, never a supersede.
		{"redelivery same id", mk("review", domain.OriginAccepted, "d1"), mk("review", domain.OriginAccepted, "d1"), false},
		{"empty cur id can be superseded", mk("split", domain.OriginMentionKeyword, ""), mk("review", domain.OriginMentionKeyword, "d1"), true},

		// Automated work never supersedes — including a same-key auto
		// split hitting a gate that already became a review.
		{"auto review vs auto review", mk("review", domain.OriginAuto, "d1"), mk("review", domain.OriginAuto, "d2"), false},
		{"auto split vs auto review", mk("review", domain.OriginAuto, "d1"), mk("split", domain.OriginAuto, "d2"), false},
		{"auto review vs auto split", mk("split", domain.OriginAuto, "d1"), mk("review", domain.OriginAuto, "d2"), false},
		{"auto split vs gate", mk("gate", domain.OriginAuto, "d1"), mk("split", domain.OriginAuto, "d2"), false},

		// Keyword intent beats automated work.
		{"keyword review vs auto gate", mk("gate", domain.OriginAuto, "d1"), mk("review", domain.OriginMentionKeyword, "d2"), true},
		{"keyword review vs auto split", mk("split", domain.OriginAuto, "d1"), mk("review", domain.OriginMentionKeyword, "d2"), true},
		{"keyword review vs dispatched review", mk("review", domain.OriginDispatched, "d1"), mk("review", domain.OriginMentionKeyword, "d2"), false},

		// Dispatched (router/agent or exact slash command).
		{"dispatched review vs gate", mk("gate", domain.OriginAuto, "d1"), mk("review", domain.OriginDispatched, "d2"), true},
		{"dispatched split vs auto split", mk("split", domain.OriginAuto, "d1"), mk("split", domain.OriginDispatched, "d2"), true},
		{"dispatched review vs keyword split", mk("split", domain.OriginMentionKeyword, "d1"), mk("review", domain.OriginDispatched, "d2"), true},
		{"dispatched vs dispatched", mk("split", domain.OriginDispatched, "d1"), mk("review", domain.OriginDispatched, "d2"), true},
		{"empty type is review cur", mk("", domain.OriginDispatched, "d1"), mk("review", domain.OriginDispatched, "d2"), false},
		{"empty type is review new", mk("review", domain.OriginDispatched, "d1"), mk("", domain.OriginDispatched, "d2"), false},
		{"dispatched vs accepted", mk("split", domain.OriginAccepted, "d1"), mk("review", domain.OriginDispatched, "d2"), false},

		// Acceptance is the strongest intent.
		{"accepted split vs auto proposal", mk("split", domain.OriginAuto, "d1"), mk("split", domain.OriginAccepted, "d2"), true},
		{"accepted split vs auto review", mk("review", domain.OriginAuto, "d1"), mk("split", domain.OriginAccepted, "d2"), true},
		{"keyword review vs accepted split", mk("split", domain.OriginAccepted, "d1"), mk("review", domain.OriginMentionKeyword, "d2"), false},

		// Issue analyses and respond jobs sit outside the origin table.
		{"issue never superseded", mk("issue", domain.OriginMentionKeyword, "d1"), mk("issue", domain.OriginAccepted, "d2"), false},
		{"respond vs review keyspace", mk("respond", "", "d1"), mk("review", domain.OriginAccepted, "d2"), false},
	}
	for _, tc := range cases {
		if got := canSupersede(tc.cur, tc.n); got != tc.want {
			t.Errorf("%s: canSupersede=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDedupSplitSupersede(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc123")
	split := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d1", PendingCommentID: 9}

	ctxS, _, ok := d.TryStart(context.Background(), split)
	if !ok {
		t.Fatal("split job should register")
	}

	// A second automated split for the same key is a plain duplicate — dropped.
	dup := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), dup); ok {
		t.Fatal("duplicate split should be dropped")
	}

	// An explicit review request supersedes the pending split proposal.
	review := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		DeliveryID: "d3", Origin: domain.OriginMentionKeyword}
	_, got, ok := d.TryStart(context.Background(), review)
	if !ok {
		t.Fatal("review should supersede a pending split job")
	}
	if got.PendingCommentID != 9 {
		t.Fatalf("review should inherit the pending comment, got %d", got.PendingCommentID)
	}
	select {
	case <-ctxS.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("supersede should cancel the split job's context")
	}

	// The stale split instance must not bind over the new job's slot.
	if bound, _ := d.BindCancel(split, func() {}); bound {
		t.Fatal("superseded split instance should not bind")
	}
	if bound, _ := d.BindCancel(*got, func() {}); !bound {
		t.Fatal("superseding review should bind")
	}

	// The stale instance's Done must not clear the new job's slot.
	d.Done(split)
	if d.Active() != 1 {
		t.Fatalf("stale Done should not clear new job, active=%d", d.Active())
	}
	d.Done(*got)
	if d.Active() != 0 {
		t.Fatalf("expected 0 active, got %d", d.Active())
	}
}

func TestDedupSplitCreateSupersedesProposal(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc123")
	propose := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d1", PendingCommentID: 9}

	ctxS, _, ok := d.TryStart(context.Background(), propose)
	if !ok {
		t.Fatal("split proposal should register")
	}

	// An accepted proposal supersedes its own pending proposal for the same
	// SHA — "create the issues" must not be dropped as a duplicate while
	// the proposal job is still running.
	create := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", SplitCreate: true, Origin: domain.OriginAccepted, DeliveryID: "d2"}
	_, got, ok := d.TryStart(context.Background(), create)
	if !ok {
		t.Fatal("split-create should supersede a pending proposal")
	}
	if got.PendingCommentID != 9 {
		t.Fatalf("split-create should inherit the pending comment, got %d", got.PendingCommentID)
	}
	select {
	case <-ctxS.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("supersede should cancel the proposal's context")
	}

	// But a proposal must never displace a running create job.
	propose2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d3"}
	if _, _, ok := d.TryStart(context.Background(), propose2); ok {
		t.Fatal("proposal must not supersede a running split-create job")
	}
	// Nor may another acceptance replace it mid-creation — re-running
	// issue creation risks duplicates.
	create2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", SplitCreate: true, Origin: domain.OriginAccepted, DeliveryID: "d4"}
	if _, _, ok := d.TryStart(context.Background(), create2); ok {
		t.Fatal("a second acceptance must not supersede a running split-create job")
	}
}

func TestDedupRespondDoesNotCancelReview(t *testing.T) {
	d := New()
	review := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123",
		JobKey: JobKey("o", "r", 1, "abc123"), DeliveryID: "d1"}

	ctxR, _, ok := d.TryStart(context.Background(), review)
	if !ok {
		t.Fatal("review should register")
	}

	// A respond job on the same PR gets its own slot — it must not cancel
	// the running review, and two mentions must both run.
	resp := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: RespondKey("o", "r", 1, 7001), Type: "respond", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), resp); !ok {
		t.Fatal("respond job should register alongside a running review")
	}
	resp2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: RespondKey("o", "r", 1, 7002), Type: "respond", DeliveryID: "d3"}
	if _, _, ok := d.TryStart(context.Background(), resp2); !ok {
		t.Fatal("a second mention should get its own slot")
	}
	if d.Active() != 3 {
		t.Fatalf("expected 3 active jobs, got %d", d.Active())
	}
	select {
	case <-ctxR.Done():
		t.Fatal("respond jobs must not cancel a running review")
	case <-time.After(50 * time.Millisecond):
	}

	// A normal job for a new SHA cancels same-PR jobs but not respond keys.
	review2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "def456",
		JobKey: JobKey("o", "r", 1, "def456"), DeliveryID: "d4"}
	if _, _, ok := d.TryStart(context.Background(), review2); !ok {
		t.Fatal("new-sha review should register")
	}
	if d.Active() != 3 {
		t.Fatalf("expected 3 active jobs (respond keys survive), got %d", d.Active())
	}
}

func TestDedupRespondSupersedeOnEdit(t *testing.T) {
	d := New()
	key := RespondKey("o", "r", 1, 7001)
	first := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: key, Type: "respond", DeliveryID: "d1"}

	ctx1, _, ok := d.TryStart(context.Background(), first)
	if !ok {
		t.Fatal("first respond job should register")
	}

	// An edited comment reuses the trigger ID → same key → the newer text
	// wins.
	edit := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: key, Type: "respond", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), edit); !ok {
		t.Fatal("edited comment should supersede the in-flight respond job")
	}
	select {
	case <-ctx1.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("edit should cancel the previous respond context")
	}
}

func TestDedupRespondRedeliveryDropped(t *testing.T) {
	d := New()
	key := RespondKey("o", "r", 1, 7001)
	first := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: key, Type: "respond", DeliveryID: "d1"}

	ctx1, _, ok := d.TryStart(context.Background(), first)
	if !ok {
		t.Fatal("first respond job should register")
	}

	// GitHub redelivery reuses the delivery GUID — a duplicate of an
	// in-flight job must be dropped, not restarted. Without the delivery-ID
	// check the redelivery would cancel the running job, then the stale
	// run's Done() could clear the replacement's slot.
	dup := domain.Review{Owner: "o", Repo: "r", PRNumber: 1,
		JobKey: key, Type: "respond", DeliveryID: "d1"}
	if _, _, ok := d.TryStart(context.Background(), dup); ok {
		t.Fatal("respond redelivery with the same delivery ID must be dropped")
	}
	select {
	case <-ctx1.Done():
		t.Fatal("redelivery must not cancel the in-flight job")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestDedupGateSupersededByExplicitRequest(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc123")
	gate := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "gate", DeliveryID: "d1", PendingCommentID: 7}

	ctxG, _, ok := d.TryStart(context.Background(), gate)
	if !ok {
		t.Fatal("gate job should register")
	}

	// A duplicate gate for the same SHA is just a duplicate — dropped.
	gateDup := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "gate", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), gateDup); ok {
		t.Fatal("duplicate gate should be dropped")
	}

	// A mention-dispatched review for the same SHA supersedes the triage —
	// the human's explicit request must not be swallowed mid-triage.
	review := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		DeliveryID: "d3", Origin: domain.OriginDispatched}
	_, got, ok := d.TryStart(context.Background(), review)
	if !ok {
		t.Fatal("explicit review should supersede a running gate")
	}
	if got.PendingCommentID != 7 {
		t.Fatalf("review should inherit the pending comment, got %d", got.PendingCommentID)
	}
	select {
	case <-ctxG.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("supersede should cancel the gate's context")
	}
}

// TestDedupGateTransitionUpdatesSlot covers review.go's UpdateJob call: once
// a gate verdict transitions the job to a review, the slot's type changes and
// supersession rules must see the review — a mere automated split must not
// kill it, while explicit intent still can.
func TestDedupGateTransitionUpdatesSlot(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc123")
	gate := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "gate", DeliveryID: "d1"}

	if _, _, ok := d.TryStart(context.Background(), gate); !ok {
		t.Fatal("gate job should register")
	}

	// Gate verdict says "review" — Process syncs the dedup slot.
	d.UpdateJob(key, func(sj *domain.Review) { sj.Type = "review" })

	// An automated split (pull_request re-delivery, stale enqueue) must not
	// replace the review the gate committed to.
	autoSplit := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), autoSplit); ok {
		t.Fatal("automated split must not supersede a gate-turned-review")
	}

	// Explicit intent still can.
	dispatched := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", Origin: domain.OriginAccepted, SplitCreate: true, DeliveryID: "d3"}
	if _, _, ok := d.TryStart(context.Background(), dispatched); !ok {
		t.Fatal("accepted split should supersede a gate-turned-review")
	}
}

func TestDedupSplitDoesNotSupersedeReview(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc123")
	review := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		DeliveryID: "d1", Origin: domain.OriginMentionKeyword}
	if _, _, ok := d.TryStart(context.Background(), review); !ok {
		t.Fatal("review should register")
	}
	// An automated split job must not displace an in-flight review for the
	// same SHA.
	split := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc123", JobKey: key,
		Type: "split", DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), split); ok {
		t.Fatal("split must not supersede a running review")
	}
}

// TryStart must hand out an independent copy: enqueue-time mutations of the
// returned job (ack fields, pending comment, check run) race with locked
// UpdateJob/reads of the stored claim unless the two objects are distinct.
func TestTryStartReturnedCopyIsIndependent(t *testing.T) {
	d := New()
	j := domain.Review{JobKey: "o/r/1/abc", Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc"}
	_, got, ok := d.TryStart(t.Context(), j)
	if !ok {
		t.Fatal("TryStart rejected fresh job")
	}
	got.PendingCommentID = 42
	got.AckReactionID = 7

	var seen int64
	d.UpdateJob(j.JobKey, func(stored *domain.Review) {
		seen = stored.PendingCommentID
		stored.PendingCommentID = 42
		stored.AckReactionID = 7
	})
	if seen != 0 {
		t.Fatalf("returned job aliases stored claim: stored pending comment %d", seen)
	}
	d.UpdateJob(j.JobKey, func(stored *domain.Review) {
		if stored.PendingCommentID != 42 || stored.AckReactionID != 7 {
			t.Errorf("UpdateJob mutation lost: %+v", stored)
		}
	})

	// Concurrent mutation of the returned copy and locked updates must not
	// race; run under -race to catch aliasing regressions.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			got.CheckRunID = int64(i)
			got.AckReactionID = int64(i)
		}
	}()
	for range 200 {
		d.UpdateJob(j.JobKey, func(stored *domain.Review) {
			stored.CheckRunID++
		})
	}
	<-done
	d.Done(j)
}

// A job recovered from a durable queue after a restart binds into an empty
// tracker. It must still be fully tracked: supersedeable, cancellable, and
// able to hand off its pending comment — all of which read st.job, which
// used to stay nil.
func TestBindCancelRecoveredJobIsTracked(t *testing.T) {
	d := New()
	key := JobKey("o", "r", 1, "abc")
	recovered := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "abc", JobKey: key,
		Type: "review", Origin: domain.OriginDispatched, DeliveryID: "d1", PendingCommentID: 42}

	// Simulate a restart: nothing in the tracker, worker picks the job from
	// the durable queue and binds.
	cancelled := false
	if bound, _ := d.BindCancel(recovered, func() { cancelled = true }); !bound {
		t.Fatal("recovered job should bind")
	}

	// UpdateJob must mutate the recovered record (nil job used to skip it).
	d.UpdateJob(key, func(j *domain.Review) { j.Type = "split" })

	// A fresh mention for a newer head supersedes same-PR work: the
	// recovered job's cancel fires and its PendingCommentID hands off.
	next := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "def", JobKey: JobKey("o", "r", 1, "def"),
		Type: "review", Origin: domain.OriginDispatched, DeliveryID: "d2"}
	_, got, ok := d.TryStart(context.Background(), next)
	if !ok {
		t.Fatal("superseding job should start")
	}
	if got.PendingCommentID != 42 {
		t.Fatalf("pending comment handoff lost: got %d, want 42", got.PendingCommentID)
	}
	if !cancelled {
		t.Fatal("recovered job was not cancelled by supersession")
	}
}

// A superseded key's tombstone must survive the first instance's Done while
// another instance of the same key is still queued — otherwise the queued
// duplicate binds and runs work the supersede already killed.
func TestTombstoneSurvivesFirstInstanceDone(t *testing.T) {
	d := New()
	keyA := JobKey("o", "r", 1, "aaa")
	a1 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "aaa", JobKey: keyA,
		Type: "review", Origin: domain.OriginMentionKeyword, DeliveryID: "d1"}
	if _, _, ok := d.TryStart(context.Background(), a1); !ok {
		t.Fatal("first instance should start")
	}

	// A stronger-intent job for a newer head supersedes everything on the PR.
	b := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "bbb", JobKey: JobKey("o", "r", 1, "bbb"),
		Type: "review", Origin: domain.OriginAccepted, DeliveryID: "d2"}
	if _, _, ok := d.TryStart(context.Background(), b); !ok {
		t.Fatal("superseding job should start")
	}

	// The running superseded instance finishes. A second copy of keyA —
	// still sitting in the durable queue — must remain unbindable.
	d.Done(a1)
	a2 := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "aaa", JobKey: keyA,
		Type: "review", Origin: domain.OriginMentionKeyword, DeliveryID: "d3"}
	if bound, _ := d.BindCancel(a2, func() {}); bound {
		t.Fatal("queued duplicate of superseded key must not bind")
	}

	// Only a fresh TryStart for that exact key lifts the tombstone.
	if _, _, ok := d.TryStart(context.Background(), a2); !ok {
		t.Fatal("fresh TryStart should reclaim the key")
	}
}

func TestTombstonesAreBounded(t *testing.T) {
	d := New()
	for i := 0; i < maxTombstones+50; i++ {
		key := JobKey("o", "r", 1+i, "sha")
		j := domain.Review{Owner: "o", Repo: "r", PRNumber: 1 + i, HeadSHA: "sha", JobKey: key,
			Type: "review", Origin: domain.OriginMentionKeyword, DeliveryID: "d"}
		if _, _, ok := d.TryStart(context.Background(), j); !ok {
			t.Fatal("job should start")
		}
		// Supersede each with stronger intent on a newer head.
		n := domain.Review{Owner: "o", Repo: "r", PRNumber: 1 + i, HeadSHA: "sha2", JobKey: JobKey("o", "r", 1+i, "sha2"),
			Type: "review", Origin: domain.OriginAccepted, DeliveryID: "d2"}
		if _, _, ok := d.TryStart(context.Background(), n); !ok {
			t.Fatal("supersede should start")
		}
	}
	d.mu.Lock()
	n := len(d.replaced)
	d.mu.Unlock()
	if n > maxTombstones {
		t.Fatalf("tombstones unbounded: %d > %d", n, maxTombstones)
	}
}

func TestCancelPRCancelsStaleHeadOnly(t *testing.T) {
	d := New()
	owner, repo, pr := "o", "r", 7
	mk := func(sha, delivery string) domain.Review {
		return domain.Review{Owner: owner, Repo: repo, PRNumber: pr, HeadSHA: sha, JobKey: JobKey(owner, repo, pr, sha), DeliveryID: delivery}
	}
	stale := mk("oldsha", "d1")
	current := mk("newsha", "d2")
	if _, _, ok := d.TryStart(t.Context(), stale); !ok {
		t.Fatal("stale job rejected")
	}
	bound, err := d.BindCancel(stale, func() {})
	if err != nil || !bound {
		t.Fatal("stale job did not bind")
	}
	// The current-head job is a different key — both can be "in flight"
	// briefly when a push lands mid-review.
	if _, _, ok := d.TryStart(t.Context(), current); !ok {
		t.Fatal("current job rejected")
	}
	if _, err := d.BindCancel(current, func() {}); err != nil {
		t.Fatal(err)
	}
	// Cancellation is keyed by the exact superseded (before) head.
	d.CancelPR(t.Context(), owner, repo, pr, "oldsha")
	// The stale job is tombstoned: a queued instance of it can never bind.
	if bound, err := d.BindCancel(stale, func() {}); err != nil || bound {
		t.Fatalf("stale job still bindable after synchronize: bound=%v err=%v", bound, err)
	}
	// The current-head job is untouched.
	if bound, err := d.BindCancel(current, func() {}); err != nil || !bound {
		t.Fatal("current-head job cancelled by synchronize")
	}
	// A cancellation keyed by anything else — including the new head —
	// touches nothing.
	if ids := d.CancelPR(t.Context(), owner, repo, pr, "newsha"); len(ids) != 0 {
		t.Fatal("cancel keyed by the new head cancelled jobs")
	}
}

func TestCancelPRExactHeadNeverKillsNewerReview(t *testing.T) {
	// A late, out-of-order synchronize for commit B must not cancel the
	// in-flight review of newer commit C.
	d := New()
	owner, repo, pr := "o", "r", 7
	jobC := domain.Review{Owner: owner, Repo: repo, PRNumber: pr, HeadSHA: "commitC", JobKey: JobKey(owner, repo, pr, "commitC"), DeliveryID: "d-c"}
	if _, _, ok := d.TryStart(t.Context(), jobC); !ok {
		t.Fatal("job C rejected")
	}
	cancelled := false
	if bound, err := d.BindCancel(jobC, func() { cancelled = true }); err != nil || !bound {
		t.Fatal("job C did not bind")
	}
	// The event says "before: B, after: B'" — B is what gets cancelled, not C.
	d.CancelPR(t.Context(), owner, repo, pr, "commitB")
	if cancelled {
		t.Fatal("late synchronize cancelled the newer review")
	}
	if bound, err := d.BindCancel(jobC, func() {}); err != nil || !bound {
		t.Fatal("job C tombstoned by unrelated cancellation")
	}
}

func TestCancelPRReturnsPendingCommentID(t *testing.T) {
	d := New()
	j := domain.Review{Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "a", JobKey: JobKey("o", "r", 7, "a"), DeliveryID: "d", PendingCommentID: 4242}
	if _, _, ok := d.TryStart(t.Context(), j); !ok {
		t.Fatal("rejected")
	}
	ids := d.CancelPR(t.Context(), "o", "r", 7, "a")
	if len(ids) != 1 || ids[0] != 4242 {
		t.Fatalf("pending comment id not returned: %v", ids)
	}
}

func TestBindCancelErrorIsNotSupersession(t *testing.T) {
	// The in-memory implementation has no failure mode — the contract is
	// structural: callers must distinguish (false, nil) from (false, err).
	d := New()
	j := domain.Review{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "x", JobKey: JobKey("o", "r", 1, "x")}
	if _, _, ok := d.TryStart(t.Context(), j); !ok {
		t.Fatal("rejected")
	}
	bound, err := d.BindCancel(j, func() {})
	if err != nil || !bound {
		t.Fatalf("healthy bind failed: bound=%v err=%v", bound, err)
	}
	// Genuine supersession returns (false, nil) — no error.
	d.CancelPR(t.Context(), "o", "r", 1, "x")
	bound, err = d.BindCancel(j, func() {})
	if err != nil || bound {
		t.Fatalf("superseded bind: bound=%v err=%v", bound, err)
	}
}

// Accepted work must survive a synchronize cancellation: a human approved
// the split's issue creation and a push race must not silently drop it.
func TestCancelPRKeepsAcceptedSplit(t *testing.T) {
	d := New()
	head := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	split := domain.Review{
		Type: "split", Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: head,
		JobKey: JobKey("o", "r", 7, head), DeliveryID: "d-split",
		SplitCreate: true, Origin: domain.OriginAccepted,
		PendingCommentID: 4242,
	}
	if _, _, ok := d.TryStart(context.Background(), split); !ok {
		t.Fatal("accepted split rejected")
	}
	cancelled := false
	if bound, err := d.BindCancel(split, func() { cancelled = true }); err != nil || !bound {
		t.Fatal("accepted split did not bind")
	}
	if ids := d.CancelPR(context.Background(), "o", "r", 7, head); len(ids) != 0 {
		t.Fatalf("accepted split cancellation returned comments: %v", ids)
	}
	if cancelled {
		t.Fatal("accepted split was cancelled by synchronize")
	}
	// The claim is still live: a redelivery cannot take it over.
	if _, _, ok := d.TryStart(context.Background(), split); ok {
		t.Fatal("cancelled claim allowed a duplicate takeover")
	}

	// A plain review job on the same key shape still cancels normally.
	plain := domain.Review{
		Type: "review", Owner: "o", Repo: "r", PRNumber: 9, HeadSHA: head,
		JobKey: JobKey("o", "r", 9, head), DeliveryID: "d-review",
	}
	if _, _, ok := d.TryStart(context.Background(), plain); !ok {
		t.Fatal("plain review rejected")
	}
	plainCancelled := false
	if bound, err := d.BindCancel(plain, func() { plainCancelled = true }); err != nil || !bound {
		t.Fatal("plain review did not bind")
	}
	d.CancelPR(context.Background(), "o", "r", 9, head)
	if !plainCancelled {
		t.Fatal("plain review was not cancelled — cancellation regressed")
	}
}
