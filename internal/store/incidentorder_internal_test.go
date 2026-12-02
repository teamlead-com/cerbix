package store

// FR-048 / NFR-041 (func-incident-order-per-target §4.1, §6): the store half of "an incident's events
// are kept in order for each target" — the claim of D3 (I6), FailOutbox clearing the token, the read
// of D8, the settling of D5 (I14, I15) and the replay of D6 — on PostgreSQL.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// seedIncidentEventAt inserts an incident_event of `incident` whose payload carries `seq` (none when
// seq is 0), created `ago` before now and due at the same instant. The 00088 trigger puts it in the
// fenced class; seed helpers below move it to another state.
func seedIncidentEventAt(t *testing.T, st *Store, incident string, seq int64, ago time.Duration) string {
	t.Helper()
	p := map[string]any{"event": domain.EventIncidentUpdated, "incident": map[string]any{"id": incident}}
	if seq != 0 {
		p["seq"] = seq
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	var id string
	if err := st.pool.QueryRow(t.Context(), `
		INSERT INTO outbox_events (topic, payload, created_at, updated_at, next_attempt_at)
		VALUES ('incident_event', $1, now() - make_interval(secs => $2), now() - make_interval(secs => $2),
		        now() - make_interval(secs => $2))
		RETURNING id::text`, string(raw), ago.Seconds()).Scan(&id); err != nil {
		t.Fatalf("seed incident_event %s/%d: %v", incident, seq, err)
	}
	return id
}

// setOutbox applies a SET clause to one outbox row.
func setOutbox(t *testing.T, st *Store, id, set string) {
	t.Helper()
	if _, err := st.pool.Exec(t.Context(), `UPDATE outbox_events SET `+set+` WHERE id = $1`, id); err != nil {
		t.Fatalf("set %q on %s: %v", set, id, err)
	}
}

// toLegacyClass moves a pending incident_event into the legacy waiting status, as a row written before
// migration 00088 is.
func toLegacyClass(t *testing.T, st *Store, id string) {
	t.Helper()
	setOutbox(t, st, id, `status = 'pending', fenced = false`)
}

// claimDirect claims one row exactly as ClaimDueOutbox's UPDATE does, whatever the order rule would
// say, and returns its token: the settling's tests need a claimed row in states the claim itself would
// not produce in one step.
func claimDirect(t *testing.T, st *Store, id string) string {
	t.Helper()
	var tok string
	if err := st.pool.QueryRow(t.Context(), `
		UPDATE outbox_events
		   SET attempts = attempts + 1,
		       next_attempt_at = now() + least(interval '1 hour', interval '10 seconds' * power(2, least(attempts, 12))),
		       claim_token = gen_random_uuid(), updated_at = now()
		 WHERE id = $1 RETURNING claim_token::text`, id).Scan(&tok); err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	return tok
}

type outboxRowState struct {
	Status    string
	Attempts  int
	Token     *string
	LastError string
	// Ahead is next_attempt_at - now() in seconds, on the database's clock.
	Ahead     float64
	NextAt    time.Time
	UpdatedAt time.Time
}

func readOutboxRow(t *testing.T, st *Store, id string) outboxRowState {
	t.Helper()
	var r outboxRowState
	if err := st.pool.QueryRow(t.Context(), `
		SELECT status, attempts, claim_token::text, last_error,
		       extract(epoch FROM next_attempt_at - now())::float8, next_attempt_at, updated_at
		  FROM outbox_events WHERE id = $1`, id).
		Scan(&r.Status, &r.Attempts, &r.Token, &r.LastError, &r.Ahead, &r.NextAt, &r.UpdatedAt); err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return r
}

func claimedIDs(t *testing.T, st *Store) []string {
	t.Helper()
	got, err := st.ClaimDueOutbox(t.Context(), 50)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	return ids
}

// ---------------------------------------------------------------------------------------------------
// I6 — the claim of D3.

// earlierState is one state an earlier event of the incident can be in, and whether D3 lets it stop
// the claim of a later one.
type earlierState struct {
	name   string
	set    string // applied to the earlier row; "" leaves it new and due
	stops  bool
	legacy bool // a waiting state that also exists in the legacy class
}

var earlierStates = []earlierState{
	{name: "new and due", stops: true, legacy: true},
	{name: "replayed", set: `attempts = 0, next_attempt_at = now(), last_error = ''`, stops: true, legacy: true},
	{name: "released", set: `attempts = 1, next_attempt_at = now(), claim_token = NULL`, stops: true, legacy: true},
	{name: "backoff run out", set: `attempts = 2, next_attempt_at = now() - interval '1 second', claim_token = NULL, last_error = 'boom'`, stops: true, legacy: true},
	{name: "claimed and not settled", set: `attempts = 1, next_attempt_at = now() + interval '1 hour', claim_token = gen_random_uuid()`, stops: true, legacy: true},
	{name: "claimed, lease run out", set: `attempts = 1, next_attempt_at = now() - interval '1 second', claim_token = gen_random_uuid()`, stops: true, legacy: true},
	{name: "in its backoff", set: `attempts = 2, next_attempt_at = now() + interval '80 seconds', claim_token = NULL, last_error = 'boom'`, stops: false, legacy: true},
	{name: "held and waiting", set: `attempts = 0, next_attempt_at = now() + interval '5 seconds', claim_token = NULL, last_error = 'held: targets waiting: 1; earliest event holding them: x (seq 1)'`, stops: false, legacy: true},
	{name: "dead", set: `status = 'dead', attempts = 10, claim_token = NULL, last_error = 'boom'`, stops: false},
	{name: "dead with a token left on it", set: `status = 'dead', attempts = 10, claim_token = gen_random_uuid(), last_error = 'boom'`, stops: false},
}

// TestTheClaimWaitsForAnAttemptNotForABackoff — D3, I6: an earlier event that is due — new, replayed,
// released, or its backoff run out — or claimed and not settled stops the claim of a later one; one in
// its backoff, one held and waiting, and a dead one do not. Both waiting statuses of the earlier event.
func TestTheClaimWaitsForAnAttemptNotForABackoff(t *testing.T) {
	for _, s := range earlierStates {
		classes := []string{"pending_fenced"}
		if s.legacy {
			classes = append(classes, "pending")
		}
		for _, class := range classes {
			t.Run(s.name+"/"+class, func(t *testing.T) {
				st, _ := outboxTestStore(t)
				earlier := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
				later := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
				if class == "pending" {
					toLegacyClass(t, st, earlier)
				}
				if s.set != "" {
					setOutbox(t, st, earlier, s.set)
				}
				ids := claimedIDs(t, st)
				gotLater := slices.Contains(ids, later)
				if s.stops && gotLater {
					t.Fatalf("an earlier event %s (%s) did not stop the later one: claimed %v", s.name, class, ids)
				}
				if !s.stops && !gotLater {
					t.Fatalf("an earlier event %s (%s) stopped the later one: claimed %v, want the later %s",
						s.name, class, ids, later)
				}
				if slices.Contains(ids, earlier) && gotLater {
					t.Fatalf("one claim returned both events of the incident: %v", ids)
				}
			})
		}
	}
}

// TestOneClaimNeverReturnsTwoEventsOfAnIncident — I6: a claim of every due row returns at most one
// event of an incident, whatever their due times, and it is the earliest one D3 lets through.
func TestOneClaimNeverReturnsTwoEventsOfAnIncident(t *testing.T) {
	type tc struct {
		name string
		sets [3]string // E1, E2, E3 (seq 1, 2, 3)
		// legacy names the events moved to the legacy waiting status.
		legacy []int
		want   int // the index claimed, -1 for none
	}
	cases := []tc{
		{name: "all due, the later ones due first", sets: [3]string{
			`next_attempt_at = now() - interval '1 minute'`,
			`next_attempt_at = now() - interval '10 minutes'`,
			`next_attempt_at = now() - interval '20 minutes'`}, want: 0},
		{name: "the first in its backoff", sets: [3]string{
			`attempts = 1, next_attempt_at = now() + interval '80 seconds', last_error = 'boom'`,
			`next_attempt_at = now() - interval '1 minute'`,
			`next_attempt_at = now() - interval '5 minutes'`}, want: 1},
		{name: "the first dead, the second in its backoff", sets: [3]string{
			`status = 'dead', attempts = 10`,
			`attempts = 3, next_attempt_at = now() + interval '80 seconds'`,
			`next_attempt_at = now() - interval '1 minute'`}, want: 2},
		{name: "the first claimed and not settled", sets: [3]string{
			`attempts = 1, claim_token = gen_random_uuid(), next_attempt_at = now() + interval '10 seconds'`,
			`next_attempt_at = now() - interval '1 minute'`,
			`next_attempt_at = now() - interval '1 minute'`}, want: -1},
		{name: "held, dead, due in the legacy class", sets: [3]string{
			`next_attempt_at = now() + interval '5 seconds', last_error = 'held'`,
			`status = 'dead', attempts = 10`,
			`next_attempt_at = now() - interval '1 minute'`}, legacy: []int{0, 2}, want: 2},
		{name: "in backoff in the legacy class, two due after it", sets: [3]string{
			`attempts = 1, next_attempt_at = now() + interval '80 seconds'`,
			`next_attempt_at = now() - interval '1 minute'`,
			`next_attempt_at = now() - interval '2 minutes'`}, legacy: []int{0, 1}, want: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _ := outboxTestStore(t)
			var ev [3]string
			for i := range ev {
				ev[i] = seedIncidentEventAt(t, st, "inc-a", int64(i+1), time.Duration(3-i)*time.Minute)
			}
			other := seedIncidentEventAt(t, st, "inc-b", 1, time.Minute)
			for _, i := range c.legacy {
				toLegacyClass(t, st, ev[i])
			}
			for i, set := range c.sets {
				setOutbox(t, st, ev[i], set)
			}
			ids := claimedIDs(t, st)
			var mine []string
			for _, id := range ids {
				if slices.Contains(ev[:], id) {
					mine = append(mine, id)
				}
			}
			if len(mine) > 1 {
				t.Fatalf("one claim returned %d events of one incident: %v", len(mine), mine)
			}
			if c.want < 0 && len(mine) != 0 {
				t.Fatalf("claimed %v of the incident, want none", mine)
			}
			if c.want >= 0 && (len(mine) != 1 || mine[0] != ev[c.want]) {
				t.Fatalf("claimed %v of the incident, want E%d %s", mine, c.want+1, ev[c.want])
			}
			if !slices.Contains(ids, other) {
				t.Fatalf("another incident's due event was not claimed: %v", ids)
			}
		})
	}
}

// TestTwoConcurrentClaimsTakeTheEarlierEventAndNothingElse — D3, I6: with the earlier event due, a row
// another session is claiming is still due in this session's snapshot, so two concurrent claims take
// the earlier one and nothing else of the incident.
func TestTwoConcurrentClaimsTakeTheEarlierEventAndNothingElse(t *testing.T) {
	st, ctx := outboxTestStore(t)
	e1 := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
	e2 := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
	// The later one became due first, so it is first in the claim's ORDER BY.
	setOutbox(t, st, e2, `next_attempt_at = now() - interval '10 minutes'`)

	// The interleaving, made deterministic: another session has claimed E1 and not committed.
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	if _, err := tx.Exec(ctx, `
		UPDATE outbox_events SET attempts = attempts + 1, claim_token = gen_random_uuid(),
		       next_attempt_at = now() + interval '10 seconds'
		 WHERE id = $1`, e1); err != nil {
		t.Fatalf("the other session's claim: %v", err)
	}
	if ids := claimedIDs(t, st); slices.Contains(ids, e1) || slices.Contains(ids, e2) {
		t.Fatalf("while another session claimed E1, this claim took %v: E2 went out beside its "+
			"earlier event", ids)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if ids := claimedIDs(t, st); slices.Contains(ids, e2) {
		t.Fatalf("E2 claimed while E1 is claimed and not settled: %v", ids)
	}

	// The same, raced for real: both due again, eight claims at once.
	setOutbox(t, st, e1, `attempts = 0, claim_token = NULL, next_attempt_at = now() - interval '1 minute'`)
	const n = 8
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		mu    sync.Mutex
		all   []string
		errs  []error
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := st.ClaimDueOutbox(ctx, 50)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			for _, e := range got {
				all = append(all, e.ID)
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("claim: %v", errs[0])
	}
	if slices.Contains(all, e2) {
		t.Fatalf("concurrent claims took E2 while E1 was due: %v", all)
	}
	if c := countOf(all, e1); c != 1 {
		t.Fatalf("E1 claimed %d times across concurrent claims (%v), want once", c, all)
	}
}

func countOf(ids []string, id string) int {
	n := 0
	for _, x := range ids {
		if x == id {
			n++
		}
	}
	return n
}

// TestRowsWithoutASequenceKeepTheirOrderUnderD3 — I6: rows without `seq` keep their order by
// created_at and then id, under the new rule too.
func TestRowsWithoutASequenceKeepTheirOrderUnderD3(t *testing.T) {
	seed := func(t *testing.T, st *Store) (first, second, third string) {
		a := seedIncidentEventAt(t, st, "inc-a", 0, time.Minute)
		b := seedIncidentEventAt(t, st, "inc-a", 0, time.Minute)
		c := seedIncidentEventAt(t, st, "inc-a", 0, 30*time.Second)
		// a and b tie on created_at: the id decides.
		setOutbox(t, st, b, `created_at = (SELECT created_at FROM outbox_events WHERE id = '`+a+`')`)
		if a > b {
			a, b = b, a
		}
		return a, b, c
	}
	t.Run("all due", func(t *testing.T) {
		st, _ := outboxTestStore(t)
		first, second, third := seed(t, st)
		setOutbox(t, st, third, `next_attempt_at = now() - interval '1 hour'`)
		ids := claimedIDs(t, st)
		if !slices.Contains(ids, first) || slices.Contains(ids, second) || slices.Contains(ids, third) {
			t.Fatalf("claimed %v, want only the first by (created_at, id) %s", ids, first)
		}
	})
	t.Run("the first in its backoff", func(t *testing.T) {
		st, _ := outboxTestStore(t)
		first, second, third := seed(t, st)
		setOutbox(t, st, first, `attempts = 1, next_attempt_at = now() + interval '80 seconds'`)
		ids := claimedIDs(t, st)
		if !slices.Contains(ids, second) || slices.Contains(ids, third) {
			t.Fatalf("claimed %v, want only the second by (created_at, id) %s", ids, second)
		}
	})
}

// TestOtherTopicsAreClaimedAsBefore — I16's claim part: the order rule is the incident_event's alone. A
// regression guard: it held before FR-048 and holds after.
func TestOtherTopicsAreClaimedAsBefore(t *testing.T) {
	st, ctx := outboxTestStore(t)
	// An incident_event of inc-a claimed and not settled, which stops later incident_events of inc-a.
	held := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
	setOutbox(t, st, held, `attempts = 1, claim_token = gen_random_uuid(), next_attempt_at = now() + interval '1 hour'`)
	var ids []string
	for _, seq := range []int{2, 3} {
		var id string
		if err := st.pool.QueryRow(ctx, `
			INSERT INTO outbox_events (topic, payload, next_attempt_at)
			VALUES ('monitor_transition', $1, now() - interval '1 minute') RETURNING id::text`,
			fmt.Sprintf(`{"incident":{"id":"inc-a"},"seq":%d}`, seq)).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		ids = append(ids, id)
	}
	got := claimedIDs(t, st)
	for _, id := range ids {
		if !slices.Contains(got, id) {
			t.Fatalf("a monitor_transition %s was not claimed (%v): the incident order reached another topic", id, got)
		}
	}
}

// ---------------------------------------------------------------------------------------------------
// FailOutbox (D3): a failed attempt clears the claim token, so a row in its backoff no longer looks
// like a row being delivered.

func TestAFailedAttemptClearsItsClaimToken(t *testing.T) {
	st, ctx := outboxTestStore(t)
	ev := seedIncidentEventAt(t, st, "inc-a", 1, time.Minute)
	legacy := seedOutboxEvent(t, st, "pending", 0)
	setOutbox(t, st, legacy, `attempts = 0`)
	for _, id := range []string{ev, legacy} {
		tok := claimDirect(t, st, id)
		before := readOutboxRow(t, st, id)
		applied, err := st.FailOutbox(ctx, id, tok, "webhook: 500", 10)
		if err != nil || !applied {
			t.Fatalf("fail %s: applied=%v err=%v", id, applied, err)
		}
		after := readOutboxRow(t, st, id)
		if after.Token != nil {
			t.Fatalf("FailOutbox left claim_token %s on %s: a row in its backoff looks like one being "+
				"delivered and stops the incident's later events (D3)", *after.Token, id)
		}
		wantStatus := "pending_fenced"
		if id == legacy {
			wantStatus = "pending"
		}
		if after.Status != wantStatus || after.Attempts != before.Attempts || after.LastError != "webhook: 500" ||
			!after.NextAt.Equal(before.NextAt) {
			t.Fatalf("after FailOutbox: %+v, want %s, attempts %d, the error, next_attempt_at kept at %v",
				after, wantStatus, before.Attempts, before.NextAt)
		}
	}
	// At the last attempt it is parked dead, the token cleared too.
	setOutbox(t, st, ev, `attempts = 9`)
	tok := claimDirect(t, st, ev)
	if applied, err := st.FailOutbox(ctx, ev, tok, "webhook: 500", 10); err != nil || !applied {
		t.Fatalf("fail at ten: applied=%v err=%v", applied, err)
	}
	if after := readOutboxRow(t, st, ev); after.Status != "dead" || after.Token != nil || after.Attempts != 10 {
		t.Fatalf("at ten: %+v, want dead, no token, attempts 10", after)
	}
	// A stale token still matches nothing.
	if applied, err := st.FailOutbox(ctx, legacy, "00000000-0000-0000-0000-000000000001", "x", 10); err != nil || applied {
		t.Fatalf("a stale token applied=%v err=%v", applied, err)
	}
}

// ---------------------------------------------------------------------------------------------------
// D8 — the read.

func targets(pairs ...string) domain.DeliveredTargets {
	d := domain.DeliveredTargets{}
	for i := 0; i+1 < len(pairs); i += 2 {
		d.Add(domain.DeliveryTargetKind(pairs[i]), pairs[i+1])
	}
	return d
}

func sameTargets(a, b domain.DeliveredTargets) bool {
	count := func(d domain.DeliveredTargets) int {
		n := 0
		for _, keys := range d {
			n += len(keys)
		}
		return n
	}
	if count(a) != count(b) {
		return false
	}
	for kind, keys := range a {
		for key := range keys {
			if !b.Has(kind, key) {
				return false
			}
		}
	}
	return true
}

func earlierIDs(r domain.IncidentOrderRead) []string {
	out := make([]string, 0, len(r.Earlier))
	for _, e := range r.Earlier {
		out = append(out, e.ID)
	}
	return out
}

func TestTheIncidentOrderRead(t *testing.T) {
	sub := domain.SubscriberTargetKey("reader@example.org")

	t.Run("none earlier", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		ev := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
		later := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
		mustRecordOutboxDelivery(t, st, ev, domain.TargetWebhook, "w1")
		mustRecordOutboxDelivery(t, st, ev, domain.TargetSubscriber, sub)
		mustRecordOutboxDelivery(t, st, later, domain.TargetWebhook, "w9")
		got, err := st.OutboxIncidentOrder(ctx, ev)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if got.Own == nil || !sameTargets(got.Own, targets("webhook", "w1", "subscriber", sub)) {
			t.Fatalf("own records = %v, want w1 and the subscriber", got.Own)
		}
		if len(got.Earlier) != 0 {
			t.Fatalf("earlier = %v, want none (a later event is not earlier)", earlierIDs(got))
		}
	})

	t.Run("none earlier, no records, and a row that is gone", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		ev := seedIncidentEventAt(t, st, "inc-a", 1, time.Minute)
		for _, id := range []string{ev, "00000000-0000-0000-0000-0000000000aa"} {
			got, err := st.OutboxIncidentOrder(ctx, id)
			if err != nil {
				t.Fatalf("read %s: %v", id, err)
			}
			if got.Own == nil || len(got.Own) != 0 || len(got.Earlier) != 0 {
				t.Fatalf("read %s = %+v, want a non-nil empty own set and nothing earlier", id, got)
			}
		}
	})

	t.Run("earlier without records and with records, every unfinished status", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		e1 := seedIncidentEventAt(t, st, "inc-a", 1, 4*time.Minute) // pending_fenced, no records
		e2 := seedIncidentEventAt(t, st, "inc-a", 2, 3*time.Minute) // legacy pending, records
		e3 := seedIncidentEventAt(t, st, "inc-a", 3, 2*time.Minute) // dead, records
		ev := seedIncidentEventAt(t, st, "inc-a", 4, time.Minute)
		toLegacyClass(t, st, e2)
		setOutbox(t, st, e3, `status = 'dead', attempts = 10`)
		mustRecordOutboxDelivery(t, st, e2, domain.TargetWebhook, "w1")
		mustRecordOutboxDelivery(t, st, e2, domain.TargetSubscriber, sub)
		mustRecordOutboxDelivery(t, st, e3, domain.TargetWebhook, "w2")
		mustRecordOutboxDelivery(t, st, ev, domain.TargetWebhook, "w3")

		got, err := st.OutboxIncidentOrder(ctx, ev)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !sameTargets(got.Own, targets("webhook", "w3")) {
			t.Fatalf("own = %v, want w3", got.Own)
		}
		if ids := earlierIDs(got); !slices.Equal(ids, []string{e1, e2, e3}) {
			t.Fatalf("earlier = %v, want [%s %s %s]", ids, e1, e2, e3)
		}
		want := []struct {
			status string
			seq    int64
			recs   domain.DeliveredTargets
		}{
			{"pending_fenced", 1, targets()},
			{"pending", 2, targets("webhook", "w1", "subscriber", sub)},
			{"dead", 3, targets("webhook", "w2")},
		}
		for i, w := range want {
			e := got.Earlier[i]
			if e.Status != w.status || e.Seq != w.seq || e.Delivered == nil || !sameTargets(e.Delivered, w.recs) {
				t.Fatalf("earlier[%d] = %+v, want status %s, seq %d, records %v", i, e, w.status, w.seq, w.recs)
			}
			var p domain.IncidentEvent
			if err := json.Unmarshal(e.Payload, &p); err != nil || p.Incident.ID != "inc-a" || p.Seq != w.seq {
				t.Fatalf("earlier[%d] payload %s (%v), want the stored one", i, e.Payload, err)
			}
			var stored time.Time
			if err := st.pool.QueryRow(ctx, `SELECT created_at FROM outbox_events WHERE id = $1`, e.ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if !e.CreatedAt.Equal(stored) {
				t.Fatalf("earlier[%d] created_at %v, want %v", i, e.CreatedAt, stored)
			}
		}
	})

	t.Run("delivered earlier events and other incidents are not read", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		delivered := seedIncidentEventAt(t, st, "inc-a", 1, 5*time.Minute)
		setOutbox(t, st, delivered, `status = 'delivered'`)
		mustRecordOutboxDelivery(t, st, delivered, domain.TargetWebhook, "w1")
		pending := seedIncidentEventAt(t, st, "inc-a", 2, 4*time.Minute)
		otherInc := seedIncidentEventAt(t, st, "inc-b", 1, 4*time.Minute)
		var otherTopic string
		if err := st.pool.QueryRow(ctx, `
			INSERT INTO outbox_events (topic, payload, created_at)
			VALUES ('monitor_transition', '{"incident":{"id":"inc-a"},"seq":1}', now() - interval '6 minutes')
			RETURNING id::text`).Scan(&otherTopic); err != nil {
			t.Fatal(err)
		}
		ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
		got, err := st.OutboxIncidentOrder(ctx, ev)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if ids := earlierIDs(got); !slices.Equal(ids, []string{pending}) {
			t.Fatalf("earlier = %v, want only %s (not the delivered %s, the other incident's %s, the "+
				"other topic's %s)", ids, pending, delivered, otherInc, otherTopic)
		}
	})

	t.Run("D1 order", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		// seq 2 written before seq 1: the sequence decides first.
		s2 := seedIncidentEventAt(t, st, "inc-a", 2, 10*time.Minute)
		s1 := seedIncidentEventAt(t, st, "inc-a", 1, 5*time.Minute)
		// Rows without a sequence tie at 0 and come first, by created_at and then id.
		n1 := seedIncidentEventAt(t, st, "inc-a", 0, 3*time.Minute)
		n2 := seedIncidentEventAt(t, st, "inc-a", 0, 3*time.Minute)
		setOutbox(t, st, n2, `created_at = (SELECT created_at FROM outbox_events WHERE id = '`+n1+`')`)
		if n1 > n2 {
			n1, n2 = n2, n1
		}
		n0 := seedIncidentEventAt(t, st, "inc-a", 0, 4*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
		later := seedIncidentEventAt(t, st, "inc-a", 4, 20*time.Minute)
		got, err := st.OutboxIncidentOrder(ctx, ev)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		want := []string{n0, n1, n2, s1, s2}
		if ids := earlierIDs(got); !slices.Equal(ids, want) {
			t.Fatalf("earlier = %v, want %v by (COALESCE(seq, 0), created_at, id); %s (seq 4) is later",
				ids, want, later)
		}
	})
}

// ---------------------------------------------------------------------------------------------------
// D5 — the settling.

const heldFmt = "held: targets waiting: %d; earliest event holding them: %s (seq %d)"
const heldDeadFmt = "held: targets waiting: %d; dead event holding them: %s (seq %d) — replay it"

func TestSettlingAHeldAttempt(t *testing.T) {
	t.Run("held: a holding event pending in its backoff", func(t *testing.T) {
		for _, class := range []string{"pending_fenced", "pending"} {
			t.Run(class, func(t *testing.T) {
				st, ctx := outboxTestStore(t)
				h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
				ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
				if class == "pending" {
					toLegacyClass(t, st, h)
					toLegacyClass(t, st, ev)
				}
				setOutbox(t, st, h, `attempts = 2, next_attempt_at = now() + interval '80 seconds', last_error = 'boom'`)
				setOutbox(t, st, ev, `attempts = 2`)
				tok := claimDirect(t, st, ev)
				got, err := st.SettleHeldOutbox(ctx, ev, tok, 2, []string{h})
				if err != nil {
					t.Fatalf("settle: %v", err)
				}
				wantErr := fmt.Sprintf(heldFmt, 2, h, 1)
				if got.Outcome != domain.HeldWaiting || got.Attempts != 2 || got.LastError != wantErr ||
					got.HoldingEvent != h || got.HoldingSeq != 1 {
					t.Fatalf("settlement = %+v, want held, attempts 2, %q, %s seq 1", got, wantErr, h)
				}
				row := readOutboxRow(t, st, ev)
				hRow := readOutboxRow(t, st, h)
				if row.Status != class || row.Attempts != 2 || row.Token != nil || row.LastError != wantErr {
					t.Fatalf("row = %+v, want %s, attempts 2, no token, the sentence", row, class)
				}
				if want := hRow.NextAt.Add(5 * time.Second); !row.NextAt.Equal(want) {
					t.Fatalf("next_attempt_at = %v, want five seconds after the holding event's backoff end %v",
						row.NextAt, want)
				}
			})
		}
	})

	t.Run("held: the earliest backoff end among pending holding events", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h1 := seedIncidentEventAt(t, st, "inc-a", 1, 3*time.Minute)
		h2 := seedIncidentEventAt(t, st, "inc-a", 2, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
		setOutbox(t, st, h1, `attempts = 3, next_attempt_at = now() + interval '80 seconds'`)
		setOutbox(t, st, h2, `attempts = 1, next_attempt_at = now() + interval '20 seconds'`)
		tok := claimDirect(t, st, ev)
		got, err := st.SettleHeldOutbox(ctx, ev, tok, 3, []string{h2, h1})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if got.Outcome != domain.HeldWaiting || got.HoldingEvent != h1 {
			t.Fatalf("settlement = %+v, want held naming the earliest %s", got, h1)
		}
		row := readOutboxRow(t, st, ev)
		if want := readOutboxRow(t, st, h2).NextAt.Add(5 * time.Second); !row.NextAt.Equal(want) {
			t.Fatalf("next_attempt_at = %v, want %v (h2's backoff end, the earliest, + 5 s)", row.NextAt, want)
		}
	})

	t.Run("held: an earlier dead and a later pending holding event", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h1 := seedIncidentEventAt(t, st, "inc-a", 1, 3*time.Minute)
		h2 := seedIncidentEventAt(t, st, "inc-a", 2, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
		setOutbox(t, st, h1, `status = 'dead', attempts = 10`)
		setOutbox(t, st, h2, `attempts = 1, next_attempt_at = now() + interval '20 seconds'`)
		tok := claimDirect(t, st, ev)
		got, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h1, h2})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if wantErr := fmt.Sprintf(heldFmt, 1, h1, 1); got.Outcome != domain.HeldWaiting || got.LastError != wantErr {
			t.Fatalf("settlement = %+v, want held with %q: one holding event is pending, the earliest "+
				"unfinished is named", got, wantErr)
		}
	})

	t.Run("dead: no holding event pending, the earliest dead named", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h0 := seedIncidentEventAt(t, st, "inc-a", 1, 4*time.Minute)
		h1 := seedIncidentEventAt(t, st, "inc-a", 2, 3*time.Minute)
		h2 := seedIncidentEventAt(t, st, "inc-a", 3, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 4, time.Minute)
		setOutbox(t, st, h0, `status = 'delivered'`)
		setOutbox(t, st, h1, `status = 'dead', attempts = 10`)
		setOutbox(t, st, h2, `status = 'dead', attempts = 10`)
		setOutbox(t, st, ev, `attempts = 4`)
		tok := claimDirect(t, st, ev)
		got, err := st.SettleHeldOutbox(ctx, ev, tok, 3, []string{h2, h0, h1})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		wantErr := fmt.Sprintf(heldDeadFmt, 3, h1, 2)
		if got.Outcome != domain.HeldDead || got.Attempts != 4 || got.LastError != wantErr || got.HoldingEvent != h1 ||
			got.HoldingSeq != 2 {
			t.Fatalf("settlement = %+v, want dead, attempts 4, %q", got, wantErr)
		}
		if row := readOutboxRow(t, st, ev); row.Status != "dead" || row.Attempts != 4 || row.Token != nil ||
			row.LastError != wantErr {
			t.Fatalf("row = %+v, want dead, attempts 4, no token, the sentence", row)
		}
	})

	t.Run("released: every holding event delivered or gone", func(t *testing.T) {
		for _, class := range []string{"pending_fenced", "pending"} {
			t.Run(class, func(t *testing.T) {
				st, ctx := outboxTestStore(t)
				h1 := seedIncidentEventAt(t, st, "inc-a", 1, 3*time.Minute)
				h2 := seedIncidentEventAt(t, st, "inc-a", 2, 2*time.Minute)
				ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
				if class == "pending" {
					toLegacyClass(t, st, ev)
				}
				setOutbox(t, st, h1, `status = 'delivered'`)
				if _, err := st.pool.Exec(ctx, `DELETE FROM outbox_events WHERE id = $1`, h2); err != nil {
					t.Fatal(err)
				}
				setOutbox(t, st, ev, `attempts = 1, last_error = 'held: from before'`)
				tok := claimDirect(t, st, ev)
				got, err := st.SettleHeldOutbox(ctx, ev, tok, 2, []string{h1, h2})
				if err != nil {
					t.Fatalf("settle: %v", err)
				}
				if got.Outcome != domain.HeldReleased || got.Attempts != 1 || got.LastError != "" || got.HoldingEvent != "" {
					t.Fatalf("settlement = %+v, want released, attempts 1, no sentence, no id", got)
				}
				row := readOutboxRow(t, st, ev)
				if row.Status != class || row.Attempts != 1 || row.Token != nil || row.LastError != "" || row.Ahead > 0 {
					t.Fatalf("row = %+v, want %s, attempts 1, no token, empty last_error, due at once", row, class)
				}
			})
		}
	})

	t.Run("the claim token lost: nothing changes", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
		setOutbox(t, st, h, `attempts = 1, next_attempt_at = now() + interval '20 seconds'`)
		tok := claimDirect(t, st, ev)
		before := readOutboxRow(t, st, ev)
		got, err := st.SettleHeldOutbox(ctx, ev, "00000000-0000-0000-0000-000000000001", 1, []string{h})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if got.Outcome != domain.HeldClaimLost {
			t.Fatalf("settlement = %+v, want claim_lost", got)
		}
		after := readOutboxRow(t, st, ev)
		if after.Status != before.Status || after.Attempts != before.Attempts || after.Token == nil ||
			*after.Token != tok || after.LastError != before.LastError || !after.NextAt.Equal(before.NextAt) ||
			!after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("a lost token changed the row: %+v → %+v", before, after)
		}
		// A row settled already (token cleared) is lost too.
		if _, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h}); err != nil {
			t.Fatal(err)
		}
		if again, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h}); err != nil || again.Outcome != domain.HeldClaimLost {
			t.Fatalf("a second settling with the same token = %+v, %v; want claim_lost", again, err)
		}
	})

	t.Run("I14: the holding event claimed and not settled", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
		setOutbox(t, st, h, `attempts = 6, claim_token = gen_random_uuid(), next_attempt_at = now() + interval '1 hour'`)
		tok := claimDirect(t, st, ev)
		if _, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h}); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if row := readOutboxRow(t, st, ev); row.Ahead <= 3 || row.Ahead > 5 {
			t.Fatalf("next_attempt_at is %.1f s ahead, want five: the holding event's next_attempt_at "+
				"is a lease, not a backoff", row.Ahead)
		}
	})

	t.Run("I14: the holding event's backoff already run out", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
		setOutbox(t, st, h, `attempts = 2, next_attempt_at = now() - interval '30 seconds'`)
		tok := claimDirect(t, st, ev)
		if _, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h}); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if row := readOutboxRow(t, st, ev); row.Ahead <= 3 || row.Ahead > 5 {
			t.Fatalf("next_attempt_at is %.1f s ahead, want five — never in the past", row.Ahead)
		}
	})

	t.Run("I15: a held attempt spends nothing, an own failure has the rest of ten", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
		setOutbox(t, st, h, `attempts = 1, next_attempt_at = now() + interval '20 seconds'`)
		const k = 7
		setOutbox(t, st, ev, fmt.Sprintf(`attempts = %d`, k))
		for range 3 { // three held attempts in a row
			tok := claimDirect(t, st, ev)
			got, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h})
			if err != nil || got.Attempts != k {
				t.Fatalf("held settlement = %+v, %v; want attempts %d", got, err, k)
			}
		}
		if row := readOutboxRow(t, st, ev); row.Attempts != k {
			t.Fatalf("attempts = %d after held attempts, want %d", row.Attempts, k)
		}
		// Its own failures: attempts 8, 9 stay pending, 10 parks it dead.
		for i := k + 1; i <= 10; i++ {
			tok := claimDirect(t, st, ev)
			if applied, err := st.FailOutbox(ctx, ev, tok, "webhook: 500", 10); err != nil || !applied {
				t.Fatalf("fail %d: applied=%v err=%v", i, applied, err)
			}
			row := readOutboxRow(t, st, ev)
			want := "pending_fenced"
			if i == 10 {
				want = "dead"
			}
			if row.Status != want || row.Attempts != i {
				t.Fatalf("after own failure %d: %+v, want %s", i, row, want)
			}
		}
	})

	t.Run("a holding event delivered between the read and the settling is not named", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h1 := seedIncidentEventAt(t, st, "inc-a", 1, 3*time.Minute)
		h2 := seedIncidentEventAt(t, st, "inc-a", 2, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
		setOutbox(t, st, h1, `attempts = 1, next_attempt_at = now() + interval '20 seconds'`)
		setOutbox(t, st, h2, `attempts = 1, next_attempt_at = now() + interval '40 seconds'`)
		tok := claimDirect(t, st, ev)
		read, err := st.OutboxIncidentOrder(ctx, ev)
		if err != nil || !slices.Equal(earlierIDs(read), []string{h1, h2}) {
			t.Fatalf("read %v, %v; want both holding events", earlierIDs(read), err)
		}
		setOutbox(t, st, h1, `status = 'delivered'`) // between the read and the settling
		got, err := st.SettleHeldOutbox(ctx, ev, tok, 2, []string{h1, h2})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		wantErr := fmt.Sprintf(heldFmt, 2, h2, 2)
		if got.Outcome != domain.HeldWaiting || got.HoldingEvent != h2 || got.LastError != wantErr {
			t.Fatalf("settlement = %+v, want held naming %s: %s was delivered since the read", got, h2, h1)
		}
		if row := readOutboxRow(t, st, ev); !row.NextAt.Equal(readOutboxRow(t, st, h2).NextAt.Add(5 * time.Second)) {
			t.Fatalf("next_attempt_at %v: want h2's backoff end + 5 s, the delivered one counts for nothing", row.NextAt)
		}
	})

	t.Run("seq 0 when the payload carries none", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		h := seedIncidentEventAt(t, st, "inc-a", 0, 2*time.Minute)
		ev := seedIncidentEventAt(t, st, "inc-a", 0, time.Minute)
		setOutbox(t, st, h, `status = 'dead', attempts = 10`)
		tok := claimDirect(t, st, ev)
		got, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if want := fmt.Sprintf(heldDeadFmt, 1, h, 0); got.LastError != want || got.HoldingSeq != 0 {
			t.Fatalf("settlement = %+v, want %q", got, want)
		}
	})
}

// ---------------------------------------------------------------------------------------------------
// D6 — the replay of an incident's chain.

func TestReplayReleasesTheIncidentsDeadChain(t *testing.T) {
	seedDead := func(t *testing.T, st *Store, incident string, seq int64, ago time.Duration) string {
		id := seedIncidentEventAt(t, st, incident, seq, ago)
		setOutbox(t, st, id, `status = 'dead', attempts = 10, last_error = 'boom', next_attempt_at = now() + interval '1 hour'`)
		return id
	}
	for _, by := range []string{"the earlier", "the later"} {
		t.Run("by "+by, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			a1 := seedDead(t, st, "inc-a", 1, 3*time.Minute)
			a2 := seedDead(t, st, "inc-a", 2, 2*time.Minute)
			aDelivered := seedIncidentEventAt(t, st, "inc-a", 3, time.Minute)
			setOutbox(t, st, aDelivered, `status = 'delivered'`)
			b1 := seedDead(t, st, "inc-b", 1, 3*time.Minute)
			var mt string
			if err := st.pool.QueryRow(ctx, `
				INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
				VALUES ('monitor_transition', '{"incident":{"id":"inc-a"}}', 'dead', 10, 'boom') RETURNING id::text`).Scan(&mt); err != nil {
				t.Fatal(err)
			}
			named := a1
			if by == "the later" {
				named = a2
			}
			if n, err := st.ReplayDeadOutbox(ctx, named); err != nil || n != 2 {
				t.Fatalf("replay = %d, %v; want 2 — the named row and the rest of its chain", n, err)
			}
			for _, id := range []string{a1, a2} {
				if row := readOutboxRow(t, st, id); row.Status != "pending_fenced" || row.Attempts != 0 ||
					row.LastError != "" || row.Ahead > 0 {
					t.Fatalf("%s after replaying %s: %+v, want pending, attempts 0, due at once — one replay "+
						"releases the incident's chain", id, named, row)
				}
			}
			if row := readOutboxRow(t, st, aDelivered); row.Status != "delivered" {
				t.Fatalf("a delivered event of the incident became %s", row.Status)
			}
			for _, id := range []string{b1, mt} {
				if row := readOutboxRow(t, st, id); row.Status != "dead" {
					t.Fatalf("%s became %s: a replay reached another incident or another topic", id, row.Status)
				}
			}
		})
	}

	t.Run("a dead row of another topic is replayed alone", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		a1 := seedDead(t, st, "inc-a", 1, time.Minute)
		var mt, mt2 string
		for _, p := range []*string{&mt, &mt2} {
			if err := st.pool.QueryRow(ctx, `
				INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
				VALUES ('monitor_transition', '{"incident":{"id":"inc-a"}}', 'dead', 10, 'boom') RETURNING id::text`).Scan(p); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := st.ReplayDeadOutbox(ctx, mt); err != nil || n != 1 {
			t.Fatalf("replay = %d, %v; want 1 — the named row alone", n, err)
		}
		if row := readOutboxRow(t, st, mt); row.Status != "pending" || row.Attempts != 0 {
			t.Fatalf("the named row: %+v, want pending, attempts 0", row)
		}
		for _, id := range []string{a1, mt2} {
			if row := readOutboxRow(t, st, id); row.Status != "dead" {
				t.Fatalf("%s became %s: a replay of another topic is of the row alone", id, row.Status)
			}
		}
	})

	t.Run("an incident_event naming no incident is replayed alone", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		e1 := seedDead(t, st, "", 1, 2*time.Minute)
		e2 := seedDead(t, st, "", 2, time.Minute)
		var noIncident string
		if err := st.pool.QueryRow(ctx, `
			INSERT INTO outbox_events (topic, payload, status, attempts, last_error)
			VALUES ('incident_event', '{"event":"incident.updated","seq":3}', 'dead', 10, 'boom') RETURNING id::text`).Scan(&noIncident); err != nil {
			t.Fatal(err)
		}
		if n, err := st.ReplayDeadOutbox(ctx, e1); err != nil || n != 1 {
			t.Fatalf("replay = %d, %v; want 1 — the named row alone", n, err)
		}
		if row := readOutboxRow(t, st, e1); row.Status != "pending_fenced" {
			t.Fatalf("the named row: %+v, want pending", row)
		}
		for _, id := range []string{e2, noIncident} {
			if row := readOutboxRow(t, st, id); row.Status != "dead" {
				t.Fatalf("%s became %s: an empty incident id matches no other row", id, row.Status)
			}
		}
		if _, err := st.ReplayDeadOutbox(ctx, noIncident); err != nil {
			t.Fatalf("replay a payload without an incident: %v", err)
		}
		if row := readOutboxRow(t, st, e2); row.Status != "dead" {
			t.Fatalf("e2 became %s after replaying a row with no incident", row.Status)
		}
	})

	t.Run("a row that is not dead is not found and releases nothing", func(t *testing.T) {
		st, ctx := outboxTestStore(t)
		a1 := seedDead(t, st, "inc-a", 1, 2*time.Minute)
		a2 := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute) // pending
		if _, err := st.ReplayDeadOutbox(ctx, a2); !errors.Is(err, ErrNotFound) {
			t.Fatalf("replay of a pending row = %v, want ErrNotFound", err)
		}
		if row := readOutboxRow(t, st, a1); row.Status != "dead" {
			t.Fatalf("a replay of a pending row released %s (%s)", a1, row.Status)
		}
	})
}

// ---------------------------------------------------------------------------------------------------
// FR-048 D5/D6 together: a replay and a held settling are serialised. Without that, a replay that
// commits after a settling's snapshot leaves the later event parked dead behind a holding event that
// is pending again — stranded, its sentence naming an id that is no longer dead.

// waitBlockedOrDone polls until a session waits on the outbox replay lock, or until done delivers. It
// reports which: true for a waiter seen. No sleeps stand in for an ordering.
func waitBlockedOrDone[T any](t *testing.T, st *Store, done <-chan T) (blocked bool, got T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case got = <-done:
			return false, got
		default:
		}
		var waiters int
		if err := st.pool.QueryRow(t.Context(), `
			SELECT count(*) FROM pg_locks
			 WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
			   AND classid::bigint = ($1::bigint >> 32) AND objid::bigint = ($1::bigint & 4294967295)
			   -- This test's database only, and never this polling session: a waiter in another
			   -- test database on the same server is not the one this test is waiting for.
			   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			   AND pid <> pg_backend_pid()`,
			outboxReplayLockKey).Scan(&waiters); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiters > 0 {
			return true, got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("neither a waiter on the replay lock nor a result within 15 s")
	return false, got
}

type settleResult struct {
	s   domain.HeldSettlement
	err error
}

func TestAHeldSettlingWaitsForAReplayInFlight(t *testing.T) {
	st, ctx := outboxTestStore(t)
	heldSettlingWaitsForAReplayInFlight(t, st, ctx)
}

func heldSettlingWaitsForAReplayInFlight(t *testing.T, st *Store, ctx context.Context) {
	t.Helper()
	h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
	ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
	setOutbox(t, st, h, `status = 'dead', attempts = 10, last_error = 'boom'`)
	tok := claimDirect(t, st, ev)

	// The replay of the dead holding event, in flight: its statement ran, it has not committed. It saw
	// ev pending, so ev is not in its chain.
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	if n, err := replayDeadOutboxTx(ctx, tx, h); err != nil || n != 1 {
		t.Fatalf("replay in flight: n=%d err=%v, want the holding event alone", n, err)
	}

	done := make(chan settleResult, 1)
	go func() {
		s, err := st.SettleHeldOutbox(ctx, ev, tok, 1, []string{h})
		done <- settleResult{s, err}
	}()
	blocked, r := waitBlockedOrDone(t, st, done)
	if !blocked {
		t.Errorf("the settling did not wait for the replay in flight: it settled %+v (err %v) from a "+
			"snapshot in which the holding event is still dead", r.s, r.err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the replay: %v", err)
	}
	if blocked {
		r = <-done
	}
	if r.err != nil {
		t.Fatalf("settle: %v", r.err)
	}
	if r.s.Outcome != domain.HeldWaiting || r.s.HoldingEvent != h {
		t.Errorf("settlement after the replay = %+v, want held naming %s, which is pending again", r.s, h)
	}
	if row, hRow := readOutboxRow(t, st, ev), readOutboxRow(t, st, h); row.Status != "pending_fenced" || row.Token != nil {
		t.Fatalf("the later event = %+v while its holding event is %s: want pending and unclaimed, not "+
			"stranded dead behind a row that is no longer dead", row, hRow.Status)
	}
}

func TestAReplayWaitsForAHeldSettlingInFlight(t *testing.T) {
	for _, all := range []bool{false, true} {
		name := "ReplayDeadOutbox"
		if all {
			name = "ReplayAllDeadOutbox"
		}
		t.Run(name, func(t *testing.T) {
			st, ctx := outboxTestStore(t)
			replayWaitsForAHeldSettlingInFlight(t, st, ctx, all)
		})
	}
}

func replayWaitsForAHeldSettlingInFlight(t *testing.T, st *Store, ctx context.Context, all bool) {
	t.Helper()
	h := seedIncidentEventAt(t, st, "inc-a", 1, 2*time.Minute)
	ev := seedIncidentEventAt(t, st, "inc-a", 2, time.Minute)
	setOutbox(t, st, h, `status = 'dead', attempts = 10, last_error = 'boom'`)
	tok := claimDirect(t, st, ev)

	// The settling in flight: it parked ev dead behind h and has not committed.
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	s, err := settleHeldOutboxTx(ctx, tx, ev, tok, 1, []string{h})
	if err != nil || s.Outcome != domain.HeldDead {
		t.Fatalf("settling in flight = %+v, %v; want dead", s, err)
	}

	done := make(chan error, 1)
	go func() {
		if all {
			_, err := st.ReplayAllDeadOutbox(ctx)
			done <- err
			return
		}
		_, err := st.ReplayDeadOutbox(ctx, h)
		done <- err
	}()
	blocked, replayErr := waitBlockedOrDone(t, st, done)
	if !blocked {
		t.Errorf("the replay did not wait for the settling in flight (err %v): its snapshot "+
			"missed the event being parked dead", replayErr)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the settling: %v", err)
	}
	if blocked {
		replayErr = <-done
	}
	if replayErr != nil {
		t.Fatalf("replay: %v", replayErr)
	}
	for _, id := range []string{h, ev} {
		if row := readOutboxRow(t, st, id); row.Status != "pending_fenced" || row.Attempts != 0 {
			t.Fatalf("%s after the replay = %+v, want pending, attempts 0: the replay released "+
				"the chain including the event the settling parked dead", id, row)
		}
	}
}

// TestTheReplayLockHoldsUnderARepeatableReadDefault: the lock orders the two sides only because each
// statement takes its snapshot AFTER the lock is granted, which is READ COMMITTED's rule. A server or
// database whose `default_transaction_isolation` is `repeatable read` takes the transaction's snapshot
// at its first statement — the lock statement itself, before the wait — and the strand reopens. So the
// three transactions pin READ COMMITTED, and both interleavings hold on a pool whose sessions default to
// repeatable read.
func TestTheReplayLockHoldsUnderARepeatableReadDefault(t *testing.T) {
	t.Run("a held settling waits for a replay in flight", func(t *testing.T) {
		st, ctx := outboxTestStoreRepeatableRead(t)
		heldSettlingWaitsForAReplayInFlight(t, st, ctx)
	})
	for _, all := range []bool{false, true} {
		name := "ReplayDeadOutbox waits for a held settling in flight"
		if all {
			name = "ReplayAllDeadOutbox waits for a held settling in flight"
		}
		t.Run(name, func(t *testing.T) {
			st, ctx := outboxTestStoreRepeatableRead(t)
			replayWaitsForAHeldSettlingInFlight(t, st, ctx, all)
		})
	}
}

// outboxTestStoreRepeatableRead is outboxTestStore's database, migrated and emptied, opened by a second
// store whose every session defaults to REPEATABLE READ (a runtime parameter of the DSN).
func outboxTestStoreRepeatableRead(t *testing.T) (*Store, context.Context) {
	t.Helper()
	_, ctx := outboxTestStore(t)
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	q := u.Query()
	q.Set("default_transaction_isolation", "repeatable read")
	u.RawQuery = q.Encode()
	st, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open with a repeatable-read default: %v", err)
	}
	t.Cleanup(st.Close)
	var level string
	if err := st.pool.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&level); err != nil || level != "repeatable read" {
		t.Fatalf("default_transaction_isolation = %q (%v), want repeatable read", level, err)
	}
	return st, ctx
}

func TestTheOutboxReplayLockKeyIsItsOwnSlot(t *testing.T) {
	const schedulerLeaderKey int64 = 0x6365726269780001 // internal/scheduler advisoryLockKey
	for name, k := range map[string]int64{
		"scheduler leadership": schedulerLeaderKey, "migrations": migrateLockKey,
		"gate maintenance": GateMaintenanceLockKey, "audit retention": AuditRetentionMaintenanceLockKey,
	} {
		if k == outboxReplayLockKey {
			t.Fatalf("the outbox replay lock shares advisory key %#x with %s", k, name)
		}
	}
	if outboxReplayLockKey != 0x6365726269780005 {
		t.Fatalf("outbox replay key %#x is not slot 5 of the cerbix namespace", outboxReplayLockKey)
	}
}
