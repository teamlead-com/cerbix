package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestAnAuditWriteThatReachesItsBoundDoesNotHoldTheResponse: a replay's audit row is one of the
// replay's own statements (iter-0232 round 7, step 13), so it is bounded like them. Here the row cannot
// be written — the acting person's user row is held FOR UPDATE by another session, as a deletion of
// that person holds it — past the replay's lock bound: the replay answers ErrOutboxReplayTimeout (the
// API's 503) within that bound, every dead row is as it was, and no row is written. Before, the row
// was written after the replay committed, on a context of its own bounded by 3 s (auditWriteTimeout,
// iter-0228), and a row that reached that bound left the replay standing without it.
func TestAnAuditWriteThatReachesItsBoundDoesNotHoldTheResponse(t *testing.T) {
	for _, call := range []struct {
		name string
		run  func(ctx context.Context, st *Store, f replayFixture, actor AuditActor) error
	}{
		{"ReplayDeadOutbox", func(ctx context.Context, st *Store, f replayFixture, actor AuditActor) error {
			_, err := st.ReplayDeadOutbox(ctx, f.h, actor)
			return err
		}},
		{"ReplayAllDeadOutbox", func(ctx context.Context, st *Store, f replayFixture, actor AuditActor) error {
			_, err := st.ReplayAllDeadOutbox(ctx, actor)
			return err
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			const bound = 300 * time.Millisecond
			setReplayBounds(t, bound, 10*time.Second, 20*time.Second)
			f := seedReplayFixture(t, st)
			actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "replayer@example.com"), Label: "replayer@example.com"}
			holder, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }()
			if _, err := holder.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, actor.ActorUserID); err != nil {
				t.Fatal(err)
			}
			cctx, cancel := context.WithTimeout(ctx, bound+4*time.Second)
			defer cancel()
			start := time.Now()
			err = call.run(cctx, st, f, actor)
			took := time.Since(start)
			if !errors.Is(err, ErrOutboxReplayTimeout) {
				t.Fatalf("%s whose audit row cannot be written = %v after %s, want ErrOutboxReplayTimeout within %s",
					call.name, err, took.Round(time.Millisecond), bound)
			}
			if took > bound+2*time.Second {
				t.Fatalf("%s answered the timeout after %s, want within %s", call.name, took, bound)
			}
			f.wantDeadUnchanged(t, st, "after the replay whose audit row reached its bound")
			if err := holder.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var rows int
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'outbox.replay%'`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Fatalf("%s timed out and wrote %d audit rows, want none", call.name, rows)
			}
		})
	}
}
