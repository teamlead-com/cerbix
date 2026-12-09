package store

import (
	"context"
	"fmt"
	"time"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// Test-only bridges. This file compiles only under `go test`, so the unchecked maintenance
// writers stay unexported to production while external-package tests can still seed fixtures
// that deliberately predate the checked contract.

// SeedMaintenanceWindowForTest inserts a window with no preview/generation/repair/audit.
func (s *Store) SeedMaintenanceWindowForTest(ctx context.Context, mw domain.MaintenanceWindow) (domain.MaintenanceWindow, error) {
	return s.createMaintenanceWindowUnchecked(ctx, mw)
}

// OpenAutoIncidentForTest opens a monitor's automatic incident for a FIXTURE, as the system door that
// did the work of no transition did before iter-0232 round 4 item 6 removed it from the product: no
// actor, no audit row, the project's default impact, title and body cut — and no transition judged
// or settled. The product opens one only through OpenAutoIncidentOfTransition; a fixture that wants
// an incident without staging a transition, or one that stands for a round-2 binary's opening that
// left its transition's debt standing, comes here. Other packages' tests reach the product's door
// through testdb.OpenAutoIncident.
func (s *Store) OpenAutoIncidentForTest(ctx context.Context, inc domain.Incident, openingBody, author string) (domain.Incident, error) {
	if inc.Source != domain.SourceAuto || inc.MonitorID == "" || inc.ServiceID != "" || inc.Impact != "" {
		return domain.Incident{}, fmt.Errorf("%w: the system door takes a monitor-anchored auto incident with no impact",
			ErrWrongIncidentDoor)
	}
	inc.Title = alerttext.Cut(inc.Title, alerttext.TitleMax)
	openingBody = alerttext.Cut(openingBody, alerttext.BodyMax)
	return s.createIncident(ctx, inc, domain.ImpactBasisProjectDefault, openingBody, author, nil, 0)
}

// AddIncidentUpdateForTest writes an update with no actor and no audit row, its body cut, for a
// FIXTURE — the system's update door had no machine caller and is gone from the product (iter-0232
// round 4 item 6); the reconciler's one update is ResolveAutoIncidentOfTransition.
func (s *Store) AddIncidentUpdateForTest(ctx context.Context, upd domain.IncidentUpdate) (domain.IncidentUpdate, error) {
	upd.Body = alerttext.Cut(upd.Body, alerttext.BodyMax)
	return s.addIncidentUpdate(ctx, upd, nil, nil)
}

// The bare monitor writers, for FIXTURES. The product exports none of them (FR-026 §10, D11): a
// handler reaches only the …ByPrincipal doors. Tests seed monitors by the dozen and none of that is a
// principal's write, so they get the unexported writer with no audit hook — through a file that is
// compiled into the test binary only.
func (s *Store) CreateMonitor(ctx context.Context, m domain.Monitor) (domain.Monitor, error) {
	return s.createMonitor(ctx, m, MonitorLinks{}, nil)
}

// ReplaceMonitorDependenciesForTest writes a monitor's parent set for a FIXTURE, with the validation
// and locks of the product's dependency write — the graph's advisory lock, the tenant, then
// replaceMonitorDependenciesTx — and nothing else: no change of the monitor and no audit record. The
// product writes a monitor's dependencies only inside its create (CreateMonitorWithLinksByPrincipal)
// or its update (UpdateMonitorByPrincipal); the standalone exported write had no product caller and
// was removed (iter-0232 round 5).
func (s *Store) ReplaceMonitorDependenciesForTest(ctx context.Context, monitorID, projectID string, parents []string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin replace dependencies: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := lockDependencyGraphTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := keyShareTenantTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := replaceMonitorDependenciesTx(ctx, tx, monitorID, projectID, parents); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) UpdateMonitor(ctx context.Context, m domain.Monitor) (domain.Monitor, error) {
	return s.updateMonitor(ctx, m, nil, true, nil)
}

func (s *Store) DeleteMonitor(ctx context.Context, id string) error {
	return s.deleteMonitor(ctx, id, fixtureActor, nil)
}

// ApplyFileManagedBundleForTest runs a bundle apply on a POOL connection, outside any leadership, for
// the store's own fixtures — the product variant on *Store that did this had no caller outside the
// tests, and since iter-0232 round 5 item 11 an exported entry of the store that may resolve an
// incident with nobody to audit is a system door, which needs a machine caller. The product applies
// only through LeaderSession.ApplyFileManagedBundle. The bounds are the leader's: 20 s per statement,
// 10 s per lock, 60 s for the call.
func (s *Store) ApplyFileManagedBundleForTest(ctx context.Context, providerID string, desired *fileprovider.DesiredProject,
	sourcePath string, orphanGrace time.Duration, maxManaged int, allowAbsence bool) (ApplyResult, error) {
	ctx, cancel := context.WithTimeout(ctx, applyBundleTimeout)
	defer cancel()
	tx, err := beginUnder(ctx, s.pool)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("store: begin apply bundle: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '20s'`); err != nil {
		return ApplyResult{}, fmt.Errorf("store: set statement_timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
		return ApplyResult{}, fmt.Errorf("store: set lock_timeout: %w", err)
	}
	res, err := s.applyBundleTx(ctx, tx, providerID, desired, sourcePath, orphanGrace, maxManaged, allowAbsence)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("store: commit apply bundle: %w", err)
	}
	return res, nil
}

// RecordAudit seeds an audit row for a test, as the product wrote them after its act before iter-0232
// round 7 (step 13). The product writes every row in its act's transaction (insertAuditTx).
// An empty ActorUserID is stored as NULL; an empty OrgID too.
func (s *Store) RecordAudit(ctx context.Context, e domain.AuditEntry) error {
	var actor, org *string
	if e.ActorUserID != "" {
		actor = &e.ActorUserID
	}
	if e.OrgID != "" {
		org = &e.OrgID
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO audit_logs (org_id, actor_user_id, via_token, action, target)
		 VALUES ($1, $2, $3, $4, $5)`,
		org, actor, e.ViaToken, e.Action, e.Target)
	if err != nil {
		return fmt.Errorf("store: record audit: %w", err)
	}
	return nil
}
