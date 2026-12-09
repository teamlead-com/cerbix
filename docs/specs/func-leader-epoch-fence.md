# func-leader-epoch-fence — a slow database costs the leader a slice, not its leadership (FR-049 / NFR-042)

> **STATUS: implemented in iter-0231 (D-0296). Revision 6 — APPROVED by external review pass 6
> (0 P0 / 0 P1 / 0 P2 / 0 P3; §11); ordered by the owner on 2026-12-01 (variant B + D + E of
> iter-0227 § P). The build and the three rounds of its code review differ from the text in the
> points §12 lists (D-0296).** Stated against `main` at `1840985f` (iter-0230); the branch was
> last rebased onto `main` at `5322b287` (FR-048, iter-0228), which changed none of the leadership,
> scheduler or file-provider code this spec describes.

## 1. Why

The scheduler's leader does its fenced work — the service slice, the repair claim, the service
alert evaluations — on the one connection that holds its advisory lock. That work runs under
D-0159's budget, whose client deadline is the budget plus 25 ms. When the client deadline fires
before the server's own timeout answers, the driver closes the socket, and the lock goes with it.

So a database that is merely slow takes the leadership away:

- about 10 s follow with no leader: no scheduled check, no escalation step, no reminder;
- the deposed node goes on for up to 5 s, until its next liveness check;
- every such refusal is logged at ERROR and counted as `error`, though it is a budget refusal.

iter-0227 § P reproduced it: at 0.05 CPU the real scheduler lost 2 of 3 leaderships in 120 s on
TimescaleDB, and a 20 ms server-side delay in front of the claim lost the connection in 14–18
of 20 slices (20 of 20 from 30 ms).

The system fails at the moment the database is under load. The owner ordered the complete
remedy: the lock and the work on separate connections, and a fence that does not depend on
sharing one.

## 2. What exists (read from the code)

- `internal/store/leadership.go`
  - `TryBecomeLeaderSession(ctx, key)` acquires one pooled connection, takes
    `pg_try_advisory_lock(key)` on it and returns a `LeaderSession{store, conn, key}`.
  - `Check` asks `pg_locks` on that connection whether this backend still holds the lock. It
    runs on the caller's context, with no deadline of its own.
  - `Release` runs `pg_advisory_unlock` on `context.Background()`; if the unlock fails it closes
    the connection, also on `context.Background()`; then it returns the connection to the pool.
    A second call uses a released `pgxpool.Conn` and panics.
  - `RunServiceRepairSlice`, `RunServiceSlice`, `EvaluateServiceAlerts` and
    `EvaluateServiceBurnAlerts` run on `ls.conn`. The comment on `RunServiceRepairSlice` states
    the fence: losing the connection releases the lock and aborts the in-flight transaction
    together, so a deposed leader cannot write behind its successor.
  - `TryBecomeLeader`, an older constructor that returns two callbacks, has no caller in the
    product; one store test and the connection-leak guard name it.
- The slice budget (`servicerepair.go`, `deadlinetx.go`, `servicematerialize.go`):
  - `runRepairBatch` builds the deadline envelope (`newDeadlineTx`) and the client deadline of
    `deadline + schedulingTolerance` (25 ms);
  - `claimRepairRangeBounded` begins its transaction under the claim deadline itself and adds
    the tolerance only after the Begin;
  - `boundedLifecycleExec` and `AdvanceServiceMaterializationOn` follow the same envelope;
  - the envelope's `lock_timeout` is the smaller of the remaining budget and 3 s, so inside a
    slice (at most 250 ms) a lock wait ends as SQLSTATE 55P03 after the whole remaining budget.
- Inside a repair (`runRepairRangeOn`) only SQLSTATE 57014 is taken for a budget refusal
  (`isStatementTimeout`, `gate.go`); any other error, 55P03 included, goes to
  `failRepairRange`, a further write that fails the range with a backoff. A first batch of one
  bucket that is refused is failed on purpose.
- The alert evaluations (`servicealerteval.go`, `serviceburneval.go`): one transaction each,
  opened by `beginAlertSnapshot` at REPEATABLE READ. Its first statement reads
  `statement_timestamp()`, so the snapshot and the evaluation's instant are one. Their only bound is the scheduler's client
  timeout, `subCadenceTimeout` (30 s); they set no `statement_timeout` and no `lock_timeout` on
  the server.
- The file provider's store calls (`fileapply.go`):
  - `ApplyFileManagedBundle` begins a transaction and then sets `statement_timeout` 20 s and
    `lock_timeout` 10 s inside it, in `applyBundleTx`, which the pool's variant shared (iter-0232
    round 5 removed the pool's variant from the product; it is a test helper now); the
    provider calls it under a client timeout of 60 s;
  - `RecordBundleAttempt` and `RecordBundleAttemptByPath` run on `ls.conn` with no transaction
    and no bound of any kind, and the provider ignores their errors.
- `store.Open`
  - keeps the driver's default deadline handling: a context that ends during a statement, a
    Begin, a Commit or a Rollback closes the socket;
  - installs no hook that resets a connection when it returns to the pool;
  - sizes the pool by `RequiredMaxConns`: one pinned connection per file provider, the
    reconcile concurrency, `poolPinnedAppBaseline` (4: the scheduler's lock and three
    listeners) and `poolQueryHeadroom` (2), never below a floor of 12.
    `TestPoolSizingFitsFileProviderLeaders` holds it. `internal/cli` passes the reconcile
    concurrency (4) also to a process with no file provider, which then gets the floor; an
    operator's `pool_max_conns` below the required number is refused at start.
- `internal/scheduler/scheduler.go`
  - `Run` contends with `TryBecomeLeaderSession`, calls `lead`, then `session.Release()`.
  - `lead` runs `session.Check` every `leaderCheckEvery` (5 s) and steps down when it fails
    (`scheduler_leadership_check_failed` at ERROR, or `scheduler_leadership_lost` at WARN).
  - `lead` logs `service_slice_failed` at ERROR and counts `RecordServiceSlice("error")` for
    any slice error. An evaluation error is logged as `service_alert_eval_failed` or
    `service_burn_eval_failed` at ERROR and feeds readiness; neither ends the leadership.
  - The leader's background loops (service fact maintenance, phone retry, phone fallback,
    service statistics) stop when `lead` returns: its context is cancelled and they are joined.
  - Everything else the leader writes — dispatch, the expectation ledger, reminders,
    escalations, purges, about 45 store calls — goes through the pool, with no fence but that
    5 s check.
- The file provider (`internal/fileprovider/runtime/provider.go`) is a long-lived holder. It
  runs in the roles `api` and `all`, never in `scheduler`. Its first reconcile runs before its
  loop. A reconcile records attempts before its first apply (scan errors, invalid, frozen and
  oversized bundles) and after a failed one; `persistAttempt` and `persistAttemptByPath`
  swallow every error with a WARN; after the walk the reconcile always publishes its metrics,
  a pool query included. A provider whose directory holds no bundle makes no fenced call at
  all, and one whose files do not change makes none until its resync (5 min).
- Every role that has a database DSN runs the migrations at start — a core worker too.
- Gate-ledger maintenance (`gatemaintenance.go`) and audit retention (`auditretention.go`) each
  hold a session for one pass, with their own budget and, for the gate ledger, a proved release
  (`releaseProved`) that takes the connection out of the pool and closes its socket.
- `Store.Close` is `pool.Close()`, which waits without a bound: for every acquired connection,
  for connections under construction, and for each connection's close.
- A leader that is cut off from the network without a FIN keeps its advisory lock on the server
  until the server's TCP stack gives the peer up — by the operating system's defaults, hours.
  Nothing in cerbix sets a keepalive on the lock's session.

## 3. Decisions

### D1. Two connections

A leadership session of a **long-lived holder** — the scheduler and the file provider — uses
two connections:

- the **lock connection**: it takes the advisory lock, writes the epoch once (D2), answers
  `Check` and runs the unlock. No statement under a work budget ever runs on it. It is pinned
  for the whole leadership and is **never given back to the pool**: `Release` closes it (D6).
- the **work connection**: every fenced transaction runs on it. It carries no session state —
  every bound it needs is set inside the transaction (D3) — so it is an ordinary pooled
  connection.
  - The **scheduler** keeps its work connection between calls, so a slice of at most 250 ms
    never waits for the pool. When that connection is closed — by a client deadline or by
    anything else — the session drops it and the next call acquires another, inside that
    call's own deadline.
  - The **file provider** acquires a work connection for each fenced call and gives it back
    when the call ends. A provider's fenced calls happen only inside a reconcile, and
    reconciles are capped process-wide, so the number of such connections is the reconcile
    concurrency, not the number of providers.
  - In both cases the leadership is not affected by what happens to a work connection.

The pass-scoped holders, gate-ledger maintenance and audit retention, keep one connection. Their
session lives for one pass, a lost connection ends that pass and nothing more, the gate ledger's
proved release is built on the single connection, and its `DETACH PARTITION CONCURRENTLY` cannot
run inside a transaction at all. They keep `TryBecomeLeaderSession`, unchanged in behaviour; the
long-lived holders take a new constructor.

**The pool.** `RequiredMaxConns` becomes: one lock connection per file provider; **twice** the
number of reconciles that can run at once, which is the smaller of the provider count and the
reconcile concurrency (a reconcile's pool queries and its work connection are counted
separately, though it holds one at a time); a baseline of **5** (the scheduler's lock
connection, its work connection, three listeners); and the headroom of 2. The floor of 12
stays. Without a file provider that is 7, so the floor: a process that starts today with
`pool_max_conns=12` still starts. With 15 providers and a concurrency of 4 it is 30 instead of
25; with 64 providers, 79.

### D2. The epoch is the fence

Migration 00125 adds one table:

```sql
CREATE TABLE leader_epochs (
    lock_key    bigint PRIMARY KEY,
    epoch       bigint NOT NULL,
    acquired_at timestamptz NOT NULL DEFAULT now()
);
```

**At acquisition** the new constructor does, on the lock connection, in this order:

1. `pg_try_advisory_lock`. Answered false, without an error: the connection goes back to the
   pool untouched, as today. An error — the answer may have been lost after the server granted
   the lock — closes the connection (D6).
2. The session bounds of D5, in one statement, and then the keepalive of D3, one statement per
   setting.
3. The increment, one statement in autocommit, under the session bounds of step 2:

```sql
INSERT INTO leader_epochs (lock_key, epoch) VALUES ($1, 1)
ON CONFLICT (lock_key) DO UPDATE
   SET epoch = leader_epochs.epoch + 1, acquired_at = now()
RETURNING epoch
```

If step 2 or 3 fails, the lock is unlocked on a best effort and the lock connection is closed
(D6) — which releases the lock in any case — and the acquisition answers an error; the caller contends again as after any failed election. A holder
is never returned without its epoch, and a connection that holds the lock or the session
settings never returns to the pool.

**Every transaction on a work connection** is opened by one private method of the session. It
takes the transaction's options (the evaluations need REPEATABLE READ) and its bounds (D3),
and runs, before any statement of the caller, the bounds and then the fence statement:

```sql
SELECT statement_timestamp() FROM leader_epochs WHERE lock_key = $1 AND epoch = $2 FOR SHARE
```

The method refuses, without a statement, when the session is already lost (D5). Its client
deadline has two phases:

- until the bounds are in force the server bounds nothing, the bounds statement itself
  included. So taking the work connection, the Begin and the bounds statement run under the
  caller's server bound itself, without a tolerance — for the repair claim its own claim
  deadline, as today, so D-0159's flat bound and `TestAClaimCannotOutliveItsBound` do not
  move;
- the fence statement runs under the server bound plus `schedulingTolerance`.

These two phases are the opening's. Once it returned, the caller's statements run under the
call's own deadline (D3).

A work connection on which the Begin, the bounds or the fence statement failed for any reason
but a moved epoch is closed (D6), not reused.

The fence statement answers the server's clock. At REPEATABLE READ it is the statement that
takes the snapshot, so the evaluations take their instant from it and send no clock statement
of their own: the snapshot and the instant stay one, as today, and the instant is read as UTC,
as `beginAlertSnapshot` reads it today. For that reason the bounds are sent as plain
`SET LOCAL` statements, which take no snapshot, and never as a `SELECT`.

The table is named without a schema in all three statements that read or write it, like every
table of the store: one `search_path` decides for all of them alike.

- A row: the transaction holds a share lock on it until it ends. A successor's increment needs
  a lock that conflicts with it, so the successor waits for that transaction to commit or
  abort.
- **The epoch has moved** — any of these three answers of the fence statement itself:
  - no row (READ COMMITTED: the statement waited for a concurrent increment and re-read the
    row, or the increment was committed before);
  - SQLSTATE 40001 (REPEATABLE READ: the statement waited for a concurrent increment that then
    committed). Nothing but an acquisition updates this row, so on this statement 40001 has no
    other cause;
  - SQLSTATE 42P01, the table is gone (D7).

  The transaction is rolled back, the call answers `ErrLeadershipLost`, and the session is
  marked lost (D5). The same codes from any later statement keep their ordinary meaning.

That gives the guarantee the shared connection gave, without the connection: **once a successor
holds its epoch, no transaction of an earlier epoch commits.**

No fenced work runs outside a transaction: `RecordBundleAttempt` and `RecordBundleAttemptByPath`,
which are single statements in autocommit today, become fenced transactions.

### D3. How long a successor can wait

A successor's increment waits for the predecessor's open fenced transaction. That wait is
bounded on the server, so that a predecessor that is slow, frozen or cut off cannot hold it.

**Every fenced transaction sets three bounds with `SET LOCAL` before its fence statement**, the
three in one round trip (one string of three statements; the envelope sends two round trips
today), so they cover the fence statement too and end with the transaction:

| fenced work | `statement_timeout` | `lock_timeout` | `idle_in_transaction_session_timeout` |
|---|---|---|---|
| slice, repair, materialization | the envelope, as today | the envelope, as today | 5 s |
| `EvaluateServiceAlerts`, `EvaluateServiceBurnAlerts` | what is left of the caller's deadline less `schedulingTolerance`, at most 30 s, in whole milliseconds | the same value | 5 s |
| `ApplyFileManagedBundle` | 20 s, as today | 10 s, as today | 30 s |
| `RecordBundleAttempt`, `RecordBundleAttemptByPath` | 5 s | 3 s | 30 s |

**The client deadline of each call:**

- a slice: the envelope's, as today. The envelope derives the server bounds again before every
  statement, so the server answers first on each of them;
- an evaluation: the caller's deadline, and never later than 30 s plus the tolerance from the
  opening — also when the caller has no deadline or a longer one. An evaluation whose caller
  has less than the tolerance plus 1 ms left is refused with the caller's deadline error
  before it takes a work connection: a bound of 0 would mean no bound;
- an apply: 60 s for the whole call, as today;
- an attempt record: 5 s plus the tolerance.

For the last three the bounds are set once, at the opening. The server therefore answers first
on the fence statement and on every statement that begins with its whole bound left inside the
call's deadline, and the work connection survives that refusal. A call whose deadline runs out
across several statements is ended by the client: that costs the work connection, never the
leadership (I1), and the server ends the statement it was in within that statement's bound.
Deriving the bounds again before every statement of these three, as the envelope does, is not
done (§10 item 12).

The evaluations' lock bound equals their statement bound, so no wait that succeeds today is
refused.

The pool's variant of the apply keeps its own bounds: the bounds are set by whoever opens the
transaction — the fenced method for the session, the pool's function for itself — and no
longer inside the shared body.

The idle bounds do not cut legitimate work: between two statements of these transactions the
process only computes in memory — a reduction of one bucket, at most 50 services or 200 rules,
a plan of one bundle. A transaction ended by the idle bound costs its work connection, not the
leadership.

**The lock connection** is prepared, once, with `tcp_keepalives_idle` 5 s,
`tcp_keepalives_interval` 2 s, `tcp_keepalives_count` 3 and `tcp_user_timeout` 10 s, so the
server gives up a peer that vanished within about 11 s and releases its advisory lock, instead
of after the operating system's default. Pass 2 measured 11.3 s on an idle connection and
10.4 s with data in flight, and no loss for a client process paused for 15 s.

- The four settings are sent apart from the session bounds, each as its own `SET` statement in
  autocommit: in one string the first refusal would skip the settings after it. A server that
  refuses one as unsupported on its platform (SQLSTATE 22023; `tcp_user_timeout` exists on
  Linux only) does not fail the acquisition: the other settings stay in force, the session
  leads without that one and logs `leader_keepalive_unsupported` at WARN with the setting's
  name, once per process and setting — a later acquisition does not log it again. What was
  logged is kept on the store, which the scheduler and all file providers of a process share,
  not in a package variable, and is safe for their concurrent acquisitions. A server
  that refuses all four still gets a leader, with four such events. Any other error fails the
  acquisition.
- On a connection that is not TCP the settings have no effect and read back as 0; a process
  that dies there is seen by the server at once.
- Behind a proxy or a session-mode pooler the settings guard the server's side of the proxy
  only; a cerbix node that vanishes in front of it is found by the proxy's own timeouts.
  `docs/runbook.md` says so.

**The bounds that follow.** The successor's increment has a 2 s `lock_timeout` and is tried
again at the caller's retry cadence (10 s for the scheduler, 1 s for a file provider). Counted
from the moment the predecessor stops, the successor waits at most:

- a predecessor frozen between two statements: the idle bound;
- a predecessor cut off or frozen during a statement: that statement's `statement_timeout`
  plus the idle bound — 35 s for the scheduler (an evaluation), 50 s for the file provider (an
  apply), 5.25 s for a scheduler that was in a slice;

plus one retry. A predecessor that vanished holds the advisory lock for about 11 s, and that
time runs together with the above, not after it. Today both are bounded by nothing but the
operating system.

A predecessor that is **alive** and lost only its lock connection is a different case: its
transaction in flight is legitimate work and runs to its own client deadline — 60 s for an
apply, 30 s for an evaluation, 250 ms for a slice — and the successor waits for it. If that
deadline cuts a statement, the server may still finish the statement before it sees the closed
socket, within the statement's own bound: at most 20 s more for an apply and 30 s more for an
evaluation, nothing more for a slice, whose bounds are derived per statement. The predecessor
opens no further transaction (D2, D5).

### D4. A budget refusal is not an error

- `internal/store` exports `ErrLeadershipLost` and one predicate, `IsSliceBudgetRefusal(err)`;
  the scheduler asks the store and reads no SQLSTATE itself.
- **A budget refusal** of a slice is any of: `errSliceBudget`; SQLSTATE 57014; SQLSTATE 55P03
  (inside a slice the lock bound is the remaining budget, so a lock wait that ends is the budget
  ending); a client deadline of the slice while the leader's own context is alive — a work
  connection that could not be acquired in time included. It is logged as
  `service_slice_budget` at WARN and counted as
  `cerbix_service_slices_total{outcome="budget"}`.
- **One rule inside the repair too.** For `runRepairRangeOn` a batch is refused for its budget
  in two ways:
  - **before a statement**: `errSliceBudget` — the envelope found no time left and sent
    nothing;
  - **in flight**, three forms: 57014; 55P03; the batch's own client deadline while the context
    the repair was called with is alive.

  It tests the two codes with `isStatementBudgetError`.
  `isStatementTimeout` is not changed: `DecideGate`, outside the slice, keeps its meaning of
  57014 alone. The materialization is not changed either: it catches neither code — the server
  has aborted the transaction — rolls back and hands the error up, where
  `IsSliceBudgetRefusal` reads it.
- **What the repair does with a refused batch:**
  - refused before a statement: the range is released at its cursor, without an attempt and
    without a backoff, in every state — the first batch of one bucket included. This is
    today's rule, unchanged: nothing was tried, so nothing is known about the bucket;
  - refused in flight, after progress in this slice or with a batch larger than one bucket:
    released the same way. Today's rule for 57014, now also for the other two forms;
  - refused in flight on the first batch of one bucket: the range is failed, as today (the
    limitation D-0267 records stays).
- **A range the store failed is not a budget refusal.** When `failRepairRange` or
  `markRepairRangeUnrecomputable` changed the range's row, the slice answers an error that
  carries a marker, `errRepairRangeFailed`, and still carries its cause — the server's error
  stays readable in the chain, as the repair's tests read it. `IsSliceBudgetRefusal` answers
  false for any error with the marker: ERROR and `outcome="error"`, as today.
- **A closing record that was not written** leaves no range failed and no
  `errRepairRangeFailed`. "A failing batch" below is one whose error sends the range to
  `failRepairRange` or `markRepairRangeUnrecomputable`; a superseded range is not one — it is
  released, like a range out of budget.
  - The write changed no row — the range is gone with its service. The answer depends on the
    closing function, and is today's in all four:
    - `releaseRepairRange` and `completeRepairRange` answer no error, whatever sent the range
      there — the slice's remainder spent, a batch refused for its budget, a superseded range,
      the range's end. The slice counts as `worked`;
    - `failRepairRange` and `markRepairRangeUnrecomputable` answer the batch's error, without a
      marker: a budget refusal for a first batch of one bucket refused in flight, an error for
      any other failing batch.
  - The write itself failed, for anything but a lost leadership: the slice answers the write's
    own error, its text beginning with the function's prefix as today
    (`store: fail repair range:` and the three like it). That is a budget refusal when the
    write was refused for its budget and an error when the database failed otherwise.
    After a failing batch whose reason is not its budget the same answer also carries the
    batch's error in its chain and a second marker, `errRepairBatchFailed`, for which
    `IsSliceBudgetRefusal` answers false — so a real failure is never logged as a budget
    refusal, and both errors stay readable: the write's, which says the range is left to its
    lease, and the batch's, which says why it was being closed.
- So `service_slice_budget` is logged only when no range was failed and neither a batch nor a
  closing record failed for a reason other than its budget.
- **A lost leadership writes nothing more.** `ErrLeadershipLost` from a batch or from a closing
  record returns at once and outranks every other answer: no `failRepairRange`, no lifecycle
  statement. The range's lease (60 s) gives it to the successor.
- **A stop**: the caller's context is cancelled or expired. The predicate sees an error only
  and cannot tell a slice's deadline from the caller's, so the caller's context is tested
  first, in two places:
  - the repair tests the context it was called with before it classifies a batch's error. When
    that context has ended it writes no closing record — the write would be sent on a context
    that cannot carry it — and returns an error that wraps the context's own error, never nil.
    The range stays `running` and its lease (60 s) gives it to the next claim, as after a lost
    leadership. `RunServiceRepairSlice`, `RunServiceSlice` and `RunRepairRange` hand that
    error up unchanged, so a direct caller whose context expired is told so;
  - `lead` tests its own context before it asks `IsSliceBudgetRefusal`. When it has ended,
    `lead` logs nothing, counts no slice outcome and returns at once, without the rest of the
    tick: the steps after the slice would each start on the ended context and each log a
    failure that is none.

  The silence is `lead`'s; the store's answer is always an error.
- **`ErrLeadershipLost`** is neither: no `service_slice_*` event, no slice counter; D5 applies.
- Any other slice failure stays `service_slice_failed` at ERROR and `outcome="error"`.
- After a budget refusal the cycle stops for this sub-tick, as it does today after an error.
- D-0159's bound does not move: the client deadline stays `deadline + schedulingTolerance`, and
  it still closes the socket — the work connection's.

### D5. Stepping down at once

`Lost()` is true, and stays true, once any of these happened; the session keeps the first as
its reason:

- `epoch`: a fenced call answered `ErrLeadershipLost`;
- `lock_connection_closed`: the lock connection reports itself closed (a local test, no
  statement);
- `check_failed`: `Check` answered false or an error.

**The scheduler's `lead`** tests it at the start of every tick and directly after each of its
three fenced calls — `RunServiceSlice`, `EvaluateServiceAlerts`, `EvaluateServiceBurnAlerts` —
outside their timeout closures. When it is true, `lead`:

- returns before any further store call of that tick, dispatch included;
- does not record the refused call as an evaluation or slice error (no
  `service_alert_eval_failed`, no `service_burn_eval_failed`, no readiness error, no error
  counter);
- logs `scheduler_leadership_lost` at WARN with that `reason` and, for a `Check` that answered
  an error, the `error`. This one event replaces `scheduler_leadership_check_failed` (ERROR
  today): a check that cannot answer on a slow database is the case this spec is about, not an
  error of the program. `Run` then logs `scheduler_leader_lost_recontending` as today.

**The file provider** does the same:

- a reconcile stops at the first `ErrLeadershipLost`, whichever fenced call answered it: an
  apply of a bundle, the apply that removes a project whose bundle is gone, or an attempt
  record — `persistAttempt` and `persistAttemptByPath` hand it up. For that answer the
  reconcile logs none of `file_provider_apply_failed`, `file_provider_orphan_failed` and
  `file_provider_attempt_persist_failed`, does not mark the pass degraded, and sends no
  further bundle, no attempt record and no pool query — the list of managed projects and the
  counts for the metrics included. It publishes no metrics and no reconcile counter;
- a reconcile that waited for its concurrency slot tests `Lost()` when it gets the slot and
  does nothing if the session is lost;
- its loop tests `Lost()` after the first reconcile, after every later one, on its check tick
  and on its poll tick, and leaves with `file_provider_leadership_lost` at WARN, the same
  `reason` and, for a `Check` that answered an error, the `error`.

**`Check`** stays at its 5 s cadence and gets a bound: the lock connection carries a session
`statement_timeout` and `lock_timeout` of 2 s, set once at acquisition, and the call has a
client deadline of 2 s. A `Check` that cannot answer in that time is a failed check — a node
that cannot prove its lock does not lead.

`Check` of a long-lived session stays one statement and asks two things: that this backend
holds the lock, and that the row of its key still carries its epoch — read by primary key,
without a row lock. So a holder that makes no fenced call — a file provider with an empty
directory — also learns within one check that its epoch moved or its table is gone (D7).
`Check` of a pass-scoped session is unchanged.

### D6. Release and Close

- `Release` is idempotent: the second and later calls do nothing.
- `Release` has **one bound of 3 s** for everything it does:
  - the lock connection: `pg_advisory_unlock`, then it is taken out of the pool and its socket
    is closed — always, whether the unlock answered or not. Closing the socket does not wait
    for the server.
  - the scheduler's work connection: if it is idle and outside a transaction it goes back to
    the pool; otherwise it is taken out of the pool and its socket is closed the same way.
- The same closing is used wherever a session connection may not be reused: a failed
  acquisition (D2), a work connection whose transaction did not end or whose fenced opening
  failed (D2). A connection taken out of the pool frees its place there.
- `Release` does not touch `leader_epochs`. The epoch moves only at acquisition.
- `Store.Close` runs once however often it is called, and returns within 10 s. When that bound
  fires — for whatever the pool is waiting on — it logs `store_close_timeout` at WARN with the
  pool's acquired, constructing and total counts, and returns; the pool goes on closing in the
  background. It does not close a session its holder never released; that stays the holder's.
- `TryBecomeLeader`, the constructor without a caller, is removed with its test use.

### D7. Mixed versions and rollback

A node without this feature and a node with it contend for the same advisory lock, so there is
one leader at a time. The fence between them is not symmetric:

- an old leader deposed by a new one is fenced as before — its work dies with its lock
  connection;
- a new leader deposed by an old one is **not** fenced: the old node writes no epoch, so the new
  node's work connection still passes its fence statement.

This holds for the scheduler's key and for every file provider's key, and file providers run in
the role `api`. So nodes of the two kinds must not run together:

- **Upgrade:** every instance of the roles `all`, `scheduler` and `api` is stopped before the
  first new node starts.
- **Rollback:** every new instance of those roles is stopped first; then the Down migration;
  then the old nodes start.

The release this ships in already requires the same stop of the same three roles for an upgrade
from a release without FR-045 (FR-048 D9); this decision extends it to every upgrade and
rollback across this feature, and `CHANGELOG.md` says so under "Read before upgrading".

Workers and agents do not contend for a lock. But every role with a database DSN migrates at
start, a core worker too: on a **rollback** a new binary left on such a worker would create
the table again at its next restart. So the rollback also replaces the binary of every worker
that has a DSN before the Down migration. Agents and workers without a DSN are not concerned.

The Down migration drops the table. If it is run against the rule, while a new node leads:

- that node's next fenced call answers 42P01 on its fence statement, which is a lost leadership
  (D2), and its next `Check`, within 5 s, fails on the missing table (D5) — whichever comes
  first, and for a holder with no fenced call the `Check` alone: it steps down and releases the
  lock, instead of holding it for ever;
- its next acquisition fails at the increment, releases the lock (D2) and is tried again at
  the retry cadence — it never leads, and an old node can take the lock.

## 4. Changes

### 4.1 `internal/store`

- Migration 00125, a new file: the table of D2; Down drops it. The table holds no tenant data
  and is not in the list `testdb.TruncateAll` truncates (`internal/testdb`): an epoch grows
  across tests, as it does across restarts.
- `leadership.go`
  - `LeaderSession` gains the work connection, the epoch, the holder's kind (pinned or
    per-call work connection, its idle bound) and the lost flag.
  - One private method opens a fenced transaction: it takes or replaces the work connection,
    begins with the caller's `pgx.TxOptions`, sets the bounds of D3 and runs the fence
    statement, mapping its three answers of D2. It is the only place that begins a transaction
    or runs a statement on a work connection.
  - A new constructor for the long-lived holders does D1 and D2. `TryBecomeLeaderSession` keeps
    its single-connection behaviour for the pass-scoped holders. `TryBecomeLeader` is removed.
  - `Check`, `Release`, `Lost()` as in D5 and D6; `ErrLeadershipLost` and
    `IsSliceBudgetRefusal` as in D4.
  - `RunServiceRepairSlice`, `RunServiceSlice`, `EvaluateServiceAlerts`,
    `EvaluateServiceBurnAlerts` run on the work connection.
- `servicerepair.go`, `deadlinetx.go`, `servicematerialize.go`: wherever a function takes the
  session's connection and begins a transaction on it, it begins through the fenced method; the
  envelope sends its bounds and the idle bound in one round trip and counts the fence statement
  in its statement hook. `runRepairRangeOn`, `failRepairRange` and
  `markRepairRangeUnrecomputable` follow D4: a batch refused before a statement and the three
  forms refused in flight, the caller's context tested before a batch's error is classified,
  the markers `errRepairRangeFailed` and `errRepairBatchFailed`, the answer when a closing
  record was not written, and `ErrLeadershipLost`, which is never retried and never counted
  as a budget refusal. `releaseRepairRange` and `completeRepairRange` are not changed in what
  they answer. The
  repair claim keeps its two-phase deadline (D2). `servicematerialize.go` changes only where
  it begins a transaction.
- `servicemaintenance.go`: `isStatementBudgetError` gains the repair as a caller and is not
  changed. `gate.go`: `isStatementTimeout` loses the repair as a caller and is not changed, so
  `DecideGate` behaves as before.
- `servicealerteval.go`, `serviceburneval.go`: `beginAlertSnapshot` and the `alertConn` it
  takes open the snapshot through the fenced method at REPEATABLE READ, with the bounds of D3,
  and take the instant the fence statement answered (D2).
- `fileapply.go`: the session's `ApplyFileManagedBundle` hands its bounds to the fenced method;
  the pool's set the same two itself before calling the shared body, which sets none; the
  session's `RecordBundleAttempt` and `RecordBundleAttemptByPath`
  become fenced transactions with the bounds of D3. The pool variants were unchanged; iter-0232
  round 5 removed the pool's apply from the product (a test helper now, with the same body and
  bounds).
- `store.go`: `RequiredMaxConns`, `poolPinnedAppBaseline` and their comments as in D1; `Close`
  as in D6; `Store` gains the state of D3 that records which `leader_keepalive_unsupported`
  events were logged, guarded for concurrent acquisitions.
- Nothing in the fenced work may depend on running in the lock's own session — a session
  setting, a temporary object, a session-level advisory lock. Review pass 1 found none; the
  iteration's report repeats the check on the final code.

### 4.2 `internal/scheduler`, `internal/fileprovider/runtime`, `internal/cli`

- The `Store` interface of the scheduler and the `Applier` interface of the provider gain the
  new constructor; `StoreAdapter` and `storeApplier` call it; `Run` of both uses it.
- The `LeaderSession` interface each package declares gains `Lost()`.
- `lead` and the provider's reconcile and loop step down as in D5 — `persistAttempt`,
  `persistAttemptByPath` and the metrics publication included; `lead` classifies a slice
  failure as in D4.
- `internal/cli`: the pool's log line and its check follow the new `RequiredMaxConns`.

### 4.3 Tests and guards that change with it

- Fakes: the scheduler's `fakeStore`, `fakeLeaderSession` and `recordingServiceSink`; the
  provider's `fakeApplier` and `fakeSession`.
- `TestNoTestHoldsAPooledConnectionAcrossAStop` (`harness_release_internal_test.go`) learns the
  new constructor and loses `TryBecomeLeader`: its list `heldAcquisitions` and the rule that
  takes `TryBecomeLeader`'s result for the release itself. `TestNoTestLeaksARawConnectionAcrossAStop`
  in the same file watches raw connections only and is not changed.
- `TestPoolSizingFitsFileProviderLeaders` states the new formula and runs fenced applies with
  every provider leading. `TestRequiredMaxConns` and `TestRequiredMaxConnsFitsMaxProviders`
  (`pool_internal_test.go`) state it too, with the cases of 0, 1 and 3 providers.
- `TestLeaderSessionFencing` (`leadership_internal_test.go`), the proof FR-017 cites, is
  rewritten for the two connections and the epoch, without reading the session's fields.
- `TestLeadershipMutualExclusion` (`store_integration_test.go`), the one user of
  `TryBecomeLeader`, moves to a session constructor.
- `TestProviderLeadershipFailover` (the provider's `leadership_integration_test.go`) elects
  through the new constructor.
- The test helper `leaderSessionForTest` follows. The budget tests' refusal predicate,
  `sliceRefusalIsOurs` (`leadership_service_internal_test.go`), tells a refused claim by its
  statement count; the hook now counts the fence statement, so that count is at most two, not
  one.
- The test helper `isLifecycleWriteRefusal` and the tests that retry through it —
  `TestRecomputeOverDestroyedEvidenceFailsClosed` among them, whose batch answers
  `ErrEvidenceGone` — are not changed and keep their retry: a closing record refused for its
  budget still answers the write's error under its prefix (D4), so the helper still sees it,
  and the batch's error it now carries is what that test already accepts.
- `TestADeposedLeaderCannotCommitAnEvaluation` is rewritten for two connections: it no longer
  requires the waiting backend to be the lock's backend, and it proves I4 — the evaluation's
  transaction ends before the successor's acquisition returns, and the predecessor's next
  evaluation is refused.
- `TestFencedSliceOnAnEmptyQueueIsCheap` states the new cost (I12) for `RunServiceRepairSlice`
  and for `RunServiceSlice`.
- The store's slice, repair, evaluation and file-provider suites that elect through
  `TryBecomeLeaderSession` to reach a fenced method elect through the new constructor; tests
  that read a bound from the session's connection read it inside a fenced transaction.
- `TestRepairLockTimeoutKeepsTheFailurePath` (`servicerepair_internal_test.go`) states the
  opposite of D4 today — a 55P03 after progress fails the range — and is rewritten and renamed
  for the new rule: after progress the range is released with no attempt and no backoff and
  the slice answers no error; on the first batch of one bucket the range is failed and the
  answer still carries the server's error.
  `TestRepairTimeoutIsAReleaseAfterProgressAndAFaultOnAFreshBucket` passes unchanged in what it
  asserts.
- `TestAClaimPastItsDeadlineIsABudgetRefusal` and
  `TestAnEmptyQueueWithinTheDeadlineIsNoWorkAndNoError`
  (`servicerepair_claimexpiry_internal_test.go`) reach the claim through a fenced opening and
  assert the same answers. `TestAClaimCannotOutliveItsBound` passes with its bound unchanged.

### 4.4 `internal/metrics`, documents

- `RecordServiceSlice` and its comment name `budget`; the metrics test follows.
- `docs/runbook.md`: the `cerbix_service_slices_total` row and its alert rule name the new
  outcome; a section on `leader_epochs` says what the epoch is, that the row shows the last
  epoch issued and not who holds the lock, gives the query that joins `pg_locks` and
  `pg_stat_activity` for the holder, and says the row is never edited by hand; the pool's
  required size and `max_connections`; the upgrade and rollback order of D7; that
  `scheduler_leadership_check_failed` is gone and a log alert on it moves to
  `scheduler_leadership_lost`, whose `reason` says why; that the keepalive behind a proxy or a
  session-mode pooler guards the server's side of the proxy only, and that a server without
  `tcp_user_timeout` logs `leader_keepalive_unsupported` and relies on the other three.
- `docs/overview.md` and `docs/project-description.md`: the leader's description — two
  connections and the epoch.
- `docs/decisions.md`: D-0296, which records that the single-connection fence of D-0159 and
  D-0168 is replaced, and that D-0267's rule for the repair — 57014 alone is the slice ending
  — now covers 55P03 and the batch's client deadline.
- `docs/traceability.md`: the rows for FR-049 and NFR-042; the rows of FR-021 and of FR-017
  that state the single-connection fence; the row of D-0135, which names `TryBecomeLeader` and
  `scheduler_leadership_check_failed`.
- `docs/specs/func-service-reliability.md`, `docs/specs/func-monitoring-as-code.md` and
  `docs/specs/func-reliability-gate.md`: a note at each place that describes the fence by the
  shared connection, pointing here.
- `CHANGELOG.md` under Unreleased: the fix, and under "Read before upgrading" D7 and the
  renamed leadership event.
- The iteration report of iter-0231, a new file. `docs/status.md` is not the implementer's: at
  the merge the author closes it, with the rows of FR-049 and NFR-042 and their code, tests
  and metrics.

## 5. Invariants

- **I1.** A statement refused for its budget on the work connection, with the socket closed by
  the client deadline, leaves the advisory lock held; the next slice runs and commits on a new
  work connection, which is another backend.
- **I2.** No statement under a work budget runs on the lock connection.
- **I3.** Every statement a session method sends on a work connection is inside a transaction
  opened by the fenced method, and in that transaction nothing but the `SET LOCAL` bounds
  precedes the fence statement. This includes both evaluations and both attempt records.
- **I4.** After a successor's acquisition returned, no transaction of an earlier epoch of the
  same key commits — also one that was open before the successor's increment began, at READ
  COMMITTED and at REPEATABLE READ.
- **I5.** A fence statement answered by no row, by 40001 or by 42P01 answers
  `ErrLeadershipLost`, writes nothing, and the holder steps down in that tick, before any
  further store call — no `failRepairRange`, no attempt record, no metrics query — without an
  error event or an error counter for the refused call. A session that is lost opens no
  further fenced transaction.
- **I6.** A session is never returned without an epoch greater than every epoch returned before
  for that key. A failed increment leaves the advisory lock free.
- **I7.** A predecessor whose fenced transaction stays open without a statement is ended by the
  server within its idle bound, and one that stays inside a statement within that statement's
  bound plus the idle bound; the successor's acquisition then succeeds. Every fenced
  transaction has a server-side statement, lock and idle bound.
- **I8.** A budget refusal (D4; 55P03 and a batch's client deadline included) is WARN and
  `outcome="budget"`, and is logged only when no range was failed and neither a batch nor a
  closing record failed for another reason; a batch refused before a statement fails no range
  in any state; a slice in which the store failed a range is ERROR and `outcome="error"`; a
  failing batch (D4) whose reason is not its budget is ERROR also when its closing record was
  not written; a superseded range is never an error by itself; a range gone with its service
  is no error at a release or a completion; a stop — the caller's context
  cancelled or expired, tested before the classification — is an error from the store with no
  closing record written, and silent in `lead`, which returns at once; any other slice failure is ERROR and `outcome="error"`; `ErrLeadershipLost` is
  none of them and is logged once as the holder's leadership-lost event with its reason, one
  of `epoch`, `lock_connection_closed`, `check_failed`.
- **I9.** `Check` answers or fails within 2 s; for a long-lived session it fails when the row
  of its key no longer carries its epoch or the table is gone. `Release` returns within 3 s, also when the
  server does not answer and when the work connection is mid-transaction; a second `Release`
  does nothing; `Release` leaves `leader_epochs` unchanged.
- **I10.** `Store.Close` returns within 10 s with a session never released, logs
  `store_close_timeout` at WARN then, and a second `Close` does nothing.
- **I11.** The pass-scoped holders behave as before: same statements on the same single
  connection, same answers.
- **I12.** On a database that never refuses a budget, the scheduler's writes are the same rows
  as before. Counted by the envelope's statement hook, which counts the fence statement and
  not the `SET LOCAL` bounds (those are one round trip instead of two): an empty `RunServiceRepairSlice` is two statements, the fence statement and
  the claim; an empty `RunServiceSlice` is five statements in two transactions. On an
  installation without services neither writes a row.
- **I13.** Two sessions for two different keys do not wait on each other.
- **I14.** Both storage modes.
- **I15.** No connection returns to the pool holding an advisory lock, a session setting of
  this feature or an open transaction: after any `Release`, and after any failed acquisition,
  every pooled connection shows the default `statement_timeout`, `lock_timeout`,
  `idle_in_transaction_session_timeout` and TCP settings, is outside a transaction and holds no
  advisory lock.
- **I16.** With every configured file provider leading and the reconcile concurrency in use,
  the pool sized by `RequiredMaxConns` serves the fenced applies and the reconcile queries
  without a wait that does not end. Without a file provider `RequiredMaxConns` is the floor.
- **I17.** A lock connection whose peer vanished is given up by the server within the keepalive
  bound: on a TCP connection to a server that supports them the session's four TCP settings
  are in force. A server that refuses one as unsupported still gets a leader.
- **I18.** An evaluation's instant is the instant of its snapshot: the fence statement's clock.

## 6. Tests

Each on PostgreSQL in both storage modes unless it has no database in it. Each is red on
`main` at `1840985f` for the reason it names, or is a regression guard stated as such.

- **I1, the defect:** 20 slices with a server-side delay of 30 ms in front of the claim — the
  lock is held after every one of them (`pg_locks`, from a third connection) and no leadership
  is lost; then a 21st slice without the delay commits on a work connection with another
  backend pid. On `1840985f` the connection is lost in 20 of 20.
- **I1, the real scheduler:** the scheduler with the same delay injected runs 30 s with one
  `scheduler_leader_acquired` and no `scheduler_leader_lost_recontending`.
- **I2, I3:** a source-level test — outside the fenced method no code in `internal/store`
  begins a transaction or sends a statement on a work connection, and no budgeted function
  receives the lock connection; plus a statement recorder that sees, in every transaction of a
  slice, of both evaluations, of a file apply and of both attempt records, only `SET LOCAL`
  before the fence statement.
- **I4, READ COMMITTED:** forced interleaving — the predecessor's fenced transaction is open;
  the predecessor's lock connection is closed; the successor's acquisition waits; the
  predecessor commits; the successor returns; the predecessor's next transaction is refused.
  And the other order: the predecessor's fence statement arrives during the successor's
  increment and finds no row.
- **I4, I5, REPEATABLE READ:** the same second order with an evaluation — the fence statement
  answers 40001 and the evaluation answers `ErrLeadershipLost`; and the rewritten
  `TestADeposedLeaderCannotCommitAnEvaluation`.
- **I5:** the scheduler's `lead` leaves in the tick a slice, an alert evaluation or a burn
  evaluation is refused: no dispatch in that tick, no error event, no readiness error, the
  leadership-lost event with `reason=epoch`. A repair whose batch is refused for a moved epoch
  sends no further statement and leaves the range unfailed; so does a repair whose closing
  record — a release, a completion, a failure — is refused for a moved epoch, and the slice
  answers `ErrLeadershipLost` whatever the batch answered. The provider's reconcile stops at
  the first refused apply and at the first refused attempt record, each of the four that
  precede an apply included — on the first reconcile and on a later one — with no further
  attempt record, no `file_provider_attempt_persist_failed`, no metrics query and no reconcile
  counter. Both holders leave on a locally closed lock connection without waiting for `Check`
  (`reason=lock_connection_closed`) and on a failed `Check` (`reason=check_failed`, and no
  `scheduler_leadership_check_failed`; the event carries `error` when `Check` answered one); a
  lost session refuses a fenced call without a statement. The provider's reconcile also stops
  at a refused apply of a project whose bundle is gone, logs neither
  `file_provider_apply_failed` nor `file_provider_orphan_failed` for a lost leadership, and a
  reconcile that got its concurrency slot after the session was lost sends nothing.
- **I6:** concurrent acquisitions and releases of one key return strictly growing epochs; an
  increment made to fail or to time out, and a lock statement whose answer is lost, leave the
  advisory lock free, no session, and no such connection in the pool.
- **I7:** a predecessor frozen inside a fenced transaction — the successor acquires within the
  idle bound plus one retry; a predecessor blocked inside a statement of an evaluation and of
  an attempt record — the statement ends at its server bound; a recorder shows the three
  bounds in every kind of fenced transaction.
- **I8:** log level, event name and counter for: `errSliceBudget`, 57014, 55P03, a slice's
  client deadline, a cancelled leader context, another failure, a lost leadership. A 55P03 on
  a later batch of a repair fails no range and sets no backoff, and so does a batch's client
  deadline after progress — red on `1840985f`, where both fail the range; a refused first
  batch of one bucket fails the range, the slice is `error` and its answer carries the
  server's error. A batch that fails for another reason while its closing record is refused
  for the budget is `error`, and its answer carries both errors — the write's under its
  prefix and the batch's, `ErrEvidenceGone` in one case of the test; a first batch refused for its budget whose range is gone with its
  service is `budget`. A first batch of one bucket refused before a statement — the claim
  left less than the commit reserve — releases the range with no attempt, a regression guard.
  A first batch refused in flight whose failing record meets a database error that is not a
  budget is `error`; a superseded range whose release is refused for the budget is `budget`.
  A range gone with its service answers no error and `worked` at a completion, at a release
  for a spent remainder, after a batch refused for its budget and after a superseded range —
  a regression guard. A repair whose caller's context ended, cancelled in one case and expired
  in the other, sends no closing record, leaves the range `running` and answers an error that
  wraps the context's; in `lead` the same is silent — no event, no slice counter — and no
  later step of the tick runs. `DecideGate` answers a 55P03 as before, a
  regression guard.
- **I9, I15:** `Check` against a server that does not answer; `Check` after the epoch of the
  key moved; `Release` twice; `Release` with an unlock that does not answer; `Release` with the
  work connection mid-transaction; a fenced opening that fails after the Begin. After each, and
  after a failed acquisition, the test holds **all** idle connections of the pool at once (the
  pool hands out the last one returned, so one at a time would read the same one) and reads on
  each the three settings, the four TCP settings, the transaction status and its advisory
  locks; `leader_epochs` is unchanged by `Release`.
- **I10:** `Close` with a session never released returns within the bound and logs the event;
  a second `Close` returns at once; the test then releases the session.
- **I11, a regression guard:** the gate-ledger and audit-retention suites pass unchanged; a
  recorder shows one connection and the unchanged `Check`.
- **I12:** `TestFencedSliceOnAnEmptyQueueIsCheap` states both costs, two and five; a recorder
  shows the bounds of a fenced transaction in one round trip; the existing slice, repair and
  evaluation suites pass after the changes of §4.3 and no other.
- **D2, D3, deadlines:** `TestAClaimCannotOutliveItsBound` unchanged, a regression guard; an
  evaluation called with less than the tolerance plus 1 ms left is refused before any
  statement and takes no work connection; an evaluation called without a deadline, and one
  called with a longer deadline, run under a 30 s server bound and a client deadline 25 ms
  later; a bounds statement that does not answer ends the claim within its flat bound; the pool's `ApplyFileManagedBundle`
  still runs under 20 s and 10 s, read inside its transaction, a regression guard — removed with the
  pool's apply in iter-0232 round 5.
- **I13, a regression guard:** a session of one key holds a fenced transaction open while a session of another key
  is acquired, runs a fenced transaction and is released, without waiting.
- **I16:** `TestPoolSizingFitsFileProviderLeaders` and the two formula tests as in §4.3; a
  store opened with `pool_max_conns=12` and no file provider starts.
- **I17:** the four settings read from the lock connection's session, on a TCP connection
  (`inet_server_addr()` is not null; skipped otherwise); one settings statement made to answer
  22023 still yields a leader, the WARN for that setting and the other three in force; a
  second acquisition in the same process does not log it again; all four refused still yield a
  leader.
- **I18:** an evaluation whose fence statement is delayed writes `evaluated_at` equal to the
  fence statement's clock, and sends no clock statement of its own.
- **D7:** the migration's Up and Down; a new binary on a schema without the table does not
  lead and leaves the lock free; a leader whose table is dropped steps down and leaves the
  lock free — the scheduler, and a file provider with an empty directory, within one check.
- Gates: `go build`, `go vet`, `gofmt -l`, `make race-both` in both modes, `make docs-check`,
  `make dev-test`, and `make dev-test-distributed` because the scheduler runs as its own role
  there. No SPA change, so no vitest run and no snapshot.

## 7. Not in this spec

- **The leader's writes through the pool** — dispatch, the expectation ledger, reminders,
  escalations, purges. They are not fenced today and are not fenced by this spec. Between
  nodes that all have this feature the exposure shrinks: a slow database no longer deposes a
  leader at all, and a leader that is deposed learns it at its next fenced call, about 1 s,
  instead of at its next check. Fencing these writes themselves, one fenced transaction per
  write, is a change to about 45 store calls and their idempotency rules and is its own spec
  (§10 item 4).
- The pass-scoped holders' connections (D1).
- The budget itself: no bound of D-0159 changes.
- Any SPA surface: there is none, so there is no mock.

## 8. Requirements

- **FR-049.** A statement of the leader's fenced work that is refused for its budget, or whose
  connection is closed, does not end the leadership: the lock is held on a connection that
  carries no budgeted work, and the work is fenced by an epoch written at acquisition and
  checked at the start of every transaction, so that no transaction of a deposed leader commits
  after its successor holds the lock. A leader steps down in the tick it learns it is deposed.
- **NFR-042.** With a 30 ms server-side delay in front of every repair claim the scheduler loses
  no leadership in 20 slices; D-0159's bounds are unchanged; a budget refusal is logged at WARN
  and counted apart from errors; a liveness check is bounded at 2 s, a release at 3 s and the
  store's close at 10 s; every fenced transaction is bounded on the server, so that a
  predecessor that is frozen or cut off holds its successor no longer than its longest
  statement bound plus its idle bound (35 s for the scheduler, 50 s for a file provider) plus
  one retry, and a live one no longer than its transaction in flight and the statement that
  transaction's deadline cut; a leader that vanished
  loses its lock within about 11 s on a Linux server reached without a proxy; the pool is sized
  for two connections per scheduler and one more per concurrent reconcile, and stays at its
  floor without a file provider.

## 9. Numbers

FR-049 / NFR-042; iteration iter-0231; decision D-0296; migration 00125. The next free numbers
after it: FR-050 / NFR-043.

## 10. The owner's decisions

1. **The complete variant** — two connections and an epoch fence (B), stepping down at once (D),
   a budget refusal at WARN (E) — the owner's order of 2026-12-01, over the cancel-request
   variant, which loosens D-0159's bound.

Proposed by the author and confirmed by the owner's order of 2026-12-01 ("all three by the
author's recommendation"):

2. **Only the long-lived holders are split** (D1). The gate ledger and audit retention keep one
   connection.
3. **No mixed versions** (D7), also between two builds that both have FR-045.
4. **Fencing the leader's pool writes is a later spec**, FR-050, written after this one is
   built (§7).
5. **No mock**: no SPA surface.

Chosen by the author in revision 2, under the same order; the owner can overrule any of them:

6. **The stop covers the role `api` too**, on upgrade and on rollback (D7) — file providers
   lead there. It is the same stop FR-048 D9 already requires.
7. **The file provider takes its work connection per call** (D1), so the pool grows by five
   connections at most instead of by one per provider.
8. **A keepalive on the lock's session** (D3), so a leader that vanished is replaced in seconds
   and not after the operating system's default.
9. **The unused `TryBecomeLeader` is removed** (D6).

Pass 2 supported items 6–9. Chosen by the author in revision 3:

10. **One leadership-lost event at WARN** replaces `scheduler_leadership_check_failed` at ERROR
    (D5). An alert rule on the old event's name must be moved; the runbook says so.
11. **A server without `tcp_user_timeout` still gets a leader**, with a WARN (D3), instead of
    making a Linux database server a requirement.

Pass 3 supported items 10 and 11; pass 4 supported items 12 and 13. Chosen by the author in
revision 4:

12. **The bounds of an evaluation, an apply and an attempt record are set once per
    transaction**, not derived again before every statement (D3). Rejected: running them
    through the slice's envelope. It would save a work connection when a call's whole deadline
    runs out and shorten the wait behind a live predecessor by one statement bound, at the
    price of one more round trip before the statements of every evaluation and of a second
    deadline rule inside the apply's body, which the pool shares. Losing a work connection
    costs a reconnect and no leadership — that is what this spec establishes.
13. **`leader_epochs` is not schema-qualified** (D2), against pass 3's P3-1: no table of the
    store is, so qualifying one would break exactly the installation whose `search_path` is
    not `public`, while every other statement of it works.

## 11. Review history

**Pass 1 — CHANGES REQUIRED (4 P0, 4 P1, 4 P2, 2 P3), against revision 1 at `6ea0d09b`.** The
reviewer confirmed on PostgreSQL 16 that the fence is sound at READ COMMITTED and that no
interleaving breaks I4, and supported §10 items 2, 4 and 5. Answered in revision 2:

- **P0-1** two pinned connections per file provider exhaust the pool → the provider's work
  connection is per call; `RequiredMaxConns` restated (D1, I16).
- **P0-2** at REPEATABLE READ the fence statement answers 40001, not "no row" → 40001 on the
  fence statement is a moved epoch; the fenced method takes transaction options (D2, I4, I5).
- **P0-3** four of seven fenced methods had no server bound, and the wait formula was wrong →
  the table of D3; the two attempt records become transactions; the formula restated (D3, I7,
  NFR-042).
- **P0-4** the role `api` and a Down migration under a live leader were missing → D7; 42P01 on
  the fence statement is a lost leadership (D2).
- **P1-1** session settings could reach the pool, and `Release` could exceed its bound → the
  idle bound is `SET LOCAL`; the lock connection is never pooled again; one 3 s bound; sockets
  closed without waiting (D1, D3, D6, I15).
- **P1-2** `Store.Close` over the pool's own close → D6, I10.
- **P1-3** stepping down was not specified per call site → D5, I5.
- **P1-4** classification of a budget refusal → D4, I8.
- **P2-1** §2 corrected line by line. **P2-2** I12 states both costs. **P2-3** I3 reworded, the
  existing evaluation-fence test rewritten, the missing tests added (§4.3, §6). **P2-4** §4
  lists the interfaces, fakes, guards and documents.
- **P3-1** the runbook's query (§4.4). **P3-2** `TryBecomeLeader` removed (D6).

Added by the author beyond the review: the keepalive on the lock's session (D3, I17) — pass 1's
answer to D3 showed that a vanished predecessor is bounded by the operating system alone, and
that is true of its advisory lock as well.

**Pass 2 — CHANGES REQUIRED (0 P0, 4 P1, 5 P2, 1 P3), against revision 2 at `0fabffb8`.** The
reviewer found the four P0 of pass 1 resolved in substance, confirmed on PostgreSQL 16 the
40001 answer, the `SET LOCAL` idle bound and the keepalive (11.3 s idle, 10.4 s with data in
flight, no loss for a paused client), and supported §10 items 6–9. Answered in revision 3:

- **P1-1** the new pool formula gave 15 without a file provider and refused a start with
  `pool_max_conns=12` → the reconcile term is capped by the provider count (D1, I16).
- **P1-2** error paths wrote after a lost leadership and disagreed about 55P03 → one rule in
  the store, no `failRepairRange` after a lost leadership, a failed range is an error; the
  provider's attempt records hand the loss up and no metrics are published (D4, D5, I5, I8).
- **P1-3** the fence statement moved the snapshot away from the evaluation's instant, and the
  client and server deadlines of an evaluation coincided → the fence statement answers the
  clock; the client deadline is always the server bound plus the tolerance (D2, D3, I18).
- **P1-4** a file provider with no bundle never met the fence, and a core worker migrates →
  `Check` of a long-lived session reads its epoch; the rollback covers workers with a DSN (D5,
  D7, I9).
- **P2-1** keepalive portability → 22023 does not fail the acquisition; unix sockets and
  proxies stated (D3, I17).
- **P2-2** the 35 s and 50 s were stated without their condition; the claim's Begin deadline;
  the shared apply body → D3, D2, §4.1, NFR-042.
- **P2-3** `check_failed` contradicted `Lost()` → D5, §10 item 10.
- **P2-4** missing tests (I13, the reasons, the attempt records, the pool's order) and the
  mechanics of I12 → §5, §6.
- **P2-5** further files, tests and document rows → §4.
- **P3-1** an error of the lock statement closes the connection; the increment is one statement
  with a best-effort unlock on failure; `docs/status.md` at the merge → D2, §4.4.

**Pass 3 — CHANGES REQUIRED (0 P0, 2 P1, 3 P2, 1 P3), against revision 3 at `9c483e95`.** The
reviewer confirmed on PostgreSQL 16 and in the driver's code that the three `SET LOCAL` take no
snapshot and go as one message outside the statement cache, that the fence statement's clock
is the snapshot's instant, that every consumer of an evaluation's instant takes it from there,
that the extended `Check` never waits on a row lock, and that nothing but the row of D-0135
names the retired event; and supported §10 items 10 and 11. Answered in revision 4:

- **P1-1** a batch's client deadline after progress still failed the range, an existing test
  states the opposite of the 55P03 rule, and the materialization was named wrongly → the four
  forms of a refused batch, the marker, the closing record that was not written; the test
  rewritten; `isStatementTimeout` and the materialization unchanged (D4, I8, §4.1, §4.3, §6).
- **P1-2** the claim's Begin deadline broke D-0159's flat bound; an evaluation with almost no
  time left got no bound; the "server answers first" claim did not hold across statements →
  the two-phase deadline, the refusal under 1 ms, the claim restated and its cost named, the
  wait behind a live predecessor corrected (D2, D3, NFR-042, §10 item 12).
- **P2-1** the four keepalive settings in one string → one statement each (D2, D3, I17).
- **P2-2** two more provider events, the orphan apply, the concurrency slot, the `error` field
  → D5, §6.
- **P2-3** §4.3, §4.4 and §6 behind the text → the two runbook notes, the changelog, D-0267 in
  D-0296, the test files, I13 as a regression guard, the missing tests.
- **P3-1** the instant is read as UTC (D2); the schema qualification is declined (§10 item 13).

**Pass 4 — CHANGES REQUIRED (0 P0, 1 P1, 2 P2, 1 P3), against revision 4 at `fae195ef`.** The
reviewer walked every exit of `runRepairRangeOn` against D4, confirmed the two-phase deadline,
the marker, the evaluation's refusal and the corrected waits behind a live predecessor, and
supported §10 items 12 and 13. Answered in revision 5:

- **P1-1** revision 4 put `errSliceBudget` under the rule of the in-flight refusals, so a
  healthy range whose first batch had no time left would be failed → a batch refused before a
  statement always releases, as today; the split applies to the three in-flight forms only
  (D4, I8, §6).
- **P2-1** three cells of the classification → a closing record that fails for a reason other
  than its budget is an error; a superseded range is not a failing batch; the caller's context
  is tested before the predicate (D4, I8, §6).
- **P2-2** the bounds statement belongs to the first phase of the opening, and the phases end
  with the opening; `sliceRefusalIsOurs` counts the fence statement; two tests added (D2,
  §4.3, §6).
- **P3-1** the once-per-process state of the keepalive event lives on the store (D3).

**Pass 5 — CHANGES REQUIRED (0 P0, 0 P1, 3 P2, 1 P3), against revision 5 at `4a9cf307`.** The
reviewer wrote out every exit of `runRepairRangeOn` against every outcome of its closing
record, confirmed the two-phase opening for all seven fenced methods and for the claim's
cadence limit, and confirmed the rebase onto `1840985f`. Answered in revision 6:

- **P2-1** a range gone with its service was stated for a failing batch only, and read
  literally turned a release into a budget refusal → stated per closing function, today's
  answers. Revision 5 answered the batch's error alone when the closing record was refused,
  which took the retry from the tests that tell such a refusal by its prefix → the write's
  error keeps its prefix and, after a batch that failed for another reason, carries the
  batch's error and `errRepairBatchFailed` (D4, §4.1, §4.3, I8, §6).
- **P2-2** what the repair does on a stop was not said → no closing record, an error that
  wraps the context's, never nil; the silence and the immediate return are `lead`'s (D4, I8,
  §6).
- **P2-3** §4.3 named the wrong guard → `TestNoTestHoldsAPooledConnectionAcrossAStop`.
- **P3-1** the truncation list is `testdb`'s; `store.go` names the keepalive state;
  `servicerepair.go`'s summary follows D4; the red runs are stated against `1840985f`.

**Pass 6 — APPROVED (0 P0, 0 P1, 0 P2, 0 P3), against revision 6 at `760e46e2`.** The reviewer
rebuilt the table of exits of `runRepairRangeOn` and found no cell undefined, defined twice or
differing from `1840985f` without the spec saying so; confirmed that the retry helpers of the
store's tests work unchanged with `errRepairBatchFailed`; and confirmed that `lead`'s immediate
return on a stop runs its deferred shutdown and leaves `Run` to release the session.

## 12. Where the build differs from the text (D-0296)

The approved text above is kept as reviewed. D-0296 ("Deviations found in implementation",
"Round 2", "Round 3") holds all eighteen points with their reasons and tests; those that change
what a reader of this spec would expect are:

1. **`Lost()` answers `(reason, lost)`** in one call, the reason being the first one recorded;
   §4.1 and §4.2 speak of two questions.
2. **A blocked epoch increment answers SQLSTATE 57014, not 55P03.** Its 2 s bound is the session
   bound of D5 (`statement_timeout` and `lock_timeout` both 2 s), and the statement's timer ends
   first. No caller tells the two apart: the lock is freed, the connection closed, the next
   attempt follows the schedule.
3. **The holders' store interfaces carry the new constructor only.** The scheduler and the file
   provider ask for `TryBecomeLongLivedLeader`; `TryBecomeLeaderSession` stays in the store for
   the pass-scoped holders (I11).
4. **A pass-scoped session refuses a fenced call without a statement**, and its second `Release`
   is a no-op instead of a panic.
5. **`Release` and a transaction that ends beside it** (D6, I15). `Release` closes the socket of a
   work connection still inside a fenced transaction, for both holders, and touches no pooled
   connection another goroutine owns; a work connection of a released session never returns to
   the pool, also when its transaction's last answer arrived before the socket was closed.
6. **A stop is tested before every closing record of a repair** (D4), a completion and a release
   at the slice's end included, not only before a failed batch is classified.
7. **`Check` of a released long-lived session answers false with an error**; the text does not
   say what it answers.
8. **The file provider asks `Lost()` more often than §4.2 lists**: also after a call that did not
   answer `ErrLeadershipLost` and before it reads the managed projects.
9. **An alert evaluation ended by the leader's own stop still logs `service_alert_eval_failed` or
   `service_burn_eval_failed`.** D4's silence on a stop covers the slice only; the rest of the tick
   logs as before FR-049.
10. **§4.3's file list lacks one test**: `TestFR044NoMigrationAndSchemaUnchanged` registers
    migration 00125, as it did 00123 and 00124.
11. **Two reds of §6 read differently on the old code**: I1's is 15 of 20 slices, not 20 of 20, and
    I7's test was green before the change and is kept as a guard — the wait it bounds exists only
    once the lock and the work are on two connections.
