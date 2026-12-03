package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Test access to the leadership seams (FR-049). Kept apart from the shared helpers so that a red
// run on the unchanged tree can stand them in with its own shim.

// setLeaderHooks installs (or, with nil, removes) the leadership test seams.
func (s *Store) setLeaderHooks(h *leaderTestHooks) { s.sh().leaderHooks.Store(h) }

// beginFencedForTest opens a fenced transaction of ls with bounds of 5 s and 3 s and its holder's
// idle bound: 5 s for the scheduler, 30 s for a file provider.
func (ls *LeaderSession) beginFencedForTest(ctx context.Context) (pgx.Tx, error) {
	spec := fileOpening(ctx, attemptStatementBound, attemptLockBound)
	if ls.holder == LeaderHolderScheduler {
		spec.idle = sliceIdleBound
	}
	tx, _, err := ls.openFenced(ctx, spec)
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// closeLockConnForTest closes the lock connection locally, as a broken socket would.
func (ls *LeaderSession) closeLockConnForTest() {
	ls.lockMu.Lock()
	defer ls.lockMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = ls.lockConn.Close(ctx)
}
