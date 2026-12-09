package store

import (
	"context"
)

// deadlockAttempts is how many times in all retryOnDeadlock runs a transaction that PostgreSQL
// picked as a deadlock victim: the first run and at most two more.
const deadlockAttempts = 3

// retryOnDeadlock runs fn — one whole transaction, from Begin to Commit — and runs it again when it
// failed as a deadlock victim (40P01), at most deadlockAttempts runs in all.
//
// Contract:
//   - fn must own its transaction: it begins it, and every return path ends it (commit, or the
//     deferred rollback). A re-run therefore never sees a write of the failed run.
//   - Nothing but 40P01 (isDeadlockError, anywhere in err's chain) is retried. PostgreSQL rolls the
//     victim's whole transaction back, so nothing it wrote survives and a run from Begin starts clean.
//     Nothing else is retried. Any other error, and nil, is returned at once, unchanged.
//   - After the last run the 40P01 error is returned unchanged, so callers see what they saw before.
//   - A cancelled or expired ctx stops it: no further run starts, and the last error is returned.
//   - fn must not have a side effect outside its transaction that may not happen twice; the
//     retried paths do all their work inside it.
//
// Used where the owner chose a retry over a tenant lock (iter-0220): the deletions of an
// organization, a project, a monitor, a service and a user, and the hot and batch paths the
// lock order does not cover (expected-run reserve and confirm, the daily rollup, the agent backfill,
// and the recording of a scheduled or a push result); the confirmation of a component conversion,
// which a monitor deletion's trigger meets at the page (iter-0232); and a component's create and a
// composite's successor, which take their bindings before the page (iter-0232 round 6).
func (s *Store) retryOnDeadlock(ctx context.Context, fn func() error) error {
	_, err := retryOnDeadlockValue(ctx, s, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// retryOnDeadlockValue is retryOnDeadlock for a transaction that returns a value. The value of the
// run that ended the loop is returned with its error.
func retryOnDeadlockValue[T any](ctx context.Context, s *Store, fn func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	for attempt := 1; ; attempt++ {
		if s.deadlockAttempt != nil {
			s.deadlockAttempt(attempt)
		}
		v, err = fn()
		if err == nil || !isDeadlockError(err) || attempt >= deadlockAttempts || ctx.Err() != nil {
			return v, err
		}
	}
}
