package testdb

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// AutoIncidentDoor is the product's one door for a monitor's automatic incident; *store.Store has it.
type AutoIncidentDoor interface {
	OpenAutoIncidentOfTransition(ctx context.Context, inc domain.Incident, openingBody, author string,
		seq int64) (domain.Incident, error)
}

// Querier is what OpenAutoIncident needs of a database handle; *pgxpool.Pool, *pgx.Conn and pgx.Tx
// have it.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// OpenAutoIncident opens inc — a monitor's automatic incident — for a test of a package other than
// internal/store, through the product's door (iter-0232 round 4 item 6: the system door that did the
// work of no transition is gone; internal/store's own tests have Store.OpenAutoIncidentForTest).
//
// The door opens an automatic incident only for the monitor's latest transition while that
// transition owes it, so the monitor's current state_sequence is first made to owe one — as a flip
// into down of a monitor with auto_incident records it — and the door then opens the incident for it
// and settles the debt in the same transaction. The sequence itself is left as it is (raised to 1 only
// for a monitor that never flipped: the door names a transition), so the outbox events and the phone
// rows of the monitor's current outage keep the number they carry. The door's own answers come back
// unchanged: ErrAlreadyOpen when an open automatic incident of an earlier outage goes on covering
// this one, store.ErrTransitionNotOwed when an automatic incident of this outage exists already.
func OpenAutoIncident(ctx context.Context, db Querier, door AutoIncidentDoor, inc domain.Incident,
	openingBody, author string) (domain.Incident, error) {
	if inc.MonitorID == "" {
		return domain.Incident{}, errors.New("testdb: an automatic incident names its monitor")
	}
	var seq int64
	if err := db.QueryRow(ctx, `UPDATE monitors SET state_sequence = GREATEST(state_sequence, 1),
		       incident_due_seq = GREATEST(state_sequence, 1), incident_due_at = statement_timestamp()
		 WHERE id = $1 RETURNING state_sequence`, inc.MonitorID).Scan(&seq); err != nil {
		return domain.Incident{}, fmt.Errorf("testdb: stage the monitor's transition: %w", err)
	}
	return door.OpenAutoIncidentOfTransition(ctx, inc, openingBody, author, seq)
}
