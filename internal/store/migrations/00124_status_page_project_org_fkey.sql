-- Defect E (iter-0229, D-0294): a status page's project must be a project of the page's own
-- organization, in the schema and not only in CreateStatusPage (defect K, iter-0227).
--
--   status_pages_project_org_fkey  (project_id, org_id) → projects (id, org_id) ON DELETE CASCADE
--
-- `status_pages.project_id → projects (id)` (00007, ON DELETE CASCADE) proves only that the project
-- exists. The composite key below also proves whose it is. It is MATCH SIMPLE, the default: a page
-- with no project (an organization page, project_id NULL) is not checked, as before. ON DELETE is
-- CASCADE, the same as the 00007 key's: deleting a project deletes its pages, and 00007's key stays
-- as it is. Its target, UNIQUE (id, org_id) on projects, exists since 00001
-- (projects_id_org_id_key; memberships, monitors and components already reference it), so nothing is
-- added on that side.
--
-- NOT VALID, on purpose: before iter-0227 a page could be stored on another organization's project,
-- and validating here would fail the upgrade of a database holding one. Every INSERT and every
-- UPDATE that changes project_id or org_id is checked from now on; a row already stored is left as
-- it is, stays readable and editable (an UPDATE that changes neither column is not re-checked).
-- docs/runbook.md, "Status pages bound to another organization's project", finds such rows and ends
-- with the VALIDATE CONSTRAINT this migration does not run.
--
-- Nothing moves a project to another organization. A direct `UPDATE projects SET org_id` of a
-- project that a page names is now refused (23503) — as it already was for a project with a
-- membership, a monitor or a component — and status_pages_scope_trg (00081) is unaffected.
--
-- The whole file runs in goose's transaction; the guard makes a re-run a no-op.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conrelid = 'status_pages'::regclass
                      AND conname = 'status_pages_project_org_fkey') THEN
        ALTER TABLE status_pages ADD CONSTRAINT status_pages_project_org_fkey
            FOREIGN KEY (project_id, org_id) REFERENCES projects (id, org_id) ON DELETE CASCADE
            NOT VALID;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
ALTER TABLE status_pages DROP CONSTRAINT IF EXISTS status_pages_project_org_fkey;
