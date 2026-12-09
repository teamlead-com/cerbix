package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The tenant's rows first (iter-0220; D-0285 item 5 names the order for the phone paths).
//
// DeleteOrganization deletes the organization's row — FOR UPDATE, in effect — and only then cascades
// into its projects and everything under them; DeleteProject does the same from the project's row.
// A transaction that locks a row under a project (explicitly, by writing it, or through a foreign
// key's FOR KEY SHARE on a parent) and LATER asks for the organization or the project — an audit row,
// whose foreign key on organizations takes FOR KEY SHARE at the end of its INSERT; a row whose foreign
// key reaches the project — closes a cycle with a deletion that came in between: the deletion holds
// the parent and waits for the row, the writer holds the row and waits for the parent (40P01).
//
// The rule: a writer that will do either takes its organization FOR KEY SHARE, then its project FOR
// KEY SHARE, before any other row lock — after an advisory lock, which no deletion takes. A deletion
// then waits for the writer at its very first row, and a writer that comes after a deletion waits
// for it holding nothing. FOR KEY SHARE conflicts with nothing but a deletion of the row or a change
// of its key, so no other writer of the organization or the project waits for these locks.
//
// Every helper here locks nothing and returns nil for a tenant that does not exist or an id that is
// not a uuid: the writer's own reads then answer exactly as they did before the lock was added. The
// id is checked before it reaches the database, because a malformed uuid would abort the transaction
// and turn the writer's own answer into "current transaction is aborted" (25P02). The check is
// pgUUIDText, which accepts exactly what PostgreSQL's uuid input accepts: an id the writer's own
// statements would take is never skipped, and one they would refuse never reaches a lock query.
//
// A helper that locks the organization and the project does it in ONE statement, FOR KEY SHARE OF
// o, p. PostgreSQL takes a joined row's row marks in the order of the FOR … OF list, not in the
// order of FROM or of the plan (measured on PostgreSQL 16 in both storage modes; pinned by
// TestTenantKeyShareTakesTheOrganizationBeforeTheProject): the organization first, then the project.

// pgUUIDText reports whether PostgreSQL's uuid input (uuid_in → string_to_uuid) accepts s: 32 hex
// digits, upper or lower case, optionally hyphenated after any group of four of them (the standard
// 8-4-4-4-12 form among others), the whole optionally in braces — and nothing else, no whitespace,
// no prefix. It is how this file decides, without a round trip, whether an id may reach a query.
// TestPGUUIDTextAgreesWithPostgres compares it with the database's own cast both ways.
//
// IsUUIDText is the same answer for a caller outside the store: whether PostgreSQL's uuid would take s.
func IsUUIDText(s string) bool { return pgUUIDText(s) }

func pgUUIDText(s string) bool {
	i := 0
	braces := len(s) > 0 && s[0] == '{'
	if braces {
		i = 1
	}
	for b := 0; b < 16; b++ {
		if i+2 > len(s) || !isHexDigit(s[i]) || !isHexDigit(s[i+1]) {
			return false
		}
		i += 2
		if b%2 == 1 && b < 15 && i < len(s) && s[i] == '-' {
			i++
		}
	}
	if braces {
		if i >= len(s) || s[i] != '}' {
			return false
		}
		i++
	}
	return i == len(s)
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// keyShareTenantTx takes the organization of projectID, then the project, FOR KEY SHARE — one
// statement, the organization's row mark first.
func keyShareTenantTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if !pgUUIDText(projectID) {
		return nil
	}
	// lock-order: one row of each table, the organization and then the project — the order of the
	// FOR … OF list (step 2 of "Rows of monitors").
	return keyShareTenantByTx(ctx, tx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o, p`, projectID)
}

// keyShareTenantFoundTx is keyShareTenantTx for a writer whose project must exist: ErrNotFound for a
// project that does not exist, was deleted before the lock was granted, or whose id is not a uuid
// (iter-0232 round 7, step 9).
func keyShareTenantFoundTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if !pgUUIDText(projectID) {
		return ErrNotFound
	}
	var one int
	// lock-order: one row of each table, the organization and then the project (keyShareTenantTx).
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o, p`, projectID).Scan(&one)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: key-share the tenant: %w", err)
	}
	return nil
}

// keyShareMonitorInProjectTx takes one monitor of the project FOR KEY SHARE, after the tenant
// (iter-0232 round 7, step 9). ErrNotFound for a monitor that does not exist, is not of the project,
// was deleted before the lock was granted, or whose id is not a uuid.
func keyShareMonitorInProjectTx(ctx context.Context, tx pgx.Tx, projectID, monitorID string) error {
	if !pgUUIDText(monitorID) || !pgUUIDText(projectID) {
		return ErrNotFound
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 AND project_id = $2 FOR KEY SHARE`,
		monitorID, projectID).Scan(&one)
	if noRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: key-share the monitor: %w", err)
	}
	return nil
}

// keyShareProjectOfOrgTx takes one project of the organization FOR KEY SHARE, for a writer that holds
// the organization already (insertUnderOrgTx) and names the project only through a foreign key
// (iter-0232 round 7, step 9). ErrProjectNotInOrganization for a project that does not exist, is of
// another organization, was deleted before the lock was granted, or whose id is not a uuid — unless
// the organization itself is gone: then nothing is answered here, and the writer's own foreign key
// on the organization answers it, as before.
func keyShareProjectOfOrgTx(ctx context.Context, tx pgx.Tx, orgID, projectID string) error {
	if !pgUUIDText(orgID) {
		return nil // the writer's own statement answers an organization id that is not a uuid, as before
	}
	if !pgUUIDText(projectID) {
		return ErrProjectNotInOrganization
	}
	var orgThere bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1)`, orgID).Scan(&orgThere)
	if err != nil {
		return fmt.Errorf("store: read the organization: %w", err)
	}
	if !orgThere {
		return nil
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 AND org_id = $2 FOR KEY SHARE`, projectID, orgID).Scan(&one)
	if noRows(err) {
		return ErrProjectNotInOrganization
	}
	if err != nil {
		return fmt.Errorf("store: key-share the project: %w", err)
	}
	return nil
}

// keyShareTenantByTx runs one tenant lock statement (FOR KEY SHARE OF o, p) for id. No row: nothing
// to lock — an unknown row, or a tenant already gone.
func keyShareTenantByTx(ctx context.Context, tx pgx.Tx, lock, id string) error {
	var one int
	err := tx.QueryRow(ctx, lock, id).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the tenant: %w", err)
	}
	return nil
}

// keyShareOrgOfProjectTx takes only the organization of projectID FOR KEY SHARE, for a writer that
// goes on to lock the project's row FOR UPDATE itself: FOR KEY SHARE on the project first would make
// two such writers each hold it and wait for the other's FOR UPDATE.
func keyShareOrgOfProjectTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	return keyShareProjectOrgTx(ctx, tx, projectID)
}

// keyShareTenantsTx is keyShareTenantTx for a batch that spans projects: every organization of the
// projects, then every project, FOR KEY SHARE, each in id order — the order any two such batches,
// and every single-tenant writer, take them in. Unknown projects lock nothing; ids that are not
// uuids are left out.
func keyShareTenantsTx(ctx context.Context, tx pgx.Tx, projectIDs []string) error {
	ids := make([]string, 0, len(projectIDs))
	for _, id := range projectIDs {
		if pgUUIDText(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations
		 WHERE id IN (SELECT org_id FROM projects WHERE id = ANY($1::uuid[]))
		 ORDER BY id FOR KEY SHARE`, ids); err != nil {
		return fmt.Errorf("store: key-share the organizations: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM projects WHERE id = ANY($1::uuid[]) ORDER BY id FOR KEY SHARE`, ids); err != nil {
		return fmt.Errorf("store: key-share the projects: %w", err)
	}
	return nil
}

// keyShareUserTenantsTx takes, FOR KEY SHARE and in id order, every organization and then every
// project the person's memberships and phone channels belong to — for the deletion of a person, whose
// cascade deletes those memberships and whose first statement updates those channels: rows a
// deletion of the organization or the project reaches through its own cascade, in its own order.
func keyShareUserTenantsTx(ctx context.Context, tx pgx.Tx, userID string) error {
	if !pgUUIDText(userID) {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations WHERE id IN (
		     SELECT org_id FROM memberships WHERE user_id = $1
		     UNION SELECT p.org_id FROM notification_channels c JOIN projects p ON p.id = c.project_id
		      WHERE c.recipient_user_id = $1)
		 ORDER BY id FOR KEY SHARE`, userID); err != nil {
		return fmt.Errorf("store: key-share the person's organizations: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM projects WHERE id IN (
		     SELECT project_id FROM memberships WHERE user_id = $1 AND project_id IS NOT NULL
		     UNION SELECT project_id FROM notification_channels WHERE recipient_user_id = $1)
		 ORDER BY id FOR KEY SHARE`, userID); err != nil {
		return fmt.Errorf("store: key-share the person's projects: %w", err)
	}
	return nil
}

// keyShareOrgTx takes an organization FOR KEY SHARE, for a write whose tenant is the organization
// itself (an organization-level status page, a membership).
func keyShareOrgTx(ctx context.Context, tx pgx.Tx, orgID string) error {
	if !pgUUIDText(orgID) {
		return nil
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR KEY SHARE`, orgID).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the organization: %w", err)
	}
	return nil
}

// keyShareIncidentTenantTx is keyShareTenantTx for the project of an incident, in the same one
// statement; the incident's row itself is not locked (an incident's project never changes).
func keyShareIncidentTenantTx(ctx context.Context, tx pgx.Tx, incidentID string) error {
	if !pgUUIDText(incidentID) {
		return nil
	}
	// lock-order: one row of each table, the organization and then the project — the order of the
	// FOR … OF list (step 2 of "Rows of monitors").
	return keyShareTenantByTx(ctx, tx, `SELECT 1 FROM incidents i
		 JOIN projects p ON p.id = i.project_id JOIN organizations o ON o.id = p.org_id
		 WHERE i.id = $1 FOR KEY SHARE OF o, p`, incidentID)
}

// keyShareMonitorTenantTx is keyShareTenantTx for the project of a monitor, in one statement (a
// monitor's project never changes either; the monitor's row is not locked).
func keyShareMonitorTenantTx(ctx context.Context, tx pgx.Tx, monitorID string) error {
	if !pgUUIDText(monitorID) {
		return nil
	}
	// lock-order: one row of each table, the organization and then the project — the order of the
	// FOR … OF list (step 2 of "Rows of monitors").
	return keyShareTenantByTx(ctx, tx, `SELECT 1 FROM monitors m
		 JOIN projects p ON p.id = m.project_id JOIN organizations o ON o.id = p.org_id
		 WHERE m.id = $1 FOR KEY SHARE OF o, p`, monitorID)
}

// keyShareComponentTenantTx is the tenant of a component write: the page's organization FOR KEY
// SHARE, then, FOR KEY SHARE and in id order, every project of that organization the write can reach
// — the page's own (a project's page), the project of the monitor and of the service the write binds
// (on an organization's page, projects the page itself does not name), and the CURRENT source_project
// of the component it changes (componentID; "" for a component not yet written). Deleting a project
// deletes the components sourced from it in the first wave of its cascade and only then, at the end
// of its statement, bumps their pages; deleting a monitor of it locks every page that shows the
// monitor before the cascade reaches those components. So a writer that held the page and then
// reached such a component, or key-shared such a monitor, closed a cycle with it. A page's tenant
// never changes, nor does a component's page; the reads here are unlocked.
func keyShareComponentTenantTx(ctx context.Context, tx pgx.Tx, pageID, monitorID, serviceID, componentID string) error {
	return keySharePageTenantTx(ctx, tx, pageID, monitorID, serviceID, componentID, false)
}

// keyShareStatusPageDeletionTenantTx is keyShareComponentTenantTx for the deletion of a whole page:
// the current source_project of EVERY component on it, since the page's cascade deletes them all.
func keyShareStatusPageDeletionTenantTx(ctx context.Context, tx pgx.Tx, pageID string) error {
	return keySharePageTenantTx(ctx, tx, pageID, "", "", "", true)
}

func keySharePageTenantTx(ctx context.Context, tx pgx.Tx, pageID, monitorID, serviceID, componentID string, allComponents bool) error {
	if !pgUUIDText(pageID) {
		return nil
	}
	// A malformed binding or component id reaches no query (the writer's own reads refuse it).
	for _, id := range []*string{&monitorID, &serviceID, &componentID} {
		if !pgUUIDText(*id) {
			*id = ""
		}
	}
	var orgID string
	err := tx.QueryRow(ctx, `SELECT org_id::text FROM status_pages WHERE id = $1`, pageID).Scan(&orgID)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read the status page's tenant: %w", err)
	}
	if err := keyShareOrgTx(ctx, tx, orgID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM projects
		 WHERE org_id = $6 AND id IN (
		       SELECT project_id FROM status_pages WHERE id = $1
		 UNION SELECT project_id FROM monitors WHERE id = NULLIF($2, '')::uuid
		 UNION SELECT project_id FROM services WHERE id = NULLIF($3, '')::uuid
		 UNION SELECT source_project FROM components
		        WHERE status_page_id = $1 AND ($5 OR id = NULLIF($4, '')::uuid))
		 ORDER BY id FOR KEY SHARE`, pageID, monitorID, serviceID, componentID, allComponents, orgID); err != nil {
		return fmt.Errorf("store: key-share the page's projects: %w", err)
	}
	return nil
}

// insertUnderOrgTx runs one tenant-scoped INSERT in a transaction of its own after taking its
// organization FOR KEY SHARE (orgID, or the organization of projectID when orgID is empty). A row
// that names both an organization and a project is checked by two foreign keys at the end of the one
// statement, in the order of their check triggers' NAMES — by oid, which an upgraded database does
// not keep in creation order. With the project's check first, the insert held the project while it
// waited for an organization DeleteOrganization holds while its cascade waits for that project.
// write's error is returned as it is, so every caller maps it exactly as before.
func (s *Store) insertUnderOrgTx(ctx context.Context, orgID, projectID string, write func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if orgID != "" {
		err = keyShareOrgTx(ctx, tx, orgID)
	} else {
		err = keyShareOrgOfProjectTx(ctx, tx, projectID)
	}
	if err != nil {
		return err
	}
	if err := write(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

func keyShareTenantOfTx(ctx context.Context, tx pgx.Tx, projectOf, id string) error {
	if !pgUUIDText(id) {
		return nil
	}
	var projectID string
	err := tx.QueryRow(ctx, projectOf, id).Scan(&projectID)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read the row's project: %w", err)
	}
	return keyShareTenantTx(ctx, tx, projectID)
}

// keyShareProjectOrgTx takes the organization of projectID FOR KEY SHARE — the VERY FIRST lock of
// every phone channel writer that audits (T3 review, a reproduced 40P01). The audit row's foreign key
// takes that same lock; met only there, it waits for a DeleteOrganization that holds the organization
// FOR UPDATE while its cascade waits for the project or the channel this writer holds. Taken first,
// the deletion waits for the writer instead (T2's lockProjectForTelephonyTx does the same). An unknown
// or malformed project locks nothing: the writer's own reads then refuse it. A malformed one never
// reaches the database — its 22P02 would abort the writer's transaction, and the writer's own refusal
// (ErrNotFound) would come back as 25P02.
func keyShareProjectOrgTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if !pgUUIDText(projectID) {
		return nil
	}
	var one int
	// lock-order: one row, the organization of one project.
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o`, projectID).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the project's organization: %w", err)
	}
	return nil
}

// keyShareProjectTx takes a project's row FOR KEY SHARE: what keeps DeleteProject — and so the cascade
// into the project's channels — waiting for this transaction. An unknown project locks nothing; a
// malformed id is ErrNotFound, decided before the query (its 22P02 would abort the transaction).
func keyShareProjectTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if !pgUUIDText(projectID) {
		return ErrNotFound
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the project: %w", err)
	}
	return nil
}

// Rows of monitors: ONE order for every path that locks more than one (iter-0232 round 5, item 7).
//
// A transaction of a project takes its locks in these steps, each only when it needs it, and never a
// lock of an earlier step after one of a later step:
//
//  1. The advisory locks: a file provider's quota lock (the file apply only), then the project's
//     service membership (lockServiceMembership), then the service graph (lockServiceGraph), then the
//     monitor dependency graph (lockDependencyGraphTx).
//  2. The tenant: the organization, then the project, FOR KEY SHARE (above).
//  3. Rows of project_secrets in id order: FOR KEY SHARE for a secret a monitor references, FOR
//     UPDATE for the one secret a rotation or a rename changes.
//  4. Rows of monitors, in ONE pass in ascending id order: EVERY monitor row the transaction will
//     lock, each in the strongest mode it needs on that row — FOR UPDATE for a row it writes or
//     deletes, FOR KEY SHARE for a row it only names (a dependency parent, a composite's child, a
//     member a declaration keeps or names) — and no monitor row after the pass, nor a held one again
//     in a stronger mode. A row the transaction inserts itself is invisible to every other one and is
//     outside the rule. lockMonitorRowsTx takes such a pass; a pass of one mode may be one statement
//     ORDER BY id. A path with one monitor row (a check result, a retire, a successor) takes it here.
//  5. Everything below the monitors: their dependency edges, channel links, secret references,
//     provenance and schedules; then rows of services in ONE pass in id order ("Rows of services"
//     below) and what hangs off them (revisions, epochs, the metric counters), and the sla_targets of
//     the services and the monitors in id order; then pages; then incidents, in id order ("Rows of
//     incidents" below); the audit row last, whose organization step 2 holds. An escalation policy or
//     an on-call rotation comes after every monitors and services row ("Rows of escalation policies
//     and on-call rotations" below).
//
// Two passes in ascending id order cannot wait for each other in a circle: the one waiting for the
// higher row holds only lower ones. And no lock of steps 1–3 is asked for while a monitor row is held,
// nor a monitor row while a lock of step 5 is held.
//
// The paths that lock more than one monitor row, and what they lock in step 4:
//   - a monitor's create (createMonitor) and a multi-region set's (CreateMonitorSetByPrincipal): the
//     dependency parents of every monitor created, FOR KEY SHARE, in one pass before the first insert —
//     lockMonitorCreatesTx takes steps 1–4 once for all of them (the new rows are their own);
//   - a monitor's edit with depends_on (updateMonitor): the monitor FOR UPDATE and its new parents;
//   - a monitor's deletion (deleteMonitor): the monitor FOR UPDATE and the remaining members of every
//     service that declares it, read before the pass under the membership lock, which keeps every
//     declaration writer out;
//   - a secret's rotation and rename (fenceSecretMonitors, repointSecretRefs): every monitor that
//     references it, FOR UPDATE, after the secret's row;
//   - a composite's conversion into a service (ConvertCompositeToService): the composite FOR UPDATE and
//     its children, read before the pass and checked again under it;
//   - a service declaration (putServiceDeclarationTx, PutServiceDeclaration): its monitors;
//   - a service's deletion (DeleteService): the composites it supersedes, FOR NO KEY UPDATE;
//   - a file provider's apply (applyBundleTx): every monitor it writes FOR UPDATE, and every existing
//     monitor it names — a dependency's child or parent, a service's member — FOR KEY SHARE;
//   - the renotify pass (EnqueueRenotifyReminders, iter-0232 round 6): every due monitor of the
//     database, of every project, read unlocked, then the tenants of all of them (step 2,
//     keyShareTenantsTx), then the monitors FOR UPDATE in one statement ORDER BY id. It writes only
//     the monitors it holds and outbox rows. In the heap's order it closed a cycle with the secret's
//     rotation, its rename and the conversion; without the tenants, with a deletion of a project or an
//     organization, whose cascade takes the project's monitors in the heap's or the slug's order.
//
// Before this order was one, the edit took its monitor before its parents, the conversion its
// composite before the children, the deletion its monitor before the services' members, and the file
// apply each monitor as its entry came, with services and counters in between. Against a rotation or a
// rename, which takes the same rows in id order, or against each other, each closed a cycle: 40P01,
// which the API answered 500. TestMonitorRowWritersDoNotDeadlockWithEachOther forces every ordered pair
// of the ten paths and prints the grid of both answers of each.
//
// Rows of incidents: ONE order for every path that locks more than one (iter-0232 round 6, P2-2).
//
// An incident's row comes after its monitor's (step 4) and after its service's and the service's
// sla_targets (step 5): a check result locks its monitor and then opens or resolves the monitor's
// incident; a service's alert writers (the live evaluation, UpdateServiceAlertPolicy, DeleteService)
// lock the service FOR UPDATE and then its incident. A path that locks several incidents takes them
// in ONE pass in ascending id order, after every service row it will lock:
//   - CorrelateIncident: the services its links name FOR KEY SHARE in id order (each link's foreign
//     key takes that lock at its insert), then the anchor and its witnesses FOR UPDATE, one statement
//     ORDER BY id;
//   - AdvanceEscalations: the candidates of both its queries, the monitors' and the services',
//     read unlocked, their tenants FOR KEY SHARE (step 2), then the candidates FOR UPDATE in one
//     statement ORDER BY id (lockEscalatingIncidentsTx), then read again under the locks;
//   - the live evaluation (evaluateServiceAlertsOn): its slice's services FOR UPDATE in id order, then
//     the slice in ascending order of each service's open auto-incident, the one row its raise or its
//     close locks.
// Before, the escalation pass locked the monitors' incidents in one statement and the services' in a
// second, each in the plan's order; the evaluation locked them in the order of its slice; and the
// correlation locked its incidents before the services its links name, which the evaluation holds
// FOR UPDATE before their incidents. Each pair closed a cycle (40P01).
// TestIncidentRowWritersDoNotDeadlockWithEachOther forces every ordered pair of the three.
//
// Rows of sla_targets: in id order (iter-0232 round 6). A target comes after the monitor or the service
// it belongs to, and before any incident. The monitors' burn evaluation (EvaluateBurnAlerts) reads
// every burn-enabled monitor target unlocked, takes their tenants FOR KEY SHARE (step 2), then locks
// the targets in one statement ORDER BY id; the services' burn evaluation locks its slice's tenants,
// its services and then their targets, each in one statement ORDER BY id (lockAlertConfigRowsTx), as
// SetServiceBurnAlerting takes its service and then its one target. A monitor's deletion locks the
// monitor's targets FOR UPDATE ORDER BY id before its DELETE, whose cascade would take them in the
// order of its own scan (by window, or by the heap). A deletion of a service, a project or an
// organization holds the service's or the tenant's row before its cascade reaches a target, and every
// path that locks several targets takes that row first. Before follow-up 1 of round 6 the burn
// evaluation took no tenant and a monitor's deletion left its targets to the cascade: each closed a
// cycle with the other (40P01). The two burn evaluations take disjoint rows: a target belongs to a
// monitor or to a service. TestBurnEvaluationLocksItsTargetsInIdOrder holds the order;
// TestSLATargetWritersDoNotDeadlockWithEachOther forces every ordered pair of the burn evaluations and
// the deletions of a monitor, a service, a project and an organization;
// TestLeaderPassesAndTenantDeletionsDoNotDeadlock forces the renotify and the escalation passes against
// a deletion of a project and of an organization.
//
// Rows of services: ONE order for every path that locks more than one (iter-0232 round 7, P1-2).
//
// A services row is locked explicitly (SELECT … FOR UPDATE / NO KEY UPDATE / KEY SHARE), by writing or
// deleting it, and — the lock no FOR clause shows — by the foreign key of every row that names a
// service: an INSERT of an edge, an epoch, an ingest mark, a suppression, a link… takes the service
// FOR KEY SHARE when its statement ends, in the order the rows are written. The services come in step
// 5 of "Rows of monitors": after the tenant and the monitors, before their revisions, epochs, marks
// and latches, the epoch counter (service_metric_events, one row every epoch writer bumps), the
// sla_targets, the pages and the incidents. A path that locks several takes EVERY services row it
// will lock in ONE pass in ascending id order (lockServiceRowsTx), each in the strongest mode it
// needs — FOR UPDATE for a row it writes or deletes, FOR NO KEY UPDATE for a service whose evaluation
// epoch it opens (two such writers number their epochs from the same last one, so they must wait for
// each other; an ingest mark's FOR KEY SHARE waits for neither), FOR KEY SHARE for a row it only
// names — and no services row after the pass, nor a held one again in a stronger mode. A row the
// transaction inserts itself is outside the rule. A service the pass does not find — deleted
// meanwhile — is left out, so no foreign key meets a deleted row (23503).
//
// The paths that lock more than one services row:
//   - ReplaceServiceDependencies: the service FOR UPDATE and its new parents FOR KEY SHARE, in one pass
//     after the graph lock and the tenant; CreateServiceWithDependencies: the parents FOR KEY SHARE,
//     after its own new row (applyServiceDependenciesTx writes the edges under either pass);
//   - the file apply (lockBundleServicesTx, after its monitors' pass): FOR UPDATE every existing
//     service the bundle declares, FOR NO KEY UPDATE every service whose SLI names a monitor it
//     writes;
//   - the epoch fan-out of a monitor write (bumpEpochsForMonitorsTx — an edit, a retire, a
//     reactivation, a grace-disable, and a secret's rotation for all its monitors at once): FOR NO
//     KEY UPDATE every service whose SLI names one of the monitors;
//   - a monitor's deletion: FOR UPDATE every service the retirement rewrites, after the monitors;
//   - the ingest marks of a result (noteHeartbeatForServices) and of an agent's batch
//     (noteHeartbeatsForServices, over every project at once): FOR KEY SHARE, after the monitor;
//   - RecordSuppression: the monitor, then the owners FOR KEY SHARE; an owner gone is left out;
//   - the live and the burn evaluation (lockAlertConfigRowsTx) and CorrelateIncident: their services
//     in one statement ORDER BY id, as before;
//   - a maintenance mutation: one repair range per affected service, in ascending id order;
//   - the deletion of an escalation policy and of an on-call rotation (DeleteEscalationPolicy,
//     DeleteOnCallSchedule), whose foreign keys' SET NULL writes every monitor (the policy's) and every
//     service that names it: after the tenant, those monitors and then those services FOR NO KEY
//     UPDATE, the cascade's mode, each in one statement ORDER BY id, and only then the policy's or the
//     rotation's own row (round 8; "Rows of escalation policies and on-call rotations" below);
//   - the deletion of a project (after its project and the pages of its components, as before) and of
//     an organization (after the organization and then its projects, FOR UPDATE): every monitor and
//     then every service of them, FOR UPDATE, each in one statement ORDER BY id, before the cascade,
//     which takes them in the order of its own scans.
// Every other path locks one services row. Before this order was one, the replacement took its
// service and then the parents at each edge's insert in the request's order; the create its parents
// in the request's order; the file apply its declared services in the order of their slugs and the
// epochs' services monitor by monitor; the rotation each monitor's services in turn; the edit and
// the deletion of a monitor each service in turn with the epoch counter in between; the suppression
// its owners in the order of their slugs; and the deletions of a project and an organization in the
// cascade's order, as did the deletions of a policy and of a rotation. Against the evaluation, which
// takes the same services in id order, and against each other, each closed a cycle (40P01, answered
// 500). TestServiceRowWritersDoNotDeadlockWithEachOther forces every ordered pair of the eighteen
// paths (round 8 added a push result and the attachment of a policy to a monitor) and prints the grid
// of both answers of each;
// TestFileApplyLocksItsServicesInIdOrder holds the file apply's own order. A foreign key's lock is
// one no FOR clause shows: TestEveryMultiRowLockIsOrderedOrExplained asks every write of a column
// whose foreign key references services (serviceForeignKeys, which
// TestTheGuardsServiceForeignKeysAreTheSchemas checks against the schema) for its "// lock-order:"
// reason — one row, which, or the pass that holds the rows.
//
// Rows of escalation policies and on-call rotations: after every monitors and services row (iter-0232
// round 8, step 3, P2-3).
//
// A policy is named by monitors (monitors.escalation_policy_id) and by services, a rotation by
// services (services.oncall_schedule_id) and by its overrides; each foreign key is ON DELETE SET NULL
// (the overrides' CASCADE). Two kinds of lock meet on such a row:
//   - FOR UPDATE, by its deletion (DeleteEscalationPolicy, DeleteOnCallSchedule) and by a deletion of
//     its project or organization, whose cascade deletes it. Each takes every monitors and services
//     row its SET NULL or its cascade writes first — the policy's or the rotation's deletion those
//     that name it, FOR NO KEY UPDATE, the cascade's mode, monitors and then services, each in one
//     statement ORDER BY id; the tenant's deletion all of the tenant's, FOR UPDATE — and only then the
//     policy or the rotation.
//   - FOR KEY SHARE, by the foreign key of a monitors or services row a writer writes: at the end of an
//     INSERT that names one, of an UPDATE that changes the reference, and of ANY write of a row the
//     same transaction has written before — PostgreSQL checks every key of a row version its own
//     transaction created again, whatever the second write sets (a push or a scheduled result writes
//     its monitor twice, the file apply a service's row and then its paging). The key-share comes
//     after the row, by construction; and by an owner check (assertOwnerInProjectTx, before a
//     service's insert or after the service's row, SetServiceEscalationPolicy) and an override's
//     insert (FOR KEY SHARE OF the rotation and the channel).
// FOR KEY SHARE conflicts with nothing but FOR UPDATE. So the rule a writer keeps is one: after it
// holds a policy or a rotation, it locks no monitors or services row FOR UPDATE or FOR NO KEY UPDATE —
// its passes of "Rows of monitors" and "Rows of services" come before the first write that can
// key-share one. A deletion that waits for a writer's row then holds nothing the writer asks for, and
// a writer that waits for a deletion's policy holds no row the deletion still needs. The paths that
// write such a row, and how each keeps the rule:
//   - a push or a scheduled result (recordPushResultOnce, the scheduled one): the monitor FOR UPDATE,
//     the services' ingest marks FOR KEY SHARE, two writes of the monitor;
//   - an agent's batch: its monitors FOR KEY SHARE, no write of them;
//   - a monitor's create and a multi-region set's: their parents' pass, then the inserts that name a
//     policy; after them no lock but on their own rows and key-shares of rows they hold;
//   - a monitor's edit (updateMonitorTxRow, the file apply's update too): the monitor FOR UPDATE, then
//     the services its epochs lock (lockEpochServicesTx, the fan-out's own pass taken early), then the
//     write that sets the policy, then the epochs, whose pass takes nothing new;
//   - a secret's rotation and rename, a retire, a reactivation, a grace-disable, a composite's
//     conversion, a monitor's deletion, the renotify pass: every monitors and services lock first;
//     their writes of a monitor change no policy, and a second write of one comes after the passes;
//   - a service's create (CreateService, CreateServiceWithDependencies, a conversion's service): the
//     owner check FOR KEY SHARE, the insert, then the parents FOR KEY SHARE only;
//   - SetServiceEscalationPolicy: the service FOR UPDATE, then the owner check, then the write;
//   - the file apply (ApplyFileManagedBundle): both passes, then the inserts and updates of monitors
//     and services that name a policy or a rotation, a service's paging the second write of its row;
//   - a service's declaration, a dependency replacement, an alert policy's write, the evaluation, the
//     burn evaluation, a deletion of a service: every services lock in the pass, the writes after;
//   - an override's insert (AddOnCallOverride): the rotation and the channel, then the insert; no
//     monitors or services row;
//   - UpdateEscalationPolicy, UpdateOnCallSchedule: the row itself (FOR NO KEY UPDATE, which a
//     key-share does not wait for), nothing else.
// Before, the policy's and the rotation's deletions took their own row first and the rows that name
// it after. A push result's second write of its monitor, waiting for the policy the deletion held,
// held the monitor the deletion waited for; a file apply's second write of a service it held, the same
// with the service's policy or rotation (40P01). TestServiceRowWritersDoNotDeadlockWithEachOther and
// TestMonitorRowWritersDoNotDeadlockWithEachOther force those pairs and every other one of the two
// deletions. A row that comes to name a policy between a deletion's passes and its lock of the policy
// (its writer committed in between) is taken under the policy's lock NOWAIT; a held one rolls the
// attempt back and runs it again (TestARoutingDeletionTakesARowNamingItMeanwhileWithoutWaiting). A
// foreign key's lock is one no FOR clause shows: TestEveryMultiRowLockIsOrderedOrExplained asks every
// write of a column whose foreign key references a policy or a rotation (routingForeignKeys, which
// TestTheGuardsRoutingForeignKeysAreTheSchemas checks against the schema) for its "// lock-order:"
// reason. A second write's check shows in no statement; the rule above makes it harmless.
//
// Every locking statement (iter-0232 round 6, item 7). A statement of internal/store that locks rows —
// FOR UPDATE, FOR NO KEY UPDATE, FOR SHARE, FOR KEY SHARE — locks one row, or takes its rows in the
// order this file declares for their table, or carries the reason it needs none.
// TestEveryMultiRowLockIsOrderedOrExplained reads the source and holds it:
//   - one row: the WHERE of the statement's own SELECT pins every column of one of the table's unique
//     keys with `=` to one value (no IN, no ANY, no OR at its top level), or the SELECT ends LIMIT 1;
//   - several rows of one table: ORDER BY the table's key below, ascending, in the SELECT that locks;
//   - SKIP LOCKED or NOWAIT: the statement never waits for a row, so its order closes no cycle;
//   - anything else — rows of two tables, one row the WHERE does not pin by a key — a comment
//     "// lock-order: <reason>" directly above the Go statement that sends it, or inside it.
//
// The order of a table's rows (the key each multi-row lock orders by):
//
//	incidents: id
//	monitor_schedule: monitor_id
//	monitors: id
//	notification_channels: id
//	organizations: id
//	phone_deliveries: id
//	phone_quota_usage: scope_id
//	project_secrets: id
//	projects: id
//	region_worker_alerts: region
//	service_changes: id
//	services: id
//	sla_targets: id
//	status_pages: id
//	user_phones: user_id
//	users: id
//
// phone_quota_usage's key is (scope_kind, scope_id, month, kind); each statement that locks several of
// its rows pins scope_kind, month and kind, so scope_id orders them.

// lockMonitorRowsTx is one pass of step 4 above, for the project projectID: every id of write FOR
// UPDATE and every other id of share FOR KEY SHARE, all of them in ascending id order. An id that is
// not a uuid or no monitor of the project — one deleted meanwhile included — is skipped: the caller's
// own reads answer for it exactly as before. It returns the ids it locked, as the database spells them.
func lockMonitorRowsTx(ctx context.Context, tx pgx.Tx, projectID string, write, share []string) (map[string]bool, error) {
	locked := map[string]bool{}
	if !pgUUIDText(projectID) {
		return locked, nil
	}
	valid := func(ids []string) []string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if pgUUIDText(id) {
				out = append(out, id)
			}
		}
		return out
	}
	write, share = valid(write), valid(share)
	if len(write)+len(share) == 0 {
		return locked, nil
	}
	// The rows and their modes in id order, read unlocked; then each run of one mode in one statement.
	rows, err := tx.Query(ctx, `SELECT id::text, id = ANY($2::text[]::uuid[]) FROM monitors
		 WHERE project_id = $1 AND (id = ANY($2::text[]::uuid[]) OR id = ANY($3::text[]::uuid[]))
		 ORDER BY id`, projectID, write, share)
	if err != nil {
		return nil, fmt.Errorf("store: order the monitor rows: %w", err)
	}
	type run struct {
		update bool
		ids    []string
	}
	var runs []run
	for rows.Next() {
		var id string
		var update bool
		if err := rows.Scan(&id, &update); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: order the monitor rows: %w", err)
		}
		if len(runs) == 0 || runs[len(runs)-1].update != update {
			runs = append(runs, run{update: update})
		}
		runs[len(runs)-1].ids = append(runs[len(runs)-1].ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: order the monitor rows: %w", err)
	}
	for _, r := range runs {
		mode := "FOR KEY SHARE"
		if r.update {
			mode = "FOR UPDATE"
		}
		got, err := tx.Query(ctx, `SELECT id::text FROM monitors WHERE project_id = $1 AND id = ANY($2::text[]::uuid[])
			 ORDER BY id `+mode, projectID, r.ids)
		if err != nil {
			return nil, fmt.Errorf("store: lock the monitor rows: %w", err)
		}
		for got.Next() {
			var id string
			if err := got.Scan(&id); err != nil {
				got.Close()
				return nil, fmt.Errorf("store: lock the monitor rows: %w", err)
			}
			locked[id] = true
		}
		got.Close()
		if err := got.Err(); err != nil {
			return nil, fmt.Errorf("store: lock the monitor rows: %w", err)
		}
	}
	return locked, nil
}

// Rows of users: ONE pass in ascending id order for a path that locks more than one (iter-0232 round
// 8, step 2).
//
// An audited act takes its actor's row FOR KEY SHARE (keyShareActorTx), so a deletion of the actor
// waits for the act. A deletion of a person (DeleteUser) is such an act, and it also takes the person's
// row FOR UPDATE: two rows of users in modes that conflict. It takes both in ONE pass in id order
// (lockUserRowsTx), after the person's tenants and the first pass over the person's channels, before
// the second pass, the person's deletion and its audit row. Before, it took its actor's row first,
// then the channels, then the person: two administrators deleting each other each held their own row
// and asked for the other's (40P01; the victim's retry then found its actor gone). Now the two meet at
// the lower id; the second finds its actor gone and its audit row is refused (ActingUserGone, the
// API's 401), so its act rolls back. TestTwoAdministratorsDeletingEachOtherDoNotDeadlock forces it.
// Every other path locks one users row, or two in modes that do not conflict with each other
// (SetGlobalAdminByPrincipal: its actor FOR KEY SHARE and the person it changes FOR NO KEY UPDATE).

// lockUserRowsTx is one pass of "Rows of users": every id of write FOR UPDATE and every other id of
// share FOR KEY SHARE, all of them in ascending id order. An id that is not a uuid or no user — one
// deleted meanwhile included — is skipped: the caller's own reads answer for it. It returns the ids it
// locked, as the database spells them.
func lockUserRowsTx(ctx context.Context, tx pgx.Tx, write, share []string) (map[string]bool, error) {
	locked := map[string]bool{}
	valid := func(ids []string) []string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if pgUUIDText(id) {
				out = append(out, id)
			}
		}
		return out
	}
	write, share = valid(write), valid(share)
	if len(write)+len(share) == 0 {
		return locked, nil
	}
	// The rows and their modes in id order, read unlocked; then each run of one mode in one statement.
	rows, err := tx.Query(ctx, `SELECT id::text, id = ANY($1::text[]::uuid[]) FROM users
		 WHERE id = ANY($1::text[]::uuid[]) OR id = ANY($2::text[]::uuid[])
		 ORDER BY id`, write, share)
	if err != nil {
		return nil, fmt.Errorf("store: order the user rows: %w", err)
	}
	type run struct {
		update bool
		ids    []string
	}
	var runs []run
	for rows.Next() {
		var id string
		var update bool
		if err := rows.Scan(&id, &update); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: order the user rows: %w", err)
		}
		if len(runs) == 0 || runs[len(runs)-1].update != update {
			runs = append(runs, run{update: update})
		}
		runs[len(runs)-1].ids = append(runs[len(runs)-1].ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: order the user rows: %w", err)
	}
	for _, r := range runs {
		mode := "FOR KEY SHARE"
		if r.update {
			mode = "FOR UPDATE"
		}
		got, err := tx.Query(ctx, `SELECT id::text FROM users WHERE id = ANY($1::text[]::uuid[]) ORDER BY id `+mode, r.ids)
		if err != nil {
			return nil, fmt.Errorf("store: lock the user rows: %w", err)
		}
		for got.Next() {
			var id string
			if err := got.Scan(&id); err != nil {
				got.Close()
				return nil, fmt.Errorf("store: lock the user rows: %w", err)
			}
			locked[id] = true
		}
		got.Close()
		if err := got.Err(); err != nil {
			return nil, fmt.Errorf("store: lock the user rows: %w", err)
		}
	}
	return locked, nil
}

// serviceLockMode is the mode a pass of "Rows of services" takes a row in, weakest first.
type serviceLockMode int

const (
	// serviceKeyShare is FOR KEY SHARE: a service the transaction names — an edge's parent, a
	// link's, an ingest mark's or a suppression's service — and must not vanish under it.
	serviceKeyShare serviceLockMode = iota
	// serviceNoKeyUpdate is FOR NO KEY UPDATE: a service whose evaluation epoch the transaction opens
	// for a monitor it changed. Two epoch writers of one service wait for each other here, as they
	// must — each numbers its epoch from the service's last one — while an ingest mark (FOR KEY
	// SHARE) does not wait for either.
	serviceNoKeyUpdate
	// serviceUpdate is FOR UPDATE: a service the transaction writes or deletes.
	serviceUpdate
)

// serviceLocks is what one pass of "Rows of services" takes: each id in the strongest mode asked
// for it.
type serviceLocks map[string]serviceLockMode

func (l serviceLocks) add(mode serviceLockMode, ids ...string) {
	for _, id := range ids {
		if cur, ok := l[id]; !ok || mode > cur {
			l[id] = mode
		}
	}
}

// lockServiceRowsTx is one pass of "Rows of services" for the project projectID: every id of locks in
// its mode, all of them in ascending id order. An id that is not a uuid or no service of the project —
// one deleted meanwhile included — is skipped: the caller's own reads answer for it, or the caller
// leaves it out. projectID "" is every project, for a batch that spans projects (the agents' results).
// It returns the ids it locked, as the database spells them.
func lockServiceRowsTx(ctx context.Context, tx pgx.Tx, projectID string, locks serviceLocks) (map[string]bool, error) {
	locked := map[string]bool{}
	if projectID != "" && !pgUUIDText(projectID) {
		return locked, nil
	}
	ids := make([]string, 0, len(locks))
	modes := make([]int32, 0, len(locks))
	for id, mode := range locks {
		if pgUUIDText(id) {
			ids = append(ids, id)
			modes = append(modes, int32(mode))
		}
	}
	if len(ids) == 0 {
		return locked, nil
	}
	// The rows and their modes in id order, read unlocked; then each run of one mode in one statement.
	rows, err := tx.Query(ctx, `SELECT s.id::text, max(w.mode) FROM services s
		 JOIN unnest($2::text[]::uuid[], $3::int[]) AS w(id, mode) ON w.id = s.id
		 WHERE ($1 = '' OR s.project_id = NULLIF($1, '')::uuid)
		 GROUP BY s.id ORDER BY s.id`, projectID, ids, modes)
	if err != nil {
		return nil, fmt.Errorf("store: order the service rows: %w", err)
	}
	type run struct {
		mode serviceLockMode
		ids  []string
	}
	var runs []run
	for rows.Next() {
		var id string
		var mode int32
		if err := rows.Scan(&id, &mode); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: order the service rows: %w", err)
		}
		if len(runs) == 0 || runs[len(runs)-1].mode != serviceLockMode(mode) {
			runs = append(runs, run{mode: serviceLockMode(mode)})
		}
		runs[len(runs)-1].ids = append(runs[len(runs)-1].ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: order the service rows: %w", err)
	}
	for _, r := range runs {
		mode := "FOR KEY SHARE"
		switch r.mode {
		case serviceNoKeyUpdate:
			mode = "FOR NO KEY UPDATE"
		case serviceUpdate:
			mode = "FOR UPDATE"
		}
		got, err := tx.Query(ctx, `SELECT id::text FROM services
			 WHERE ($1 = '' OR project_id = NULLIF($1, '')::uuid) AND id = ANY($2::text[]::uuid[])
			 ORDER BY id `+mode, projectID, r.ids)
		if err != nil {
			return nil, fmt.Errorf("store: lock the service rows: %w", err)
		}
		for got.Next() {
			var id string
			if err := got.Scan(&id); err != nil {
				got.Close()
				return nil, fmt.Errorf("store: lock the service rows: %w", err)
			}
			locked[id] = true
		}
		got.Close()
		if err := got.Err(); err != nil {
			return nil, fmt.Errorf("store: lock the service rows: %w", err)
		}
	}
	return locked, nil
}

// Bindings of a component and a successor (iter-0232 round 6, item 9).
//
// A component's create binds a monitor, a service or both; a composite's successor names a service.
// Both used to check the binding with an unlocked read and meet it again only at the write's foreign
// key, which takes it FOR KEY SHARE at the end of the statement:
//
//   - a monitor's deletion holds the monitor FOR UPDATE (step 4) and then, in its BEFORE DELETE
//     trigger, every status page that shows it; a service's deletion holds the service FOR UPDATE and
//     then every page that keeps a dormant binding to it. A create that held its page and then met
//     the binding at its foreign key closed a cycle with either (40P01);
//   - a deletion that committed between the check and the write left the foreign key nothing to find
//     (23503). Both were answered 500.
//
// The rule: CreateComponent takes, after its tenant (step 2) and before its page, the monitor it
// binds (step 4) and then the service (step 5), FOR KEY SHARE, each a single row by its primary key
// within the page's organization (keyShareComponentBindingsTx); SetMonitorSuccessor takes its
// monitor FOR UPDATE (step 4, lockMonitorRowsTx) and then the service FOR KEY SHARE (step 5), before
// either is checked. A deletion then waits for the writer, or the writer for the deletion, and a
// writer that comes after a deletion finds no binding and answers the refusal it gives a binding
// that does not exist: ErrComponentBindingNotFound ("binding not found", 400), ErrSuccessorNotAService
// (400). Each is a retrying door (deadlock_retry.go), as ConfirmComponentConversion is.
// TestCreateComponentRacingTheBindingsDeletionIsNeverAServerError and
// TestSetMonitorSuccessorRacingTheServicesDeletionIsNeverAServerError force each interleaving.
