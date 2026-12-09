package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-026 §10 (D-0233) — a monitor write says who wrote it.
//
// FR-029's invariant 13 promised an acknowledged `cleanup.kind: none` "visible in the audit trail",
// and the discharge map could not cite a test for it: a monitor write left no `audit_logs` row, for any
// type. This file applies FR-026's rules to the three monitor writers the API reaches — the same
// validated actor, the same one-row-in-the-transaction, the same door split — and nothing new.

// monitorAuditHook is what a principal door hands the unexported writer: it runs inside the writer's
// transaction, immediately before the commit, so the row and the mutation share a fate (D2, D7).
// prevEnabled is meaningful for the update hook only; it lets the target name a pause or a resume.
type monitorAuditHook func(ctx context.Context, tx pgx.Tx, m domain.Monitor, prevEnabled bool) error

// MonitorAuditAction is D12's closed vocabulary: three words, as a type, beside the incident five.
type MonitorAuditAction string

const (
	MonitorAuditCreate MonitorAuditAction = "monitor.create"
	MonitorAuditUpdate MonitorAuditAction = "monitor.update"
	MonitorAuditDelete MonitorAuditAction = "monitor.delete"
)

// CreateMonitorWithLinksByPrincipal is the exported create door: the monitor, its dependency parents
// and its notification-channel links (MonitorLinks) and one monitor.create audit record, in ONE
// transaction (iter-0232 round 4, item 7). A refused parent or channel creates nothing and audits
// nothing; the links write no audit record of their own, as POST /monitors/{id}/notifications writes
// none. The actor is in the signature, so a handler that forgets it does not compile — guard 1 is the
// compiler here. It is the store's one door for a single monitor's create (iter-0232 round 5): a
// create with no links passes MonitorLinks{}.
func (s *Store) CreateMonitorWithLinksByPrincipal(ctx context.Context, m domain.Monitor, links MonitorLinks, actor AuditActor) (domain.Monitor, error) {
	if err := actor.valid(); err != nil {
		return domain.Monitor{}, err
	}
	return s.createMonitor(ctx, m, links, func(ctx context.Context, tx pgx.Tx, created domain.Monitor, _ bool) error {
		return insertProjectAudit(ctx, tx, created.ProjectID, actor, string(MonitorAuditCreate), MonitorCreateTarget(actor, created))
	})
}

// UpdateMonitorByPrincipal is the only exported update door.
//
// configSubmitted is whether the request carried a `config`; without one the stored config and its
// references are left exactly as they are (sec-hardening-3 S20). dependsOn, when not nil, replaces the
// monitor's dependency parents in the same transaction, after the file-ownership check; nil leaves
// them as they are.
func (s *Store) UpdateMonitorByPrincipal(ctx context.Context, m domain.Monitor, actor AuditActor, configSubmitted bool, dependsOn *[]string) (domain.Monitor, error) {
	if err := actor.valid(); err != nil {
		return domain.Monitor{}, err
	}
	// `updated` is the row the UPDATE returned, so the target's slug and enabled flag are the stored
	// facts, not what the caller claimed.
	return s.updateMonitor(ctx, m, func(ctx context.Context, tx pgx.Tx, updated domain.Monitor, prevEnabled bool) error {
		return insertProjectAudit(ctx, tx, updated.ProjectID, actor, string(MonitorAuditUpdate), MonitorUpdateTarget(actor, updated, prevEnabled))
	}, configSubmitted, dependsOn)
}

// DeleteMonitorByPrincipal is the only exported delete door. It takes an ID and nothing else: the
// target names slug, type and region, and those come from the row `deleteMonitor` holds FOR UPDATE at
// the moment of the delete — not from a copy the caller read earlier, which a concurrent update can
// have made stale and a careless caller can have assembled from another monitor (reviewer P1 [112]).
// The tenant the row lands under is the locked row's project, for the same reason.
func (s *Store) DeleteMonitorByPrincipal(ctx context.Context, id string, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
	// (deadlock_retry.go); deleteMonitor is one whole transaction.
	return s.retryOnDeadlock(ctx, func() error { return s.deleteMonitorByPrincipalOnce(ctx, id, actor) })
}

// deleteMonitorByPrincipalOnce is one attempt of DeleteMonitorByPrincipal: its whole transaction.
func (s *Store) deleteMonitorByPrincipalOnce(ctx context.Context, id string, actor AuditActor) error {
	return s.deleteMonitor(ctx, id, actor, func(ctx context.Context, tx pgx.Tx, locked domain.Monitor, _ bool) error {
		return insertProjectAudit(ctx, tx, locked.ProjectID, actor, string(MonitorAuditDelete), MonitorDeleteTarget(actor, locked))
	})
}

// ── D13: the target names the document, never its contents ──────────────────────────────────────

func monitorAuditBody(m domain.Monitor) string {
	return fmt.Sprintf("monitor %s · %s · %s · region=%s", m.ID, m.Slug, m.Type, m.Region)
}

// monitorCleanupSuffix is FR-029 invariant 13's clause: an async canary whose workflow declares
// `cleanup.kind: none` with `acknowledged: true` says so in the trail. Any other document, and any
// canary whose document does not parse, contributes nothing — the target must never fail a write
// over a detail it could not read.
func monitorCleanupSuffix(m domain.Monitor) string {
	if m.Type != domain.MonitorAsyncCanary {
		return ""
	}
	w, err := domain.ParseCanaryConfig(m.Config)
	if err != nil {
		return ""
	}
	if w.Cleanup.Kind == domain.CanaryCleanupNone && w.Cleanup.Acknowledged {
		return " · cleanup=none acknowledged"
	}
	return ""
}

// MonitorCreateTarget, MonitorUpdateTarget and MonitorDeleteTarget are exported so the tests that pin
// D13's shapes read the builder the product uses rather than a copy that can drift.
func MonitorCreateTarget(actor AuditActor, m domain.Monitor) string {
	return incidentAuditTarget(actor, monitorAuditBody(m)+monitorCleanupSuffix(m))
}

func MonitorUpdateTarget(actor AuditActor, m domain.Monitor, prevEnabled bool) string {
	body := fmt.Sprintf("monitor %s · %s · updated", m.ID, m.Slug)
	if prevEnabled != m.Enabled {
		body += fmt.Sprintf(" · enabled %t→%t", prevEnabled, m.Enabled)
	}
	return incidentAuditTarget(actor, body+monitorCleanupSuffix(m))
}

func MonitorDeleteTarget(actor AuditActor, m domain.Monitor) string {
	return incidentAuditTarget(actor, monitorAuditBody(m)+" · deleted")
}
