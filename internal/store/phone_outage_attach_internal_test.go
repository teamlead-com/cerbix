package store

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §3 D32 revision 14 (§14, second pass of the code review, P1; §11 row "Code review, second
// pass"): a monitor's DOWN row is attached at reservation only to the incident of ITS OWN outage —
// incidents.monitor_seq equal to the row's monitor_seq, or none (opened before the column existed);
// an incident the reservation found open is judged as it is once its row lock is granted; and the
// opener that finds the monitor's auto-incident already open raises its monitor_seq to the monitor's
// current state_sequence and attaches the rows of that number. Every row here is written by the REAL
// reservation. DB-gated; the rigs are phone_ackcodes_internal_test.go's (acWorld: codes on).

// downSMS is a user-bound, coded DOWN SMS of the monitor's outage seq.
func (w acWorld) downSMS(t *testing.T, monitorID, userID string, seq int64) domain.PhoneReserveInput {
	t.Helper()
	in := w.userSMS(t, monitorID, userID, pdNumber)
	in.MonitorSeq = seq
	return in
}

// incidentSeq reads incidents.monitor_seq; ok is false for NULL.
func (w acWorld) incidentSeq(t *testing.T, id string) (int64, bool) {
	t.Helper()
	var v *int64
	if err := w.st.pool.QueryRow(w.ctx, `SELECT monitor_seq FROM incidents WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		return 0, false
	}
	return *v, true
}

// The reviewer's scenario: the monitor fails again while the incident of its earlier outage is still
// open. The new outage's DOWN row is reserved unattached and with a code; a row of the incident's own
// outage still joins it.
func TestADownOfANewOutageIsNotAttachedToTheOldIncident(t *testing.T) {
	w := newAcWorld(t)
	user := w.uuid(t)
	m := w.monitor(t, "new-outage")
	w.setSeq(t, m, 2)
	old := w.openAuto(t, m)

	own := w.reserve(t, w.downSMS(t, m, user, 2))
	if own.IncidentID != old.ID {
		t.Fatalf("a DOWN of the incident's own outage joined %q; want %s", own.IncidentID, old.ID)
	}
	w.wantCode(t, "the own outage's DOWN", own)

	w.setSeq(t, m, 4)
	fresh := w.reserve(t, w.downSMS(t, m, user, 4))
	if fresh.IncidentID != "" {
		t.Fatalf("the new outage's DOWN joined the old incident %q; want none", fresh.IncidentID)
	}
	w.wantCode(t, "the new outage's DOWN", fresh)
	if got := w.row(t, fresh.ID).incidentID; got != "" {
		t.Fatalf("the new outage's row names incident %q; want none", got)
	}
}

// Scenario A of the reviewer, and the rule that an incident is judged as it is once its lock is
// granted: a resolve is committing — the incident locked and written, not committed — when the
// reservation of a DOWN looks for the monitor's open auto-incident. Whatever the incident's number,
// once the resolve commits the row is written unattached, with its code.
func TestADownWhoseIncidentIsResolvedWhileItWaitsIsUnattachedWithACode(t *testing.T) {
	cases := []struct {
		name string
		// seq is the incident's monitor_seq at the resolve; 0 for none.
		seq int64
	}{
		{"an older outage's incident", 2},
		{"an incident without monitor_seq", 0},
		{"the incident of the row's own outage", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newAcWorld(t)
			user := w.uuid(t)
			m := w.monitor(t, "resolving")
			w.setSeq(t, m, 2)
			inc := w.openAuto(t, m)
			if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET monitor_seq = NULLIF($2::bigint, 0) WHERE id = $1`,
				inc.ID, tc.seq); err != nil {
				t.Fatal(err)
			}
			w.setSeq(t, m, 4)

			resolve, err := w.st.pool.Begin(w.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer resolve.Rollback(w.ctx) //nolint:errcheck // committed below
			if _, err := resolve.Exec(w.ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, inc.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := resolve.Exec(w.ctx, `UPDATE incidents SET status = 'resolved', resolved_at = statement_timestamp()
				 WHERE id = $1`, inc.ID); err != nil {
				t.Fatal(err)
			}

			in := w.downSMS(t, m, user, 4)
			done := make(chan struct{})
			var res domain.PhoneReservation
			var rerr error
			go func() {
				defer close(done)
				res, rerr = w.st.ReservePhoneDelivery(w.ctx, in)
			}()
			w.doneOrWaitingOn(t, done, resolve)
			if err := resolve.Commit(w.ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			if rerr != nil {
				t.Fatalf("reserve: %v", rerr)
			}
			if res.IncidentID != "" {
				t.Fatalf("the DOWN joined the incident resolved while it waited (%q); want none", res.IncidentID)
			}
			w.wantCode(t, "the DOWN that met a resolve in flight", res)
			if got := w.row(t, res.ID).incidentID; got != "" {
				t.Fatalf("the row names incident %q; want none", got)
			}
		})
	}
}

// The opener that finds the monitor's auto-incident already open — a monitor that fell again while it
// stayed open — opens no second one: under the D32 lock it raises the incident's monitor_seq to the
// monitor's current state_sequence and attaches that outage's rows, so their codes close with it.
func TestAnAlreadyOpenIncidentTakesTheNewOutage(t *testing.T) {
	w := newAcWorld(t)
	user := phoneUser(t, w.st, w.ctx, "ada@example.com")
	m := w.monitor(t, "already-open")
	w.setSeq(t, m, 2)
	inc := w.openAuto(t, m)

	w.setSeq(t, m, 3)
	between := w.reserve(t, w.downSMS(t, m, user, 3))
	w.setSeq(t, m, 4)
	fresh := w.reserve(t, w.downSMS(t, m, user, 4))
	burn := w.in(t, domain.PhoneAlertMonitorBurn, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000})
	burn.MonitorID, burn.MonitorSeq = m, 4
	burnRes := w.reserve(t, burn)
	for _, r := range []domain.PhoneReservation{between, fresh} {
		if r.IncidentID != "" {
			t.Fatalf("a DOWN of a later outage joined the open incident at reservation: %+v", r)
		}
	}

	if _, err := w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); !errors.Is(err, ErrAlreadyOpen) {
		t.Fatalf("the second opening: %v; want ErrAlreadyOpen", err)
	}
	if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM incidents WHERE monitor_id = $1`, m); n != 1 {
		t.Fatalf("%d incidents of the monitor; want the one", n)
	}
	if seq, ok := w.incidentSeq(t, inc.ID); !ok || seq != 4 {
		t.Fatalf("the open incident's monitor_seq = %d (set %v); want 4, the monitor's current sequence", seq, ok)
	}
	if got := w.row(t, fresh.ID).incidentID; got != inc.ID {
		t.Fatalf("the current outage's row names %q; want the incident %s", got, inc.ID)
	}
	if got := w.row(t, between.ID).incidentID; got != "" {
		t.Fatalf("an outage that is not the current one was attached to %q", got)
	}
	if got := w.row(t, burnRes.ID).incidentID; got != "" {
		t.Fatalf("a burn alert was attached to %q", got)
	}
	// A later DOWN of the outage the incident now covers joins it at reservation.
	again := w.reserve(t, w.downSMS(t, m, user, 4))
	if again.IncidentID != inc.ID {
		t.Fatalf("a DOWN of the covered outage joined %q; want %s", again.IncidentID, inc.ID)
	}
	// The same outage's opener again: nothing moves.
	if _, err := w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); !errors.Is(err, ErrAlreadyOpen) {
		t.Fatalf("the same outage's opener again: %v; want ErrAlreadyOpen", err)
	}
	if seq, _ := w.incidentSeq(t, inc.ID); seq != 4 {
		t.Fatalf("monitor_seq moved to %d on the same outage", seq)
	}

	// The acknowledgement by phone, with the new outage's code, closes that code with the incident.
	if _, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, user,
		AuditActor{ActorUserID: user, Label: "ada@example.com"}, PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: fresh.ID}); err != nil {
		t.Fatalf("acknowledge by phone: %v", err)
	}
	if code, open := w.ackOf(t, fresh.ID); code == "" || open {
		t.Fatalf("the new outage's code is %q open=%v after its incident was acknowledged; want closed", code, open)
	}
}

// The opener judges the incident it found open as it is once its lock is granted (D32 revision 14):
// a resolve of the monitor's open auto-incident is committing — the incident locked and written, not
// committed — when the monitor falls again and its auto-incident is opened. Whatever the old
// incident's number (an older outage's, none, or already the current one), the opener raises
// nothing into it: once the resolve commits it opens a new incident for the current outage, which
// takes that outage's row, and the row's code stays open. Before, the raise extended the resolved
// incident, the down monitor was left with no open incident and the new outage's code was closed.
func TestAnOpenerThatMeetsAResolveInFlightOpensANewIncident(t *testing.T) {
	cases := []struct {
		name string
		// seq is the old incident's monitor_seq at the resolve; 0 for none. The monitor is at 4.
		seq int64
	}{
		{"an older outage's incident", 2},
		{"an incident without monitor_seq", 0},
		{"an incident already of the current outage", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newAcWorld(t)
			user := w.uuid(t)
			m := w.monitor(t, "raise-meets-resolve")
			w.setSeq(t, m, 2)
			old := w.openAuto(t, m)
			w.setSeq(t, m, 4)
			fresh := w.reserve(t, w.downSMS(t, m, user, 4))
			if fresh.IncidentID != "" {
				t.Fatalf("setup: the new outage's DOWN joined %q at reservation", fresh.IncidentID)
			}
			if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET monitor_seq = NULLIF($2::bigint, 0) WHERE id = $1`,
				old.ID, tc.seq); err != nil {
				t.Fatal(err)
			}

			resolve, err := w.st.pool.Begin(w.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer resolve.Rollback(w.ctx) //nolint:errcheck // committed below
			if _, err := resolve.Exec(w.ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, old.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := resolve.Exec(w.ctx, `UPDATE incidents SET status = 'resolved', resolved_at = statement_timestamp()
				 WHERE id = $1`, old.ID); err != nil {
				t.Fatal(err)
			}

			done := make(chan struct{})
			var opened domain.Incident
			var oerr error
			go func() {
				defer close(done)
				opened, oerr = w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m,
					Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
			}()
			w.doneOrWaitingOn(t, done, resolve)
			if err := resolve.Commit(w.ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			if oerr != nil {
				t.Fatalf("the opener after the resolve committed: %v; want a new incident", oerr)
			}
			if opened.ID == "" || opened.ID == old.ID {
				t.Fatalf("the opener returned incident %q; want a new one (old %s)", opened.ID, old.ID)
			}
			if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM incidents WHERE monitor_id = $1 AND status <> 'resolved'`,
				m); n != 1 {
				t.Fatalf("%d open incidents of the down monitor; want the new one", n)
			}
			if seq, ok := w.incidentSeq(t, opened.ID); !ok || seq != 4 {
				t.Fatalf("the new incident's monitor_seq = %d (set %v); want 4", seq, ok)
			}
			seq, ok := w.incidentSeq(t, old.ID)
			if tc.seq == 0 && ok || tc.seq != 0 && seq != tc.seq {
				t.Fatalf("the resolved incident's monitor_seq moved to %d (set %v); want %d", seq, ok, tc.seq)
			}
			if got := w.row(t, fresh.ID).incidentID; got != opened.ID {
				t.Fatalf("the new outage's row names %q; want the new incident %s (old %s)", got, opened.ID, old.ID)
			}
			if _, err := w.st.ClosePhoneAckCodes(w.ctx, 24*time.Hour); err != nil {
				t.Fatal(err)
			}
			if code, open := w.ackOf(t, fresh.ID); code == "" || !open {
				t.Fatalf("the new outage's code is %q open=%v after the leader's close; want open", code, open)
			}
		})
	}
}

// The opener that re-judges the incident it found holds that incident's lock; when the incident turns
// out resolved, it goes on to insert a new incident, whose foreign-key check asks for the monitor. A
// delete of the monitor locks the monitor and then, through ON DELETE SET NULL, the monitor's
// incidents: the opposite order, 40P01 — unless the opener takes the monitor before the incident, a
// delete's cascade order from the top. The interleaving: a resolve is committing, the opener waits for
// the incident, the delete of the monitor starts, the resolve commits. Neither side may be the victim
// of a deadlock.
func TestAnOpenerThatMeetsAResolveAgainstADeleteOfItsMonitor(t *testing.T) {
	w := newAcWorld(t)
	m := w.monitor(t, "raise-meets-delete")
	w.setSeq(t, m, 2)
	old := w.openAuto(t, m)
	w.setSeq(t, m, 4)

	resolve, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer resolve.Rollback(w.ctx) //nolint:errcheck // committed below
	var resolvePID int
	if err := resolve.QueryRow(w.ctx, `SELECT pg_backend_pid()`).Scan(&resolvePID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve.Exec(w.ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve.Exec(w.ctx, `UPDATE incidents SET status = 'resolved', resolved_at = statement_timestamp()
		 WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}

	openerDone := make(chan struct{})
	var oerr error
	go func() {
		defer close(openerDone)
		_, oerr = w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m,
			Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
	}()
	w.doneOrWaitingOn(t, openerDone, resolve)

	deleteDone := make(chan struct{})
	var derr error
	go func() {
		defer close(deleteDone)
		derr = w.st.DeleteMonitor(w.ctx, m)
	}()
	// Both wait — the opener on the resolve, the delete on the resolve or on the opener — before the
	// resolve commits.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := w.st.pool.QueryRow(w.ctx, `WITH b1 AS (
			    SELECT pid FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid))),
			  b2 AS (
			    SELECT a.pid FROM pg_stat_activity a JOIN b1 ON b1.pid = ANY (pg_blocking_pids(a.pid)))
			SELECT count(*) FROM (SELECT pid FROM b1 UNION SELECT pid FROM b2) x`, resolvePID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 2 {
			break
		}
		select {
		case <-openerDone:
			t.Fatalf("the opener finished before the resolve committed: %v", oerr)
		case <-deleteDone:
			t.Fatalf("the delete of the monitor finished before the resolve committed: %v", derr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the opener and the delete of the monitor do not both wait")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := resolve.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	<-openerDone
	<-deleteDone
	for side, err := range map[string]error{"the opener": oerr, "the delete of the monitor": derr} {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
			t.Fatalf("%s was the victim of a deadlock: %v", side, err)
		}
		if err != nil {
			t.Fatalf("%s: %v", side, err)
		}
	}
	if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM monitors WHERE id = $1`, m); n != 0 {
		t.Fatal("the monitor is still there")
	}
	if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM incidents WHERE project_id = $1 AND status <> 'resolved'`,
		w.project); n != 1 {
		t.Fatalf("%d open incidents; want the one the opener opened before the delete", n)
	}
}

// An incident opened before the column existed has no monitor_seq: a DOWN reserved while it is open
// joins it as before, and an opener that finds it open leaves it without a number.
func TestAnIncidentWithoutMonitorSeqAttachesAsBefore(t *testing.T) {
	w := newAcWorld(t)
	user := w.uuid(t)
	m := w.monitor(t, "no-seq")
	w.setSeq(t, m, 2)
	inc := w.openAuto(t, m)
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE incidents SET monitor_seq = NULL WHERE id = $1`, inc.ID); err != nil {
		t.Fatal(err)
	}
	w.setSeq(t, m, 4)
	res := w.reserve(t, w.downSMS(t, m, user, 4))
	if res.IncidentID != inc.ID {
		t.Fatalf("a DOWN joined %q; want the incident without a number %s", res.IncidentID, inc.ID)
	}
	w.wantCode(t, "a DOWN of an incident without a number", res)
	if _, err := w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system"); !errors.Is(err, ErrAlreadyOpen) {
		t.Fatalf("the opener: %v; want ErrAlreadyOpen", err)
	}
	if seq, ok := w.incidentSeq(t, inc.ID); ok {
		t.Fatalf("the opener gave an incident opened before the column a monitor_seq (%d)", seq)
	}
}

// The reviewer's adjacent note (§14, second pass, first P1): a delivery re-armed WITHOUT a code, and
// RecordUnsentPhoneDelivery, used to lock their delivery row before writing incident_id into it — a
// foreign-key check that asks for the incident — while a delete of the project locks the project,
// cascades into the incident and then into the delivery rows: the opposite order, 40P01. The
// references are now taken first, in a cascade's order from the top. A service alert whose first
// attempt found no incident and whose retry does is such a row; the project's delete runs against it
// in both orders, and neither side may be the victim of a deadlock.
func TestUncodedRowGainingAnIncidentAgainstADeleteOfItsProject(t *testing.T) {
	storm := domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	// setup is a number-channel service alert (no user: never a code) whose first attempt found no
	// incident and was not delivered, and the incident its retry names.
	setup := func(t *testing.T) (phoneDeliveryWorld, domain.PhoneReserveInput, string) {
		t.Helper()
		w := newPhoneDeliveryWorld(t)
		in := w.in(t, domain.PhoneAlertServiceHealth, storm)
		in.ServiceID, in.ServiceState = w.uuid(t), "down"
		first := w.reserve(t, in)
		w.finish(t, first.ID, domain.PhoneReasonProviderUnreachable)
		inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, Title: "svc",
			Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
		in.IncidentID = inc.ID
		return w, in, first.ID
	}
	isDeadlock := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "40P01"
	}
	writes := []struct {
		name string
		run  func(w phoneDeliveryWorld, in domain.PhoneReserveInput) error
	}{
		{"re-arm", func(w phoneDeliveryWorld, in domain.PhoneReserveInput) error {
			_, err := w.st.ReservePhoneDelivery(w.ctx, in)
			return err
		}},
		{"record unsent", func(w phoneDeliveryWorld, in domain.PhoneReserveInput) error {
			_, _, err := w.st.RecordUnsentPhoneDelivery(w.ctx, in, domain.PhoneReasonTelephonyDisabled)
			return err
		}},
	}
	for _, wr := range writes {
		// The write first: it holds the delivery row when the delete starts. The re-arm stops at its
		// step hook with the row locked; RecordUnsentPhoneDelivery locks and writes the row in one
		// statement, so a third session holds the row until both the write and the delete queue for it.
		t.Run(wr.name+", the write first", func(t *testing.T) {
			w, in, rowID := setup(t)
			deleted := make(chan error, 1)
			startDelete := func() {
				go func() { deleted <- w.st.deleteProjectOnce(w.ctx, w.org, w.project, fixtureActor) }()
				waitLockWaitOf(t, w.st, w.ctx, `DELETE FROM projects WHERE`, deleteProjectLockSQL)
			}
			wrote := make(chan error, 1)
			if wr.name == "re-arm" {
				phoneReserveStep = func(eventID, step string) {
					if eventID == in.OutboxEventID && step == "row_locked" {
						startDelete()
					}
				}
				t.Cleanup(func() { phoneReserveStep = nil })
				wrote <- wr.run(w, in)
				phoneReserveStep = nil
			} else {
				blocker := w.lockRow(t, rowID)
				go func() { wrote <- wr.run(w, in) }()
				w.waitRowWaiters(t, blocker)
				startDelete()
				if err := blocker.Rollback(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			werr, derr := <-wrote, <-deleted
			if isDeadlock(werr) || isDeadlock(derr) {
				t.Fatalf("deadlock: write %v; delete %v", werr, derr)
			}
			if werr != nil && !errors.Is(werr, domain.ErrPhoneChannelGone) {
				t.Fatalf("the write: %v", werr)
			}
			if derr != nil {
				t.Fatalf("the delete of the project: %v", derr)
			}
			if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM phone_deliveries WHERE id = $1`, rowID); n != 0 {
				t.Fatal("the delete left the delivery row")
			}
		})
		// The delete first: it holds the project, its incident and its rows when the write starts.
		t.Run(wr.name+", the delete first", func(t *testing.T) {
			w, in, rowID := setup(t)
			del, err := w.st.pool.Begin(w.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer del.Rollback(w.ctx) //nolint:errcheck // committed below
			if _, err := del.Exec(w.ctx, `DELETE FROM projects WHERE id = $1`, w.project); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var werr error
			go func() {
				defer close(done)
				werr = wr.run(w, in)
			}()
			w.doneOrWaitingOn(t, done, del)
			if err := del.Commit(w.ctx); err != nil {
				t.Fatalf("the delete of the project: %v", err)
			}
			<-done
			if isDeadlock(werr) {
				t.Fatalf("deadlock: %v", werr)
			}
			if !errors.Is(werr, domain.ErrPhoneChannelGone) {
				t.Fatalf("the write after the delete: %v; want ErrPhoneChannelGone", werr)
			}
			if n := countSQL(t, w.st, w.ctx, `SELECT count(*) FROM phone_deliveries WHERE id = $1`, rowID); n != 0 {
				t.Fatal("the delivery row outlived its project")
			}
		})
	}
}
