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
	return keyShareTenantByTx(ctx, tx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o, p`, projectID)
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
