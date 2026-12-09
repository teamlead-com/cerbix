package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0230 round 2 P3-2: a composite's children are read from its stored configuration, not from
// the request. A stored element that is not a UUID is a corrupted record — a server error the API
// answers 500 — and must not reach the query as one: PostgreSQL would refuse it with 22P02, which the
// API's request-value net answers 400 ("a value of your request"), and its message quotes the value,
// which the error log would then carry.
func TestConvertCompositeWithAMalformedStoredChildIsAServerError(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	f := seedProjection(t, st, ctx)
	a := newChild(t, st, ctx, f.projectID, "edge-a", domain.DefaultRegion)
	b := newChild(t, st, ctx, f.projectID, "edge-b", domain.DefaultRegion)
	comp := newComposite(t, st, ctx, f.projectID, "Edge", "all", "", []string{a.ID, b.ID})

	const corrupt = "stored-child-corrupt-7c1"
	if _, err := st.pool.Exec(ctx,
		`UPDATE monitors SET config = jsonb_set(config, '{children}', to_jsonb($2::text)) WHERE id = $1`,
		comp.ID, a.ID+","+corrupt); err != nil {
		t.Fatalf("corrupt the stored children: %v", err)
	}

	_, err := st.ConvertCompositeToService(ctx, f.projectID, comp.ID, []string{a.ID}, convActor)
	if err == nil {
		t.Fatal("a composite whose stored children hold a malformed id was converted")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		t.Fatalf("the error wraps the database's %s (%v): the API would answer it as a refused request value", pgErr.Code, err)
	}
	if strings.Contains(err.Error(), corrupt) {
		t.Fatalf("the error carries the stored value: %v", err)
	}
	for _, refusal := range []error{ErrNotFound, ErrCompositeNotComposite, ErrCompositeChildMissing,
		ErrCompositeSLIRequired, ErrCompositeSLINotAChild, ErrCompositeQuorumNotTranslatable, ErrCompositeQuorumOutOfRange,
		ErrServiceSlugTaken, ErrConflict, ErrManagedByFile, ErrServiceManagedByFile} {
		if errors.Is(err, refusal) {
			t.Fatalf("the error is the refusal %q (answered 4xx), want a server error: %v", refusal, err)
		}
	}
	var services int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM services WHERE project_id = $1 AND slug <> 'checkout'`,
		f.projectID).Scan(&services); err != nil {
		t.Fatalf("count services: %v", err)
	}
	if services != 0 {
		t.Fatalf("the refused conversion left %d service(s) behind", services)
	}
}
