package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const escalationPolicyColumns = "id, project_id, name, repeat_last, steps, created_at, updated_at"
const oncallColumns = "id, project_id, name, shift_seconds, anchor_at, participants, created_at, updated_at"

func scanEscalationPolicy(row pgx.Row) (domain.EscalationPolicy, error) {
	var (
		p     domain.EscalationPolicy
		steps []byte
	)
	if err := row.Scan(&p.ID, &p.ProjectID, &p.Name, &p.RepeatLast, &steps, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return domain.EscalationPolicy{}, err
	}
	if len(steps) > 0 {
		if err := json.Unmarshal(steps, &p.Steps); err != nil {
			return domain.EscalationPolicy{}, fmt.Errorf("store: decode escalation steps: %w", err)
		}
	}
	return p, nil
}

// CreateEscalationPolicy inserts a validated policy.
func (s *Store) CreateEscalationPolicy(ctx context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error) {
	if err := p.Validate(); err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: invalid escalation policy: %w", err)
	}
	if err := assertEscalationTargetsInProject(ctx, s.pool, p.ProjectID, p.Steps); err != nil {
		return domain.EscalationPolicy{}, err
	}
	steps, err := json.Marshal(p.Steps)
	if err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: encode escalation steps: %w", err)
	}
	row := s.pool.QueryRow(ctx,
		`INSERT INTO escalation_policies (project_id, name, repeat_last, steps)
		 VALUES ($1,$2,$3,$4) RETURNING `+escalationPolicyColumns,
		p.ProjectID, p.Name, p.RepeatLast, steps)
	created, err := scanEscalationPolicy(row)
	if err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: create escalation policy: %w", err)
	}
	return created, nil
}

// GetEscalationPolicy returns a policy by id, or ErrNotFound.
func (s *Store) GetEscalationPolicy(ctx context.Context, id string) (domain.EscalationPolicy, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+escalationPolicyColumns+` FROM escalation_policies WHERE id = $1`, id)
	p, err := scanEscalationPolicy(row)
	if noRows(err) {
		return domain.EscalationPolicy{}, ErrNotFound
	}
	if err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: get escalation policy: %w", err)
	}
	return p, nil
}

// ListEscalationPolicies returns a project's policies (newest first).
func (s *Store) ListEscalationPolicies(ctx context.Context, projectID string) ([]domain.EscalationPolicy, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+escalationPolicyColumns+` FROM escalation_policies WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list escalation policies: %w", err)
	}
	defer rows.Close()
	var out []domain.EscalationPolicy
	for rows.Next() {
		p, err := scanEscalationPolicy(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan escalation policy: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateEscalationPolicy updates a policy's mutable fields. ErrNotFound if gone.
func (s *Store) UpdateEscalationPolicy(ctx context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error) {
	if err := p.Validate(); err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: invalid escalation policy: %w", err)
	}
	if err := assertEscalationTargetsInProject(ctx, s.pool, p.ProjectID, p.Steps); err != nil {
		return domain.EscalationPolicy{}, err
	}
	steps, err := json.Marshal(p.Steps)
	if err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: encode escalation steps: %w", err)
	}
	row := s.pool.QueryRow(ctx,
		`UPDATE escalation_policies SET name = $2, repeat_last = $3, steps = $4, updated_at = now()
		  WHERE id = $1 AND project_id = $5 RETURNING `+escalationPolicyColumns,
		p.ID, p.Name, p.RepeatLast, steps, p.ProjectID)
	updated, err := scanEscalationPolicy(row)
	if noRows(err) {
		return domain.EscalationPolicy{}, ErrNotFound
	}
	if err != nil {
		return domain.EscalationPolicy{}, fmt.Errorf("store: update escalation policy: %w", err)
	}
	return updated, nil
}

// routingDeletionAttempts bounds the restarts of a policy's or a rotation's deletion when a row that
// came to name it meanwhile is held by another transaction (see DeleteEscalationPolicy).
const routingDeletionAttempts = 5

// retryRoutingDeletion runs one attempt of a policy's or a rotation's deletion, and again — after a
// short backoff, at most routingDeletionAttempts runs in all — when the attempt rolled back on a NOWAIT
// lock that was held (55P03). The last answer is returned as it is.
func retryRoutingDeletion(ctx context.Context, once func() error) error {
	for attempt := 1; ; attempt++ {
		err := once()
		if !isLockNotAvailable(err) || attempt == routingDeletionAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 20 * time.Millisecond):
		}
	}
}

// DeleteEscalationPolicy removes a policy (monitors referencing it are detached by
// the ON DELETE SET NULL fk). ErrNotFound if gone.
//
// The foreign keys' SET NULL writes every monitor and every service that names the policy, in the
// order of the cascade's own scans. So the deletion takes, after its tenant (lock_order.go), those
// monitors and then those services FOR NO KEY UPDATE — the mode the cascade's UPDATE takes — each in
// one statement in id order (lock_order.go, "Rows of services"), and only then the policy, before
// the DELETE (lock_order.go, "Rows of escalation policies and on-call rotations"; iter-0232 round 8,
// step 3). The policy before the monitors and services closed a cycle with every writer that holds a
// row naming the policy and then checks that row's key again — a push result, whose second write of
// its monitor key-shares the policy; a file apply, whose second write of a service it holds
// key-shares the service's owner (40P01).
//
// A row that came to name the policy after the passes and before the policy's lock — its writer
// committed in between — is taken again under the policy's lock, NOWAIT: a writer that holds such a
// row may be about to ask for the policy this deletion now holds. When one is held, the attempt rolls
// back (55P03), which lets that writer finish, and the deletion runs again (retryRoutingDeletion).
func (s *Store) DeleteEscalationPolicy(ctx context.Context, id string) error {
	if !pgUUIDText(id) {
		return ErrNotFound
	}
	return retryRoutingDeletion(ctx, func() error { return s.deleteEscalationPolicyOnce(ctx, id) })
}

// deleteEscalationPolicyOnce is one attempt of DeleteEscalationPolicy, in one transaction.
func (s *Store) deleteEscalationPolicyOnce(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete escalation policy: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := keyShareTenantOfTx(ctx, tx, `SELECT project_id::text FROM escalation_policies WHERE id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM monitors WHERE escalation_policy_id = $1 ORDER BY id FOR NO KEY UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the policy's monitors: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE escalation_policy_id = $1 ORDER BY id FOR NO KEY UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the policy's services: %w", err)
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM escalation_policies WHERE id = $1 FOR UPDATE`, id).Scan(&one); noRows(err) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("store: lock escalation policy: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM monitors WHERE escalation_policy_id = $1 ORDER BY id FOR NO KEY UPDATE NOWAIT`, id); err != nil {
		return fmt.Errorf("store: lock the policy's monitors: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE escalation_policy_id = $1 ORDER BY id FOR NO KEY UPDATE NOWAIT`, id); err != nil {
		return fmt.Errorf("store: lock the policy's services: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM escalation_policies WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: delete escalation policy: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete escalation policy: %w", err)
	}
	return nil
}

func scanOnCallSchedule(row pgx.Row) (domain.OnCallSchedule, error) {
	var (
		sc           domain.OnCallSchedule
		participants []byte
	)
	if err := row.Scan(&sc.ID, &sc.ProjectID, &sc.Name, &sc.ShiftSeconds, &sc.AnchorAt, &participants, &sc.CreatedAt, &sc.UpdatedAt); err != nil {
		return domain.OnCallSchedule{}, err
	}
	if len(participants) > 0 {
		if err := json.Unmarshal(participants, &sc.Participants); err != nil {
			return domain.OnCallSchedule{}, fmt.Errorf("store: decode participants: %w", err)
		}
	}
	return sc, nil
}

// CreateOnCallSchedule inserts a validated rotation.
func (s *Store) CreateOnCallSchedule(ctx context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	if err := sc.Validate(); err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: invalid on-call schedule: %w", err)
	}
	if err := assertParticipantsAreChannelsTx(ctx, s.pool, sc.ProjectID, sc.Participants); err != nil {
		return domain.OnCallSchedule{}, err
	}
	participants, err := json.Marshal(sc.Participants)
	if err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: encode participants: %w", err)
	}
	row := s.pool.QueryRow(ctx,
		`INSERT INTO oncall_schedules (project_id, name, shift_seconds, anchor_at, participants)
		 VALUES ($1,$2,$3,$4,$5) RETURNING `+oncallColumns,
		sc.ProjectID, sc.Name, sc.ShiftSeconds, sc.AnchorAt, participants)
	created, err := scanOnCallSchedule(row)
	if err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: create on-call schedule: %w", err)
	}
	return created, nil
}

// GetOnCallSchedule returns a schedule by id, or ErrNotFound.
func (s *Store) GetOnCallSchedule(ctx context.Context, id string) (domain.OnCallSchedule, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+oncallColumns+` FROM oncall_schedules WHERE id = $1`, id)
	sc, err := scanOnCallSchedule(row)
	if noRows(err) {
		return domain.OnCallSchedule{}, ErrNotFound
	}
	if err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: get on-call schedule: %w", err)
	}
	if sc.Overrides, err = loadOverrides(ctx, s.pool, sc.ID); err != nil {
		return domain.OnCallSchedule{}, err
	}
	return sc, nil
}

// ListOnCallSchedules returns a project's rotations (newest first).
func (s *Store) ListOnCallSchedules(ctx context.Context, projectID string) ([]domain.OnCallSchedule, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+oncallColumns+` FROM oncall_schedules WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list on-call schedules: %w", err)
	}
	defer rows.Close()
	var out []domain.OnCallSchedule
	for rows.Next() {
		sc, err := scanOnCallSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan on-call schedule: %w", err)
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// UpdateOnCallSchedule updates a rotation's mutable fields. ErrNotFound if gone.
func (s *Store) UpdateOnCallSchedule(ctx context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	if err := sc.Validate(); err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: invalid on-call schedule: %w", err)
	}
	if err := assertParticipantsAreChannelsTx(ctx, s.pool, sc.ProjectID, sc.Participants); err != nil {
		return domain.OnCallSchedule{}, err
	}
	participants, err := json.Marshal(sc.Participants)
	if err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: encode participants: %w", err)
	}
	row := s.pool.QueryRow(ctx,
		`UPDATE oncall_schedules SET name = $2, shift_seconds = $3, anchor_at = $4, participants = $5, updated_at = now()
		  WHERE id = $1 AND project_id = $6 RETURNING `+oncallColumns,
		sc.ID, sc.Name, sc.ShiftSeconds, sc.AnchorAt, participants, sc.ProjectID)
	updated, err := scanOnCallSchedule(row)
	if noRows(err) {
		return domain.OnCallSchedule{}, ErrNotFound
	}
	if err != nil {
		return domain.OnCallSchedule{}, fmt.Errorf("store: update on-call schedule: %w", err)
	}
	return updated, nil
}

// DeleteOnCallSchedule removes a rotation. ErrNotFound if gone.
//
// The services' foreign key SET NULL writes every service that names the rotation, in the order of
// the cascade's scan; the deletion takes them FOR NO KEY UPDATE in one statement in id order, after
// its tenant, and only then the rotation, before the DELETE (lock_order.go, "Rows of escalation
// policies and on-call rotations"; iter-0232 round 8, step 3) — as DeleteEscalationPolicy does, and
// for its reason: a file apply's second write of a service it holds key-shares the service's
// rotation. A service that came to name the rotation meanwhile is taken again under the rotation's
// lock, NOWAIT, and a held one runs the deletion again (retryRoutingDeletion).
func (s *Store) DeleteOnCallSchedule(ctx context.Context, id string) error {
	if !pgUUIDText(id) {
		return ErrNotFound
	}
	return retryRoutingDeletion(ctx, func() error { return s.deleteOnCallScheduleOnce(ctx, id) })
}

// deleteOnCallScheduleOnce is one attempt of DeleteOnCallSchedule, in one transaction.
func (s *Store) deleteOnCallScheduleOnce(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete on-call schedule: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := keyShareTenantOfTx(ctx, tx, `SELECT project_id::text FROM oncall_schedules WHERE id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE oncall_schedule_id = $1 ORDER BY id FOR NO KEY UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the rotation's services: %w", err)
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM oncall_schedules WHERE id = $1 FOR UPDATE`, id).Scan(&one); noRows(err) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("store: lock on-call schedule: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM services WHERE oncall_schedule_id = $1 ORDER BY id FOR NO KEY UPDATE NOWAIT`, id); err != nil {
		return fmt.Errorf("store: lock the rotation's services: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM oncall_schedules WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: delete on-call schedule: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete on-call schedule: %w", err)
	}
	return nil
}

const overrideColumns = "id, schedule_id, channel_id, starts_at, ends_at, created_at"

// rowQuerier is satisfied by both *pgxpool.Pool and pgx.Tx, so override loading works
// on the pool and inside a transaction.
type rowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadOverrides(ctx context.Context, q rowQuerier, scheduleID string) ([]domain.OnCallOverride, error) {
	rows, err := q.Query(ctx, `SELECT `+overrideColumns+` FROM oncall_overrides WHERE schedule_id = $1 ORDER BY starts_at`, scheduleID)
	if err != nil {
		return nil, fmt.Errorf("store: load overrides: %w", err)
	}
	defer rows.Close()
	var out []domain.OnCallOverride
	for rows.Next() {
		var o domain.OnCallOverride
		if err := rows.Scan(&o.ID, &o.ScheduleID, &o.ChannelID, &o.StartsAt, &o.EndsAt, &o.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan override: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// AddOnCallOverride inserts a validated override for a schedule.
func (s *Store) AddOnCallOverride(ctx context.Context, o domain.OnCallOverride) (domain.OnCallOverride, error) {
	if err := o.Validate(); err != nil {
		return domain.OnCallOverride{}, fmt.Errorf("store: invalid override: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.OnCallOverride{}, fmt.Errorf("store: begin add override: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The schedule's tenant first (iter-0220, lock_order.go): the statement below key-shares the
	// schedule and the channel, siblings under the project that a deletion of the project reaches in
	// the order of its cascade triggers' names.
	if err := keyShareTenantOfTx(ctx, tx, `SELECT project_id::text FROM oncall_schedules WHERE id = $1`, o.ScheduleID); err != nil {
		return domain.OnCallOverride{}, err
	}

	var projectID string
	// lock-order: one row of each table, the schedule and then the channel — the order of the FOR … OF
	// list. A deletion of either takes its own row before its cascade, which reaches only the overrides.
	err = tx.QueryRow(ctx,
		`SELECT sc.project_id::text
		   FROM oncall_schedules sc
		   JOIN notification_channels c ON c.id = $2 AND c.project_id = sc.project_id
		  WHERE sc.id = $1
		  FOR KEY SHARE OF sc, c`, o.ScheduleID, o.ChannelID).Scan(&projectID)
	if noRows(err) {
		return domain.OnCallOverride{}, ErrRoutingReferenceNotInProject
	}
	if err != nil {
		return domain.OnCallOverride{}, fmt.Errorf("store: resolve override tenancy: %w", err)
	}
	row := tx.QueryRow(ctx,
		// lock-order: one rotation row, which the statement above holds FOR KEY SHARE.
		`INSERT INTO oncall_overrides (schedule_id, channel_id, project_id, starts_at, ends_at)
		 VALUES ($1,$2,$3,$4,$5) RETURNING `+overrideColumns,
		o.ScheduleID, o.ChannelID, projectID, o.StartsAt, o.EndsAt)
	var created domain.OnCallOverride
	if err := row.Scan(&created.ID, &created.ScheduleID, &created.ChannelID, &created.StartsAt, &created.EndsAt, &created.CreatedAt); err != nil {
		return domain.OnCallOverride{}, fmt.Errorf("store: add override: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.OnCallOverride{}, fmt.Errorf("store: commit add override: %w", err)
	}
	return created, nil
}

// ListOnCallOverrides returns a schedule's overrides (soonest first).
func (s *Store) ListOnCallOverrides(ctx context.Context, scheduleID string) ([]domain.OnCallOverride, error) {
	return loadOverrides(ctx, s.pool, scheduleID)
}

// GetOnCallOverride returns an override by id (for access checks), or ErrNotFound.
func (s *Store) GetOnCallOverride(ctx context.Context, id string) (domain.OnCallOverride, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+overrideColumns+` FROM oncall_overrides WHERE id = $1`, id)
	var o domain.OnCallOverride
	if err := row.Scan(&o.ID, &o.ScheduleID, &o.ChannelID, &o.StartsAt, &o.EndsAt, &o.CreatedAt); err != nil {
		if noRows(err) {
			return domain.OnCallOverride{}, ErrNotFound
		}
		return domain.OnCallOverride{}, fmt.Errorf("store: get override: %w", err)
	}
	return o, nil
}

// DeleteOnCallOverride removes an override. ErrNotFound if gone.
func (s *Store) DeleteOnCallOverride(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM oncall_overrides WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: delete override: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// EnabledChannelsByIDs returns the enabled notification channels among the given ids
// (missing/disabled ids are simply absent) — used to deliver a resolved escalation step.
func (s *Store) EnabledChannelsByIDs(ctx context.Context, ids []string) ([]domain.NotificationChannel, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+channelColumns("c")+` FROM notification_channels c WHERE c.id = ANY($1) AND c.enabled`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: channels by ids: %w", err)
	}
	defer rows.Close()
	return s.collectChannels(rows)
}

// EscalationPass is what ONE ladder pass did, split by the subject that paged. FR-023 gave the ladder
// a second kind of subject, and a single total would hide which one is paging — the same reason
// FR-022's incident counters are kept apart from the alert edges. `Total` is what the old single
// return value meant, so a caller that only wants "did anything fire" still has it.
type EscalationPass struct {
	MonitorSteps int
	ServiceSteps int
}

// Total is every step this pass enqueued, of either subject.
func (p EscalationPass) Total() int { return p.MonitorSteps + p.ServiceSteps }

// escalatingMonitorIncidentsSQL is the monitor candidates of an escalation pass (AdvanceEscalations);
// $1 keeps it to the incidents the pass has locked, NULL reads them all unlocked.
var escalatingMonitorIncidentsSQL = `SELECT i.id, i.monitor_id, i.started_at, i.escalation_step, i.last_escalated_at,
	        m.name, m.escalation_policy_id, m.renotify_seconds, m.project_id::text,
	        ` + escalationPauseAtSQL(monitorIncidentAtSQL) + `, ` + escalationPausedAtStepSQL + `, ` + monitorIncidentAtSQL + `
	   FROM incidents i
	   JOIN monitors m ON m.id = i.monitor_id
	  WHERE i.source = 'auto' AND i.status <> 'resolved' AND i.acknowledged_at IS NULL
	    AND m.escalation_policy_id IS NOT NULL
	    -- FR-041b §5.3: no step and no repeat while the ladder is snoozed. Like the recovery run
	    -- below, a CONDITION: the due times move by the pause, measured from the row itself, so
	    -- nothing is accrued at the moment the snooze ends and nothing is dumped at it either.
	    AND ` + escalationNotSnoozedAtSQL(monitorIncidentAtSQL) + `
	    -- A disabled monitor is no longer probed, so it can never auto-recover to
	    -- resolve the incident; without this it would page the on-call ladder
	    -- forever. (Deletion is already handled: the JOIN drops the row.)
	    AND m.enabled
	    -- Only page while the monitor is actually DOWN. A re-enabled monitor sits in
	    -- pending for a fresh interval+grace window (re-arm, D-0144); a lingering
	    -- pre-disable auto-incident must NOT escalate during that window. The ladder
	    -- resumes once the monitor is confirmed down again (dead-man or a real
	    -- failure); a recovery (pending to up) resolves the stale incident instead.
	    AND m.status = 'down'
	    -- FR-043 D2, D9: no step and no repeat_last while a recovery run is in progress —
	    -- waking the next line while the first line's fix is being confirmed is the page
	    -- nobody wants. A CONDITION, not a re-dating: due times stay absolute offsets from the
	    -- incident's base, so every step that fell due during a run that then breaks fires
	    -- on the first pass after it. The service incident query below is not paused.
	    AND m.consecutive_successes = 0
	    -- Dependency suppression (D-0100): the ladder pauses while a
	    -- (transitive) parent is down — the parent's own alerting owns the
	    -- page. It resumes on the next tick after the parent recovers if this
	    -- monitor is still down.
	    AND NOT EXISTS (
	        WITH RECURSIVE anc AS (
	            SELECT d.depends_on_id, 1 AS depth
	              FROM monitor_dependencies d
	             WHERE d.monitor_id = m.id
	            UNION
	            SELECT d.depends_on_id, anc.depth + 1
	              FROM monitor_dependencies d
	              JOIN anc ON d.monitor_id = anc.depends_on_id
	             WHERE anc.depth < 10
	        )
	        SELECT 1 FROM anc JOIN monitors p ON p.id = anc.depends_on_id
	         WHERE p.status = 'down'
	    )
	    -- Under the pass's locks: only the incidents lockEscalatingIncidentsTx holds; NULL is the
	    -- unlocked read of the candidates.
	    AND ($1::uuid[] IS NULL OR i.id = ANY($1::uuid[]))`

// escalatingServiceIncidentsSQL is FR-023: the SERVICE candidates, in their own query; $1 as for the
// monitors.
//
// A second query rather than a generalized first one, for the reason FR-022 gave when it
// added the second anchor: the way to keep "a monitor's ladder is byte-identical" (NFR-018)
// is to add a path, not to widen the one that already works. NFR-018 is BEHAVIOURAL — the
// monitor ladder suite is its proof (traceability row 14) — and FR-041b's snooze is the one
// change both queries took (§5.3): the same predicate and the same pause. At the columns'
// defaults the predicate is true for every row and the pause is zero, so a ladder nobody
// snoozed fires the same steps at the same times (P14; the unchanged suite and the P14 golden
// prove it).
//
// Every predicate here is the service analogue of a monitor predicate, and the last two are
// where D3's FAIL-CLOSED rule lives:
//
//	s.escalation_policy_id IS NOT NULL   ← m.escalation_policy_id IS NOT NULL
//	s.owns_paging                        ← m.enabled (a service that stopped owning paging
//	                                       is not the thing that pages, so it escalates nothing)
//	st.live_firing                       ← m.status = 'down' (the LEVEL, not an edge)
//	st.lease_until > now()               ← no monitor analogue: a monitor's status is a fact
//	                                       it maintains, while a service's verdict is one an
//	                                       evaluator must keep refreshing.
//
// The JOIN itself is the fail-closed half: no state row means no candidate. A stale lease means
// no candidate. A read error fails the whole pass, which fires nothing. Ambiguity never
// advances a ladder — the asymmetry with delegation's fail-open is deliberate and stated in the
// spec's D3: at delivery time ambiguity means a page EXISTS; here it would mean a page
// MULTIPLIES on a state nobody can currently confirm.
//
// NOT here, deliberately: any pause driven by the SERVICE GRAPH. §14 says the impact graph
// "annotates and links; never suppresses, merges or hides" (spec D5), so a graph sold as
// advisory does not become a suppression mechanism because this feature found it convenient.
//
// The ladder comes from the incident's SNAPSHOT, not from the service's current policy. Joining
// `escalation_policy_id` here is what made attaching a policy page an old incident retroactively,
// against FR-023 §8: every step's delay is measured from `started_at`, so a two-hour-old incident
// found them all elapsed on the very next pass. An incident that opened without a policy has no
// snapshot and is simply not selected — attaching one starts the NEXT incident's ladder.
var escalatingServiceIncidentsSQL = `SELECT i.id, i.service_id, i.started_at, i.escalation_step, i.last_escalated_at,
	        s.name, COALESCE(esc.policy_id::text, ''), esc.policy_name, esc.repeat_last, esc.steps,
	        esc.due_base, s.renotify_seconds, s.project_id::text,
	        ` + escalationPauseAtSQL(serviceIncidentAtSQL) + `, ` + escalationPausedAtStepSQL + `, ` + serviceIncidentAtSQL + `
	   FROM incidents i
	   JOIN services s ON s.id = i.service_id
	   JOIN service_alert_state st ON st.service_id = s.id
	   JOIN incident_escalation_snapshots esc ON esc.incident_id = i.id
	  WHERE i.source = 'auto' AND i.status <> 'resolved' AND i.acknowledged_at IS NULL
	    AND i.service_id IS NOT NULL
	    -- The service must STILL have a ladder attached. The snapshot freezes what the steps
	    -- ARE; it does not make the ladder unstoppable. Detaching a policy is an operator saying
	    -- "stop paging through this", and continuing after that would be worse than the
	    -- retroactive paging above, because it overrides an action somebody took on purpose.
	    AND s.escalation_policy_id IS NOT NULL
	    AND s.owns_paging
	    AND st.live_firing
	    AND st.lease_until > now()
	    -- FR-041b §5.3, as in the monitor query: skipped while snoozed, measured through the pause.
	    AND ` + escalationNotSnoozedAtSQL(serviceIncidentAtSQL) + `
	    -- Under the pass's locks: only the incidents lockEscalatingIncidentsTx holds; NULL is the
	    -- unlocked read of the candidates.
	    AND ($1::uuid[] IS NULL OR i.id = ANY($1::uuid[]))`

// lockEscalatingIncidentsTx reads both kinds of an escalation pass's candidates unlocked, takes their
// tenants FOR KEY SHARE, and locks them all FOR UPDATE in one statement in ascending id order,
// returning the ids it locked. A candidate
// resolved or acknowledged meanwhile is locked and then left out by the read under the locks.
func lockEscalatingIncidentsTx(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT c.id::text, c.project_id FROM (`+escalatingMonitorIncidentsSQL+`) c
		 UNION SELECT c.id::text, c.project_id FROM (`+escalatingServiceIncidentsSQL+`) c`, nil)
	if err != nil {
		return nil, fmt.Errorf("store: read escalating incidents: %w", err)
	}
	var ids, projectIDs []string
	for rows.Next() {
		var id, projectID string
		if err := rows.Scan(&id, &projectID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: read escalating incidents: %w", err)
		}
		ids, projectIDs = append(ids, id), append(projectIDs, projectID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read escalating incidents: %w", err)
	}
	locked := []string{}
	if len(ids) == 0 {
		return locked, nil
	}
	// Their tenants first, FOR KEY SHARE (lock_order.go, step 2): a deletion of a project or an
	// organization holds its tenant's row before its cascade takes the project's incidents, newest
	// first (incidents_project_idx); met at the tenant, neither holds an incident (follow-up 1).
	if err := keyShareTenantsTx(ctx, tx, projectIDs); err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `SELECT id::text FROM incidents WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: lock escalating incidents: %w", err)
	}
	if locked, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, fmt.Errorf("store: lock escalating incidents: %w", err)
	}
	if locked == nil {
		locked = []string{} // never NULL: NULL is the unlocked read
	}
	return locked, nil
}

// advanceEscalationsClockHook, when set by a test, runs once a pass has begun its transaction — its
// clock, now(), is fixed — and before it reads its candidates: where another transaction's commit
// lands between the two.
var advanceEscalationsClockHook func()

// AdvanceEscalations drives every open, unacknowledged auto-incident whose monitor has
// an escalation policy: it fires each ladder step whose offset from the incident's BASE instant
// (`dueBase`: the incident's start, except for a ladder carried across 00085 — D-0175)
// has elapsed (resolving targets — channels + whoever is on call — to concrete channel
// ids at fire time), latching progress on the incident so a step fires once. When all
// steps are done and the policy repeats, it re-sends the last step on the monitor's
// renotify cadence. Acknowledgement or recovery removes an incident from the query; a snooze
// (FR-041b §5.3) skips it while in force and shifts its steps and repeats by the pause.
// Returns the number of step notifications enqueued. Leader-only.
func (s *Store) AdvanceEscalations(ctx context.Context) (pass EscalationPass, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return pass, fmt.Errorf("store: begin advance escalations: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The pass's clock is now(), its transaction's start; every incident is judged at the later of it
	// and the incident's base, in the candidate queries themselves (monitorIncidentAtSQL,
	// serviceIncidentAtSQL).
	if advanceEscalationsClockHook != nil {
		advanceEscalationsClockHook()
	}

	// The candidates of both queries, read unlocked, then locked in ONE pass in ascending id order —
	// the order of every path that locks several incidents (lock_order.go, "Rows of incidents"); then
	// read again under the locks, each query kept to the incidents the pass holds. The two queries
	// with their own row locks took the monitors' incidents in one statement and the services' in a
	// second, each in the plan's order: the pass held one while it waited for the other, and a
	// correlation, which takes both in id order, closed a cycle with it (iter-0232 round 6, P2-2).
	locked, err := lockEscalatingIncidentsTx(ctx, tx)
	if err != nil {
		return pass, err
	}
	rows, err := tx.Query(ctx, escalatingMonitorIncidentsSQL, locked)
	if err != nil {
		return pass, fmt.Errorf("store: select escalating incidents: %w", err)
	}
	type openInc struct {
		id, monitorID, name, policyID, projectID string
		// serviceID is the FR-023 anchor; exactly one of monitorID/serviceID is set, as the
		// incident's own anchor CHECK guarantees. `name` is the SUBJECT's name either way.
		serviceID string
		startedAt time.Time
		// dueBase is where this incident's step OFFSETS are measured from. It equals startedAt for a
		// monitor and for any service incident opened normally; it differs only for a ladder carried
		// across the 00085 upgrade, whose base is the migration instant because the attachment history
		// it would need is not recorded anywhere.
		dueBase         time.Time
		step            int
		lastEscalated   *time.Time
		renotifySeconds int
		// at is the instant the pass judges this incident at, the later of its clock and dueBase
		// (monitorIncidentAtSQL, serviceIncidentAtSQL): its steps, its repeat, its snooze's end and
		// whoever is on call are all judged at it.
		at time.Time
		// pauseNow is pause(at) of FR-041b §5.3 — every settled snooze plus the elapsed part of
		// the current one — and pausedAtStep is the pause as it stood when last_escalated_at was last
		// written. Both are zero for an incident nobody ever snoozed, which is what keeps that ladder
		// the ladder it was (P14, NFR-018).
		pauseNow, pausedAtStep time.Duration
		// frozen is the ladder snapshotted onto the incident when it opened (FR-023 §8). Service
		// incidents always have one — the selection below requires it — and monitor incidents never
		// do, which is why the policy load below branches on it rather than on the anchor.
		frozen *domain.EscalationPolicy
	}
	var incs []openInc
	for rows.Next() {
		var o openInc
		var pauseUS, pausedAtStepUS int64
		if err := rows.Scan(&o.id, &o.monitorID, &o.startedAt, &o.step, &o.lastEscalated, &o.name, &o.policyID, &o.renotifySeconds, &o.projectID,
			&pauseUS, &pausedAtStepUS, &o.at); err != nil {
			rows.Close()
			return pass, fmt.Errorf("store: scan escalating incident: %w", err)
		}
		o.pauseNow, o.pausedAtStep = escalationPauseFromMicros(pauseUS), escalationPauseFromMicros(pausedAtStepUS)
		// A monitor's ladder has always measured from the incident start, and still does.
		o.dueBase = o.startedAt
		incs = append(incs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return pass, fmt.Errorf("store: iterate escalating incidents: %w", err)
	}

	srows, err := tx.Query(ctx, escalatingServiceIncidentsSQL, locked)
	if err != nil {
		return pass, fmt.Errorf("store: select escalating service incidents: %w", err)
	}
	for srows.Next() {
		var o openInc
		var frozen domain.EscalationPolicy
		var rawSteps []byte
		var pauseUS, pausedAtStepUS int64
		if err := srows.Scan(&o.id, &o.serviceID, &o.startedAt, &o.step, &o.lastEscalated,
			&o.name, &o.policyID, &frozen.Name, &frozen.RepeatLast, &rawSteps, &o.dueBase,
			&o.renotifySeconds, &o.projectID, &pauseUS, &pausedAtStepUS, &o.at); err != nil {
			srows.Close()
			return pass, fmt.Errorf("store: scan escalating service incident: %w", err)
		}
		o.pauseNow, o.pausedAtStep = escalationPauseFromMicros(pauseUS), escalationPauseFromMicros(pausedAtStepUS)
		if err := json.Unmarshal(rawSteps, &frozen.Steps); err != nil {
			srows.Close()
			return pass, fmt.Errorf("store: decode frozen escalation ladder: %w", err)
		}
		frozen.ID, frozen.ProjectID = o.policyID, o.projectID
		o.frozen = &frozen
		// `renotify_seconds` comes from the SERVICE, live, and is deliberately NOT part of the frozen
		// ladder (D-0185). The snapshot exists so an incident climbs the steps it started with —
		// editing a policy mid-outage must not re-time a page already in flight. A repeat cadence is
		// a different kind of thing: it governs how often the LAST step recurs from here on, and an
		// operator turning it down during a noisy incident means "stop paging me every ten minutes",
		// which is an instruction about now rather than a rewrite of what already happened.
		//
		// Zero is off, and zero is the default, so a service nobody has configured behaves exactly as
		// it did before the column existed.
		incs = append(incs, o)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return pass, fmt.Errorf("store: iterate escalating service incidents: %w", err)
	}

	policies := map[string]domain.EscalationPolicy{}
	schedules := map[string]domain.OnCallSchedule{}
	loadPolicy := func(projectID, id string) (domain.EscalationPolicy, error) {
		key := projectID + "\x00" + id
		if p, ok := policies[key]; ok {
			return p, nil
		}
		row := tx.QueryRow(ctx,
			`SELECT `+escalationPolicyColumns+` FROM escalation_policies WHERE id = $1 AND project_id = $2`,
			id, projectID)
		p, err := scanEscalationPolicy(row)
		if err != nil {
			return domain.EscalationPolicy{}, err
		}
		policies[key] = p
		return p, nil
	}
	loadSchedule := func(projectID, id string) (domain.OnCallSchedule, error) {
		key := projectID + "\x00" + id
		if sc, ok := schedules[key]; ok {
			return sc, nil
		}
		row := tx.QueryRow(ctx,
			`SELECT `+oncallColumns+` FROM oncall_schedules WHERE id = $1 AND project_id = $2`,
			id, projectID)
		sc, err := scanOnCallSchedule(row)
		if err != nil {
			return domain.OnCallSchedule{}, err
		}
		if sc.Overrides, err = loadOverrides(ctx, tx, id); err != nil {
			return domain.OnCallSchedule{}, err
		}
		schedules[key] = sc
		return sc, nil
	}
	// channelInProject is the channel's tenancy and, for an sms/voice row ONLY, D31 rule 1 (FR-041a
	// §4.6). It deliberately does not test `enabled`: a disabled channel of the four other types is
	// still enqueued, still moves last_escalated_at and is dropped at send, as before (P14). A step
	// whose channels are all non-route phones resolves to nothing — an empty step, which advances.
	channelInProject := func(projectID, id string) (bool, error) {
		var ok bool
		err := tx.QueryRow(ctx,
			`SELECT true FROM notification_channels c
			  WHERE c.id::text = $1 AND c.project_id = $2 AND `+phoneRouteSQL("c"),
			id, projectID).Scan(&ok)
		if noRows(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("store: resolve escalation channel tenancy: %w", err)
		}
		return true, nil
	}
	// resolveTargets resolves a step's targets at the instant `at` the pass judges its incident at:
	// whoever is on call then, overrides included.
	resolveTargets := func(projectID string, step domain.EscalationStep, at time.Time) ([]string, error) {
		seen := map[string]bool{}
		var out []string
		add := func(id string) {
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		for _, t := range step.Targets {
			switch t.Type {
			case domain.EscalationTargetChannel:
				ok, err := channelInProject(projectID, t.ID)
				if err != nil {
					return nil, err
				}
				if ok {
					add(t.ID)
				}
			case domain.EscalationTargetSchedule:
				sc, err := loadSchedule(projectID, t.ID)
				if err != nil {
					if noRows(err) {
						continue // schedule deleted — skip its target
					}
					return nil, err
				}
				channelID := sc.OnCall(at)
				ok, err := channelInProject(projectID, channelID)
				if err != nil {
					return nil, err
				}
				if ok {
					add(channelID)
				}
			}
		}
		return out, nil
	}
	enqueueStep := func(inc openInc, step int, repeat bool, channelIDs []string) error {
		if len(channelIDs) == 0 {
			return nil // nothing resolved (e.g. empty schedule) — no-op, still advance
		}
		payload, err := json.Marshal(domain.EscalationStepAlert{
			IncidentID: inc.id, MonitorID: inc.monitorID, ServiceID: inc.serviceID,
			// SubjectName is authoritative; MonitorName carries the same value as the legacy
			// render field, so a pre-FR-023 worker names the service instead of nothing.
			SubjectName: inc.name, MonitorName: inc.name,
			Step: step, Repeat: repeat, ChannelIDs: channelIDs,
		})
		if err != nil {
			return fmt.Errorf("store: marshal escalation step: %w", err)
		}
		return enqueueOutboxTx(ctx, tx, domain.TopicEscalationStep, payload)
	}

	for _, inc := range incs {
		// A service incident runs the ladder it froze; a monitor incident reads its policy live,
		// exactly as before — FR-023 changed no monitor behaviour.
		p := domain.EscalationPolicy{}
		if inc.frozen != nil {
			p = *inc.frozen
		} else {
			var err error
			p, err = loadPolicy(inc.projectID, inc.policyID)
			if err != nil {
				if noRows(err) {
					continue // policy deleted since the monitor referenced it
				}
				return pass, fmt.Errorf("store: load escalation policy: %w", err)
			}
		}
		// incNow is the instant the candidate query judged the incident at (monitorIncidentAtSQL,
		// serviceIncidentAtSQL): the steps and the repeat below, the snooze's end and the pause in that
		// query, and whoever is on call (resolveTargets) are all judged at this one instant.
		incNow := inc.at
		step := inc.step
		changed := false
		lastEsc := inc.lastEscalated
		// moved is "last_escalated_at := now in this pass"; pausedAtStep follows it (§5.3: written
		// whenever, and only when, last_escalated_at is), so a step that resolved no target moves
		// neither and the pause since the last real page is still counted by the next repeat.
		moved := false
		pausedAtStep := inc.pausedAtStep
		// Fire every step whose offset from the incident's base has elapsed. Every elapsed step fires
		// in THIS pass, which is why `dueBase` matters so much for a carried-over ladder: measured
		// from a two-hour-old outage, a three-step ladder empties itself into the rotation at once.
		// The offset is measured from `dueBase + pause(now())` (FR-041b §5.3): a snoozed ladder keeps
		// its spacing, shifted by the pause, instead of dumping every step that fell inside it.
		for step < len(p.Steps) {
			due := inc.dueBase.Add(time.Duration(p.Steps[step].AfterSeconds)*time.Second + inc.pauseNow)
			if incNow.Before(due) {
				break
			}
			targets, err := resolveTargets(inc.projectID, p.Steps[step], incNow)
			if err != nil {
				return pass, err
			}
			if err := enqueueStep(inc, step, false, targets); err != nil {
				return pass, err
			}
			if len(targets) > 0 {
				pass.count(inc.serviceID)
				t := incNow
				lastEsc = &t
				moved, pausedAtStep = true, inc.pauseNow
			}
			step++
			changed = true
		}
		// All steps done: optionally repeat the last on the renotify cadence. A repeat is measured
		// from last_escalated_at, not from dueBase, so it is held by the pause that accrued SINCE that
		// write — `pause(now()) - escalation_paused_at_step` — and a pause is counted once, however
		// many repeats follow it (§5.3).
		if step >= len(p.Steps) && p.RepeatLast && inc.renotifySeconds > 0 && len(p.Steps) > 0 {
			ready := lastEsc == nil ||
				!incNow.Before(lastEsc.Add(time.Duration(inc.renotifySeconds)*time.Second+(inc.pauseNow-pausedAtStep)))
			if ready {
				last := len(p.Steps) - 1
				targets, err := resolveTargets(inc.projectID, p.Steps[last], incNow)
				if err != nil {
					return pass, err
				}
				if err := enqueueStep(inc, last, true, targets); err != nil {
					return pass, err
				}
				if len(targets) > 0 {
					pass.count(inc.serviceID)
					t := incNow
					lastEsc = &t
					moved, pausedAtStep = true, inc.pauseNow
					changed = true
				}
			}
		}
		if changed {
			if _, err := tx.Exec(ctx,
				`UPDATE incidents SET escalation_step = $2, last_escalated_at = $3,
				        escalation_paused_at_step = CASE WHEN $4::boolean
				            THEN $5::bigint * interval '1 microsecond'
				            ELSE escalation_paused_at_step END
				  WHERE id = $1`,
				inc.id, step, lastEsc, moved, pausedAtStep.Microseconds()); err != nil {
				return pass, fmt.Errorf("store: latch escalation state: %w", err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return pass, fmt.Errorf("store: commit advance escalations: %w", err)
	}
	return pass, nil
}

// The instant a pass judges an incident at: the later of the pass's clock — now(), its transaction's
// start, read before the candidates — and the incident's base (dueBase: started_at for a monitor, the
// snapshot's due_base for a service). An incident whose opening committed after the pass began, or was
// dated by a database clock that has since stepped back, has a base LATER than now(); it has begun all
// the same — the pass sees it — so its elapsed time is never below zero: a step due at once fires in
// this pass instead of one pass (escalationEvery) later, and a step due after it is not brought
// forward (iter-0232 round 4, open defect 9). For every incident whose base is not later than the
// pass's clock it IS the pass's clock.
//
// Everything the pass decides about the incident is judged at this one instant (iter-0232 round 5,
// open defect 5): the steps and the repeat (in Go, from the column the queries select), the snooze's
// end and the pause (escalationNotSnoozedAtSQL, escalationPauseAtSQL) and whoever is on call, overrides
// included (resolveTargets). Judged at now() instead, an incident whose base is ahead of the pass's
// clock had its step fired at one instant and its snooze and its on-call read at an earlier one.
const (
	monitorIncidentAtSQL = `GREATEST(now(), i.started_at)`
	serviceIncidentAtSQL = `GREATEST(now(), esc.due_base)`
)

// FR-041b §5.3. The pause in force at an instant T is a pure function of the incident's row:
//
//	pause(T) = escalation_paused_total + (snoozed_at IS NULL ? 0 : min(T, snoozed_until) - snoozed_at)
//
// Both candidate queries read it at the instant they judge the incident at (monitorIncidentAtSQL,
// serviceIncidentAtSQL) and read escalation_paused_at_step beside it, both as whole microseconds
// (R11). An expired snooze stays in its two columns and keeps counting through pause, so nothing is
// accrued "on the first pass after the snooze ends", which an incident unselectable at that moment
// would have missed.
func escalationPauseAtSQL(at string) string {
	return `(EXTRACT(EPOCH FROM (i.escalation_paused_total + CASE
		            WHEN i.escalation_snoozed_at IS NULL THEN interval '0'
		            ELSE LEAST(` + at + `, i.escalation_snoozed_until) - i.escalation_snoozed_at END)) * 1000000)::bigint`
}

// escalationNotSnoozedAtSQL is "no snooze in force at the instant at": none was ever set, or it has ended.
func escalationNotSnoozedAtSQL(at string) string {
	return `(i.escalation_snoozed_until IS NULL OR i.escalation_snoozed_until <= ` + at + `)`
}

const escalationPausedAtStepSQL = `(EXTRACT(EPOCH FROM i.escalation_paused_at_step) * 1000000)::bigint`

func escalationPauseFromMicros(us int64) time.Duration { return time.Duration(us) * time.Microsecond }

// count attributes one enqueued step to its subject. Taking the SERVICE id rather than a boolean is
// deliberate: the anchors are exclusive at the schema, so the id's emptiness is the same fact the
// payload branches on, and there is no second flag to keep in sync with it.
func (p *EscalationPass) count(serviceID string) {
	if serviceID != "" {
		p.ServiceSteps++
		return
	}
	p.MonitorSteps++
}

// ErrOnCallParticipantNotChannel is returned (as an *OnCallParticipantError) when an on-call schedule
// names a participant that is not a channel id at all.
var ErrOnCallParticipantNotChannel = errors.New("store: on-call schedule participant is not a channel id")

// OnCallParticipantError names the participant, by its position (1-based), that is not a channel id.
// The value is not repeated: it is the request's, and may be anything.
type OnCallParticipantError struct{ Position int }

func (e *OnCallParticipantError) Error() string {
	return fmt.Sprintf("store: on-call schedule: participant %d is not a channel id", e.Position)
}

// Unwrap makes errors.Is(err, ErrOnCallParticipantNotChannel) hold.
func (e *OnCallParticipantError) Unwrap() error { return ErrOnCallParticipantNotChannel }

// ErrStoredOnCallNotChannel is returned (as a *StoredOnCallNotChannelError) when a STORED on-call
// schedule names, as the one on call, a value that is not a channel id at all — a row written before
// the write path refused such values (iter-0232 round 2, defect 10). It is the evaluation's error, not
// the request's: ErrOnCallParticipantNotChannel is the write path's refusal of a request value.
var ErrStoredOnCallNotChannel = errors.New("store: an on-call schedule names a value that is not a channel id")

// StoredOnCallNotChannelError names the schedule whose on-call value is not a channel id. The value is
// not repeated: it is stored text that may be anything, and this error reaches the logs.
type StoredOnCallNotChannelError struct{ ScheduleID string }

func (e *StoredOnCallNotChannelError) Error() string {
	return fmt.Sprintf("store: on-call schedule %s names a value that is not a channel id", e.ScheduleID)
}

// Unwrap makes errors.Is(err, ErrStoredOnCallNotChannel) hold.
func (e *StoredOnCallNotChannelError) Unwrap() error { return ErrStoredOnCallNotChannel }

// assertParticipantsAreChannelsTx refuses a rotation naming anything that is not a notification
// channel of this project.
//
// The check belongs at the WRITE path because it is the only place the answer is unambiguous. At read
// time a participant that names nothing is indistinguishable from a channel deleted since — and those
// have opposite correct answers: §16.6 falls back for a deletion, while a typo must be fixed by a
// person rather than papered over by falling back forever. The evaluator's own guard
// (`domain.IsChannelID`) can only catch the crude case; this catches the real one, tenancy included.
//
// A participant that is not a channel id at all is refused first, whatever its position, as the typed
// *OnCallParticipantError (ErrOnCallParticipantNotChannel), which the API answers 400 (item 18,
// iter-0232): an untyped error here could not be told from a server failure.
func assertParticipantsAreChannelsTx(ctx context.Context, q dbConn, projectID string, participants []string) error {
	for i, p := range participants {
		if !domain.IsChannelID(p) {
			return &OnCallParticipantError{Position: i + 1}
		}
	}
	for i, p := range participants {
		var ok bool
		err := q.QueryRow(ctx,
			`SELECT true FROM notification_channels WHERE id::text = $1 AND project_id = $2`,
			p, projectID).Scan(&ok)
		if noRows(err) {
			return fmt.Errorf("%w: on-call schedule participant %d (%q) is not a channel of this project",
				ErrRoutingReferenceNotInProject, i+1, p)
		}
		if err != nil {
			return fmt.Errorf("store: verify schedule participant: %w", err)
		}
	}
	return nil
}

func assertEscalationTargetsInProject(
	ctx context.Context, q dbConn, projectID string, steps []domain.EscalationStep,
) error {
	for stepIndex, step := range steps {
		for targetIndex, target := range step.Targets {
			var table string
			switch target.Type {
			case domain.EscalationTargetChannel:
				table = "notification_channels"
			case domain.EscalationTargetSchedule:
				table = "oncall_schedules"
			default:
				continue
			}
			var ok bool
			err := q.QueryRow(ctx,
				`SELECT true FROM `+table+` WHERE id::text = $1 AND project_id = $2`,
				target.ID, projectID).Scan(&ok)
			if noRows(err) {
				return fmt.Errorf("%w: escalation step %d target %d",
					ErrRoutingReferenceNotInProject, stepIndex+1, targetIndex+1)
			}
			if err != nil {
				return fmt.Errorf("store: verify escalation target: %w", err)
			}
		}
	}
	return nil
}
