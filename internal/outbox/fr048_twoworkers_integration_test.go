package outbox

// FR-048 I13 (docs/specs/func-incident-order-per-target.md §6, "two workers with the stops of I13"):
// worker A retries the earlier event while worker B delivers the later one, each through its own
// wrapper over the real store that stops it at a named point until the test lets it go. Every stop is a
// pair of channels — reached, release — so the interleaving is the test's, never the scheduler's.
//
// The time a worker spends stopped after its claim is the test's, not the worker's: the stop at
// stopClaimed gives the claim back its lease for the time it waited (holdLease), so how long the other
// side takes before the test lets B go never spends E2's delivery budget.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// The named points a worker can be stopped at.
const (
	stopClaimed = "claimed" // ClaimDueOutbox returned the event
	stopRead    = "read"    // D8's read of the event returned: immediately before its fan-out
	stopRecord  = "record"  // RecordOutboxDelivery of (event, key) was called, before it writes
	stopMark    = "mark"    // MarkOutboxDelivered of the event was called, before it settles
	stopSettle  = "settle"  // SettleHeldOutbox of the event was called, before it settles
)

type fr048Gate struct {
	event, key       string
	reached, release chan struct{}
	fired            bool
	once             sync.Once
}

// open lets the stopped worker go on; once.
func (g *fr048Gate) open() { g.once.Do(func() { close(g.release) }) }

// fr048Stops is outbox.Store over the real store for ONE worker: at a point armed for an event (and,
// for stopRecord, a key) the worker signals reached and waits for release, once. refuseRecord makes the
// record write of (event, key) fail without writing.
type fr048Stops struct {
	*store.Store
	t            *testing.T
	dsn          string // the rig's database, for holdLease's own connection
	mu           sync.Mutex
	gates        map[string]*fr048Gate
	all          []*fr048Gate
	refuseRecord map[string]bool
	// claims counts the claims between their stop at stopClaimed and the end of their holdLease, so the
	// test's end can wait for them: holdLease reports through t, which must not be used after the test
	// has completed. ending, under mu, says the end has begun and no claim is counted any more.
	claims sync.WaitGroup
	ending bool
}

// newFR048Stops opens every stop at the test's end, so a failed test leaves no worker waiting, and then
// waits for every claim the opening let go to finish its holdLease, so none reports after the test.
func newFR048Stops(t *testing.T, st *store.Store, dsn string) *fr048Stops {
	s := &fr048Stops{Store: st, t: t, dsn: dsn, gates: map[string]*fr048Gate{}, refuseRecord: map[string]bool{}}
	t.Cleanup(func() {
		s.mu.Lock()
		s.ending = true
		for _, g := range s.all {
			g.open()
		}
		s.mu.Unlock()
		s.claims.Wait()
	})
	return s
}

// arm sets a stop and returns it.
func (s *fr048Stops) arm(point, event, key string) *fr048Gate {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &fr048Gate{event: event, key: key, reached: make(chan struct{}), release: make(chan struct{})}
	s.gates[point] = g
	s.all = append(s.all, g)
	return g
}

// at stops the worker if the point is armed for (event, key), and returns how long it was stopped: 0
// when it did not stop.
func (s *fr048Stops) at(point, event, key string) time.Duration {
	s.mu.Lock()
	g := s.gates[point]
	if g == nil || g.fired || g.event != event || (g.key != "" && g.key != key) {
		s.mu.Unlock()
		return 0
	}
	g.fired = true
	s.mu.Unlock()
	stopped := time.Now()
	close(g.reached)
	<-g.release
	return time.Since(stopped)
}

func (s *fr048Stops) ClaimDueOutbox(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	evs, err := s.Store.ClaimDueOutbox(ctx, limit)
	for i := range evs {
		s.mu.Lock()
		if s.ending {
			s.mu.Unlock()
			break
		}
		s.claims.Add(1)
		s.mu.Unlock()
		if waited := s.at(stopClaimed, evs[i].ID, ""); waited > 0 {
			s.holdLease(ctx, &evs[i], waited)
		}
		s.claims.Done()
	}
	return evs, err
}

// holdLease gives a claim back the lease it spent stopped: the row's lease in the database, guarded by
// the claim token, and the claim's LeaseUntil the worker budgets its delivery by, both moved on by the
// time waited. The worker then goes on with the budget it had when it reached the stop, however long
// the test kept it there, and no other claim can take the row in the meantime.
//
// A worker whose context has ended — the test is over — has no lease to keep: holdLease then returns
// without a word, also when the end comes while it works.
func (s *fr048Stops) holdLease(ctx context.Context, e *domain.OutboxEvent, waited time.Duration) {
	if ctx.Err() != nil {
		return
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		if ctx.Err() == nil {
			s.t.Errorf("hold the lease of %s: connect: %v", e.ID, err)
		}
		return
	}
	defer conn.Close(context.Background()) //nolint:errcheck // a test connection
	tag, err := conn.Exec(ctx, `UPDATE outbox_events SET next_attempt_at = next_attempt_at + $3::interval
		 WHERE id = $1 AND claim_token = $2`, e.ID, e.ClaimToken, fmt.Sprintf("%d microseconds", waited.Microseconds()))
	if err != nil && ctx.Err() != nil {
		return
	}
	if err != nil || tag.RowsAffected() != 1 {
		s.t.Errorf("hold the lease of %s: %v (%d rows): the claim was lost while the worker was stopped", e.ID, err, tag.RowsAffected())
		return
	}
	e.LeaseUntil = e.LeaseUntil.Add(waited)
}

func (s *fr048Stops) OutboxIncidentOrder(ctx context.Context, eventID string) (domain.IncidentOrderRead, error) {
	read, err := s.Store.OutboxIncidentOrder(ctx, eventID)
	s.at(stopRead, eventID, "")
	return read, err
}

func (s *fr048Stops) OutboxDeliveredTargets(ctx context.Context, eventID string) (domain.DeliveredTargets, error) {
	set, err := s.Store.OutboxDeliveredTargets(ctx, eventID)
	s.at(stopRead, eventID, "")
	return set, err
}

func (s *fr048Stops) RecordOutboxDelivery(ctx context.Context, eventID string, kind domain.DeliveryTargetKind, key string) error {
	s.mu.Lock()
	refuse := s.refuseRecord[eventID+"|"+key]
	s.mu.Unlock()
	if refuse {
		return errors.New("record refused")
	}
	s.at(stopRecord, eventID, key)
	return s.Store.RecordOutboxDelivery(ctx, eventID, kind, key)
}

func (s *fr048Stops) MarkOutboxDelivered(ctx context.Context, id, token string) (bool, error) {
	s.at(stopMark, id, "")
	return s.Store.MarkOutboxDelivered(ctx, id, token)
}

func (s *fr048Stops) SettleHeldOutbox(ctx context.Context, id, token string, held int, holding []string) (domain.HeldSettlement, error) {
	s.at(stopSettle, id, "")
	return s.Store.SettleHeldOutbox(ctx, id, token, held, holding)
}

// fr048Pair is the rig with workers A and B, each over its own fr048Stops, and the incident's events
// E1 and E2 (see newFR048Pair).
type fr048Pair struct {
	r      *fr048Rig
	a, b   *fr048Stops
	wa, wb *Worker
	e1, e2 string
}

// newFR048Pair: webhooks bad (refusing) and good, subscriber s (refusing); E1's first attempt fails at
// bad and s; E2 is enqueued and due. Neither worker has run E2.
func newFR048Pair(t *testing.T) *fr048Pair {
	t.Helper()
	r := newFR048Rig(t)
	r.webhook("bad", false)
	r.webhook("good", false)
	r.subscriber(fr048Sub)
	r.rx.setRefuse("bad", true)
	r.rx.setRefuse(fr048Sub, true)
	p := &fr048Pair{r: r, a: newFR048Stops(t, r.p.st, r.p.dsn), b: newFR048Stops(t, r.p.st, r.p.dsn)}
	p.wa, p.wb = r.worker(p.a, r.p.st), r.worker(p.b, r.p.st)
	p.e1 = r.enqueue(r.event(domain.EventIncidentOpened, 1, nil))
	p.wa.drain(r.ctx())
	if w := r.row(p.e1); !w.pending() || w.dueNow {
		t.Fatalf("E1 after its first attempt: %+v; want pending in its backoff", w)
	}
	p.e2 = r.enqueue(r.event(domain.EventIncidentResolved, 2, nil))
	return p
}

// run starts a drain of w and returns a channel closed when it ends.
func (p *fr048Pair) run(w *Worker) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.drain(p.r.ctx())
	}()
	return done
}

// reach waits until the worker reaches the stop, and fails the test if its drain ends without reaching
// it.
func reach(t *testing.T, g *fr048Gate, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-g.reached:
	case <-done:
		t.Fatalf("the worker's drain ended without reaching %s", what)
	}
}

// answer lets the earlier event through at its retry: bad and the subscriber accept, E1 is due.
func (p *fr048Pair) answer() {
	p.r.rx.setRefuse("bad", false)
	p.r.rx.setRefuse(fr048Sub, false)
	p.r.due(p.e1)
}

// finish delivers whatever is left, both events, and checks the order at every receiver.
func (p *fr048Pair) finish(t *testing.T) {
	t.Helper()
	p.answer()
	for i := 0; i < 4; i++ {
		p.r.due(p.e1)
		p.r.due(p.e2)
		p.wa.drain(p.r.ctx())
	}
	for _, id := range []string{p.e1, p.e2} {
		if w := p.r.row(id); w.status != "delivered" {
			t.Fatalf("%s: %+v; want delivered in the end", id, w)
		}
	}
	for _, name := range []string{"bad", "good", fr048Sub} {
		if got := p.r.rx.accepted(name); !sameSeqs(got, seqs(1, 2)) {
			t.Fatalf("%s accepted %v; want E1, then E2", name, got)
		}
	}
	p.r.rx.inOrder(t, 1, 2)
}

// I13, the first four stops: B claims E2 while E1 is in its backoff and stops; E1 becomes due and A
// claims it and stops at the point; B delivers E2; A goes on. No receiver sees E2 first.
func TestTwoWorkersNeverSendTheLaterEventFirst(t *testing.T) {
	for _, c := range []struct {
		name   string
		point  string
		key    string // stopRecord's target: "bad" → its id
		refuse bool   // the record of E1 at bad is refused, and A stops at stopMark
	}{
		{"before the earlier one's send", stopRead, "", false},
		{"between the receiver's acceptance and the record's write", stopRecord, "bad", false},
		{"between the record and MarkOutboxDelivered", stopMark, "", false},
		{"with the record's write refused", stopMark, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newFR048Pair(t)
			r := p.r
			gb := p.b.arm(stopClaimed, p.e2, "")
			bDone := p.run(p.wb)
			reach(t, gb, bDone, "E2's claim") // B holds E2's claim; E1 is in its backoff

			p.answer()
			key := ""
			if c.key != "" {
				key = r.hookIDs[c.key]
			}
			ga := p.a.arm(c.point, p.e1, key)
			if c.refuse {
				p.a.mu.Lock()
				p.a.refuseRecord[p.e1+"|"+r.hookIDs["bad"]] = true
				p.a.mu.Unlock()
			}
			aDone := p.run(p.wa)
			reach(t, ga, aDone, c.point) // A holds E1's retry at the point

			gb.open()
			<-bDone // B delivered E2 — or held what it had to
			// D4: the worst a race does is hold a target for one more attempt. Only with E1's records
			// already written does B send E2 to bad and the subscriber at once.
			w := r.row(p.e2)
			if c.point == stopMark && !c.refuse {
				if w.status != "delivered" {
					t.Fatalf("E2 after B's attempt: %+v; want delivered — every target had E1's record", w)
				}
			} else if !w.pending() || w.lastErr != heldSentence(2, p.e1, 1) {
				t.Fatalf("E2 after B's attempt: %+v; want held for bad and the subscriber, %q", w, heldSentence(2, p.e1, 1))
			}
			ga.open()
			<-aDone
			if w := r.row(p.e1); w.status != "delivered" {
				t.Fatalf("E1: %+v; want delivered by A", w)
			}
			r.rx.inOrder(t, 1, 2)
			p.finish(t)
		})
	}
}

// I13, the last three stops: B reads E2's earlier events and holds, and stops before it settles; E1 is
// then delivered, or dead, or replayed. E2 ends pending and due with an empty last_error, dead, and
// held respectively — never dead behind a delivered event.
func TestTheSettlingDecidesByTheHoldingEventsStateNotTheRead(t *testing.T) {
	for _, c := range []string{"delivered", "dead", "replayed"} {
		t.Run("E1 "+c+" between the read and the settling", func(t *testing.T) {
			p := newFR048Pair(t)
			r := p.r
			switch c {
			case "dead":
				r.kill(p.e1)
			case "replayed":
				r.kill(p.e1)
				r.due(p.e1)
				p.wa.drain(r.ctx())
				if w := r.row(p.e1); w.status != "dead" {
					t.Fatalf("E1: %+v; want dead before B's read", w)
				}
			}
			gb := p.b.arm(stopSettle, p.e2, "")
			bDone := p.run(p.wb)
			reach(t, gb, bDone, "E2's settling as held") // B read E2's earlier events, held bad and the subscriber, and waits to settle

			switch c {
			case "delivered":
				p.answer()
				p.wa.drain(r.ctx())
				if w := r.row(p.e1); w.status != "delivered" {
					t.Fatalf("E1: %+v; want delivered", w)
				}
			case "dead":
				r.due(p.e1)
				p.wa.drain(r.ctx())
				if w := r.row(p.e1); w.status != "dead" {
					t.Fatalf("E1: %+v; want dead", w)
				}
			case "replayed":
				if _, err := r.p.st.ReplayDeadOutbox(r.ctx(), p.e1, fixtureAuditActor); err != nil {
					t.Fatal(err)
				}
			}
			gb.open()
			<-bDone

			w := r.row(p.e2)
			switch c {
			case "delivered":
				if !w.pending() || !w.dueNow || w.lastErr != "" || w.attempts != 0 {
					t.Fatalf("E2: %+v; want pending and due with an empty last_error — what held it has ended", w)
				}
			case "dead":
				if w.status != "dead" || w.lastErr != deadSentence(2, p.e1, 1) {
					t.Fatalf("E2: %+v; want dead, %q", w, deadSentence(2, p.e1, 1))
				}
			case "replayed":
				if !w.pending() || w.dueNow || w.lastErr != heldSentence(2, p.e1, 1) {
					t.Fatalf("E2: %+v; want held, %q", w, heldSentence(2, p.e1, 1))
				}
			}
			r.rx.inOrder(t, 1, 2)
			if c == "dead" {
				if _, err := r.p.st.ReplayDeadOutbox(r.ctx(), p.e2, fixtureAuditActor); err != nil {
					t.Fatal(err)
				}
			}
			p.finish(t)
		})
	}
}

// I13, two holding events: E1 and E2 both hold bad; B reads E3's earlier events and stops before it
// settles; E1 is delivered meanwhile. The sentence names E2, the one still pending — never the one
// delivered since the read.
func TestTheSentenceNamesAHoldingEventThatIsStillUnfinished(t *testing.T) {
	p := newFR048Pair(t)
	r := p.r
	p.wa.drain(r.ctx()) // E2's first attempt: held by E1 at bad and the subscriber
	if w := r.row(p.e2); w.lastErr != heldSentence(2, p.e1, 1) {
		t.Fatalf("E2: %+v; want held by E1", w)
	}
	e3 := r.enqueue(r.event(domain.EventIncidentUpdated, 3, nil))
	gb := p.b.arm(stopSettle, e3, "")
	bDone := p.run(p.wb)
	reach(t, gb, bDone, "E3's settling as held")

	p.answer()
	p.wa.drain(r.ctx())
	if w := r.row(p.e1); w.status != "delivered" {
		t.Fatalf("E1: %+v; want delivered", w)
	}
	gb.open()
	<-bDone
	if w := r.row(e3); !w.pending() || w.lastErr != heldSentence(2, p.e2, 2) {
		t.Fatalf("E3: %+v; want held naming E2, %q", w, heldSentence(2, p.e2, 2))
	}
	r.rx.inOrder(t, 1, 2, 3)
}
