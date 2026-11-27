package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// indexEntryRoutines are the PostgreSQL 16 routines that raise SQLSTATE 54000 for an index entry
// that does not fit (FR-046 D6, docs/specs/func-field-bounds.md): `_bt_check_third_page` for an
// entry up to 8,191 bytes — a btree refuses more than a third of a page and names the index as the
// constraint — and `index_form_tuple_context` above, where no constraint is named. A later major
// version that renames either makes TestFR046IndexEntryTooLargeIsA400 fail (internal/api).
var indexEntryRoutines = map[string]bool{
	"_bt_check_third_page":     true,
	"index_form_tuple_context": true,
}

// IndexEntryTooLarge reports whether err is PostgreSQL's refusal of an index entry too large to be
// stored, and the constraint (index) it names, if any. It is recognised by the error's code AND the
// routine that raised it, never by its message, which follows the server's language. Every other
// 54000 — a row too big, an array too large — is not this, and stays the server's fault.
func IndexEntryTooLarge(err error) (constraint string, ok bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "54000" || !indexEntryRoutines[pgErr.Routine] {
		return "", false
	}
	return pgErr.ConstraintName, true
}
