package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/sla"
)

// SLICounts are heartbeat aggregates over a window, with maintenance-window
// heartbeats already excluded.
type SLICounts struct {
	Total        int64
	Up           int64
	AvgLatencyMS float64
	P95LatencyMS float64
	// DataFrom is the UTC day the counted data starts when the window is INCOMPLETE — no data
	// older than the window exists in its scope — and nil when it is complete (D-0268).
	DataFrom *time.Time
	// LatencyFrom is the UTC day the raw latency aggregates start, set only when that is later
	// than the first day availability covers (availability can reach back through the daily
	// rollup; latency cannot).
	LatencyFrom *time.Time
}

// monitorSLISQL is MonitorSLI's statement: $1 monitor, $2 window start, $3-$5 windowDays.
var monitorSLISQL = `WITH scope AS (SELECT $1::uuid AS id), ` + windowRollupCTEs(2, 3, 4, 5) + `,
		 ` + maintenanceWindowsCTE("scope", "$2") + `,
		 raw AS (
		     SELECT count(*)::bigint AS total,
		            count(*) FILTER (WHERE h.up)::bigint AS up,
		            COALESCE(avg(h.latency_ms) FILTER (WHERE h.up), 0)::float8 AS avg_ms,
		            COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY h.latency_ms) FILTER (WHERE h.up), 0)::float8 AS p95_ms,
		            min(h.ts) AS first_ts
		       FROM heartbeats h
		      WHERE h.monitor_id = $1 AND h.ts >= $2
		        AND ` + maintenanceExcluded + `
		 )
		 SELECT raw.total, raw.up, raw.avg_ms, raw.p95_ms, raw.first_ts, ` + scopeRollupColumns + `
		   FROM raw`

// MonitorSLI aggregates a monitor's heartbeats since `since`, excluding any that
// fall inside a maintenance window covering the monitor (monitor-scoped or its
// project-scoped windows). Availability reaches back through the daily rollup when the
// window is longer than raw retention; latency stays raw (D-0268). Raw aggregate and rollup
// part are ONE statement — one snapshot (see slawindow.go).
func (s *Store) MonitorSLI(ctx context.Context, monitorID string, since time.Time) (SLICounts, error) {
	var c SLICounts
	var firstRaw, firstRollup *time.Time
	var rollTotal, rollUp int64
	var complete bool
	ceil, day, today := windowDays(since)
	err := s.pool.QueryRow(ctx, monitorSLISQL,
		monitorID, since, ceil, day, today).Scan(&c.Total, &c.Up, &c.AvgLatencyMS, &c.P95LatencyMS, &firstRaw,
		&rollTotal, &rollUp, &firstRollup, &complete)
	if err != nil {
		return SLICounts{}, fmt.Errorf("store: monitor sli: %w", err)
	}
	c.Total, c.Up, c.DataFrom, c.LatencyFrom = windowCoverage(
		newRollupPart(rollTotal, rollUp, firstRollup, complete), c.Total, c.Up, firstRaw)
	return c, nil
}

// ProjectSLI aggregates all heartbeats of a project's monitors since `since`,
// excluding maintenance windows (monitor- or project-scoped).
func (s *Store) ProjectSLI(ctx context.Context, projectID string, since time.Time) (SLICounts, error) {
	return projectSLI(ctx, s.pool, projectID, since)
}

// sliQuerier is satisfied by both *pgxpool.Pool and pgx.Tx, so projectSLI can run
// on the pool OR inside a caller's transaction. Running it on the tx is what lets
// EnqueueDueSLAReports compute SLIs WITHOUT acquiring a second pooled connection
// while already holding one — the nested acquire could self-deadlock once the pool
// is saturated (leader lock + notifiers + concurrent requests).
type sliQuerier = windowQuerier

// projectSLISQL is projectSLI's statement: $1 project, $2 window start, $3-$5 windowDays.
var projectSLISQL = `WITH scope AS (SELECT id FROM monitors WHERE project_id = $1), ` + windowRollupCTEs(2, 3, 4, 5) + `,
		 ` + maintenanceWindowsCTE("scope", "$2") + `,
		 raw AS (
		     SELECT count(*)::bigint AS total,
		            count(*) FILTER (WHERE h.up)::bigint AS up,
		            COALESCE(avg(h.latency_ms) FILTER (WHERE h.up), 0)::float8 AS avg_ms,
		            COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY h.latency_ms) FILTER (WHERE h.up), 0)::float8 AS p95_ms,
		            min(h.ts) AS first_ts
		       FROM heartbeats h
		       JOIN monitors m ON m.id = h.monitor_id
		      WHERE m.project_id = $1 AND h.ts >= $2
		        AND ` + maintenanceExcluded + `
		 )
		 SELECT raw.total, raw.up, raw.avg_ms, raw.p95_ms, raw.first_ts, ` + scopeRollupColumns + `
		   FROM raw`

func projectSLI(ctx context.Context, q sliQuerier, projectID string, since time.Time) (SLICounts, error) {
	var c SLICounts
	var firstRaw, firstRollup *time.Time
	var rollTotal, rollUp int64
	var complete bool
	ceil, day, today := windowDays(since)
	err := q.QueryRow(ctx, projectSLISQL,
		projectID, since, ceil, day, today).Scan(&c.Total, &c.Up, &c.AvgLatencyMS, &c.P95LatencyMS, &firstRaw,
		&rollTotal, &rollUp, &firstRollup, &complete)
	if err != nil {
		return SLICounts{}, fmt.Errorf("store: project sli: %w", err)
	}
	c.Total, c.Up, c.DataFrom, c.LatencyFrom = windowCoverage(
		newRollupPart(rollTotal, rollUp, firstRollup, complete), c.Total, c.Up, firstRaw)
	return c, nil
}

const slaTargetColumns = "id, monitor_id, project_id, objective, window_name, " +
	"burn_alert_enabled, burn_rules, created_at, updated_at"

func scanSLATarget(row pgx.Row) (domain.SLATarget, error) {
	var (
		t                 domain.SLATarget
		monitorID, projID *string
		rules             []byte
	)
	if err := row.Scan(&t.ID, &monitorID, &projID, &t.Objective, &t.Window,
		&t.BurnAlertEnabled, &rules, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return domain.SLATarget{}, err
	}
	if monitorID != nil {
		t.MonitorID = *monitorID
	}
	if projID != nil {
		t.ProjectID = *projID
	}
	if len(rules) > 0 {
		if err := json.Unmarshal(rules, &t.BurnRules); err != nil {
			return domain.SLATarget{}, fmt.Errorf("decode burn rules: %w", err)
		}
	}
	return t, nil
}

// GetProjectSLATarget reads a PROJECT-scoped objective for a window, or ErrNotFound when the project
// has none. A project objective is REPORTING ONLY (iter-0155): the schema refuses burn alerting on
// this scope, so the returned target's burn fields are always empty and the report may state the
// objective and the budget without implying that anything will page.
func (s *Store) GetProjectSLATarget(ctx context.Context, projectID, window string) (domain.SLATarget, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+slaTargetColumns+`
		   FROM sla_targets WHERE project_id = $1 AND window_name = $2`, projectID, window)
	t, err := scanSLATarget(row)
	if err != nil {
		if noRows(err) {
			return domain.SLATarget{}, ErrNotFound
		}
		return domain.SLATarget{}, fmt.Errorf("store: get project sla target: %w", err)
	}
	return t, nil
}

// UpsertProjectSLATarget sets (or replaces) a project's SLO objective for a window. There is no burn
// argument by design and none can be added here without a migration: the schema's
// `sla_targets_project_no_burn_chk` refuses a paging project target, so this write cannot become an
// alerting write by accident. The objective must already be canonical — `domain.CanonicalObjective`
// is the one rule for every scope and runs at the request boundary.
//
// Its `project.sla_target` audit row ("<project slug> <window>") is written in the organization's
// trail in its transaction, naming the actor (iter-0232 round 7, step 13). A project that does not
// exist is ErrNotFound.
func (s *Store) UpsertProjectSLATarget(ctx context.Context, projectID, window string, objective float64, actor AuditActor) (domain.SLATarget, error) {
	var t domain.SLATarget
	err := s.projectSLAActTx(ctx, projectID, window, actor, "project.sla_target", func(tx pgx.Tx) error {
		var err error
		t, err = scanSLATarget(tx.QueryRow(ctx,
			`INSERT INTO sla_targets (project_id, window_name, objective, burn_alert_enabled, burn_rules)
			 VALUES ($1, $2, $3, false, '[]'::jsonb)
			 ON CONFLICT (project_id, window_name) WHERE project_id IS NOT NULL DO UPDATE
			    SET objective = EXCLUDED.objective, updated_at = now()
			 RETURNING `+slaTargetColumns, projectID, window, objective))
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return domain.SLATarget{}, ErrNotFound
	}
	if err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: upsert project sla target: %w", err)
	}
	return t, nil
}

// DeleteProjectSLATarget removes a project's objective for a window. It is NOT idempotent by
// accident: an absent target answers ErrNotFound, because the UI's Clear is a statement about a
// promise that exists, and silently succeeding on a window that never had one would let a mis-typed
// window read as "cleared".
//
// Deleting the objective deletes the budget with it — there is no stored budget, it is derived — which
// is why the row returns to dashes rather than to 100%.
//
// Its `project.sla_target_clear` audit row is written in its transaction, naming the actor (iter-0232
// round 7, step 13).
func (s *Store) DeleteProjectSLATarget(ctx context.Context, projectID, window string, actor AuditActor) error {
	err := s.projectSLAActTx(ctx, projectID, window, actor, "project.sla_target_clear", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM sla_targets WHERE project_id = $1 AND window_name = $2`, projectID, window)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete project sla target: %w", err)
	}
	return nil
}

// projectSLAActTx runs one write of a project's objective and its audit row in one transaction: the
// project's tenant, then the actor, then the row (lock_order.go). A project that does not exist is
// ErrNotFound.
func (s *Store) projectSLAActTx(ctx context.Context, projectID, window string, actor AuditActor, action string,
	write func(tx pgx.Tx) error) error {
	if err := actor.valid(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareTenantFoundTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var orgID, slug string
		if err := tx.QueryRow(ctx, `SELECT org_id, slug FROM projects WHERE id = $1`, projectID).Scan(&orgID, &slug); err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, orgID, actor, action, ProjectSLAAuditTarget(slug, window))
	})
}

// UpsertMonitorSLATarget sets (or replaces) a monitor's SLO objective for a
// window and its burn-rate alerting. Rules semantics: enabling burn alerts with
// no rules provided keeps the target's existing rules (or seeds the SRE default
// pair on a fresh target); an explicit rules slice replaces the set. Firing
// latches survive edits for rules whose configuration is unchanged (matched by
// Key), so an in-flight alert isn't reset by an unrelated save.
func (s *Store) UpsertMonitorSLATarget(ctx context.Context, monitorID, window string, objective float64, burnAlert bool, rules []domain.BurnRule) (domain.SLATarget, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: begin upsert sla target: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The monitor FOR KEY SHARE before its target (lock_order.go, step 4 before the rows below it):
	// a first target's insert met the monitor only at its foreign key, and a deletion of the monitor
	// that committed in between made it 23503, answered 500 (iter-0232 round 6, item 10). A monitor
	// gone, or never there, is ErrNotFound — the answer the route gives a monitor it does not find.
	if err := keyShareMonitorRowTx(ctx, tx, monitorID); err != nil {
		return domain.SLATarget{}, err
	}

	var existing []domain.BurnRule
	var raw []byte
	err = tx.QueryRow(ctx,
		`SELECT burn_rules FROM sla_targets WHERE monitor_id = $1 AND window_name = $2 FOR UPDATE`,
		monitorID, window).Scan(&raw)
	if err != nil && !noRows(err) {
		return domain.SLATarget{}, fmt.Errorf("store: read burn rules: %w", err)
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &existing)
	}

	next := rules
	if burnAlert && next == nil {
		next = existing
		if len(next) == 0 {
			next = domain.DefaultBurnRules()
		}
	}
	// Carry firing latches across the edit for unchanged rule configurations.
	latch := make(map[string]bool, len(existing))
	for _, r := range existing {
		latch[r.Key()] = r.Firing
	}
	for i := range next {
		next[i].Firing = latch[next[i].Key()]
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: encode burn rules: %w", err)
	}
	if next == nil {
		encoded = []byte(`[]`)
	}

	row := tx.QueryRow(ctx,
		`INSERT INTO sla_targets (monitor_id, objective, window_name, burn_alert_enabled, burn_rules) VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT (monitor_id, window_name) WHERE monitor_id IS NOT NULL
		 DO UPDATE SET objective = EXCLUDED.objective, burn_alert_enabled = EXCLUDED.burn_alert_enabled,
		               burn_rules = EXCLUDED.burn_rules, updated_at = now()
		 RETURNING `+slaTargetColumns,
		monitorID, objective, window, burnAlert, encoded)
	t, err := scanSLATarget(row)
	if err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: upsert monitor sla target: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: commit upsert sla target: %w", err)
	}
	return t, nil
}

// burnWindowSQL is one burn window's counts: $1 monitor, $2 window start, $3-$5 windowDays.
var burnWindowSQL = `WITH scope AS (SELECT $1::uuid AS id), ` + windowRollupCTEs(2, 3, 4, 5) + `,
			 ` + maintenanceWindowsCTE("scope", "$2") + `,
			 raw AS (
			     SELECT count(*)::bigint AS total, count(*) FILTER (WHERE h.up)::bigint AS up
			       FROM heartbeats h
			      WHERE h.monitor_id = $1 AND h.ts >= $2
			        AND ` + maintenanceExcluded + `
			 )
			 SELECT raw.total, raw.up, ` + scopeRollupColumns + ` FROM raw`

// EvaluateBurnAlerts scans every burn-enabled monitor SLA target and evaluates
// each of its burn rules over the rule's window PAIR (maintenance excluded): a
// rule fires only when the burn rate is at/over the threshold in both the long
// and the short window (multi-window multi-burn-rate, D-0098). Each rule latches
// its own firing state, so an alert is emitted once per crossing per rule. Runs
// on the scheduler leader. Returns the number of fired and resolved alerts.
func (s *Store) EvaluateBurnAlerts(ctx context.Context) (fired, resolved int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("store: begin burn eval: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The tenants of the targets first, FOR KEY SHARE (lock_order.go, step 2), then the targets in id
	// order. A deletion of a project or an organization holds its tenant's row before its cascade
	// reaches the targets, which it takes in the cascade's own order: met at the tenant, it waits for
	// this pass or this pass for it, holding no target (iter-0232 round 6, follow-up 1). A target
	// enabled after the read below waits for the next pass.
	cand, err := tx.Query(ctx,
		`SELECT t.id::text, m.project_id::text FROM sla_targets t JOIN monitors m ON m.id = t.monitor_id
		  WHERE t.burn_alert_enabled AND t.burn_rules <> '[]'`)
	if err != nil {
		return 0, 0, fmt.Errorf("store: read burn targets: %w", err)
	}
	var candIDs, projectIDs []string
	for cand.Next() {
		var id, projectID string
		if err := cand.Scan(&id, &projectID); err != nil {
			cand.Close()
			return 0, 0, fmt.Errorf("store: read burn targets: %w", err)
		}
		candIDs, projectIDs = append(candIDs, id), append(projectIDs, projectID)
	}
	cand.Close()
	if err := cand.Err(); err != nil {
		return 0, 0, fmt.Errorf("store: read burn targets: %w", err)
	}
	if len(candIDs) == 0 {
		return 0, 0, tx.Commit(ctx)
	}
	if err := keyShareTenantsTx(ctx, tx, projectIDs); err != nil {
		return 0, 0, err
	}

	rows, err := tx.Query(ctx,
		`SELECT id, monitor_id, window_name, objective, burn_rules
		   FROM sla_targets
		  WHERE id = ANY($1::uuid[]) AND burn_alert_enabled AND monitor_id IS NOT NULL AND burn_rules <> '[]'
		  -- In id order (lock_order.go, "Rows of sla_targets"), not the heap's.
		  ORDER BY id
		  FOR UPDATE`, candIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("store: select burn targets: %w", err)
	}
	type target struct {
		id, monitorID, window string
		objective             float64
		rules                 []domain.BurnRule
	}
	var targets []target
	for rows.Next() {
		var t target
		var raw []byte
		if err := rows.Scan(&t.id, &t.monitorID, &t.window, &t.objective, &raw); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("store: scan burn target: %w", err)
		}
		if err := json.Unmarshal(raw, &t.rules); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("store: decode burn rules: %w", err)
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("store: iterate burn targets: %w", err)
	}

	// burnWindowRate measures the maintenance-excluded burn rate over one window;
	// ok=false when the window holds no data (no decision, keep the latch).
	// A window can exceed raw retention (up to 7 days against a 2-day minimum), so it takes the
	// rollup days the raw heartbeats no longer hold, exactly as the SLA reads do (D-0268), in the
	// same single statement as its raw counts.
	burnWindowRate := func(monitorID string, seconds int, objective float64) (float64, bool, error) {
		var total, up, rollTotal, rollUp int64
		var firstRollup *time.Time
		var complete bool
		since := time.Now().Add(-time.Duration(seconds) * time.Second)
		ceil, day, today := windowDays(since)
		err := tx.QueryRow(ctx, burnWindowSQL,
			monitorID, since, ceil, day, today).Scan(&total, &up, &rollTotal, &rollUp, &firstRollup, &complete)
		if err != nil {
			return 0, false, fmt.Errorf("store: burn window counts: %w", err)
		}
		total, up, _, _ = windowCoverage(newRollupPart(rollTotal, rollUp, firstRollup, complete), total, up, nil)
		if total == 0 {
			return 0, false, nil
		}
		return sla.BurnRate(objective, up, total), true, nil
	}

	for _, t := range targets {
		changed := false
		for i := range t.rules {
			rule := &t.rules[i]
			longRate, ok, err := burnWindowRate(t.monitorID, rule.LongWindowSeconds, t.objective)
			if err != nil {
				return 0, 0, err
			}
			if !ok {
				continue
			}
			shortRate := longRate
			if rule.ShortWindowSeconds != rule.LongWindowSeconds {
				shortRate, ok, err = burnWindowRate(t.monitorID, rule.ShortWindowSeconds, t.objective)
				if err != nil {
					return 0, 0, err
				}
				if !ok {
					continue
				}
			}
			nowFiring := longRate >= rule.Threshold && shortRate >= rule.Threshold
			if nowFiring == rule.Firing {
				continue // no edge for this rule
			}
			payload, err := json.Marshal(domain.SLOBurnAlert{
				MonitorID: t.monitorID, Window: t.window, WindowSeconds: rule.LongWindowSeconds,
				ShortWindowSeconds: rule.ShortWindowSeconds, Severity: rule.Severity,
				Objective: t.objective, BurnRate: longRate, Threshold: rule.Threshold, Firing: nowFiring,
			})
			if err != nil {
				return 0, 0, fmt.Errorf("store: marshal burn alert: %w", err)
			}
			if err := enqueueOutboxTx(ctx, tx, domain.TopicSLOBurnAlert, payload); err != nil {
				return 0, 0, err
			}
			rule.Firing = nowFiring
			changed = true
			if nowFiring {
				fired++
			} else {
				resolved++
			}
		}
		if changed {
			encoded, err := json.Marshal(t.rules)
			if err != nil {
				return 0, 0, fmt.Errorf("store: encode burn rules: %w", err)
			}
			if _, err := tx.Exec(ctx,
				`UPDATE sla_targets SET burn_rules = $2, burn_notified_at = now() WHERE id = $1`,
				t.id, encoded); err != nil {
				return 0, 0, fmt.Errorf("store: latch burn rules: %w", err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("store: commit burn eval: %w", err)
	}
	return fired, resolved, nil
}

// GetMonitorSLATarget returns a monitor's SLO target for a window, or ErrNotFound.
func (s *Store) GetMonitorSLATarget(ctx context.Context, monitorID, window string) (domain.SLATarget, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+slaTargetColumns+` FROM sla_targets WHERE monitor_id = $1 AND window_name = $2`, monitorID, window)
	t, err := scanSLATarget(row)
	if noRows(err) {
		return domain.SLATarget{}, ErrNotFound
	}
	if err != nil {
		return domain.SLATarget{}, fmt.Errorf("store: get monitor sla target: %w", err)
	}
	return t, nil
}

// slaReportWindows are the rolling windows summarized in a weekly SLA report.
var slaReportWindows = []struct {
	name     string
	duration time.Duration
}{
	{"7d", 7 * 24 * time.Hour},
	{"30d", 30 * 24 * time.Hour},
}

// SetProjectSLAReport toggles a project's weekly SLA report and returns the new
// state. Enabling it with no prior watermark makes a report due on the next tick.
func (s *Store) SetProjectSLAReport(ctx context.Context, projectID string, enabled bool) (bool, error) {
	var got bool
	err := s.pool.QueryRow(ctx,
		`UPDATE projects SET sla_report_weekly = $2, updated_at = now() WHERE id = $1 RETURNING sla_report_weekly`,
		projectID, enabled).Scan(&got)
	if noRows(err) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("store: set project sla report: %w", err)
	}
	return got, nil
}

// ProjectSLAReportEnabled reports whether a project's weekly SLA report is on.
func (s *Store) ProjectSLAReportEnabled(ctx context.Context, projectID string) (bool, error) {
	var enabled bool
	err := s.pool.QueryRow(ctx, `SELECT sla_report_weekly FROM projects WHERE id = $1`, projectID).Scan(&enabled)
	if noRows(err) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("store: get project sla report: %w", err)
	}
	return enabled, nil
}

// EnqueueDueSLAReports enqueues a weekly SLA report for each report-enabled project
// whose watermark is older than 7 days (or unset). It runs on the scheduler leader.
// The projects are claimed FOR UPDATE and their watermark bumped in the same
// transaction as the enqueue, so a report is emitted once per period even across
// replicas. Returns the number of reports enqueued.
//
// The projects are locked in id order (iter-0220): without an ORDER BY the scan's order is the
// heap's, so two of these batches — or one and any writer locking several projects in id order —
// could take the same rows in opposite orders.
func (s *Store) EnqueueDueSLAReports(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: begin sla reports: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	rows, err := tx.Query(ctx,
		`SELECT id, name FROM projects
		  WHERE sla_report_weekly
		    AND (sla_report_last_at IS NULL OR sla_report_last_at <= now() - interval '7 days')
		  ORDER BY id
		  FOR UPDATE`)
	if err != nil {
		return 0, fmt.Errorf("store: select due sla reports: %w", err)
	}
	type proj struct{ id, name string }
	var projects []proj
	for rows.Next() {
		var p proj
		if err := rows.Scan(&p.id, &p.name); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: scan due project: %w", err)
		}
		projects = append(projects, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("store: iterate due projects: %w", err)
	}

	now := time.Now()
	for _, p := range projects {
		report := domain.SLAReport{ProjectID: p.id, ProjectName: p.name, GeneratedAt: now}
		for _, w := range slaReportWindows {
			// Run on tx, NOT s.pool: acquiring a second connection while holding
			// this tx's connection can self-deadlock under pool saturation.
			c, err := projectSLI(ctx, tx, p.id, now.Add(-w.duration))
			if err != nil {
				return 0, err
			}
			report.Windows = append(report.Windows, domain.SLAReportWindow{
				Window: w.name, UptimePercent: sla.Uptime(c.Up, c.Total), Up: c.Up, Total: c.Total,
			})
		}
		payload, err := json.Marshal(report)
		if err != nil {
			return 0, fmt.Errorf("store: marshal sla report: %w", err)
		}
		if err := enqueueOutboxTx(ctx, tx, domain.TopicSLAReport, payload); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE projects SET sla_report_last_at = $2 WHERE id = $1`, p.id, now); err != nil {
			return 0, fmt.Errorf("store: bump sla report watermark: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit sla reports: %w", err)
	}
	return len(projects), nil
}

// maintEffectiveEnd is the ONE effective-end expression every consumer of maintenance
// windows must use. An annulled or archived window stops counting at cancel_effective_at —
// an archived FUTURE window carries cancel_effective_at = starts_at, an empty interval — and
// a window nobody touched keeps its declared end. Reading raw ends_at re-creates the bug this
// replaces: an archived window kept suppressing alert delivery and excluding SLA time as if
// the operator had never touched it. The service axis reduces the same expression
// (servicemaintenance.go, servicematerialize.go); this constant is the legacy paths' copy of
// that single rule.
const maintEffectiveEnd = "LEAST(mw.ends_at, COALESCE(mw.cancel_effective_at, mw.ends_at))"

const maintenanceColumns = "id, project_id, monitor_id, starts_at, ends_at, reason, created_at, archived_at, cancel_effective_at"

func scanMaintenance(row pgx.Row) (domain.MaintenanceWindow, error) {
	var (
		mw        domain.MaintenanceWindow
		monitorID *string
	)
	if err := row.Scan(&mw.ID, &mw.ProjectID, &monitorID, &mw.StartsAt, &mw.EndsAt, &mw.Reason, &mw.CreatedAt,
		&mw.ArchivedAt, &mw.CancelEffectiveAt); err != nil {
		return domain.MaintenanceWindow{}, err
	}
	if monitorID != nil {
		mw.MonitorID = *monitorID
	}
	return mw, nil
}

// MonitorInMaintenance reports whether a monitor is inside an active maintenance
// window right now — a monitor-specific window or a project-wide one. Used by the
// outbox worker to suppress down-alert DELIVERY during maintenance (the transition is
// still recorded and enqueued; only its notification is muted), mirroring the maint
// gate in RecordCheckStatus. A missing monitor reports false (its transition is dropped
// upstream anyway). Fail-closed to false so an error never silently mutes a real alert.
func (s *Store) MonitorInMaintenance(ctx context.Context, monitorID string) (bool, error) {
	return monitorInMaintenanceOn(ctx, s.pool, monitorID)
}

// monitorInMaintenanceOn is the body on an explicit querier, so a test can pin now() to a
// transaction timestamp and drive the EXACT boundary. Every maintenance interval is
// half-open, [start, effective_end): at the cancel instant itself the window is OVER — the
// `>=` this replaces kept a just-archived window suppressing for one more comparison.
func monitorInMaintenanceOn(ctx context.Context, q queryRower, monitorID string) (bool, error) {
	var inMaint bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM maintenance_windows mw
		   JOIN monitors m ON m.id = $1
		   WHERE mw.starts_at <= now() AND `+maintEffectiveEnd+` > now()
		     AND (mw.monitor_id = m.id OR (mw.monitor_id IS NULL AND mw.project_id = m.project_id))
		 )`, monitorID).Scan(&inMaint)
	if err != nil {
		return false, fmt.Errorf("store: monitor in maintenance: %w", err)
	}
	return inMaint, nil
}

// CreateMaintenanceWindow inserts a maintenance window (validated in domain).
// createMaintenanceWindowUnchecked inserts a window with NO preview, generation, repair or
// audit. It is deliberately unexported: the checked family (CreateMaintenanceWindowChecked /
// Archive / Annul) is the only contract production may use, and an exported unchecked writer
// is a standing invitation for the next caller to bypass it. Store-internal tests seed
// through this when the fixture predates the contract on purpose.
func (s *Store) createMaintenanceWindowUnchecked(ctx context.Context, mw domain.MaintenanceWindow) (domain.MaintenanceWindow, error) {
	if err := mw.Validate(); err != nil {
		return domain.MaintenanceWindow{}, fmt.Errorf("store: invalid maintenance window: %w", err)
	}
	var monitorID *string
	if mw.MonitorID != "" {
		monitorID = &mw.MonitorID
	}
	row := s.pool.QueryRow(ctx,
		`INSERT INTO maintenance_windows (project_id, monitor_id, starts_at, ends_at, reason)
		 VALUES ($1,$2,$3,$4,$5) RETURNING `+maintenanceColumns,
		mw.ProjectID, monitorID, mw.StartsAt, mw.EndsAt, mw.Reason)
	created, err := scanMaintenance(row)
	if err != nil {
		return domain.MaintenanceWindow{}, fmt.Errorf("store: create maintenance window: %w", err)
	}
	return created, nil
}

// ListMaintenanceWindowsByProject lists a project's maintenance windows, newest first.
func (s *Store) ListMaintenanceWindowsByProject(ctx context.Context, projectID string) ([]domain.MaintenanceWindow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+maintenanceColumns+` FROM maintenance_windows WHERE project_id = $1 ORDER BY starts_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list maintenance windows: %w", err)
	}
	defer rows.Close()
	var out []domain.MaintenanceWindow
	for rows.Next() {
		mw, err := scanMaintenance(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan maintenance window: %w", err)
		}
		out = append(out, mw)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate maintenance windows: %w", err)
	}
	return out, nil
}

// GetMaintenanceWindow returns a maintenance window by id.
func (s *Store) GetMaintenanceWindow(ctx context.Context, id string) (domain.MaintenanceWindow, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+maintenanceColumns+` FROM maintenance_windows WHERE id = $1`, id)
	mw, err := scanMaintenance(row)
	if noRows(err) {
		return domain.MaintenanceWindow{}, ErrNotFound
	}
	if err != nil {
		return domain.MaintenanceWindow{}, fmt.Errorf("store: get maintenance window: %w", err)
	}
	return mw, nil
}
