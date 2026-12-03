package store

import (
	"context"
	"testing"
	"time"
)

// iter-0229 F (b), iter-0227 item 17: the claim fixes its deadline (claimRepairRangeOn: now + the
// lifecycle cap; RunServiceRepairSlice: the slice's) before claimRepairRangeBounded checks it. A
// stall between the two used to come back as (false, nil) — "the queue is empty" — so neither a
// caller nor a test could tell a refusal for the budget from an empty queue, and RunServiceSlice
// went on to the forward pass with a repair backlog still pending. A deadline already past when the
// claim starts is that stall made total: the claim must refuse for its budget, in the shape every
// other budget refusal has, and claim nothing.
func TestAClaimPastItsDeadlineIsABudgetRefusal(t *testing.T) {
	st, ctx := declStore(t)
	f := adoptedService(t, st, ctx)
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	if err := st.EnqueueRepairRange(ctx, f.projectID, f.serviceID, base, base.Add(10*time.Minute), ReasonBackfill); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var rangeID string
	if err := st.pool.QueryRow(ctx,
		`SELECT id FROM service_repair_ranges WHERE service_id=$1`, f.serviceID).Scan(&rangeID); err != nil {
		t.Fatalf("find range: %v", err)
	}
	statements := countSliceStatements(t)
	assertRefused := func(what string, ok bool, err error) {
		t.Helper()
		if ok {
			t.Fatalf("%s: claimed a range past its deadline", what)
		}
		if err == nil {
			t.Fatalf("%s: a claim past its deadline answered no work and no error — \"nothing to claim\" "+
				"on a pending queue — instead of a budget refusal", what)
		}
		if !isBudgetRefusal(err) {
			t.Fatalf("%s: %v — not a budget refusal (errSliceBudget, a context deadline or 57014)", what, err)
		}
		if !sliceRefusalIsOurs(claimRefusals, false, statements.Load(), err) {
			t.Fatalf("%s: %v after %d statements — the slice rules do not take it for the claim's refusal",
				what, err, statements.Load())
		}
		if n := statements.Load(); n != 0 {
			t.Fatalf("%s: %d statements sent past the deadline, want none", what, n)
		}
		if state, _ := rangeState(t, st, ctx, rangeID); state != "pending" {
			t.Fatalf("%s: range state %q, want pending — a refused claim takes nothing", what, state)
		}
	}

	statements.Store(0)
	_, ok, err := st.claimRepairRangeBounded(ctx, st.pool, time.Now().Add(-time.Millisecond))
	assertRefused("claimRepairRangeBounded", ok, err)

	// The fenced entry the scheduler calls hands the refusal on, so its caller counts and logs it as
	// a failed slice, never as an empty queue.
	ls, won, err := longLivedLeaderForTest(t, st, ctx, time.Now().UnixNano(), LeaderHolderScheduler)
	if err != nil || !won {
		t.Fatalf("leader session: %v ok=%v", err, won)
	}
	statements.Store(0)
	worked, err := ls.RunServiceRepairSlice(ctx, time.Now().Add(-time.Millisecond))
	assertRefused("RunServiceRepairSlice", worked, err)

	// A live deadline still claims: the range is taken, and the refusal above was the deadline's.
	r, ok, err := claimWithinBudget(t, st, ctx, st.pool)
	if err != nil || !ok || r.ID != rangeID {
		t.Fatalf("claim within the deadline: ok=%v err=%v id=%q, want %q", ok, err, r.ID, rangeID)
	}
}

// The other half of the distinction: an empty queue claimed within its deadline is still no work
// and no error — the scheduler's "empty" — and not a refusal: on the pool, and through a fenced
// opening (FR-049).
func TestAnEmptyQueueWithinTheDeadlineIsNoWorkAndNoError(t *testing.T) {
	st, ctx := declStore(t)
	var ok bool
	err := untilWithinBudget(t, ctx, lifecycleWriteBound, func(ctx context.Context) error {
		var err error
		_, ok, err = st.claimRepairRangeOn(ctx, st.pool)
		return err
	})
	if err != nil || ok {
		t.Fatalf("an empty queue: ok=%v err=%v, want no work and no error", ok, err)
	}
	ls, won, err := longLivedLeaderForTest(t, st, ctx, time.Now().UnixNano(), LeaderHolderScheduler)
	if err != nil || !won {
		t.Fatalf("leader session: %v ok=%v", err, won)
	}
	err = untilWithinBudget(t, ctx, lifecycleWriteBound, func(ctx context.Context) error {
		var err error
		ok, err = ls.RunServiceRepairSlice(ctx, time.Now().Add(lifecycleWriteBound))
		return err
	})
	if err != nil || ok {
		t.Fatalf("an empty queue through a fenced opening: ok=%v err=%v, want no work and no error", ok, err)
	}
}
