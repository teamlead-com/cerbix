package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Dependency-graph errors surfaced to the API as 400s.
var (
	ErrDependencyCycle   = errors.New("store: dependency would create a cycle")
	ErrDependencyForeign = errors.New("store: dependency parents must be monitors of the same project")
)

// dependencyDepthCap bounds the recursive graph walks (validation and
// suppression). Chains deeper than this are rejected/ignored — real dependency
// trees are a handful of levels.
const dependencyDepthCap = 10

// lockDependencyGraphTx serializes dependency mutations within a project with a transaction
// advisory lock. Without it, concurrent edits (A→B and B→A) each run their cycle check against a
// snapshot lacking the other's uncommitted edge, both pass, and both commit → a cycle. The lock
// (released on commit/rollback) forces the second edit's cycle check to see the first's committed
// edges. Namespaced so it can't collide with other advisory keys. It is taken before any row lock,
// and after the service-membership advisory lock by a path that takes both (a monitor's deletion, a
// file apply). A monitor's deletion takes it too: its cascade deletes edge rows (iter-0232 round 4).
func lockDependencyGraphTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('monitor_dependencies'), hashtext($1))`, projectID); err != nil {
		return fmt.Errorf("store: lock dependency graph: %w", err)
	}
	return nil
}

// replaceMonitorDependenciesTx validates and writes a monitor's parent set inside the caller's
// transaction, which holds lockDependencyGraphTx and the tenant (and, for an update, the monitor's
// row).
//
// The parents are checked under their row locks: FOR KEY SHARE, in id order, BEFORE the old edge rows
// are deleted (iter-0232 round 4, P1-1). A parent's deletion holds the parent FOR UPDATE and then
// cascades into its edge rows; before, the count here was unlocked and the parent was key-shared only
// by the INSERT's foreign key, after this transaction had deleted an edge row of that parent — so the
// two waited for each other (40P01), or the INSERT met a parent deleted meanwhile (23503), both a 500.
// Now a parent deleted before this check is missing from it, ErrDependencyForeign (the API's 400), and
// one locked here cannot be deleted until this transaction ends. DeleteMonitorByPrincipal takes the
// graph's advisory lock too, before every row lock, so the two are serialized as a whole. An edit's
// pass (lock_order.go, "Rows of monitors") holds the parents already; this lock then takes nothing new
// and only counts them.
func replaceMonitorDependenciesTx(ctx context.Context, tx pgx.Tx, monitorID, projectID string, parents []string) error {
	if len(parents) > 0 {
		// Same-project membership (and implicitly: existence), under the parents' row locks.
		rows, err := tx.Query(ctx,
			`SELECT id FROM monitors WHERE project_id = $1 AND id = ANY($2) AND id <> $3 ORDER BY id FOR KEY SHARE`,
			projectID, parents, monitorID)
		if err != nil {
			return fmt.Errorf("store: lock dependency parents: %w", err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: lock dependency parents: %w", err)
		}
		if n != len(dedupe(parents)) {
			return ErrDependencyForeign
		}
		// Cycle check: adding child→parent edges is cyclic iff the child is
		// reachable walking UP from any new parent through existing edges.
		var cyclic bool
		if err := tx.QueryRow(ctx, `
			WITH RECURSIVE anc AS (
			    SELECT d.depends_on_id, 1 AS depth
			      FROM monitor_dependencies d
			     WHERE d.monitor_id = ANY($1)
			    UNION
			    SELECT d.depends_on_id, anc.depth + 1
			      FROM monitor_dependencies d
			      JOIN anc ON d.monitor_id = anc.depends_on_id
			     WHERE anc.depth < $3
			)
			SELECT EXISTS (SELECT 1 FROM anc WHERE depends_on_id = $2)`,
			parents, monitorID, dependencyDepthCap).Scan(&cyclic); err != nil {
			return fmt.Errorf("store: dependency cycle check: %w", err)
		}
		if cyclic {
			return ErrDependencyCycle
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM monitor_dependencies WHERE monitor_id = $1`, monitorID); err != nil {
		return fmt.Errorf("store: clear dependencies: %w", err)
	}
	for _, p := range dedupe(parents) {
		if _, err := tx.Exec(ctx,
			`INSERT INTO monitor_dependencies (monitor_id, depends_on_id) VALUES ($1, $2)`,
			monitorID, p); err != nil {
			return fmt.Errorf("store: insert dependency: %w", err)
		}
	}
	return nil
}

// DownAncestor names one down dependency ancestor of a monitor.
type DownAncestor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DownAncestors walks the dependency graph upward from a monitor and returns
// the (transitive) parents that are currently down or carry an open
// auto-incident — the suppression decision for the child's alerts. Empty when
// the monitor is the root cause of its own outage.
func (s *Store) DownAncestors(ctx context.Context, monitorID string) ([]DownAncestor, error) {
	rows, err := s.pool.Query(ctx, `
		WITH RECURSIVE anc AS (
		    SELECT d.depends_on_id, 1 AS depth
		      FROM monitor_dependencies d
		     WHERE d.monitor_id = $1
		    UNION
		    SELECT d.depends_on_id, anc.depth + 1
		      FROM monitor_dependencies d
		      JOIN anc ON d.monitor_id = anc.depends_on_id
		     WHERE anc.depth < $2
		)
		SELECT DISTINCT m.id, m.name
		  FROM anc
		  JOIN monitors m ON m.id = anc.depends_on_id
		 WHERE m.status = 'down'
		    OR EXISTS (SELECT 1 FROM incidents i
		                WHERE i.monitor_id = m.id AND i.source = 'auto' AND i.status <> 'resolved')
		 ORDER BY m.name`,
		monitorID, dependencyDepthCap)
	if err != nil {
		return nil, fmt.Errorf("store: down ancestors: %w", err)
	}
	defer rows.Close()
	var out []DownAncestor
	for rows.Next() {
		var a DownAncestor
		if err := rows.Scan(&a.ID, &a.Name); err != nil {
			return nil, fmt.Errorf("store: scan down ancestor: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate down ancestors: %w", err)
	}
	return out, nil
}

// AppendSuppressionNote marks the monitor's open auto-incident timeline with a
// one-time system entry naming the suppressing ancestor. Idempotent per
// incident (marker-prefix check, like the RCA context note). No open incident —
// silently nothing to annotate.
func (s *Store) AppendSuppressionNote(ctx context.Context, monitorID, rootName string) (bool, error) {
	ct, err := s.pool.Exec(ctx, `
		INSERT INTO incident_updates (incident_id, status, body, author)
		SELECT i.id, i.status, $2, 'system'
		  FROM incidents i
		 WHERE i.monitor_id = $1 AND i.source = 'auto' AND i.status <> 'resolved'
		   AND NOT EXISTS (
		       SELECT 1 FROM incident_updates u
		        WHERE u.incident_id = i.id AND u.author = 'system' AND u.body LIKE $3
		   )
		 ORDER BY i.started_at DESC
		 LIMIT 1`,
		monitorID, domain.SuppressionMarker+" alerts muted: depends on "+rootName+", which is down.",
		domain.SuppressionMarker+"%")
	if err != nil {
		return false, fmt.Errorf("store: append suppression note: %w", err)
	}
	return ct.RowsAffected() == 1, nil
}

// dedupe returns the ids with duplicates removed, order preserved.
func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0:0]
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
