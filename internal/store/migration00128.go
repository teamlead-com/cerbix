package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Migration 00128 — a composite's children in one form, and what that changes (iter-0232 rounds 5–8).
//
// It is a Go migration, the only one of the tree, and the reason is the evaluation epoch. Where the
// migration changes what a composite MEANS, it writes what a PATCH of that composite writes, an epoch
// included, and an epoch's snapshot is the Go encoding of every SLI member's evaluation semantics
// (domain.MonitorEvaluationSemantics, json.Marshal, domain.EpochSnapshotHash) — of any monitor type,
// with each credentialed type's canonical setting defaults. SQL cannot reproduce that byte for byte,
// so the migration computes it with the domain's own projection.
// TestMigration00128OpensTheEpochAPatchWould compares the result with a PATCH's.
//
// It is FROZEN AT SCHEMA 128 (iter-0232 round 8, review finding P2-1). It runs once, on a database at
// version 127, with the code of whatever release upgrades that database — one that may have added
// columns since. So every statement here is its own, naming the columns of schema 128, and the file
// calls none of the store's code, which follows the current schema: not the revision fence, the
// timeline, the schedule or the epoch writers, not monitorColumns or scanMonitor, not a lock helper.
// What it takes from elsewhere is the domain's in-memory projection, which reads no table.
// TestMigration00128IsFrozenAtSchema128 parses this file and refuses any reference to the package's
// other declarations. Each statement below names the store statement it copies, and where it differs.
//
// It is registered with goose under the version 00128, so a database that applied the SQL file of
// round 5 or 6 does not run it again (00128 is unreleased; such a database is a development one). The
// goose command-line tool cannot run a Go migration: docs/runbook.md says how a rollback past 00128
// removes its version row instead — its Down changes nothing.
//
// What it does, in ONE transaction of its own (goose runs it outside one, see migrate00128Up):
//
//   - Every composite's config.children is written as the API stores it since round 4 and 5: each
//     element trimmed of what strings.TrimSpace trims (as domain.Monitor.ChildIDs trims), in lower
//     case, named once where first named, empty elements dropped, joined by "," with no space. Only a
//     JSON string is read; no children key stays none.
//   - A composite in mode exactly "quorum" whose quorum is a string of decimal digits (any length,
//     compared as a number) above N >= 1 — N the distinct children left — gets N as its quorum.
//   - A composite with no child left (N = 0) is paused, whatever its mode and quorum: nothing is left
//     to vote, and it was down at every run (internal/prober/composite.go). An already paused one is
//     not written.
//   - A composite whose enabled, quorum or vote composition changed is REVISED as a PATCH revises
//     it: a new execution_revision (the D-0142 fence, last_result_ts reset), updated_at, its row in
//     monitor_execution_revisions, its monitor_schedule row closed at the old interval and set to the
//     new revision — or removed, when it is paused — and an evaluation epoch for every service whose
//     SLI names it, unless the snapshot is unchanged. The vote composition is what the evaluator
//     counts: in mode quorum every element is a vote, so a dropped duplicate is a change; in mode all
//     and any it is the SET of children, which letter case, white space and a duplicate never change.
//   - The epochs are opened for EVERY such service: a PATCH refuses a monitor that more than
//     MaxServicesPerMonitor services name, the migration does not (round 8), so no stored database
//     stops the upgrade on it.
//   - A change of spelling alone writes the config and nothing else: no revision, no updated_at, no
//     epoch.
//   - No audit row: the migration is no person's action.
//   - A second run finds every composite in the form and writes nothing, takes no lock.
func init() {
	goose.AddNamedMigrationNoTxContext("00128_composite_children_canonical.go", migrate00128Up, migrate00128Down)
}

// migrateLedgerPolicyKey carries the instance's expected-run ledger policy from Migrate to a Go
// migration that closes schedule segments, so it materializes the windows a PATCH would.
type migrateLedgerPolicyKey struct{}

type migrateLedgerPolicy struct{ retentionDays, gapWindowsMax int }

// ledgerPolicy00128 is the policy Migrate was given, each value outside its bounds replaced by its
// default as the store takes it (Store.WithExpectedRunPolicy), or the defaults.
func ledgerPolicy00128(ctx context.Context) migrateLedgerPolicy {
	out := migrateLedgerPolicy{retentionDays: domain.DefaultExpectedRunRetentionDays, gapWindowsMax: domain.DefaultExpectedRunGapWindowsMax}
	if p, ok := ctx.Value(migrateLedgerPolicyKey{}).(migrateLedgerPolicy); ok {
		if p.retentionDays >= domain.MinExpectedRunRetentionDays && p.retentionDays <= domain.MaxExpectedRunRetentionDays {
			out.retentionDays = p.retentionDays
		}
		if p.gapWindowsMax >= domain.MinExpectedRunGapWindowsMax && p.gapWindowsMax <= domain.MaxExpectedRunGapWindowsMax {
			out.gapWindowsMax = p.gapWindowsMax
		}
	}
	return out
}

// migrate00128Up runs the migration in a pgx transaction of its own on one of goose's connections.
// goose records the version after it commits, outside it; a process that dies between the two runs
// it again, and a second run writes nothing.
func migrate00128Up(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: 00128 connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("store: 00128 needs the pgx driver, got %T", driverConn)
		}
		return pgx.BeginFunc(ctx, c.Conn(), func(tx pgx.Tx) error {
			return compositeChildrenCanonicalTx(ctx, tx, ledgerPolicy00128(ctx))
		})
	})
}

// migrate00128Down is intentionally a no-op: the spellings the migration replaced named the same
// monitors, and an older binary reads the canonical text as it reads any list it stored. A quorum
// brought down to N, a paused composite, the revision, its timeline row and the epochs stay as they
// are: the old values are not kept.
func migrate00128Down(context.Context, *sql.DB) error { return nil }

// plan00128 is what the migration does to one composite.
type plan00128 struct {
	config map[string]string // the config to store; nil: unchanged
	pause  bool              // enabled := false
	revise bool              // the composite's meaning changed: a revision and its epochs
}

func (p plan00128) writes() bool { return p.config != nil || p.pause }

// plan00128For decides, from the stored enabled flag and config alone, so a second run over its own
// result decides nothing. The mode is read as domain.Monitor.CompositeMode reads it at schema 128:
// "quorum" exactly is quorum, anything else is not.
func plan00128For(enabled bool, config map[string]string) plan00128 {
	var p plan00128
	next := maps.Clone(config)
	var votes, children []string
	raw, has := config["children"]
	if has {
		for _, e := range strings.Split(raw, ",") {
			if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
				votes = append(votes, e)
			}
		}
		children = once00128(votes)
		if canonical := strings.Join(children, ","); canonical != raw {
			next["children"] = canonical
			p.config = next
		}
	}
	n := len(children)
	if config["mode"] == "quorum" {
		if len(children) != len(votes) {
			p.revise = true // a child named twice was two votes
		}
		if q := config["quorum"]; n >= 1 && decimalDigits(q) && decimalAbove(q, n) {
			next["quorum"] = strconv.Itoa(n)
			p.config = next
			p.revise = true
		}
	}
	if n == 0 && enabled {
		p.pause = true
		p.revise = true
	}
	return p
}

// once00128 is the elements in order, each where first named.
func once00128(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, e := range in {
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out
}

// decimalDigits: s is one or more ASCII decimal digits — no sign, no point, no space.
func decimalDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// decimalAbove compares a string of decimal digits of any length with n, as numbers.
func decimalAbove(digits string, n int) bool {
	digits = strings.TrimLeft(digits, "0")
	ns := strconv.Itoa(n)
	if len(digits) != len(ns) {
		return len(digits) > len(ns)
	}
	return digits > ns
}

// composite00128 is a composite as the migration reads it.
type composite00128 struct {
	id, projectID string
	plan          plan00128
}

// readComposites00128 reads composites and plans each. A config that is not a JSON object of strings
// is not read: no reader of the product can read that monitor, and its epoch could not be written.
func readComposites00128(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]composite00128, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 00128 read composites: %w", err)
	}
	defer rows.Close()
	var out []composite00128
	for rows.Next() {
		var c composite00128
		var enabled bool
		var raw []byte
		if err := rows.Scan(&c.id, &c.projectID, &enabled, &raw); err != nil {
			return nil, fmt.Errorf("store: 00128 scan composite: %w", err)
		}
		var config map[string]string
		if len(raw) > 0 && json.Unmarshal(raw, &config) != nil {
			continue
		}
		if c.plan = plan00128For(enabled, config); c.plan.writes() {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// compositeChildrenCanonicalTx is the migration's body. It writes a revised composite as a PATCH
// writes it — the row with the fence, the timeline row, the schedule — and then opens the epochs,
// once every row is written, so a service naming two revised composites gets one epoch describing
// both.
func compositeChildrenCanonicalTx(ctx context.Context, tx pgx.Tx, policy migrateLedgerPolicy) error {
	// Without a lock first: a database in the form is read and left alone.
	found, err := readComposites00128(ctx, tx,
		`SELECT id::text, project_id::text, enabled, config FROM monitors WHERE type = 'composite'`)
	if err != nil || len(found) == 0 {
		return err
	}
	ids := make([]string, 0, len(found))
	projects := map[string]bool{}
	for _, c := range found {
		ids = append(ids, c.id)
		projects[c.projectID] = true
	}
	// The tenants — every organization, then every project, FOR KEY SHARE, each in id order: the
	// store's keyShareTenantsTx at schema 128 — then the composites in id order (lock_order.go), each
	// read again under its lock.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations
		 WHERE id IN (SELECT org_id FROM projects WHERE id = ANY($1::uuid[]))
		 ORDER BY id FOR KEY SHARE`, sorted00128(projects)); err != nil {
		return fmt.Errorf("store: 00128 key-share the organizations: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM projects WHERE id = ANY($1::uuid[]) ORDER BY id FOR KEY SHARE`,
		sorted00128(projects)); err != nil {
		return fmt.Errorf("store: 00128 key-share the projects: %w", err)
	}
	locked, err := readComposites00128(ctx, tx,
		`SELECT id::text, project_id::text, enabled, config FROM monitors
		  WHERE id = ANY($1::uuid[]) AND type = 'composite'
		  ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return err
	}
	revised := map[string][]string{} // project → its revised composites, in id order
	var all []string                 // every revised composite, in id order
	for _, c := range locked {
		var config []byte
		if c.plan.config != nil {
			if config, err = json.Marshal(c.plan.config); err != nil {
				return fmt.Errorf("store: 00128 encode config: %w", err)
			}
		}
		if !c.plan.revise {
			if _, err := tx.Exec(ctx, `UPDATE monitors SET config = $2 WHERE id = $1`, c.id, config); err != nil {
				return fmt.Errorf("store: 00128 write children: %w", err)
			}
			continue
		}
		// The D-0142 fence (the store's revisionFenceSetSQL at schema 128): the generation raised and
		// last_result_ts reset, kept only for a push monitor, which a composite never is.
		if _, err := tx.Exec(ctx,
			`UPDATE monitors
			    SET config = COALESCE($2::jsonb, config),
			        enabled = enabled AND NOT $3,
			        updated_at = now(),
			        execution_revision = execution_revision + 1,
			        last_result_ts = CASE WHEN type = 'push' THEN last_result_ts ELSE NULL END
			  WHERE id = $1`, c.id, config, c.plan.pause); err != nil {
			return fmt.Errorf("store: 00128 revise composite: %w", err)
		}
		revised[c.projectID] = append(revised[c.projectID], c.id)
		all = append(all, c.id)
	}
	order := make(map[string]bool, len(revised))
	for projectID := range revised {
		order[projectID] = true
	}
	for _, projectID := range sorted00128(order) {
		// The generation each write created, then the schedule: the segment closed at the old
		// interval, the row set to the new revision, or removed for a paused composite.
		if err := timeline00128(ctx, tx, projectID, revised[projectID]); err != nil {
			return err
		}
		if err := schedule00128(ctx, tx, policy, projectID, revised[projectID]); err != nil {
			return err
		}
	}
	return epochs00128(ctx, tx, all)
}

// timeline00128 records what each revised composite's new generation IS: the store's
// writeRevisionTimeline at schema 128.
func timeline00128(ctx context.Context, tx pgx.Tx, projectID string, monitorIDs []string) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO monitor_execution_revisions
		     (project_id, monitor_id, execution_revision,
		      interval_seconds, confirm_interval_seconds, timeout_seconds, retries, effective_from)
		 SELECT m.project_id, m.id, m.execution_revision,
		        m.interval_seconds, m.confirm_interval_seconds, m.timeout_seconds, m.retries,
		        statement_timestamp()
		   FROM monitors m
		  WHERE m.id = ANY($1::uuid[]) AND m.project_id = $2
		 ON CONFLICT (monitor_id, execution_revision) DO NOTHING`,
		monitorIDs, projectID); err != nil {
		return fmt.Errorf("store: 00128 write revision timeline: %w", err)
	}
	return nil
}

// closeScheduleSegment00128SQL is the store's closeScheduleSegmentSQL at schema 128, its
// expectedRunGapCTESQL("statement_timestamp()", "$2", "(statement_timestamp() - make_interval(days =>
// $3))") written out: the open window segment closed at the OLD interval — its missed windows
// materialized as never issued, newest first, at most $2 per monitor and none before the retention
// floor of $3 days, the fence set where older ones were skipped — and the schedule row set to the new
// revision. next_due_at is not touched (FR-032 invariant 14a).
//
// $1 monitor_id[]  $2 cap  $3 retention_days
const closeScheduleSegment00128SQL = `
WITH picked AS (
    SELECT s.monitor_id, s.project_id,
           s.execution_revision AS schedule_revision, m.region AS monitor_region,
           s.interval_in_force,
           s.next_due_at + make_interval(secs => s.interval_in_force) AS first_expected,
           (s.confirm_phase AND m.confirm_interval_seconds > 0 AND m.failure_threshold > 1)
               AS new_confirm_phase,
           m.execution_revision AS new_revision
      FROM monitor_schedule s
      JOIN monitors m ON m.id = s.monitor_id AND m.project_id = s.project_id
     WHERE s.monitor_id = ANY($1::uuid[])
     ORDER BY s.monitor_id
       FOR UPDATE OF s
),
candidate AS (
    SELECT p.monitor_id, p.project_id, p.schedule_revision, p.monitor_region,
           p.interval_in_force, p.first_expected,
           p.first_expected + make_interval(secs => p.interval_in_force::float8 * k) AS due_at,
           row_number() OVER (PARTITION BY p.monitor_id ORDER BY k DESC) AS rn
      FROM picked p
      CROSS JOIN LATERAL generate_series(
              GREATEST(0::bigint,
                       ceil(EXTRACT(epoch FROM (
                                GREATEST((statement_timestamp() - make_interval(days => $3))::timestamptz,
                                         statement_timestamp()::timestamptz - make_interval(
                                             secs => p.interval_in_force::float8 * $2::float8))
                                - p.first_expected)) / p.interval_in_force)::bigint),
              floor(EXTRACT(epoch FROM (
                       statement_timestamp()::timestamptz - interval '1 microsecond' - p.first_expected))
                    / p.interval_in_force)::bigint) AS k
),
missed AS (
    INSERT INTO expected_runs (project_id, monitor_id, due_at, job_id,
                               execution_revision, region, interval_seconds)
    SELECT c.project_id, c.monitor_id, c.due_at, NULL, c.schedule_revision, c.monitor_region,
           c.interval_in_force
      FROM candidate c
     WHERE c.rn <= $2
    ON CONFLICT (monitor_id, due_at) DO NOTHING
),
fence AS (
    SELECT c.monitor_id, min(c.due_at) AS truncated_before
      FROM candidate c
     WHERE c.rn <= $2
     GROUP BY c.monitor_id
    HAVING min(c.due_at) > min(c.first_expected)
)
UPDATE monitor_schedule s
   SET confirm_phase        = p.new_confirm_phase,
       execution_revision   = p.new_revision,
       gap_truncated_before = GREATEST(s.gap_truncated_before, f.truncated_before),
       updated_at           = statement_timestamp()
  FROM picked p
  LEFT JOIN fence f ON f.monitor_id = p.monitor_id
 WHERE s.monitor_id = p.monitor_id`

// schedule00128 is the store's syncMonitorScheduleTx at schema 128: the open segment closed, the row
// of a monitor that stopped expecting runs (a paused composite) removed, and a row created for one
// that newly expects them (never the case here: the migration enables nothing). The participant
// condition is the store's scheduleParticipantSQL at schema 128.
func schedule00128(ctx context.Context, tx pgx.Tx, policy migrateLedgerPolicy, projectID string, monitorIDs []string) error {
	if _, err := tx.Exec(ctx, closeScheduleSegment00128SQL, monitorIDs, policy.gapWindowsMax, policy.retentionDays); err != nil {
		return fmt.Errorf("store: 00128 close schedule segment: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM monitor_schedule s
		  USING monitors m
		  WHERE s.monitor_id = m.id AND s.project_id = m.project_id
		    AND m.id = ANY($1::uuid[]) AND m.project_id = $2
		    AND NOT (m.enabled AND m.type <> 'push' AND m.interval_seconds > 0)`,
		monitorIDs, projectID); err != nil {
		return fmt.Errorf("store: 00128 delete monitor schedule: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO monitor_schedule
		     (project_id, monitor_id, next_due_at, interval_in_force, confirm_phase,
		      execution_revision)
		 SELECT m.project_id, m.id, statement_timestamp(), m.interval_seconds, false,
		        m.execution_revision
		   FROM monitors m
		  WHERE m.id = ANY($1::uuid[]) AND m.project_id = $2
		    AND m.enabled AND m.type <> 'push' AND m.interval_seconds > 0
		 ON CONFLICT (monitor_id) DO NOTHING`,
		monitorIDs, projectID); err != nil {
		return fmt.Errorf("store: 00128 ensure monitor schedule: %w", err)
	}
	return nil
}

// boundaryLag00128 is nil in the product. A test sets it to read an attempt's epoch boundary from an
// instant that much before the statement's own — what a minute turning between the boundary's
// statement and the epochs' inserts does, without waiting for one.
var boundaryLag00128 func(attempt int) time.Duration

// epochs00128 opens an evaluation epoch, as the store's BumpEpochsForMonitor opens one, for every
// service whose SLI names a revised composite — every one of them, with no cap (round 8). A PATCH
// refuses a monitor named by more than MaxServicesPerMonitor services because a routine edit must not
// take unbounded locks; the migration is no routine edit, and a refusal would stop the upgrade. The
// services are locked in one pass in id order (lock_order.go, "Rows of services"), FOR NO KEY UPDATE;
// one deleted meanwhile is not locked and gets no epoch. One boundary for the whole migration, the
// first minute boundary at or after its statement, so every epoch it opens begins together — and no
// epoch begins before it was created: an attempt a minute turned through is opened again
// (attemptEpochs00128).
func epochs00128(ctx context.Context, tx pgx.Tx, composites []string) error {
	if len(composites) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT r.service_id::text, r.project_id::text
		   FROM service_member_refs r
		   JOIN monitors m ON m.id = r.monitor_id AND m.project_id = r.project_id
		  WHERE r.monitor_id = ANY($1::uuid[]) AND r.role = 'sli'`, composites)
	if err != nil {
		return fmt.Errorf("store: 00128 services declaring the composites: %w", err)
	}
	naming := map[string]string{} // service → the project of its references
	var ids []string
	for rows.Next() {
		var serviceID, projectID string
		if err := rows.Scan(&serviceID, &projectID); err != nil {
			rows.Close()
			return fmt.Errorf("store: 00128 scan service ref: %w", err)
		}
		naming[serviceID] = projectID
		ids = append(ids, serviceID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: 00128 services declaring the composites: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	rows, err = tx.Query(ctx,
		`SELECT id::text, project_id::text FROM services WHERE id = ANY($1::uuid[]) ORDER BY id FOR NO KEY UPDATE`, ids)
	if err != nil {
		return fmt.Errorf("store: 00128 lock the services: %w", err)
	}
	var lockedIDs []string
	for rows.Next() {
		var serviceID, projectID string
		if err := rows.Scan(&serviceID, &projectID); err != nil {
			rows.Close()
			return fmt.Errorf("store: 00128 lock the services: %w", err)
		}
		if naming[serviceID] == projectID {
			lockedIDs = append(lockedIDs, serviceID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: 00128 lock the services: %w", err)
	}
	for attempt := 0; ; attempt++ {
		straddled, err := attemptEpochs00128(ctx, tx, lockedIDs, naming, attempt)
		if err != nil || !straddled {
			return err
		}
	}
}

// attempts00128 bounds how often the epochs are opened again because a minute turned while they were
// written: each further attempt needs another turn within its few milliseconds.
const attempts00128 = 3

// attemptEpochs00128 opens the epochs at one boundary, in a savepoint. The boundary is the first
// minute boundary at or after the instant of its own statement, and the epochs are written by later
// statements, so a minute that turns in between leaves an epoch effective BEFORE it was created: its
// whole first minute, the part before the change included, counted under it. Such an attempt is rolled
// back to the savepoint — its epochs, the epochs it superseded, the ranges it cancelled and its
// epoch_fanout counts — and reported as straddled, so the epochs are opened again at the next
// boundary; the service locks, taken before, are kept. The last attempt is kept whatever it found, as a
// PATCH keeps it (serviceepochs.go resolves its boundary the same way).
func attemptEpochs00128(ctx context.Context, tx pgx.Tx, serviceIDs []string, naming map[string]string, attempt int) (straddled bool, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("store: 00128 savepoint: %w", err)
	}
	defer func() {
		if err != nil || straddled {
			if rerr := sp.Rollback(ctx); rerr != nil && err == nil {
				err = fmt.Errorf("store: 00128 roll back to the savepoint: %w", rerr)
			}
		}
	}()
	var lag time.Duration
	if boundaryLag00128 != nil {
		lag = boundaryLag00128(attempt)
	}
	var effectiveAt time.Time
	if err := sp.QueryRow(ctx,
		`WITH t AS (SELECT statement_timestamp() - make_interval(secs => $1::float8) AS at)
		 SELECT CASE WHEN date_bin('1 minute', at, 'epoch'::timestamptz) = at
		             THEN at
		             ELSE date_bin('1 minute', at, 'epoch'::timestamptz) + interval '1 minute' END
		   FROM t`, lag.Seconds()).Scan(&effectiveAt); err != nil {
		return false, fmt.Errorf("store: 00128 resolve epoch boundary: %w", err)
	}
	var opened []string
	for _, serviceID := range serviceIDs {
		id, err := epochForService00128(ctx, sp, naming[serviceID], serviceID, effectiveAt)
		if err != nil {
			return false, err
		}
		if id != "" {
			opened = append(opened, id)
		}
	}
	if err := sp.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM service_evaluation_epochs WHERE id = ANY($1::uuid[]) AND created_at > effective_at)`,
		opened).Scan(&straddled); err != nil {
		return false, fmt.Errorf("store: 00128 check the epochs' boundary: %w", err)
	}
	if straddled && attempt < attempts00128-1 {
		return true, nil
	}
	straddled = false
	if err := sp.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: 00128 release the savepoint: %w", err)
	}
	return false, nil
}

// epochForService00128 is the store's bumpEpochForService at schema 128, answering the id of the epoch
// it opened ("" for none): the declaration in force at
// the epoch's own boundary and its SLI members' snapshot; nothing when the snapshot's hash is the
// current epoch's; otherwise the epochs at that boundary superseded (and the repair ranges they
// started cancelled), the new epoch written and counted as epoch_fanout.
func epochForService00128(ctx context.Context, tx pgx.Tx, projectID, serviceID string, effectiveAt time.Time) (string, error) {
	var revisionID string
	var sli []string
	var policyJSON []byte
	err := tx.QueryRow(ctx,
		`SELECT r.id::text, r.policies,
		        COALESCE(ARRAY(SELECT m.monitor_id::text FROM service_definition_members m
		                        WHERE m.revision_id = r.id AND m.role = 'sli'
		                        ORDER BY m.monitor_id), '{}')
		   FROM service_definition_revisions r
		  WHERE r.service_id = $1 AND r.state = 'effective' AND r.effective_at <= $2
		  ORDER BY r.effective_at DESC, r.revision DESC
		  LIMIT 1`, serviceID, effectiveAt).Scan(&revisionID, &policyJSON, &sli)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: 00128 resolve declaration at boundary: %w", err)
	}
	if len(sli) == 0 {
		return "", nil
	}
	// Only the freshness policy reaches a snapshot, and only it is decoded; the store decodes the
	// whole policy object (domain.ServicePolicies).
	var policies struct {
		Freshness domain.FreshnessPolicy `json:"freshness"`
	}
	if err := json.Unmarshal(policyJSON, &policies); err != nil {
		return "", fmt.Errorf("store: 00128 decode policies: %w", err)
	}
	members, err := members00128(ctx, tx, projectID, sli, policies.Freshness)
	if err != nil {
		return "", err
	}
	hash := domain.EpochSnapshotHash(members)
	var currentHash string
	err = tx.QueryRow(ctx,
		`SELECT snapshot_hash FROM service_evaluation_epochs
		  WHERE service_id = $1 AND state = 'effective'
		  ORDER BY effective_at DESC, epoch_seq DESC LIMIT 1`, serviceID).Scan(&currentHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("store: 00128 read current epoch hash: %w", err)
	}
	if currentHash == hash {
		return "", nil
	}
	superseded, err := tx.Query(ctx,
		`UPDATE service_evaluation_epochs SET state = 'superseded_before_effect'
		  WHERE service_id = $1 AND effective_at = $2 AND state = 'effective'
		  RETURNING id::text`, serviceID, effectiveAt)
	if err != nil {
		return "", fmt.Errorf("store: 00128 supersede epoch at boundary: %w", err)
	}
	var origins []string
	for superseded.Next() {
		var id string
		if err := superseded.Scan(&id); err != nil {
			superseded.Close()
			return "", fmt.Errorf("store: 00128 scan superseded id: %w", err)
		}
		origins = append(origins, id)
	}
	superseded.Close()
	if err := superseded.Err(); err != nil {
		return "", fmt.Errorf("store: 00128 supersede epoch at boundary: %w", err)
	}
	if len(origins) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE service_repair_ranges SET state = 'superseded', updated_at = now()
			  WHERE service_id = $1 AND origin_id = ANY($2::uuid[]) AND state IN ('pending','running')`,
			serviceID, origins); err != nil {
			return "", fmt.Errorf("store: 00128 cancel superseded ranges: %w", err)
		}
	}
	snapshot, err := json.Marshal(members)
	if err != nil {
		return "", fmt.Errorf("store: 00128 encode epoch snapshot: %w", err)
	}
	var seq int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(epoch_seq), 0) + 1 FROM service_evaluation_epochs WHERE service_id = $1`,
		serviceID).Scan(&seq); err != nil {
		return "", fmt.Errorf("store: 00128 next epoch seq: %w", err)
	}
	var epochID string
	if err := tx.QueryRow(ctx,
		// lock-order: one service row, held FOR NO KEY UPDATE by epochs00128's pass of "Rows of services".
		`INSERT INTO service_evaluation_epochs
		   (service_id, project_id, epoch_seq, revision_id, created_at, effective_at, snapshot, snapshot_hash)
		 VALUES ($1,$2,$3,$4, statement_timestamp(), $5,$6,$7) RETURNING id::text`,
		serviceID, projectID, seq, revisionID, effectiveAt, snapshot, hash).Scan(&epochID); err != nil {
		return "", fmt.Errorf("store: 00128 insert execution epoch: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO service_metric_events (kind, value) VALUES ('epoch_fanout', 1)
		 ON CONFLICT (kind) DO UPDATE SET value = service_metric_events.value + EXCLUDED.value`); err != nil {
		return "", fmt.Errorf("store: 00128 bump metric event epoch_fanout: %w", err)
	}
	return epochID, nil
}

// members00128 is the store's loadEpochMembers at schema 128: every SLI member's evaluation semantics,
// staleness deadline and dead-man baseline, in the declaration's order. It reads only the columns the
// projection reads — never push_token_enc; the encrypted config keys are dropped unread, as the
// store's decrypt-free reader drops them — and the generations of the secrets the members reference.
func members00128(ctx context.Context, tx pgx.Tx, projectID string, sli []string, freshness domain.FreshnessPolicy) ([]domain.EpochMember, error) {
	if freshness.ActiveMultiplier == 0 && freshness.ActiveFloor == 0 {
		freshness = domain.DefaultFreshnessPolicy()
	}
	gens := map[string]map[string]string{}
	grows, err := tx.Query(ctx,
		`SELECT r.monitor_id::text, r.setting_key, COALESCE(s.rotated_at, s.created_at)
		   FROM monitor_secret_refs r
		   JOIN project_secrets s ON s.id = r.secret_id AND s.project_id = r.project_id
		  WHERE r.monitor_id = ANY($1::uuid[]) AND r.project_id = $2`, sli, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: 00128 read credential generations: %w", err)
	}
	for grows.Next() {
		var monitorID, key string
		var gen time.Time
		if err := grows.Scan(&monitorID, &key, &gen); err != nil {
			grows.Close()
			return nil, fmt.Errorf("store: 00128 scan credential generation: %w", err)
		}
		if gens[monitorID] == nil {
			gens[monitorID] = map[string]string{}
		}
		gens[monitorID][key] = gen.UTC().Format(time.RFC3339Nano)
	}
	grows.Close()
	if err := grows.Err(); err != nil {
		return nil, fmt.Errorf("store: 00128 read credential generations: %w", err)
	}

	byID := map[string]domain.EpochMember{}
	rows, err := tx.Query(ctx,
		`SELECT id::text, type, target, method, region, interval_seconds, timeout_seconds, retries,
		        grace_seconds, enabled, conditions, config, COALESCE(push_armed_at, created_at)
		   FROM monitors WHERE id = ANY($1::uuid[]) AND project_id = $2`, sli, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: 00128 read declared members: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m domain.Monitor
		var typ string
		var config []byte
		var armedAt time.Time
		if err := rows.Scan(&m.ID, &typ, &m.Target, &m.Method, &m.Region, &m.IntervalSeconds, &m.TimeoutSeconds,
			&m.Retries, &m.GraceSeconds, &m.Enabled, &m.Conditions, &config, &armedAt); err != nil {
			return nil, fmt.Errorf("store: 00128 scan declared member: %w", err)
		}
		m.Type = domain.MonitorType(typ)
		if len(config) > 0 {
			if err := json.Unmarshal(config, &m.Config); err != nil {
				return nil, fmt.Errorf("store: 00128 decode member config: %w", err)
			}
			for k := range m.Config {
				if domain.EncryptedMonitorConfigKeys[k] {
					delete(m.Config, k)
				}
			}
		}
		sem, err := domain.MonitorEvaluationSemantics(m, gens[m.ID])
		if err != nil {
			return nil, err
		}
		byID[m.ID] = domain.EpochMember{
			MonitorID: m.ID,
			Semantics: sem,
			StaleAfter: domain.ResolveStaleAfter(freshness, m.Type,
				time.Duration(m.IntervalSeconds)*time.Second, time.Duration(m.GraceSeconds)*time.Second),
			ArmedAt: armedAt,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 00128 read declared members: %w", err)
	}
	out := make([]domain.EpochMember, 0, len(sli))
	for _, id := range sli {
		m, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("store: 00128 declared sli member %s is not a monitor in this project", id)
		}
		out = append(out, m)
	}
	return out, nil
}

func sorted00128(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
