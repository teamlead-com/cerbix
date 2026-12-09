package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const statusPageColumns = "id, org_id, project_id, slug, title, visibility, unlisted_token, created_at, updated_at"

func scanStatusPage(row pgx.Row) (domain.StatusPage, error) {
	var (
		sp   domain.StatusPage
		proj *string
	)
	if err := row.Scan(&sp.ID, &sp.OrgID, &proj, &sp.Slug, &sp.Title, &sp.Visibility,
		&sp.UnlistedToken, &sp.CreatedAt, &sp.UpdatedAt); err != nil {
		return domain.StatusPage{}, err
	}
	if proj != nil {
		sp.ProjectID = *proj
	}
	return sp, nil
}

// ErrStatusPageProjectNotFound is returned when a status page names a project that is not a project
// of the page's own organization: one that does not exist and one of another organization answer
// alike, because the difference between them is a cross-tenant existence oracle.
var ErrStatusPageProjectNotFound = errors.New("store: status page project not found in its organization")

// CreateStatusPage inserts a status page (validated in domain).
//
// Its `statuspage.create` audit row is written in its transaction, naming the actor (iter-0232 round
// 7, step 13).
func (s *Store) CreateStatusPage(ctx context.Context, sp domain.StatusPage, actor AuditActor) (domain.StatusPage, error) {
	if err := sp.Validate(); err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: invalid status page: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.StatusPage{}, err
	}
	var projID *string
	if sp.ProjectID != "" {
		projID = &sp.ProjectID
	}
	// The organization first (iter-0220, insertUnderOrgTx): a project's page checks the
	// organization and the project in one statement.
	//
	// The project must be one of the PAGE'S organization (defect K, iter-0227). The foreign key
	// `status_pages.project_id → projects (id)` proves only that the project exists, so this is
	// checked in the INSERT itself: no row is written unless the project is the organization's.
	// Since migration 00124 the composite key status_pages_project_org_fkey refuses such a row too
	// (23503); the check here stays, because it is what makes a foreign and a missing project one
	// answer, ErrStatusPageProjectNotFound, rather than the key's error. The
	// subquery takes the project FOR KEY SHARE, the lock the foreign key check takes on it anyway, in
	// the same place in the lock order (organization, then project). Under READ COMMITTED a locking
	// read re-checks `org_id` on the newest committed version of the row, and while it is held the
	// project can be neither deleted nor given another `org_id` — a column of the unique key
	// (id, org_id), so changing it conflicts with FOR KEY SHARE. No code moves a project between
	// organizations; the statement does not rely on that.
	var created domain.StatusPage
	err := s.insertUnderOrgTx(ctx, sp.OrgID, "", func(tx pgx.Tx) error {
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		created, err = scanStatusPage(tx.QueryRow(ctx,
			`INSERT INTO status_pages (org_id, project_id, slug, title, visibility, unlisted_token)
			 SELECT $1::uuid, $2::uuid, $3::text, $4::text, $5::text, $6::text
			  WHERE $2::uuid IS NULL
			     OR EXISTS (SELECT 1 FROM projects p WHERE p.id = $2::uuid AND p.org_id = $1::uuid FOR KEY SHARE)
			 RETURNING `+statusPageColumns,
			sp.OrgID, projID, sp.Slug, sp.Title, sp.Visibility, sp.UnlistedToken))
		if noRows(err) {
			// A project that does not exist and one of another organization: one answer.
			return ErrStatusPageProjectNotFound
		}
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, created.OrgID, actor, "statuspage.create", StatusPageCreateAuditTarget(created))
	})
	if err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: create status page: %w", err)
	}
	return created, nil
}

// UpdateStatusPage updates a page's title, visibility, and unlisted token
// (title/visibility set by the caller; slug and org are immutable). Returns the
// refreshed row or ErrNotFound.
//
// Its `statuspage.update` audit row is written in its transaction, naming the actor and what the edit
// changed against the row as this transaction found it (iter-0232 round 7, step 13). The page's tenant
// first, then the actor, then the page (lock_order.go): the audit row's foreign key asks for the
// organization, which a deletion of the organization holds before it cascades into the page.
func (s *Store) UpdateStatusPage(ctx context.Context, sp domain.StatusPage, actor AuditActor) (domain.StatusPage, error) {
	if err := sp.Validate(); err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: invalid status page: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.StatusPage{}, err
	}
	var updated domain.StatusPage
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareComponentTenantTx(ctx, tx, sp.ID, "", "", ""); err != nil {
			return err
		}
		if err := keyShareActorTx(ctx, tx, actor); err != nil {
			return err
		}
		before, err := scanStatusPage(tx.QueryRow(ctx,
			`SELECT `+statusPageColumns+` FROM status_pages WHERE id = $1 FOR UPDATE`, sp.ID))
		if noRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		updated, err = scanStatusPage(tx.QueryRow(ctx,
			`UPDATE status_pages SET title = $2, visibility = $3, unlisted_token = $4, updated_at = now()
			 WHERE id = $1 RETURNING `+statusPageColumns,
			sp.ID, sp.Title, sp.Visibility, sp.UnlistedToken))
		if err != nil {
			return err
		}
		return insertAuditTx(ctx, tx, updated.OrgID, actor, "statuspage.update", StatusPageUpdateAuditTarget(before, updated))
	})
	if errors.Is(err, ErrNotFound) {
		return domain.StatusPage{}, ErrNotFound
	}
	if err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: update status page: %w", err)
	}
	return updated, nil
}

// DeleteStatusPage removes a status page; its components cascade (FK ON DELETE
// CASCADE). Returns ErrNotFound if nothing was deleted.
//
// The page's tenant first (lock_order.go): its organization, then every project its components are
// sourced from (and its own, for a project's page). Deleting such a project deletes those components
// before it bumps this page, so a deletion of the page that held the page and then cascaded into the
// components closed a cycle with it.
//
// Its `statuspage.delete` audit row is written in its transaction, naming the actor (iter-0232 round
// 7, step 13).
func (s *Store) DeleteStatusPage(ctx context.Context, id string, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete status page: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := keyShareStatusPageDeletionTenantTx(ctx, tx, id); err != nil {
		return err
	}
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return err
	}
	var gone domain.StatusPage
	err = tx.QueryRow(ctx, `DELETE FROM status_pages WHERE id = $1 RETURNING id, org_id, slug`, id).
		Scan(&gone.ID, &gone.OrgID, &gone.Slug)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete status page: %w", err)
	}
	if err := insertAuditTx(ctx, tx, gone.OrgID, actor, "statuspage.delete", StatusPageAuditTarget(gone)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete status page: %w", err)
	}
	return nil
}

// GetStatusPage returns a status page by id, or ErrNotFound.
func (s *Store) GetStatusPage(ctx context.Context, id string) (domain.StatusPage, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+statusPageColumns+` FROM status_pages WHERE id = $1`, id)
	sp, err := scanStatusPage(row)
	if noRows(err) {
		return domain.StatusPage{}, ErrNotFound
	}
	if err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: get status page: %w", err)
	}
	return sp, nil
}

// GetStatusPageBySlug returns a status page by its unique slug, or ErrNotFound.
func (s *Store) GetStatusPageBySlug(ctx context.Context, slug string) (domain.StatusPage, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+statusPageColumns+` FROM status_pages WHERE slug = $1`, slug)
	sp, err := scanStatusPage(row)
	if noRows(err) {
		return domain.StatusPage{}, ErrNotFound
	}
	if err != nil {
		return domain.StatusPage{}, fmt.Errorf("store: get status page by slug: %w", err)
	}
	return sp, nil
}

// ListStatusPagesByOrg lists an organization's status pages, newest first.
func (s *Store) ListStatusPagesByOrg(ctx context.Context, orgID string) ([]domain.StatusPage, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+statusPageColumns+` FROM status_pages WHERE org_id = $1 ORDER BY created_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("store: list status pages: %w", err)
	}
	defer rows.Close()
	var out []domain.StatusPage
	for rows.Next() {
		sp, err := scanStatusPage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan status page: %w", err)
		}
		out = append(out, sp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate status pages: %w", err)
	}
	return out, nil
}

const componentColumns = `id, status_page_id, org_id, COALESCE(source_project::text,''), source,
	name, description, group_name, position, COALESCE(monitor_id::text,''),
	COALESCE(service_id::text,''), manual_status, revision, created_at, updated_at`

func scanComponent(row pgx.Row) (domain.Component, error) {
	var c domain.Component
	// Bindings and the source project come back as COALESCEd text, so a dormant binding reads
	// as "" rather than needing a nullable scan target per column.
	if err := row.Scan(&c.ID, &c.StatusPageID, &c.OrgID, &c.SourceProject, &c.Source,
		&c.Name, &c.Description, &c.GroupName, &c.Position, &c.MonitorID,
		&c.ServiceID, &c.ManualStatus, &c.Revision, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return domain.Component{}, err
	}
	return c, nil
}

// ErrPageComponentCeiling is returned when a page is at its persisted component ceiling
// (FR-021 §15.0). The ceiling only ever SHRINKS, so an oversized page cannot grow: the public
// render is unauthenticated and every component multiplies its cost.
var ErrPageComponentCeiling = errors.New("store: status page is at its component ceiling")

// ErrComponentBindingNotFound is returned when a requested monitor or service binding is absent
// from the status page's organization. Missing and foreign bindings deliberately share one error
// so the API does not expose a cross-tenant existence oracle.
var ErrComponentBindingNotFound = errors.New("store: component binding not found")

// CreateComponent inserts a component (validated in domain) inside one transaction that also
// enforces the page ceiling and bumps the page's component generation — the structural CAS the
// conversion preview compares against (§15.0). The org and the binding project are derived
// SERVER-side from the page and the binding, never taken from the caller, so a component cannot
// be planted in another tenant by a crafted request.
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go), as ConfirmComponentConversion is; one attempt is one whole transaction and its
// inputs are the caller's (iter-0232 round 6, item 9).
//
// Its `statuspage.component.create` audit row is written in its transaction, naming the actor
// (iter-0232 round 7, step 13).
func (s *Store) CreateComponent(ctx context.Context, c domain.Component, actor AuditActor) (domain.Component, error) {
	if err := c.Validate(); err != nil {
		return domain.Component{}, fmt.Errorf("store: invalid component: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.Component{}, err
	}
	return retryOnDeadlockValue(ctx, s, func() (domain.Component, error) { return s.createComponentOnce(ctx, c, actor) })
}

// createComponentOnce is one attempt of CreateComponent: its whole transaction.
func (s *Store) createComponentOnce(ctx context.Context, c domain.Component, actor AuditActor) (domain.Component, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Component{}, fmt.Errorf("store: begin create component: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The tenant before the page (lock_order.go): the insert key-shares the binding's project and
	// monitor or service while the page is held, and a deletion of either holds them before it
	// reaches the page.
	if err := keyShareComponentTenantTx(ctx, tx, c.StatusPageID, c.MonitorID, c.ServiceID, ""); err != nil {
		return domain.Component{}, err
	}
	// Then the bindings themselves, FOR KEY SHARE, before the page (lock_order.go, "Bindings of a
	// component and a successor"): a monitor's deletion holds the monitor and then locks every page
	// that shows it, a service's deletion holds the service and then every page that keeps a dormant
	// binding to it. Met only at the insert's foreign key, with the page held, the binding closed a
	// cycle with such a deletion (40P01), or was deleted after the check below had seen it (23503) —
	// both answered 500. Held here, a deletion waits for this create, and a create that comes after a
	// deletion finds no binding and is refused as one that does not exist.
	if err := keyShareComponentBindingsTx(ctx, tx, c.StatusPageID, c.MonitorID, c.ServiceID); err != nil {
		return domain.Component{}, err
	}
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return domain.Component{}, err
	}

	// The page row is locked first: the ceiling check is otherwise a check-then-act, and two
	// concurrent creates could both pass it.
	var orgID, pageSlug string
	var pageProject *string
	var ceiling int
	err = tx.QueryRow(ctx,
		`SELECT org_id, project_id, component_ceiling, slug FROM status_pages WHERE id = $1 FOR UPDATE`,
		c.StatusPageID).Scan(&orgID, &pageProject, &ceiling, &pageSlug)
	if noRows(err) {
		return domain.Component{}, ErrNotFound
	}
	if err != nil {
		return domain.Component{}, fmt.Errorf("store: lock status page: %w", err)
	}
	var count int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM components WHERE status_page_id = $1`, c.StatusPageID).Scan(&count); err != nil {
		return domain.Component{}, fmt.Errorf("store: count components: %w", err)
	}
	if count >= ceiling {
		return domain.Component{}, ErrPageComponentCeiling
	}

	source, bindingProject, err := componentSourceOf(ctx, tx, c, orgID)
	if err != nil {
		return domain.Component{}, err
	}
	// `pageProject` was read above and then not consulted, so a same-org binding from a project the
	// page is not scoped to reached the deferred trigger and came back as an opaque constraint
	// error at COMMIT. The conversion path refuses it in Go with a named reason; a create now does
	// the same, which is what makes the symmetry between the two paths real rather than claimed.
	// Only when there IS a binding: a manual component has no project of its own, and asking a
	// page scoped to one project to match the empty string refuses every manual create — which is
	// what the first version of this line did, and what the existing conversion tests caught.
	if bindingProject != "" {
		if err := assertBindingInPageScope(pageProject, bindingProject); err != nil {
			return domain.Component{}, err
		}
	}
	// And the DORMANT half: a create may carry both ids — the SPA sends one, but the API is not the
	// only caller — and the row has ONE `source_project` column for both. Same check, same reason,
	// same place in the transaction as the conversion path.
	if err := assertRetainedBindingsSameProjectTx(ctx, tx, orgID, domain.Component{
		Source: source, SourceProject: bindingProject, MonitorID: c.MonitorID, ServiceID: c.ServiceID,
	}); err != nil {
		return domain.Component{}, err
	}
	row := tx.QueryRow(ctx,
		// lock-order: one service row, the binding, key-shared before the page (keyShareComponentBindingsTx).
		`INSERT INTO components (status_page_id, org_id, source_project, source, name, description,
		                         group_name, position, monitor_id, service_id, manual_status)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING `+componentColumns,
		c.StatusPageID, orgID, nullableID(bindingProject), string(source), c.Name, c.Description,
		c.GroupName, c.Position, nullableID(c.MonitorID), nullableID(c.ServiceID), c.ManualStatus)
	created, err := scanComponent(row)
	if err != nil {
		return domain.Component{}, fmt.Errorf("store: create component: %w", err)
	}
	if err := insertAuditTx(ctx, tx, orgID, actor, "statuspage.component.create", ComponentAuditTarget(pageSlug, created)); err != nil {
		return domain.Component{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Component{}, fmt.Errorf("store: commit create component: %w", err)
	}
	return created, nil
}

// keyShareComponentBindingsTx takes the monitor, then the service, a component write binds FOR KEY
// SHARE, each only when it is a row of the page's organization: a binding of another organization, a
// malformed id or one that does not exist locks nothing, and the writer's own lookup refuses it
// exactly as before. The page's organization is read unlocked (a page's organization never changes);
// a page that does not exist locks nothing either, and the page lock that follows answers for it.
func keyShareComponentBindingsTx(ctx context.Context, tx pgx.Tx, pageID, monitorID, serviceID string) error {
	if !pgUUIDText(pageID) || (!pgUUIDText(monitorID) && !pgUUIDText(serviceID)) {
		return nil
	}
	var orgID string
	err := tx.QueryRow(ctx, `SELECT org_id::text FROM status_pages WHERE id = $1`, pageID).Scan(&orgID)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read the status page's organization: %w", err)
	}
	for _, b := range []struct{ table, id string }{{"monitors", monitorID}, {"services", serviceID}} {
		if !pgUUIDText(b.id) {
			continue
		}
		var one int
		// lock-order: one row of t, the monitor or the service the id names (its primary key); the
		// join to projects only scopes it to the page's organization and locks nothing (FOR KEY SHARE OF t).
		err := tx.QueryRow(ctx, `SELECT 1 FROM `+b.table+` t JOIN projects p ON p.id = t.project_id
			 WHERE t.id = $1 AND p.org_id = $2 FOR KEY SHARE OF t`, b.id, orgID).Scan(&one)
		if err != nil && !noRows(err) {
			return fmt.Errorf("store: key-share the component's %s: %w", b.table, err)
		}
	}
	return nil
}

// bindingLookupError separates "this binding is not available to you" from "the database did not
// answer".
//
// The first version collapsed both into `ErrNotFound`, and the API then reported a connection
// failure to an operator as `400 binding not found` — an answer that is not merely unhelpful but
// false, and one that would have them looking for a deleted service while the database was
// unreachable. `bindingProjectTx` already marks the refusals it OWNS with
// `ErrComponentConversionTarget`; everything else is infrastructure and must keep its cause.
func bindingLookupError(kind string, err error) error {
	if errors.Is(err, ErrComponentConversionTarget) {
		// Absent and out-of-organization answer alike: the difference is a cross-tenant oracle.
		return ErrComponentBindingNotFound
	}
	return fmt.Errorf("store: resolve component %s: %w", kind, err)
}

// componentSourceOf resolves the ACTIVE source and its project from the requested bindings, WITHIN
// the page's organization. A service binding wins over a monitor one when both are given, because a
// caller asking for a service component with a leftover monitor id is describing a conversion, not
// an ambiguity.
//
// The org scope is the point and not a precaution. The resolver used to look a binding up by id
// alone, so the tenancy of a CREATE depended entirely on the caller above it: the API checked a
// monitor with `monitorInOrg` and nothing checked a service, because a service binding could not be
// created at all — the handler did not accept `service_id`, and `DisallowUnknownFields` turned the
// attempt into `invalid JSON body`. Accepting the field without this scope would have opened
// exactly the hole §15.0 records as a P0: a direct writer binding another organization's service.
//
// The lookup is the one the CONVERSION path already uses (`bindingProjectTx`), so the two ways a
// component can acquire a binding answer the tenancy question identically instead of nearly so.
// A binding outside the organization is `ErrComponentBindingNotFound` — the same answer as one
// that does not exist — because the difference between them is a cross-tenant existence oracle.
func componentSourceOf(ctx context.Context, tx pgx.Tx, c domain.Component, orgID string) (domain.ComponentSource, string, error) {
	switch {
	case c.ServiceID != "":
		proj, err := bindingProjectTx(ctx, tx, "services", c.ServiceID, orgID)
		if err != nil {
			return "", "", bindingLookupError("service", err)
		}
		return domain.ComponentSourceService, proj, nil
	case c.MonitorID != "":
		proj, err := bindingProjectTx(ctx, tx, "monitors", c.MonitorID, orgID)
		if err != nil {
			return "", "", bindingLookupError("monitor", err)
		}
		return domain.ComponentSourceMonitor, proj, nil
	default:
		return domain.ComponentSourceManual, "", nil
	}
}

// The page's structural CAS counter and each component's revision are advanced by DATABASE
// TRIGGERS (migration 00081), not here. "ANY component mutation bumps the generation" cannot be
// application discipline while FK actions are part of the contract: a project cascade deletes
// components with no application on the path, and a surviving org-level page's generation stayed
// put — so a preview for a DIFFERENT component on that page could still be confirmed after a
// neighbour had vanished ([314] P1-1).

// ListComponentsByPage lists a page's components in display order.
func (s *Store) ListComponentsByPage(ctx context.Context, pageID string) ([]domain.Component, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+componentColumns+` FROM components WHERE status_page_id = $1 ORDER BY position ASC, created_at ASC`, pageID)
	if err != nil {
		return nil, fmt.Errorf("store: list components: %w", err)
	}
	defer rows.Close()
	var out []domain.Component
	for rows.Next() {
		c, err := scanComponent(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan component: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate components: %w", err)
	}
	return out, nil
}

// GetComponent returns a component by id, or ErrNotFound.
func (s *Store) GetComponent(ctx context.Context, id string) (domain.Component, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+componentColumns+` FROM components WHERE id = $1`, id)
	c, err := scanComponent(row)
	if noRows(err) {
		return domain.Component{}, ErrNotFound
	}
	if err != nil {
		return domain.Component{}, fmt.Errorf("store: get component: %w", err)
	}
	return c, nil
}

// DeleteComponent removes a component and advances its page's structural generation, so a
// conversion preview taken while this line still existed cannot be confirmed against the page
// it no longer describes (§15.0, invariant 70).
//
// Its `statuspage.component.delete` audit row is written in its transaction, naming the actor and the
// component as it was deleted (iter-0232 round 7, step 13).
func (s *Store) DeleteComponent(ctx context.Context, id string, actor AuditActor) error {
	if err := actor.valid(); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete component: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// PAGE FIRST ([318] P0-2): the DELETE takes the component tuple, and the AFTER trigger then
	// waits for the page — component→page, which cycles against every page→component path. The
	// page is therefore locked before the component is touched at all.
	var pageID string
	err = tx.QueryRow(ctx, `SELECT status_page_id FROM components WHERE id = $1`, id).Scan(&pageID)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: locate component page: %w", err)
	}
	// The tenant before the page (lock_order.go): the page's organization and the component's
	// current project, whose deletion deletes this component before it bumps the page.
	if err := keyShareComponentTenantTx(ctx, tx, pageID, "", "", id); err != nil {
		return err
	}
	if err := keyShareActorTx(ctx, tx, actor); err != nil {
		return err
	}
	var orgID, pageSlug string
	err = tx.QueryRow(ctx, `SELECT org_id, slug FROM status_pages WHERE id = $1 FOR UPDATE`, pageID).Scan(&orgID, &pageSlug)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: lock component page: %w", err)
	}
	var gone domain.Component
	err = tx.QueryRow(ctx, `DELETE FROM components WHERE id = $1 RETURNING id, name`, id).Scan(&gone.ID, &gone.Name)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete component: %w", err)
	}
	if err := insertAuditTx(ctx, tx, orgID, actor, "statuspage.component.delete", ComponentAuditTarget(pageSlug, gone)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete component: %w", err)
	}
	return nil
}

// ListOpenIncidentsByProject lists a project's unresolved incidents, newest first.
func (s *Store) ListOpenIncidentsByProject(ctx context.Context, projectID string) ([]domain.Incident, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+incidentColumns+` FROM incidents
		 WHERE project_id = $1 AND status <> 'resolved' ORDER BY started_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list open incidents: %w", err)
	}
	defer rows.Close()
	var out []domain.Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan open incident: %w", err)
		}
		out = append(out, inc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate open incidents: %w", err)
	}
	return out, nil
}
