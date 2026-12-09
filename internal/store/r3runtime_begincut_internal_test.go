package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// iter-0232 round 3 (D-0297), P2-7: round 2 made a statement that its own deadline cut at the SOCKET
// the deadline it is (cutByOwnDeadline), for the deadline envelope's statements and the fenced
// opening — but not for the transaction STARTS under an own deadline outside those: the BEGIN of a
// maintenance preview (previewMutationOf) and the BEGIN of an unfenced envelope (beginEnvelope on a
// pool or a connection, as boundedLifecycleExec opens its write). pgx answers a BEGIN whose write the
// deadline cut with `write failed: … i/o timeout`, no context error in it, and the preview then
// answered 500 instead of ErrPreviewTimedOut, the lifecycle write a failure instead of a budget
// refusal. The tests stall exactly that write (stallConn, r2api_slicecut_internal_test.go).

// cutBegin warms one idle connection of a stalling store, arms the stall, and runs start, which must
// begin a transaction on that store under an own deadline as its first write. It answers start's
// error, or as miss why the stall did not take the BEGIN: the pool pings a connection idle for more
// than a second before handing it out, and a ping that takes the stall is dropped silently, the
// start then answering its context's plain deadline.
func cutBegin(t *testing.T, start func(ctx context.Context, sst *Store) error) (err error, miss string) {
	t.Helper()
	_, ctx, dsn := fenceStore(t)
	sst, d := stallingStore(t, ctx, dsn)
	if _, err := sst.pool.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("warm the pool: %v", err)
	}
	d.arm(stallUntilTheDeadline)
	err = start(ctx, sst)
	if !d.fired.Load() {
		t.Fatalf("no write was stalled; the start answered %v", err)
	}
	if err == nil {
		t.Fatal("a start whose BEGIN was cut answered no error")
	}
	// By its text: DecideGate keeps its cause's text and not its chain.
	if !strings.Contains(err.Error(), "write failed") || !strings.Contains(err.Error(), "i/o timeout") {
		return err, fmt.Sprintf("the stall did not take the BEGIN (an idle connection's ping?): %v", err)
	}
	return err, ""
}

func TestAPreviewWhoseBeginItsOwnDeadlineCutIsATimeout(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		err, miss := cutBegin(t, func(ctx context.Context, sst *Store) error {
			sst.previewBudget = 300 * time.Millisecond
			from := time.Now().Add(-time.Hour)
			_, err := sst.PreviewMutationOf(ctx, "00000000-0000-0000-0000-000000000001", "", "",
				MutationCreate, from, from.Add(time.Minute), 30*24*time.Hour, "")
			return err
		})
		if miss != "" {
			return miss
		}
		if !errors.Is(err, ErrPreviewTimedOut) {
			t.Fatalf("a preview whose BEGIN its own deadline cut at the socket: %v; want ErrPreviewTimedOut", err)
		}
		return ""
	})
}

func TestAnUnfencedEnvelopeWhoseBeginItsOwnDeadlineCutIsABudgetRefusal(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		err, miss := cutBegin(t, func(ctx context.Context, sst *Store) error {
			_, err := boundedLifecycleExec(ctx, sst.pool, time.Now().Add(300*time.Millisecond), `SELECT 1`)
			return err
		})
		if miss != "" {
			return miss
		}
		if !IsSliceBudgetRefusal(err) {
			t.Fatalf("an envelope whose BEGIN its own deadline cut at the socket is not a budget refusal: %v", err)
		}
		return ""
	})
}

// Found by the sweep: a gate decision's BEGIN runs under the decision's own begin-through-commit
// deadline, and DecideGate answers a deadline as ErrGateBudgetExceeded (503) — a BEGIN cut at the
// socket was a wrapped error instead, answered 500.
func TestAGateDecisionWhoseBeginItsOwnDeadlineCutIsOverBudget(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		err, miss := cutBegin(t, func(ctx context.Context, sst *Store) error {
			_, err := sst.DecideGate(ctx, "00000000-0000-0000-0000-000000000001",
				"00000000-0000-0000-0000-000000000002", 300*time.Millisecond)
			return err
		})
		if miss != "" {
			return miss
		}
		if !errors.Is(err, ErrGateBudgetExceeded) {
			t.Fatalf("a gate decision whose BEGIN its own deadline cut at the socket: %v; want ErrGateBudgetExceeded", err)
		}
		return ""
	})
}
