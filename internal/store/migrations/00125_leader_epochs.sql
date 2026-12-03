-- FR-049 / NFR-042 (docs/specs/func-leader-epoch-fence.md D2, iter-0231, D-0296): the epoch fence of
-- the long-lived leaders — the scheduler and every file provider.
--
-- One row per advisory-lock key. A leader's acquisition increments the row of its key ONCE, on its
-- lock connection, right after pg_try_advisory_lock; every transaction it then runs on a work
-- connection starts with
--
--   SELECT statement_timestamp() FROM leader_epochs WHERE lock_key = $1 AND epoch = $2 FOR SHARE
--
-- and holds that share lock until it ends. A successor's increment waits for it, so once a successor
-- holds its epoch no transaction of an earlier epoch commits. The row shows the last epoch ISSUED,
-- not who holds the lock (pg_locks says that), and is never edited by hand. It holds no tenant data;
-- testdb.TruncateAll does not truncate it: an epoch grows across tests as it does across restarts.
--
-- The table is named without a schema, like every table of the store (§10 item 13).
--
-- Down drops it. A Down run while a new node leads is a lost leadership on its next fence statement
-- (42P01) and a failed Check (D7); docs/runbook.md gives the stop order for upgrade and rollback.

-- +goose Up
CREATE TABLE leader_epochs (
    lock_key    bigint PRIMARY KEY,
    epoch       bigint NOT NULL,
    acquired_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE leader_epochs;
