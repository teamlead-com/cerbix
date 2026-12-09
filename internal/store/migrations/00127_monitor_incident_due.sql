-- iter-0232 round 2 (defect 14): the automatic incident a monitor's transition owes is recorded with
-- the transition, so a process that stops between the transition's commit and the reconciler loses it
-- no longer.
--
-- The transition into down or up commits in recordCheckStatusTx; the reconciler opens or resolves the
-- monitor's automatic incident AFTER that commit. A stop, a crash or a failing database in between
-- left the outage without its incident (or the recovered monitor with its incident open), and no pass
-- noticed: the next result is down → down, which reconciles nothing.
--
-- incident_due_seq is the state_sequence of the transition whose reconcile has not finished, written
-- in the transition's own transaction (NULL for a DOWN that began in maintenance, which opens no
-- incident); incident_due_at is when it is due: the transition's clock, and the clock of the leader's
-- last claim of it once a repair pass has claimed it (round 3). The reconciler clears both in the
-- transaction that does its work, and the scheduler's leader reconciles every transition still due
-- after a grace period from the monitor's state — once its state_sequence has moved on, the due
-- transition is superseded and only cleared.
--
-- Down drops both. An older binary neither writes nor reads them.

-- +goose Up
ALTER TABLE monitors ADD COLUMN IF NOT EXISTS incident_due_seq bigint;
ALTER TABLE monitors ADD COLUMN IF NOT EXISTS incident_due_at timestamptz;
CREATE INDEX IF NOT EXISTS monitors_incident_due_idx ON monitors (incident_due_at) WHERE incident_due_seq IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS monitors_incident_due_idx;
ALTER TABLE monitors DROP COLUMN IF EXISTS incident_due_at;
ALTER TABLE monitors DROP COLUMN IF EXISTS incident_due_seq;
