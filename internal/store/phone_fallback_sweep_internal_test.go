package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §5.4, §6.3, PLAN L15, owner answers O1 and O2 — the store's half of a fallback sent from
// outside the outbox: which rows the leader's sweep finds (handed, owed a message, no outbox attempt
// coming back to them, aged past the margin, inside the window, not held), a FINAL claim that never takes
// a row whose event is still pending or leased and records a failure as spent, and the source a message
// is rendered from (the row's event, a voice retry's parent's, a purged one, the incident's reference).
// The sweep racing the deletion of a project, a phone channel or a fallback raises no 40P01. DB-gated.

// outboxEvent writes an outbox row of topic with payload and status, and returns its id.
func (w fallbackWorld) outboxEvent(t *testing.T, topic, status string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO outbox_events (topic, payload, status) VALUES ($1, $2, $3)
		RETURNING id::text`, topic, raw, status).Scan(&id); err != nil {
		t.Fatalf("outbox event: %v", err)
	}
	return id
}

// aged sets the row's updated_at (and created_at, never later than it) back by age.
func (w fallbackWorld) aged(t *testing.T, id string, age time.Duration) {
	t.Helper()
	w.exec(t, `UPDATE phone_deliveries SET updated_at = now() - make_interval(secs => $2),
		       created_at = LEAST(created_at, now() - make_interval(secs => $2)) WHERE id = $1`, id, age.Seconds())
}

// retryChild writes a voice parent of event (its first call) for channel and its retry child closed
// with reason, and returns the child's id.
func (w fallbackWorld) retryChild(t *testing.T, event, channel, reason string) (parent, child string) {
	t.Helper()
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, kind, alert_kind, reason)
		VALUES ($1, $2, NULLIF($3, '')::uuid, 'voice', 'escalation_step', 'sent') RETURNING id::text`,
		w.project, channel, event).Scan(&parent); err != nil {
		t.Fatalf("parent: %v", err)
	}
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, kind, alert_kind, reason, retry_of)
		VALUES ($1, $2, 'voice', 'escalation_step', $3, $4) RETURNING id::text`,
		w.project, channel, reason, parent).Scan(&child); err != nil {
		t.Fatalf("child: %v", err)
	}
	return parent, child
}

func (w fallbackWorld) due(t *testing.T, limit int) []domain.PhoneFallbackDue {
	t.Helper()
	got, err := w.st.DuePhoneFallbacks(w.ctx, limit)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	return got
}

func dueIDs(due []domain.PhoneFallbackDue) []string {
	var out []string
	for _, d := range due {
		out = append(out, d.ID)
	}
	return out
}

// The sweep finds exactly the rows no outbox attempt will come back to (L15), each with the fallback its
// channel names now and whether that one is live, in id order, at most the limit, skipping a row another
// transaction holds.
func TestDuePhoneFallbacksFindsWhatNoAttemptComesBackTo(t *testing.T) {
	w := newFallbackWorld(t)
	off := w.textChannel(t, "off")
	w.exec(t, `UPDATE notification_channels SET enabled = false WHERE id = $1`, off)
	ann := w.phone(t, "Ann", w.slack)
	bob := w.phone(t, "Bob", "")
	cat := w.phone(t, "Cat", off)
	dan := w.phone(t, "Dan", "")
	w.exec(t, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, dan, ann) // a phone channel, by SQL
	old := domain.PhoneFallbackSweepMargin + time.Minute
	step := domain.EscalationStepAlert{IncidentID: "i1", Step: 1, ChannelIDs: []string{ann}}
	dead := w.outboxEvent(t, domain.TopicEscalationStep, "dead", step)
	delivered := w.outboxEvent(t, domain.TopicEscalationStep, "delivered", step)
	pending := w.outboxEvent(t, domain.TopicEscalationStep, "pending", step)
	fenced := w.outboxEvent(t, domain.TopicEscalationStep, "pending_fenced", step)

	want := map[string]domain.PhoneFallbackDue{}
	expect := func(id, channel, event, fallback string, live bool) {
		want[id] = domain.PhoneFallbackDue{ID: id, ProjectID: w.project, ChannelID: channel, OutboxEventID: event,
			FallbackChannelID: fallback, FallbackLive: live}
	}
	row := func(event, channel, reason string) string {
		id := w.delivery(t, event, channel, reason)
		w.aged(t, id, old)
		return id
	}
	// Due: a voice retry's row; a purged event's; a dead event's, never judged or failed by the outbox;
	// a delivered event's whose sender died after closing it; a claim gone stale; every handed reason.
	_, child := w.retryChild(t, "", ann, domain.PhoneReasonStormLimited)
	w.aged(t, child, old)
	expect(child, ann, "", w.slack, true)
	purged := w.event(t)
	expect(row(purged, ann, domain.PhoneReasonOutcomeUnknown), ann, purged, w.slack, true)
	expect(row(dead, ann, domain.PhoneReasonQuotaExceeded), ann, dead, w.slack, true)
	failed := row(dead, bob, domain.PhoneReasonProviderRejected)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'failed' WHERE id = $1`, failed)
	expect(failed, bob, dead, "", false)
	expect(row(delivered, cat, domain.PhoneReasonQuietHoursDeferred), cat, delivered, off, false)
	staleClaim := row(delivered, dan, domain.PhoneReasonTelephonyDisabled)
	w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() - make_interval(secs => $2) WHERE id = $1`,
		staleClaim, (domain.PhoneFallbackClaimStaleAfter + time.Second).Seconds())
	expect(staleClaim, dan, delivered, ann, false)
	for _, reason := range domain.PhoneFallbackReasons() {
		ev := w.event(t)
		expect(row(ev, ann, reason), ann, ev, w.slack, true)
	}

	// Not due: an event an attempt will come back to; a fresh claim; a failure that was final (spent); a
	// row judged already; a reason not handed over; a row changed within the margin; one older than the
	// window.
	row(pending, ann, domain.PhoneReasonStormLimited)
	row(fenced, bob, domain.PhoneReasonStormLimited)
	fresh := row(w.event(t), ann, domain.PhoneReasonStormLimited)
	w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() WHERE id = $1`, fresh)
	spent := row(w.event(t), ann, domain.PhoneReasonStormLimited)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'failed', fallback_claimed_at = now() - interval '1 hour' WHERE id = $1`, spent)
	for _, status := range []string{"none", "unavailable"} {
		id := row(w.event(t), ann, domain.PhoneReasonStormLimited)
		w.exec(t, `UPDATE phone_deliveries SET fallback_status = $2 WHERE id = $1`, id, status)
	}
	judged := row(w.event(t), ann, domain.PhoneReasonStormLimited)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'delivered', fallback_channel_id = $2 WHERE id = $1`, judged, w.slack)
	for _, reason := range []string{domain.PhoneReasonSent, domain.PhoneReasonProviderUnreachable, domain.PhoneReasonNotDeliverable,
		domain.PhoneReasonSending, domain.PhoneReasonIncidentSettled} {
		row(w.event(t), ann, reason)
	}
	w.delivery(t, w.event(t), ann, domain.PhoneReasonStormLimited) // just written: the closer hands it
	ancient := row(w.event(t), ann, domain.PhoneReasonStormLimited)
	w.aged(t, ancient, domain.PhoneFallbackSweepWindow+time.Minute)

	got := w.due(t, 1000)
	ids := dueIDs(got)
	if len(got) != len(want) {
		t.Fatalf("due %d rows; want %d:\n got %+v", len(got), len(want), got)
	}
	for _, d := range got {
		if want[d.ID] != d {
			t.Fatalf("due %+v; want %+v", d, want[d.ID])
		}
	}
	// The limit: the same order, cut at the limit or at the end of the event it falls in.
	if limited := w.due(t, 3); len(limited) < 3 || len(limited) > 4 ||
		strings.Join(dueIDs(limited), ",") != strings.Join(ids[:len(limited)], ",") {
		t.Fatalf("limit 3: %v; want the first three (or four, to its event's end) of %v", dueIDs(limited), ids)
	}

	// A row another transaction holds is skipped, not waited for.
	tx, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(w.ctx) //nolint:errcheck
	if _, err := tx.Exec(w.ctx, `SELECT 1 FROM phone_deliveries WHERE id = $1 FOR UPDATE`, ids[0]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	held, err := w.st.DuePhoneFallbacks(ctx, 1000)
	if err != nil {
		t.Fatalf("due while a row is held: %v", err)
	}
	if len(held) != len(want)-1 || held[0].ID == ids[0] {
		t.Fatalf("due while %s is held: %v", ids[0], dueIDs(held))
	}
}

// A FINAL claim (a voice retry's, the sweep's) leaves alone a row whose event an attempt will come back
// to; a failure it records is spent — `failed` with the claim's time kept — which no later final claim
// takes and which keeps nobody busy; a delivered one is recorded as any other. An outbox attempt of a
// replayed event may still redo a spent row.
func TestPhoneFallbackFinalClaim(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	bob := w.phone(t, "Bob", w.slack)
	step := domain.EscalationStepAlert{IncidentID: "i1", Step: 1, ChannelIDs: []string{ann, bob}}
	final := func(ids ...string) domain.PhoneFallbackClaimInput {
		return domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: w.slack, FallbackLive: true,
			DeliveryIDs: ids, Final: true}
	}

	for _, status := range []string{"pending", "pending_fenced"} {
		ev := w.outboxEvent(t, domain.TopicEscalationStep, status, step)
		id := w.delivery(t, ev, ann, domain.PhoneReasonStormLimited)
		if c := w.claim(t, final(id)); len(c.Claimed) != 0 || len(c.Rows) != 0 || c.Busy {
			t.Fatalf("a final claim took a row of a %s event: %+v", status, c)
		}
		if r := w.fb(t, id); r != (fbRow{}) {
			t.Fatalf("a final claim wrote on a %s event's row: %+v", status, r)
		}
		// The event's own attempt still claims it (not final).
		if c := w.claim(t, w.input(ev, w.slack, true, ann)); len(c.Claimed) != 1 {
			t.Fatalf("the outbox's claim of a %s event: %+v", status, c)
		}
	}

	for _, status := range []string{"dead", "delivered", ""} {
		t.Run("event "+status, func(t *testing.T) {
			ev := w.event(t) // purged
			if status != "" {
				ev = w.outboxEvent(t, domain.TopicEscalationStep, status, step)
			}
			a := w.delivery(t, ev, ann, domain.PhoneReasonQuotaExceeded)
			b := w.delivery(t, ev, bob, domain.PhoneReasonQuietHoursDeferred)
			c := w.claim(t, final(a, b))
			if !c.Final || len(c.Claimed) != 2 || c.Busy {
				t.Fatalf("final claim: %+v", c)
			}
			if busy := w.claim(t, final(a)); !busy.Busy {
				t.Fatalf("a second final claim while the first is fresh: %+v; want busy", busy)
			}
			if err := w.st.FinishPhoneFallback(w.ctx, c, false); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{a, b} {
				if r := w.fb(t, id); r.status != domain.PhoneFallbackFailed || !r.claimed || r.channel != "" {
					t.Fatalf("a final failure: %+v; want failed and spent", r)
				}
			}
			// Spent: no final claim takes it again, however old the claim, and it keeps nobody busy.
			w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() - interval '1 hour' WHERE id = ANY($1::uuid[])`,
				[]string{a, b})
			if again := w.claim(t, final(a, b)); len(again.Claimed) != 0 || again.Busy {
				t.Fatalf("a spent row was claimed again: %+v", again)
			}
			w.aged(t, a, domain.PhoneFallbackSweepMargin+time.Minute)
			for _, d := range w.due(t, 1000) {
				if d.ID == a {
					t.Fatalf("the sweep found a spent row")
				}
			}
			w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() WHERE id = $1`, b)
			replay := w.claim(t, w.input(ev, w.slack, true, ann, bob))
			if replay.Busy || len(replay.Claimed) != 2 {
				t.Fatalf("an outbox attempt of a replayed event: %+v; want both redone, nobody busy", replay)
			}
			if err := w.st.FinishPhoneFallback(w.ctx, replay, true); err != nil {
				t.Fatal(err)
			}
			if r := w.fb(t, a); r.status != domain.PhoneFallbackDelivered || r.claimed || r.channel != w.slack {
				t.Fatalf("redone: %+v", r)
			}

			// A final claim that delivers records it as any other.
			ok := w.delivery(t, w.event(t), ann, domain.PhoneReasonProviderRejected)
			c = w.claim(t, final(ok))
			if err := w.st.FinishPhoneFallback(w.ctx, c, true); err != nil {
				t.Fatal(err)
			}
			if r := w.fb(t, ok); r.status != domain.PhoneFallbackDelivered || r.claimed || r.channel != w.slack {
				t.Fatalf("a final claim delivered: %+v", r)
			}
		})
	}

	// A sender of the outbox that died holding a claim of a dead event: the final claim takes the stale
	// claim over, never a fresh one.
	ev := w.outboxEvent(t, domain.TopicEscalationStep, "dead", step)
	id := w.delivery(t, ev, ann, domain.PhoneReasonStormLimited)
	held := w.claim(t, w.input(ev, w.slack, true, ann))
	if c := w.claim(t, final(id)); !c.Busy {
		t.Fatalf("a final claim took a fresh claim over: %+v", c)
	}
	w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() - make_interval(secs => $2) WHERE id = $1`,
		id, (domain.PhoneFallbackClaimStaleAfter + time.Second).Seconds())
	if c := w.claim(t, final(id)); len(c.Claimed) != 1 {
		t.Fatalf("a final claim did not take a stale claim over: %+v", c)
	}
	if err := w.st.FinishPhoneFallback(w.ctx, held, true); err != nil {
		t.Fatal(err)
	}
	if r := w.fb(t, id); r.status != "" || !r.claimed {
		t.Fatalf("the dead sender's outcome was recorded over the final claim: %+v", r)
	}
}

// O1: the source of a row's message is its own event — or, for a voice retry, its first call's — read
// now, with the monitor the event names when the topic needs one and it exists, and the incident's
// reference; a purged event, or a retry whose first call was purged, is no event.
func TestPhoneFallbackSource(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	inc, err := w.st.CreateIncidentByPrincipal(w.ctx, domain.Incident{ProjectID: w.project, Title: "down",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor, Source: domain.SourceManual},
		domain.ImpactBasisManual, "opened", "alice", w.actor)
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT ref FROM incidents WHERE id = $1`, inc.ID).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	mon, err := w.st.CreateMonitorWithLinksByPrincipal(w.ctx, domain.Monitor{ProjectID: w.project, Name: "payments-api",
		Type: domain.MonitorTCP, Target: "10.0.0.1:80", IntervalSeconds: 60, TimeoutSeconds: 5, FailureThreshold: 1,
		RecoveryThreshold: 1, Enabled: true}, MonitorLinks{}, AuditActor{ViaToken: true, Label: "token:test"})
	if err != nil {
		t.Fatal(err)
	}
	step := domain.EscalationStepAlert{IncidentID: inc.ID, Step: 1, SubjectName: "payments-api", ChannelIDs: []string{ann}}
	stepEv := w.outboxEvent(t, domain.TopicEscalationStep, "dead", step)
	down := domain.MonitorTransition{MonitorID: mon.ID, Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 2}
	downEv := w.outboxEvent(t, domain.TopicMonitorTransition, "delivered", down)
	withIncident := func(id string) {
		w.exec(t, `UPDATE phone_deliveries SET incident_id = $2 WHERE id = $1`, id, inc.ID)
	}
	read := func(id string) domain.PhoneFallbackSource {
		t.Helper()
		src, err := w.st.PhoneFallbackSource(w.ctx, id)
		if err != nil {
			t.Fatalf("source of %s: %v", id, err)
		}
		return src
	}
	payloadOf := func(ev string) string {
		var p string
		if err := w.st.pool.QueryRow(w.ctx, `SELECT payload::text FROM outbox_events WHERE id = $1`, ev).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	own := w.delivery(t, stepEv, ann, domain.PhoneReasonStormLimited)
	withIncident(own)
	src := read(own)
	if !src.EventFound || src.Topic != domain.TopicEscalationStep || string(src.Payload) != payloadOf(stepEv) ||
		src.Monitor != nil || src.IncidentRef != ref {
		t.Fatalf("own event: %+v (payload %s); want the step and the incident's ref %s", src, src.Payload, ref)
	}

	parent, child := w.retryChild(t, downEv, ann, domain.PhoneReasonQuotaExceeded)
	withIncident(parent)
	withIncident(child)
	src = read(child)
	if !src.EventFound || src.Topic != domain.TopicMonitorTransition || string(src.Payload) != payloadOf(downEv) ||
		src.Monitor == nil || src.Monitor.ID != mon.ID || src.Monitor.Name != "payments-api" || src.IncidentRef != ref {
		t.Fatalf("a retry's source: %+v; want its first call's DOWN with the monitor", src)
	}

	// The monitor deleted since: the event, without it.
	if err := w.st.DeleteMonitor(w.ctx, mon.ID); err != nil {
		t.Fatal(err)
	}
	if src = read(child); !src.EventFound || src.Monitor != nil {
		t.Fatalf("monitor deleted: %+v; want the event without its monitor", src)
	}

	// Purged: the event of the row, or of a retry's first call, or the first call itself.
	gone := w.delivery(t, w.event(t), ann, domain.PhoneReasonStormLimited)
	if src = read(gone); src.EventFound || src.Topic != "" || src.IncidentRef != "" {
		t.Fatalf("purged: %+v; want no event and no reference", src)
	}
	w.exec(t, `DELETE FROM outbox_events WHERE id = $1`, downEv)
	if src = read(child); src.EventFound || src.IncidentRef != ref {
		t.Fatalf("a retry whose first call's event was purged: %+v; want no event, the reference kept", src)
	}
	w.exec(t, `DELETE FROM phone_deliveries WHERE id = $1`, parent)
	if src = read(child); src.EventFound || src.IncidentRef != ref {
		t.Fatalf("a retry whose first call was purged: %+v", src)
	}
	if _, err := w.st.PhoneFallbackSource(w.ctx, w.event(t)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a row that does not exist: %v; want ErrNotFound", err)
	}
}

// The sweep — due, final claim, outcome — on its own connections, racing the deletion of the project,
// of a phone channel whose rows it sweeps, and of a fallback channel whose rows' outcome it records: the
// sweep never waits for a row (SKIP LOCKED) and its claim locks in the order every writer does, so no
// side is a 40P01 victim.
func TestPhoneFallbackSweepRacesDeletes(t *testing.T) {
	for _, what := range []string{"project", "phone channel", "fallback channel"} {
		t.Run(what, func(t *testing.T) {
			for i := 0; i < 10; i++ {
				// One subtest per iteration: its world (and the store that truncated for it) closes
				// before the next one truncates, instead of staying open beside it (D-0294).
				t.Run(fmt.Sprintf("iteration %d", i), func(t *testing.T) {
					w := newFallbackWorld(t)
					var channels []string
					for j := 0; j < 4; j++ {
						ch := w.phone(t, fmt.Sprintf("P%d", j), w.slack)
						channels = append(channels, ch)
					}
					dead := w.outboxEvent(t, domain.TopicEscalationStep, "dead", domain.EscalationStepAlert{Step: 1})
					var ids []string
					for _, ch := range channels {
						ids = append(ids, w.delivery(t, dead, ch, domain.PhoneReasonStormLimited))
						_, child := w.retryChild(t, "", ch, domain.PhoneReasonQuotaExceeded)
						ids = append(ids, child)
					}
					// Earlier rows the fallback took: its deletion SET-NULLs them.
					earlier := w.event(t)
					for _, ch := range channels {
						id := w.delivery(t, earlier, ch, domain.PhoneReasonQuietHoursDeferred)
						w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'delivered', fallback_channel_id = $2 WHERE id = $1`, id, w.slack)
					}
					for _, id := range ids {
						w.aged(t, id, domain.PhoneFallbackSweepMargin+time.Minute)
					}
					if what == "fallback channel" {
						// Not deletable while named: the phone channels name another one, and the rows the sweep
						// holds name this one as the channel that took their message.
						other := w.textChannel(t, "other")
						w.exec(t, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE fallback_channel_id = $1`, w.slack, other)
					}
					sweep := func() error {
						due, err := w.st.DuePhoneFallbacks(w.ctx, 100)
						if err != nil {
							return err
						}
						var dueIDs []string
						for _, d := range due {
							dueIDs = append(dueIDs, d.ID)
						}
						c, err := w.st.ClaimPhoneFallback(w.ctx, domain.PhoneFallbackClaimInput{ProjectID: w.project,
							FallbackChannelID: w.slack, FallbackLive: true, DeliveryIDs: dueIDs, Final: true})
						if err != nil {
							return err
						}
						return w.st.FinishPhoneFallback(w.ctx, c, true)
					}
					remove := func() error {
						switch what {
						case "project":
							return w.st.deleteProjectOnce(w.ctx, w.org, w.project, fixtureActor)
						case "phone channel":
							return w.st.DeletePhoneChannel(w.ctx, channels[i%len(channels)], w.actor, nil)
						default:
							return w.st.DeleteNotificationChannel(w.ctx, w.slack)
						}
					}
					var wg sync.WaitGroup
					errs := make([]error, 3)
					start := make(chan struct{})
					for k, f := range []func() error{sweep, remove, sweep} {
						wg.Add(1)
						go func() {
							defer wg.Done()
							<-start
							errs[k] = f()
						}()
					}
					close(start)
					wg.Wait()
					for _, err := range errs {
						var pgErr *pgconn.PgError
						if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
							t.Fatalf("iteration %d: deadlock: %v", i, err)
						}
						if err != nil {
							t.Fatalf("iteration %d: %v", i, err)
						}
					}
					// Two sweeps: every row that is left was told once, and none is left claimed.
					var claimed int
					if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM phone_deliveries
						 WHERE id = ANY($1::uuid[]) AND (fallback_status IS NULL OR fallback_claimed_at IS NOT NULL)`, ids).Scan(&claimed); err != nil {
						t.Fatal(err)
					}
					if claimed != 0 && what != "project" {
						// A row the deletion held when the sweeps read was skipped: the next pass takes it.
						if left := w.due(t, 100); len(left) != claimed {
							t.Fatalf("iteration %d: %d rows left unjudged, %d due", i, claimed, len(left))
						}
					}
				})
			}
		})
	}
}

// T8 review (major): a final claim whose message was cut short by the sender's own deadline or
// step-down gives its rows back — no outcome, no claim — so they are due again; a row whose claim another
// sender took over meanwhile is that sender's and is left alone.
func TestPhoneFallbackRelease(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	bob := w.phone(t, "Bob", w.slack)
	ev := w.outboxEvent(t, domain.TopicEscalationStep, "dead", domain.EscalationStepAlert{Step: 1})
	a := w.delivery(t, ev, ann, domain.PhoneReasonStormLimited)
	b := w.delivery(t, ev, bob, domain.PhoneReasonQuotaExceeded)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'failed' WHERE id = $1`, b) // the outbox's failure
	for _, id := range []string{a, b} {
		w.aged(t, id, domain.PhoneFallbackSweepMargin+time.Minute)
	}
	c := w.claim(t, domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: w.slack, FallbackLive: true,
		DeliveryIDs: []string{a, b}, Final: true})
	if len(c.Claimed) != 2 {
		t.Fatalf("claim: %+v", c)
	}
	if err := w.st.ReleasePhoneFallback(w.ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b} {
		if r := w.fb(t, id); r != (fbRow{}) {
			t.Fatalf("released row %s: %+v; want no outcome and no claim", id, r)
		}
	}
	if got := dueIDs(w.due(t, 100)); len(got) != 2 {
		t.Fatalf("due after the release: %v; want both rows again", got)
	}

	// A claim taken over meanwhile: the late release leaves the new holder's claim alone.
	old := w.claim(t, domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: w.slack, FallbackLive: true,
		DeliveryIDs: []string{a}, Final: true})
	w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() - make_interval(secs => $2) WHERE id = $1`,
		a, (domain.PhoneFallbackClaimStaleAfter + time.Second).Seconds())
	if taken := w.claim(t, domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: w.slack, FallbackLive: true,
		DeliveryIDs: []string{a}, Final: true}); len(taken.Claimed) != 1 {
		t.Fatalf("takeover: %+v", taken)
	}
	if err := w.st.ReleasePhoneFallback(w.ctx, old); err != nil {
		t.Fatal(err)
	}
	if r := w.fb(t, a); !r.claimed {
		t.Fatalf("a stale release dropped the new holder's claim: %+v", r)
	}
	// A project deleted meanwhile: nothing to release, no error.
	if err := w.st.DeleteProject(w.ctx, w.org, w.project, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if err := w.st.ReleasePhoneFallback(w.ctx, c); err != nil {
		t.Fatalf("release after the project was deleted: %v", err)
	}
}

// T8 review (minor): the sweep's batch is cut at an event's boundary — over the limit, an event's due
// rows are all in the batch or none of them, so one event never becomes two messages to one fallback.
func TestDuePhoneFallbacksCutsAtAnEvent(t *testing.T) {
	w := newFallbackWorld(t)
	var channels []string
	for i := 0; i < 5; i++ {
		channels = append(channels, w.phone(t, fmt.Sprintf("P%d", i), w.slack))
	}
	byEvent := map[string][]string{}
	for e := 0; e < 3; e++ {
		ev := w.outboxEvent(t, domain.TopicEscalationStep, "dead", domain.EscalationStepAlert{Step: e + 1})
		for _, ch := range channels {
			id := w.delivery(t, ev, ch, domain.PhoneReasonStormLimited)
			w.aged(t, id, domain.PhoneFallbackSweepMargin+time.Minute)
			byEvent[ev] = append(byEvent[ev], id)
		}
	}
	for i := 0; i < 2; i++ {
		_, child := w.retryChild(t, "", channels[i], domain.PhoneReasonOutcomeUnknown)
		w.aged(t, child, domain.PhoneFallbackSweepMargin+time.Minute)
	}
	// 17 rows in groups of 1, 1, 5, 5, 5: no cut at 8 rows falls on a boundary.
	got := w.due(t, 8)
	if len(got) < 8 {
		t.Fatalf("due %d rows; want at least the limit", len(got))
	}
	in := map[string]int{}
	for _, d := range got {
		in[d.OutboxEventID]++
	}
	for ev, ids := range byEvent {
		if n := in[ev]; n != 0 && n != len(ids) {
			t.Fatalf("event %s: %d of its %d rows in the batch; want all or none (batch %v)", ev, n, len(ids), dueIDs(got))
		}
	}
}
