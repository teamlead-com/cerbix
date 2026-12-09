package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Leadership (FR-017, FR-021, FR-049 — docs/specs/func-leader-epoch-fence.md).
//
// Two kinds of holder take a leadership session:
//
//   - a PASS-SCOPED holder — gate-ledger maintenance, audit retention — holds its session for one
//     pass, on ONE pooled connection that takes the advisory lock and runs the pass (D1). Its
//     session comes from TryBecomeLeaderSession and behaves as it always did (I11).
//   - a LONG-LIVED holder — the scheduler, every file provider — holds its session until it steps
//     down, on TWO connections (D1): the LOCK connection takes the advisory lock, writes the epoch
//     once and answers Check, and is never given back to the pool; every fenced transaction runs
//     on a WORK connection, an ordinary pooled one. Its session comes from TryBecomeLongLivedLeader.
//
// The fence of a long-lived session is the EPOCH (D2): its acquisition increments the row of its key
// in leader_epochs, and every fenced transaction starts with a statement that takes that row FOR
// SHARE only while it still carries this session's epoch. A successor's increment waits for such a
// transaction, so once a successor holds its epoch no transaction of an earlier epoch commits — the
// guarantee the shared connection gave, without the connection: a budget refusal that closes a work
// connection no longer takes the advisory lock with it.

// ErrLeadershipLost is the answer of a fenced call whose session is no longer the leader: its
// fence statement found the epoch moved (no row, 40001, or 42P01 — the table is gone), or the
// session was already lost or released. Nothing is retried after it and it is never a budget
// refusal; the holder steps down (D5).
var ErrLeadershipLost = errors.New("store: leadership lost")

// errPassScopedFencedWork refuses a fenced call on a pass-scoped session: its one connection holds
// the lock, and no statement under a work budget runs on a lock connection (I2).
var errPassScopedFencedWork = errors.New("store: a pass-scoped leader session runs no fenced work")

// errOutsideFence is what the fencedDB stand-in answers a budgeted function that tries to send a
// statement without opening a fenced transaction first. Reaching it is a defect of the store.
var errOutsideFence = errors.New("store: a statement on a work connection outside a fenced transaction")

// LeaderHolder is the kind of long-lived holder a session serves (D1).
type LeaderHolder int

const (
	// LeaderHolderScheduler keeps its work connection between calls, so a slice of at most 250 ms
	// never waits for the pool; a closed one is dropped and another taken inside the next call's
	// own deadline. Its fenced slices are idle-bounded at 5 s.
	LeaderHolderScheduler LeaderHolder = iota + 1
	// LeaderHolderFileProvider acquires a work connection for each fenced call and gives it back
	// when the call ends: the number of such connections is the reconcile concurrency, not the
	// number of providers. Its applies and attempt records are idle-bounded at 30 s.
	LeaderHolderFileProvider
)

// The reasons a session is lost (D5). The first one is kept.
const (
	LeadershipLostEpoch                = "epoch"
	LeadershipLostLockConnectionClosed = "lock_connection_closed"
	LeadershipLostCheckFailed          = "check_failed"
)

// The bounds of FR-049 (D3, D5, D6).
const (
	// leaderSessionBound is the lock connection's session statement_timeout and lock_timeout, set
	// once at acquisition: it bounds the epoch increment (its lock wait is D3's "2 s lock_timeout")
	// and every Check on the server.
	leaderSessionBound = 2 * time.Second
	// leaderCheckBound is Check's client deadline.
	leaderCheckBound = 2 * time.Second
	// leaderReleaseBound is the one bound of everything Release does.
	leaderReleaseBound = 3 * time.Second
	// sliceIdleBound is the idle bound of the scheduler's fenced transactions.
	sliceIdleBound = 5 * time.Second
	// evaluationBoundCap caps an evaluation's server bound and its client deadline.
	evaluationBoundCap = 30 * time.Second
	// The file provider's fenced transactions: an apply, as before, and an attempt record.
	applyStatementBound   = 20 * time.Second
	applyLockBound        = 10 * time.Second
	attemptStatementBound = 5 * time.Second
	attemptLockBound      = 3 * time.Second
	fileIdleBound         = 30 * time.Second
)

const (
	leaderLockSQL = `SELECT pg_try_advisory_lock($1)`
	// leaderSessionBoundsSQL is ONE statement: the session bounds of D5 on the lock connection.
	leaderSessionBoundsSQL = `SELECT set_config('statement_timeout', '2000', false), set_config('lock_timeout', '2000', false)`
	// leaderIncrementSQL is the epoch's one write (D2), in autocommit, under the session bounds.
	leaderIncrementSQL = `INSERT INTO leader_epochs (lock_key, epoch) VALUES ($1, 1)
ON CONFLICT (lock_key) DO UPDATE
   SET epoch = leader_epochs.epoch + 1, acquired_at = now()
RETURNING epoch`
	// leaderFenceSQL opens every fenced transaction (D2). At REPEATABLE READ it takes the snapshot,
	// so its clock is the evaluation's instant (I18).
	leaderFenceSQL = `SELECT statement_timestamp() FROM leader_epochs WHERE lock_key = $1 AND epoch = $2 FOR SHARE`
	// passScopedCheckSQL is the Check of a pass-scoped session, unchanged (I11).
	passScopedCheckSQL = `SELECT EXISTS(
		   SELECT 1 FROM pg_locks
		   WHERE locktype = 'advisory' AND granted
		     AND pid = pg_backend_pid()
		     AND objsubid = 1
		     AND ((classid::bigint << 32) | objid::bigint) = $1
		 )`
	// longLivedCheckSQL is the Check of a long-lived session: ONE statement that asks whether this
	// backend holds the lock AND whether the row of its key still carries its epoch — by primary
	// key, without a row lock, so it never waits on a fenced transaction (D5).
	longLivedCheckSQL = `SELECT EXISTS(
		   SELECT 1 FROM pg_locks
		   WHERE locktype = 'advisory' AND granted
		     AND pid = pg_backend_pid()
		     AND objsubid = 1
		     AND ((classid::bigint << 32) | objid::bigint) = $1
		 ) AND EXISTS(SELECT 1 FROM leader_epochs WHERE lock_key = $1 AND epoch = $2)`
)

// leaderKeepalive is the keepalive of the lock connection (D3): the server gives up a peer that
// vanished within about 11 s and releases its advisory lock. One SET each, in autocommit: in one
// string the first refusal would skip the settings after it.
var leaderKeepalive = []struct{ name, value string }{
	{"tcp_keepalives_idle", "5"},
	{"tcp_keepalives_interval", "2"},
	{"tcp_keepalives_count", "3"},
	{"tcp_user_timeout", "'10s'"},
}

// leaderTestHooks are TEST-ONLY seams of the leadership code, nil in production (Store.leaderHooks).
type leaderTestHooks struct {
	// acquisitionSQL may rewrite a statement of a long-lived acquisition: step is "lock", "bounds",
	// "keepalive" (name is the setting) or "increment".
	acquisitionSQL func(step, name, sql string) string
	// openingSQL may rewrite a statement of a fenced opening: step is "bounds" or "fence".
	openingSQL func(step, sql string) string
	// beforeFence runs in front of every fence statement, with its 1-based count in this store.
	beforeFence func(n int)
	// fenceClock receives the clock every fence statement answered.
	fenceClock func(time.Time)
	// afterTxEnd runs when a fenced transaction's Commit or Rollback — or the rollback of an opening
	// whose fence statement found the epoch moved — has answered and before its work connection is
	// handed back to the session (endWork).
	afterTxEnd func()
}

func (s *Store) acquisitionSQL(step, name, sql string) string {
	if h := s.sh().leaderHooks.Load(); h != nil && h.acquisitionSQL != nil {
		return h.acquisitionSQL(step, name, sql)
	}
	return sql
}

func (s *Store) afterTxEnd() {
	if h := s.sh().leaderHooks.Load(); h != nil && h.afterTxEnd != nil {
		h.afterTxEnd()
	}
}

func (s *Store) openingSQL(step, sql string) string {
	if h := s.sh().leaderHooks.Load(); h != nil && h.openingSQL != nil {
		return h.openingSQL(step, sql)
	}
	return sql
}

// LeaderSession is a held leadership: pass-scoped (one connection) or long-lived (a lock
// connection and work connections, fenced by an epoch). See the top of this file.
type LeaderSession struct {
	store *Store
	// conn is the connection that holds the advisory lock: the one connection of a pass-scoped
	// session, the lock connection of a long-lived one. A long-lived session's is nil once released.
	conn *pgxpool.Conn
	key  int64

	// holder is 0 for a pass-scoped session.
	holder LeaderHolder
	epoch  int64
	// lockConn is conn's driver connection, kept so that Lost can test it without the pool.
	lockConn *pgx.Conn
	// lockMu serialises the lock connection: Check, Release and Lost's local test.
	lockMu sync.Mutex

	mu sync.Mutex
	// work is the scheduler's idle work connection, kept between calls. Whoever takes it out of this
	// field under mu owns it.
	work *pgxpool.Conn
	// inUse are the work connections inside an open fenced transaction, each with its socket. The
	// *pgxpool.Conn belongs to the goroutine that runs the transaction and is only a key here; the
	// socket, read by that goroutine in takeWork, is what Release closes — net.Conn.Close is safe from
	// any goroutine, while the pooled connection's own state is not.
	inUse    map[*pgxpool.Conn]net.Conn
	lost     string
	released bool
}

func (ls *LeaderSession) longLived() bool { return ls.holder != 0 }

// TryBecomeLeaderSession is the constructor of a PASS-SCOPED session: it acquires the advisory lock
// on a pinned connection whose pass then runs on that same connection. ok=false → the lock is held
// elsewhere. The caller MUST call Release().
func (s *Store) TryBecomeLeaderSession(ctx context.Context, key int64) (*LeaderSession, bool, error) {
	conn, err := acquireUnder(ctx, s.pool)
	if err != nil {
		return nil, false, fmt.Errorf("store: acquire leader conn: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil {
		conn.Release()
		return nil, false, fmt.Errorf("store: advisory lock: %w", err)
	}
	if !got {
		conn.Release()
		return nil, false, nil
	}
	return &LeaderSession{store: s, conn: conn, key: key}, true, nil
}

// SchedulerLeaderLockKey is the advisory-lock key of scheduler leadership: slot 1 of the cerbix
// namespace 0x6365726269780000 ("cerbix"), beside MigrateLockKey (slot 2), GateMaintenanceLockKey
// (3), AuditRetentionMaintenanceLockKey (4) and the outbox replay's key (5). The scheduler elects on
// it; it lives here so that every test naming it — in this package, the scheduler's and the file
// providers' — names the constant, not a copy of its value (iter-0232 item 30).
const SchedulerLeaderLockKey int64 = 0x6365726269780001

// TryBecomeLongLivedLeader is the constructor of a LONG-LIVED session (D1, D2). On the lock
// connection, in this order: pg_try_advisory_lock; the session bounds of D5 in one statement; the
// four keepalive settings, one statement each; the epoch increment. ok=false, without an error, when
// the lock is held elsewhere: the connection goes back to the pool untouched. On any failure after
// the lock the lock is unlocked on a best effort and the lock connection closed, so the lock is free
// in any case, and an error is answered: a session is never returned without its epoch, and a
// connection that held the lock or the session settings never returns to the pool. The caller MUST
// call Release().
func (s *Store) TryBecomeLongLivedLeader(ctx context.Context, key int64, holder LeaderHolder) (*LeaderSession, bool, error) {
	if holder != LeaderHolderScheduler && holder != LeaderHolderFileProvider {
		return nil, false, fmt.Errorf("store: unknown leader holder %d", holder)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("store: acquire leader conn: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, s.acquisitionSQL("lock", "", leaderLockSQL), key).Scan(&got); err != nil {
		// The answer may have been lost after the server granted the lock: this connection must
		// never serve anyone else. Closing it releases the lock in any case.
		discardConn(conn)
		return nil, false, fmt.Errorf("store: advisory lock: %w", err)
	}
	if !got {
		conn.Release()
		return nil, false, nil
	}
	ls := &LeaderSession{
		store: s, conn: conn, key: key, holder: holder,
		lockConn: conn.Conn(), inUse: map[*pgxpool.Conn]net.Conn{},
	}
	epoch, err := ls.prepareLockConn(ctx)
	if err != nil {
		ls.abandonAcquisition()
		return nil, false, err
	}
	ls.epoch = epoch
	return ls, true, nil
}

// prepareLockConn runs steps 2 and 3 of D2 on the lock connection and answers the new epoch. Each
// statement has a client deadline of the session bound plus the tolerance: the bounds statement has
// no server bound yet, and the ones after it have the session's.
func (ls *LeaderSession) prepareLockConn(ctx context.Context) (int64, error) {
	s := ls.store
	stepCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, leaderSessionBound+schedulingTolerance)
	}
	bctx, cancel := stepCtx()
	_, err := ls.conn.Exec(bctx, s.acquisitionSQL("bounds", "", leaderSessionBoundsSQL))
	cancel()
	if err != nil {
		return 0, fmt.Errorf("store: leader session bounds: %w", err)
	}
	for _, k := range leaderKeepalive {
		kctx, cancel := stepCtx()
		_, err := ls.conn.Exec(kctx, s.acquisitionSQL("keepalive", k.name, "SET "+k.name+" = "+k.value))
		cancel()
		if err == nil {
			continue
		}
		if pgErrCode(err) == "22023" {
			// Unsupported on the server's platform (tcp_user_timeout exists on Linux only): the
			// others stay in force and the session leads without this one.
			s.warnKeepaliveUnsupported(k.name, err)
			continue
		}
		return 0, fmt.Errorf("store: leader keepalive %s: %w", k.name, err)
	}
	ictx, cancel := stepCtx()
	defer cancel()
	var epoch int64
	if err := ls.conn.QueryRow(ictx, s.acquisitionSQL("increment", "", leaderIncrementSQL), ls.key).Scan(&epoch); err != nil {
		return 0, fmt.Errorf("store: leader epoch: %w", err)
	}
	return epoch, nil
}

// warnKeepaliveUnsupported logs leader_keepalive_unsupported once per process (store) and setting.
func (s *Store) warnKeepaliveUnsupported(setting string, err error) {
	sh := s.sh()
	sh.keepaliveMu.Lock()
	if sh.keepaliveWarned == nil {
		sh.keepaliveWarned = map[string]bool{}
	}
	seen := sh.keepaliveWarned[setting]
	sh.keepaliveWarned[setting] = true
	sh.keepaliveMu.Unlock()
	if !seen {
		s.log().Warn("leader_keepalive_unsupported", "setting", setting, "error", err.Error())
	}
}

// abandonAcquisition ends an acquisition that failed after the lock: best-effort unlock, then the
// lock connection is closed.
func (ls *LeaderSession) abandonAcquisition() {
	ls.mu.Lock()
	ls.released = true
	ls.mu.Unlock()
	ls.releaseLockConn(time.Now().Add(leaderReleaseBound))
}

// releaseLockConn unlocks on a best effort under by and then takes the lock connection out of the
// pool and closes its socket — always, whether the unlock answered or not (D6).
func (ls *LeaderSession) releaseLockConn(by time.Time) {
	ls.lockMu.Lock()
	defer ls.lockMu.Unlock()
	if ls.conn == nil {
		return
	}
	if !ls.lockConn.IsClosed() {
		ctx, cancel := context.WithDeadline(context.Background(), by)
		_, _ = ls.conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, ls.key)
		cancel()
	}
	discardConn(ls.conn)
	ls.conn = nil
}

// discardConn takes c out of the pool and closes its socket without waiting for the server (D6):
// the place in the pool is freed, and the server ends the session — its locks with it — when it
// sees the socket close.
func discardConn(c *pgxpool.Conn) {
	closeWithoutWaiting(c.Hijack())
}

func closeWithoutWaiting(raw *pgx.Conn) {
	if nc := raw.PgConn().Conn(); nc != nil {
		_ = nc.SetDeadline(time.Now())
	}
	_ = raw.Close(context.Background())
}

func (ls *LeaderSession) markLost(reason string) {
	ls.mu.Lock()
	if ls.lost == "" {
		ls.lost = reason
	}
	ls.mu.Unlock()
}

// Lost reports whether the session is lost, and why (D5): `epoch` — a fenced call answered
// ErrLeadershipLost; `lock_connection_closed` — the lock connection reports itself closed, a local
// test without a statement; `check_failed` — Check answered false or an error. Once lost it stays
// lost, with its first reason. A pass-scoped session reports nothing: its pass ends with its
// connection.
func (ls *LeaderSession) Lost() (string, bool) {
	ls.mu.Lock()
	reason, released := ls.lost, ls.released
	ls.mu.Unlock()
	if reason != "" {
		return reason, true
	}
	if !ls.longLived() || released {
		return "", false
	}
	// A Check in flight holds the lock connection; it reports for itself.
	if ls.lockMu.TryLock() {
		closed := ls.conn == nil || ls.lockConn.IsClosed()
		ls.lockMu.Unlock()
		if closed {
			ls.markLost(LeadershipLostLockConnectionClosed)
			return ls.Lost()
		}
	}
	return "", false
}

// Check reports whether this session still leads. A pass-scoped session asks pg_locks on its
// connection, unchanged (I11). A long-lived session asks, in ONE statement on its lock connection,
// that its backend holds the lock and that the row of its key still carries its epoch; the
// connection carries a 2 s server bound and the call a 2 s client deadline, so a Check that cannot
// answer in that time fails (D5). A Check that answers false or an error loses the session.
func (ls *LeaderSession) Check(ctx context.Context) (bool, error) {
	if !ls.longLived() {
		var held bool
		if err := ls.conn.QueryRow(ctx, passScopedCheckSQL, ls.key).Scan(&held); err != nil {
			return false, fmt.Errorf("store: leadership check: %w", err)
		}
		return held, nil
	}
	ls.lockMu.Lock()
	defer ls.lockMu.Unlock()
	if ls.conn == nil {
		ls.markLost(LeadershipLostCheckFailed)
		return false, errors.New("store: leadership check: the session is released")
	}
	cctx, cancel := context.WithTimeout(ctx, leaderCheckBound)
	defer cancel()
	var held bool
	if err := ls.conn.QueryRow(cctx, longLivedCheckSQL, ls.key, ls.epoch).Scan(&held); err != nil {
		ls.markLost(LeadershipLostCheckFailed)
		return false, fmt.Errorf("store: leadership check: %w", err)
	}
	if !held {
		ls.markLost(LeadershipLostCheckFailed)
	}
	return held, nil
}

// Release relinquishes the session. It is idempotent: the second and later calls do nothing.
//
// A pass-scoped session releases as it always did (I11). A long-lived session has ONE bound of
// 3 s for everything (D6): the lock connection is unlocked and then taken out of the pool and
// closed, always; the scheduler's idle work connection goes back to the pool if it is outside a
// transaction and is closed otherwise; a work connection inside an open fenced transaction has its
// socket closed, which ends that transaction on the server — its own end then takes it out of the
// pool, because the session is released (endWork). Release touches no pooled connection another
// goroutine owns: of those it closes the socket only. Release never touches leader_epochs: the
// epoch moves only at acquisition.
func (ls *LeaderSession) Release() {
	ls.mu.Lock()
	if ls.released {
		ls.mu.Unlock()
		return
	}
	ls.released = true
	ls.mu.Unlock()

	if !ls.longLived() {
		if _, err := ls.conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, ls.key); err != nil {
			// A session whose unlock proof failed must not be reused: the pool could otherwise hand
			// its still-held advisory lock to unrelated work. Closing it releases session locks.
			_ = ls.conn.Conn().Close(context.Background())
		}
		ls.conn.Release()
		return
	}

	ls.releaseLockConn(time.Now().Add(leaderReleaseBound))
	ls.mu.Lock()
	work := ls.work // taken out of the field: Release owns it now
	ls.work = nil
	sockets := make([]net.Conn, 0, len(ls.inUse))
	for _, nc := range ls.inUse {
		sockets = append(sockets, nc)
	}
	ls.mu.Unlock()
	if work != nil {
		if connReusable(work) {
			work.Release()
		} else {
			discardConn(work)
		}
	}
	for _, nc := range sockets {
		_ = nc.Close()
	}
}

// connReusable: a work connection may go back to the pool only open, idle and outside a
// transaction.
func connReusable(c *pgxpool.Conn) bool {
	pc := c.Conn().PgConn()
	return !pc.IsClosed() && !pc.IsBusy() && pc.TxStatus() == 'I'
}

// fenceSpec is what a fenced opening needs: the transaction's options, its three server bounds
// (D3), and the two phases of its client deadline (D2).
type fenceSpec struct {
	opts                  pgx.TxOptions
	statement, lock, idle time.Duration
	openBy, fenceBy       time.Time // phase one: work connection, Begin, bounds; phase two: the fence statement
}

// fencedTx is a transaction opened by openFenced: ending it hands its work connection back to the
// session.
type fencedTx struct {
	pgx.Tx
	ls   *LeaderSession
	conn *pgxpool.Conn
	once sync.Once
}

func (f *fencedTx) Commit(ctx context.Context) error {
	err := f.Tx.Commit(ctx)
	f.ls.store.afterTxEnd()
	f.end()
	return err
}

func (f *fencedTx) Rollback(ctx context.Context) error {
	err := f.Tx.Rollback(ctx)
	f.ls.store.afterTxEnd()
	f.end()
	return err
}

func (f *fencedTx) end() { f.once.Do(func() { f.ls.endWork(f.conn) }) }

// takeWork answers the work connection of the next fenced transaction: the scheduler's kept one
// while it is usable, otherwise one from the pool under ctx — the opening's first phase. It records
// the connection's socket in inUse while it still owns the connection alone. A connection taken for a
// session that is released meanwhile goes straight back to the pool: it is always reusable there.
func (ls *LeaderSession) takeWork(ctx context.Context) (*pgxpool.Conn, error) {
	ls.mu.Lock()
	c := ls.work
	ls.work = nil
	ls.mu.Unlock()
	if c != nil && !connReusable(c) {
		// Closed — by a client deadline or anything else: dropped, and another taken.
		discardConn(c)
		c = nil
	}
	if c == nil {
		var err error
		if c, err = acquireUnder(ctx, ls.store.pool); err != nil {
			return nil, fmt.Errorf("store: acquire work connection: %w", err)
		}
	}
	nc := c.Conn().PgConn().Conn()
	ls.mu.Lock()
	if ls.released {
		ls.mu.Unlock()
		// c is open, idle and outside a transaction here, so it needs no connReusable: a kept one
		// passed that check above, and a fresh one is what pgxpool's Acquire hands out — a new
		// connection, or an idle one whose ping, if any, answered, a failed ping destroying it inside
		// Acquire. No statement has run on c since, and nothing else can reach it: it is neither in
		// work nor in inUse, the only fields through which Release closes a socket. Were it not
		// reusable, pgxpool's own Release would destroy it rather than keep it.
		c.Release()
		return nil, fmt.Errorf("%w: the session is released", ErrLeadershipLost)
	}
	ls.inUse[c] = nc
	ls.mu.Unlock()
	return c, nil
}

// endWork takes back a work connection whose transaction ended: the scheduler keeps a usable one;
// a usable one otherwise goes back to the pool; any other is taken out of the pool and closed. A
// connection of a released session is never usable: Release may have closed its socket after the
// transaction's last answer, which pgconn cannot know yet — it would still report the connection
// open, idle and outside a transaction.
func (ls *LeaderSession) endWork(c *pgxpool.Conn) {
	ls.mu.Lock()
	delete(ls.inUse, c)
	reusable := !ls.released && connReusable(c)
	if reusable && ls.holder == LeaderHolderScheduler && ls.work == nil {
		ls.work = c
		ls.mu.Unlock()
		return
	}
	ls.mu.Unlock()
	if reusable {
		c.Release()
		return
	}
	discardConn(c)
}

// closeWork takes a work connection whose opening failed for any reason but a moved epoch out of
// the pool and closes it (D6): it is not reused.
func (ls *LeaderSession) closeWork(c *pgxpool.Conn) {
	ls.mu.Lock()
	delete(ls.inUse, c)
	ls.mu.Unlock()
	discardConn(c)
}

// fencedWorkAllowed refuses, without a statement, a fenced call of a session that may not run one.
func (ls *LeaderSession) fencedWorkAllowed() error {
	if !ls.longLived() {
		return errPassScopedFencedWork
	}
	if reason, lost := ls.Lost(); lost {
		return fmt.Errorf("%w (%s)", ErrLeadershipLost, reason)
	}
	ls.mu.Lock()
	released := ls.released
	ls.mu.Unlock()
	if released {
		return fmt.Errorf("%w: the session is released", ErrLeadershipLost)
	}
	return nil
}

// isMovedEpoch: the fence statement's three answers that mean the epoch moved (D2). Only on THAT
// statement; the same codes from any later statement keep their ordinary meaning.
func isMovedEpoch(err error) bool {
	if noRows(err) {
		return true
	}
	switch pgErrCode(err) {
	case "40001", "42P01":
		return true
	}
	return false
}

// openFenced is the ONE place that begins a transaction or sends a statement on a work connection
// (D2, I3). It refuses without a statement when the session is lost; takes or replaces the work
// connection; begins with the caller's options; sets the three bounds of D3 in one round trip, as
// SET LOCAL statements that take no snapshot; and runs the fence statement, whose clock it answers.
//
// The client deadline has two phases. Until the bounds are in force the server bounds nothing, so
// taking the work connection, the Begin and the bounds statement run under f.openBy, the server
// bound itself — for the repair claim its own claim deadline, so D-0159's flat bound does not move.
// The fence statement runs under f.fenceBy, the server bound plus the tolerance. A moved epoch rolls
// back, keeps the connection, loses the session and answers ErrLeadershipLost; a work connection on
// which anything else failed is closed.
func (ls *LeaderSession) openFenced(ctx context.Context, f fenceSpec) (*fencedTx, time.Time, error) {
	if err := ls.fencedWorkAllowed(); err != nil {
		return nil, time.Time{}, err
	}
	openCtx, cancelOpen := context.WithDeadline(ctx, f.openBy)
	defer cancelOpen()
	c, err := ls.takeWork(openCtx)
	if err != nil {
		return nil, time.Time{}, err
	}
	// Each of the opening's answers passes through cutByOwnDeadline with its own context (iter-0232
	// round 2, defect 23): a write its deadline cut at the socket is that deadline.
	tx, err := beginTxUnder(openCtx, c, f.opts)
	if err != nil {
		ls.closeWork(c)
		return nil, time.Time{}, fmt.Errorf("store: begin fenced transaction: %w", err)
	}
	bounds := fmt.Sprintf("SET LOCAL statement_timeout = %d; SET LOCAL lock_timeout = %d; SET LOCAL idle_in_transaction_session_timeout = %d",
		f.statement.Milliseconds(), f.lock.Milliseconds(), f.idle.Milliseconds())
	if _, err := tx.Exec(openCtx, ls.store.openingSQL("bounds", bounds)); err != nil {
		ls.closeWork(c)
		return nil, time.Time{}, fmt.Errorf("store: fenced transaction bounds: %w", cutByOwnDeadline(openCtx, err))
	}
	if h := ls.store.sh().leaderHooks.Load(); h != nil && h.beforeFence != nil {
		h.beforeFence(int(ls.store.sh().fenceCount.Add(1)))
	}
	fenceCtx, cancelFence := context.WithDeadline(ctx, f.fenceBy)
	defer cancelFence()
	var clock time.Time
	err = tx.QueryRow(fenceCtx, ls.store.openingSQL("fence", leaderFenceSQL), ls.key, ls.epoch).Scan(&clock)
	if err != nil {
		if isMovedEpoch(err) {
			rctx, cancel := context.WithTimeout(context.Background(), leaderCheckBound)
			_ = tx.Rollback(rctx)
			cancel()
			ls.store.afterTxEnd()
			ls.endWork(c)
			ls.markLost(LeadershipLostEpoch)
			return nil, time.Time{}, fmt.Errorf("%w: the fence statement found the epoch moved: %w", ErrLeadershipLost, describeFenceAnswer(err))
		}
		ls.closeWork(c)
		return nil, time.Time{}, fmt.Errorf("store: fence statement: %w", cutByOwnDeadline(fenceCtx, err))
	}
	if h := ls.store.sh().leaderHooks.Load(); h != nil && h.fenceClock != nil {
		h.fenceClock(clock)
	}
	return &fencedTx{Tx: tx, ls: ls, conn: c}, clock, nil
}

// describeFenceAnswer keeps the server's error in the chain and names a missing row.
func describeFenceAnswer(err error) error {
	if noRows(err) {
		return errors.New("no row carries this session's epoch")
	}
	return err
}

// fencedDB is what a long-lived session hands its budgeted functions in place of a connection. It
// sends no statement itself: every transaction it stands for is opened by openFenced, which the
// functions reach through beginEnvelope and beginAlertSnapshot. snapshot is an evaluation's opening.
type fencedDB struct {
	ls       *LeaderSession
	snapshot fenceSpec
}

func (fencedDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errOutsideFence
}
func (fencedDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, errOutsideFence }
func (fencedDB) QueryRow(context.Context, string, ...any) pgx.Row        { return errRow{errOutsideFence} }
func (fencedDB) Begin(context.Context) (pgx.Tx, error)                   { return nil, errOutsideFence }
func (fencedDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return nil, errOutsideFence
}

// beginEnvelope opens the deadline envelope's transaction on db. On a session's fencedDB it is a
// fenced opening whose bounds are the ones the envelope would send before its first statement —
// statement_timeout what is left of the deadline less the reserve, lock_timeout the smaller of that
// and repairLockTimeout — plus the idle bound, all in one round trip; the fence statement is counted
// by the envelope's statement hook (I12), and nothing is sent when no time is left (errSliceBudget).
// Phase one of its client deadline ends at that server bound — the claim's own deadline for a claim,
// whose reserve is zero. On a pool or a plain connection it begins under beginCtx, as before.
func beginEnvelope(ctx context.Context, db dbConn, deadline time.Time, reserve time.Duration, beginCtx context.Context) (*deadlineTx, error) {
	w, fenced := db.(fencedDB)
	if !fenced {
		rawTx, err := beginUnder(beginCtx, db)
		if err != nil {
			return nil, err
		}
		return newDeadlineTx(rawTx, deadline, reserve), nil
	}
	remaining := time.Until(deadline) - reserve
	if remaining <= 0 {
		return nil, errSliceBudget
	}
	ms := remaining.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	bound := time.Duration(ms) * time.Millisecond
	openBy := time.Now().Add(bound)
	tx, _, err := w.ls.openFenced(ctx, fenceSpec{
		statement: bound,
		lock:      time.Duration(min64(ms, repairLockTimeout.Milliseconds())) * time.Millisecond,
		idle:      sliceIdleBound,
		openBy:    openBy,
		fenceBy:   openBy.Add(schedulingTolerance),
	})
	if err != nil {
		return nil, err
	}
	recordDeadlineTxStatement() // the fence statement
	d := newDeadlineTx(tx, deadline, reserve)
	d.lastBoundMS = ms
	return d, nil
}

// evaluationOpening is the fenced opening of an evaluation (D3): a server bound of what is left of
// the caller's deadline less the tolerance, at most 30 s, in whole milliseconds, its lock bound the
// same; a client deadline the tolerance later, never later than 30 s plus the tolerance. With less
// than the tolerance plus 1 ms left it refuses with the caller's deadline error, before any
// statement and without a work connection: a bound of 0 would mean no bound. The answered context
// carries the client deadline for the whole evaluation.
func (ls *LeaderSession) evaluationOpening(ctx context.Context) (context.Context, context.CancelFunc, fencedDB, error) {
	if err := ls.fencedWorkAllowed(); err != nil {
		return nil, nil, fencedDB{}, err
	}
	now := time.Now()
	bound := evaluationBoundCap
	if dl, ok := ctx.Deadline(); ok {
		if left := dl.Sub(now) - schedulingTolerance; left < bound {
			bound = left
		}
	}
	bound = bound.Truncate(time.Millisecond)
	if bound < time.Millisecond {
		err := ctx.Err()
		if err == nil {
			err = context.DeadlineExceeded
		}
		return nil, nil, fencedDB{}, fmt.Errorf("store: begin alert snapshot: %w", err)
	}
	openBy := now.Add(bound)
	clientBy := openBy.Add(schedulingTolerance)
	ectx, cancel := context.WithDeadline(ctx, clientBy)
	return ectx, cancel, fencedDB{ls: ls, snapshot: fenceSpec{
		opts:      pgx.TxOptions{IsoLevel: pgx.RepeatableRead},
		statement: bound, lock: bound, idle: sliceIdleBound,
		openBy: openBy, fenceBy: clientBy,
	}}, nil
}

// fileOpening is the fenced opening of a file provider's apply or attempt record (D3): fixed
// bounds set once, phase one under the statement bound (within the call's own deadline), the fence
// statement a tolerance later.
func fileOpening(ctx context.Context, statement, lock time.Duration) fenceSpec {
	openBy := time.Now().Add(statement)
	if dl, ok := ctx.Deadline(); ok && dl.Before(openBy) {
		openBy = dl
	}
	return fenceSpec{statement: statement, lock: lock, idle: fileIdleBound, openBy: openBy, fenceBy: openBy.Add(schedulingTolerance)}
}

// IsSliceBudgetRefusal reports whether a slice's error is a refusal for its budget (D4): the
// envelope's errSliceBudget, SQLSTATE 57014, SQLSTATE 55P03 (inside a slice the lock bound is the
// remaining budget), or a client deadline of the slice — a work connection not acquired in time
// included, and a write the deadline cut at the socket, which the envelope and the fenced opening
// answer as that deadline only once it has passed (cutByOwnDeadline, iter-0232 round 2, defect 23). It is false for a lost leadership and for an error that carries errRepairRangeFailed or
// errRepairBatchFailed: a range the store failed, or a batch that failed for another reason, is an
// error. It sees the error only: the caller tests its own context first.
func IsSliceBudgetRefusal(err error) bool {
	if err == nil || errors.Is(err, ErrLeadershipLost) ||
		errors.Is(err, errRepairRangeFailed) || errors.Is(err, errRepairBatchFailed) {
		return false
	}
	return errors.Is(err, errSliceBudget) || isStatementBudgetError(err) || errors.Is(err, context.DeadlineExceeded)
}

// RunServiceRepairSlice claims one repair range and works it until the deadline, every
// transaction a fenced one on the session's work connection (FR-049).
//
// It is a method on the session, not on the Store, because the work is fenced: a batch that ran
// through the pool would commit happily after this node had lost leadership and another had taken
// over. Here every batch, the claim and the closing record each begin with the fence statement, and
// a successor's increment waits for the one in flight — so a deposed leader cannot commit behind
// its successor, and a budget refusal that closes the work connection costs the slice, not the
// leadership.
//
// It reports whether it found anything to do, so the caller can back off when the queue is
// empty instead of spinning.
func (ls *LeaderSession) RunServiceRepairSlice(ctx context.Context, deadline time.Time) (bool, error) {
	if err := ls.fencedWorkAllowed(); err != nil {
		return false, err
	}
	db := fencedDB{ls: ls}
	r, ok, err := ls.store.claimRepairRangeBounded(ctx, db, deadline)
	if err != nil || !ok {
		return false, err
	}
	// leaderLifecycle: every lifecycle write fits INSIDE the slice deadline — the scheduler's
	// cadence rides on it, and a write that mints its own time after the budget ran out is how a
	// 250ms slice measured ~350ms.
	if err := ls.store.runRepairRangeOn(ctx, db, r, deadline, leaderLifecycle); err != nil {
		return true, err
	}
	return true, nil
}

// RunServiceSlice is the whole service-reliability share of one leader sub-tick.
//
// Durable repair comes FIRST and forward materialization second, deliberately. Repair exists
// because something already recorded is wrong or missing; keeping up with the clock can
// wait a slice, a window known to be wrong cannot. The forward pass then runs only when the
// repair queue is empty, which is also what stops a busy repair backlog from being starved
// by a service adopting ninety days of history.
func (ls *LeaderSession) RunServiceSlice(ctx context.Context, deadline time.Time) (bool, error) {
	if err := ls.fencedWorkAllowed(); err != nil {
		return false, err
	}
	// A tail too short to claim, work and release is skipped WHOLE, before either phase. An
	// earlier revision put this guard inside the repair slice returning "nothing to do" — and
	// false there means "the repair queue is empty", so a short tail ran the forward pass
	// with a repair backlog still pending, inverting the repair-first rule this function
	// exists to enforce. Undersized means: less than the claim's own worst case plus the
	// closing lifecycle write's reserve — a claim there could only park the range under a
	// 60-second lease that exists for crashes, not for tail-of-slice claims.
	if time.Until(deadline) < lifecycleWriteBound+lifecycleReserve {
		return false, nil
	}
	worked, err := ls.RunServiceRepairSlice(ctx, deadline)
	if err != nil || worked {
		return worked, err
	}
	return ls.store.AdvanceServiceMaterializationOn(ctx, fencedDB{ls: ls}, deadline)
}

// EvaluateServiceAlerts runs the LIVE service-alert slice (FR-021 §16.3) in one fenced
// transaction on the session's work connection, at REPEATABLE READ: its fence statement takes the
// snapshot, and its clock is the evaluation's instant (FR-049 D2, I18).
//
// It lives on the session, not on the Store, and that is the fence: the whole slice — snapshot,
// state, episodes and outbox rows — runs inside a transaction that holds the epoch row, so a
// successor's acquisition waits for it and a deposed leader's next evaluation is refused. Leader
// GATING alone does not give this: a watchdog samples every few seconds, and in the window between
// two samples a deposed process would otherwise happily commit. The latch CAS is not a substitute
// either — the episode and its outbox row are written BEFORE it.
func (ls *LeaderSession) EvaluateServiceAlerts(
	ctx context.Context, cadence time.Duration,
) (ServiceAlertEvaluation, error) {
	ectx, cancel, db, err := ls.evaluationOpening(ctx)
	if err != nil {
		return ServiceAlertEvaluation{Withheld: map[string]int{}}, err
	}
	defer cancel()
	return ls.store.evaluateServiceAlertsOn(ectx, db, cadence)
}

// EvaluateServiceBurnAlerts runs the SEALED service-alert slice (§16.4) in one fenced transaction,
// for the same reason and under the same bounds.
func (ls *LeaderSession) EvaluateServiceBurnAlerts(
	ctx context.Context, cadence time.Duration,
) (ServiceBurnEvaluation, error) {
	ectx, cancel, db, err := ls.evaluationOpening(ctx)
	if err != nil {
		return ServiceBurnEvaluation{Withheld: map[string]int{}}, err
	}
	defer cancel()
	return ls.store.evaluateServiceBurnAlertsOn(ectx, db, cadence)
}
