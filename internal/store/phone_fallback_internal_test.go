package store

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.3 — the fallback's claim and outcome in the store: which rows are handed over (the seven
// reasons, never provider_unreachable nor not_deliverable), the claim by compare-and-set on
// fallback_claimed_at before any send (one message however many senders), `none` and `unavailable`
// written where nothing is sent, the outcome on every row that shared the message — `delivered` with
// the channel that took it, NULL when that channel was deleted meanwhile — and the lock order against
// the deletion of the fallback channel and of the project (no 40P01). DB-gated.

type fallbackWorld struct {
	phoneChannelWorld
	slack string // the live fallback
}

func newFallbackWorld(t *testing.T) fallbackWorld {
	t.Helper()
	w := fallbackWorld{phoneChannelWorld: newPhoneChannelWorld(t)}
	w.slack = w.textChannel(t, "team")
	return w
}

func (w fallbackWorld) textChannel(t *testing.T, name string) string {
	t.Helper()
	ch, err := w.st.CreateNotificationChannel(w.ctx, domain.NotificationChannel{ProjectID: w.project,
		Type: domain.ChannelSlack, Name: name, Enabled: true, Config: map[string]string{"url": "https://hooks.example/" + name}})
	if err != nil {
		t.Fatal(err)
	}
	return ch.ID
}

// phone is an sms channel named name whose fallback is fallback ("" for none), set by SQL so that any
// target can be named (a phone channel included: the case the CHECK cannot refuse).
func (w fallbackWorld) phone(t *testing.T, name, fallback string) string {
	t.Helper()
	ch := w.numberChannel(t, domain.ChannelSMS, "+15550100001")
	w.exec(t, `UPDATE notification_channels SET name = $2, fallback_channel_id = NULLIF($3, '')::uuid WHERE id = $1`,
		ch.ID, name, fallback)
	return ch.ID
}

func (w fallbackWorld) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.st.pool.Exec(w.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (w fallbackWorld) event(t *testing.T) string {
	t.Helper()
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// delivery writes the event's final row for channel with reason.
func (w fallbackWorld) delivery(t *testing.T, event, channel, reason string) string {
	t.Helper()
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, kind, alert_kind, reason)
		VALUES ($1, $2, NULLIF($3, '')::uuid, 'sms', 'escalation_step', $4) RETURNING id::text`,
		w.project, channel, event, reason).Scan(&id); err != nil {
		t.Fatalf("delivery %s: %v", reason, err)
	}
	return id
}

type fbRow struct {
	status, channel string
	claimed         bool
}

func (w fallbackWorld) fb(t *testing.T, id string) fbRow {
	t.Helper()
	var r fbRow
	if err := w.st.pool.QueryRow(w.ctx, `SELECT COALESCE(fallback_status, ''), COALESCE(fallback_channel_id::text, ''),
		       fallback_claimed_at IS NOT NULL FROM phone_deliveries WHERE id = $1`, id).Scan(&r.status, &r.channel, &r.claimed); err != nil {
		t.Fatalf("row %s: %v", id, err)
	}
	return r
}

func (w fallbackWorld) claim(t *testing.T, in domain.PhoneFallbackClaimInput) domain.PhoneFallbackClaim {
	t.Helper()
	c, err := w.st.ClaimPhoneFallback(w.ctx, in)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return c
}

func (w fallbackWorld) input(event string, fallback string, live bool, channels ...string) domain.PhoneFallbackClaimInput {
	return domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: fallback, FallbackLive: live,
		OutboxEventID: event, ChannelIDs: channels}
}

// Each handed reason × {delivered; failed and then redone once; unavailable — the fallback disabled, or
// itself a phone channel; none}.
func TestPhoneFallbackClaimEachReason(t *testing.T) {
	w := newFallbackWorld(t)
	for _, reason := range domain.PhoneFallbackReasons() {
		t.Run(reason, func(t *testing.T) {
			ann := w.phone(t, "Ann "+reason, w.slack)

			// delivered: claimed with its name and reason, then recorded with the channel that took it.
			ev := w.event(t)
			id := w.delivery(t, ev, ann, reason)
			c := w.claim(t, w.input(ev, w.slack, true, ann))
			if c.Busy || len(c.Claimed) != 1 || c.Claimed[0].ID != id || c.Claimed[0].Reason != reason ||
				c.Claimed[0].ChannelName != "Ann "+reason || c.Claimed[0].ChannelID != ann || c.ClaimedAt.IsZero() {
				t.Fatalf("claim: %+v", c)
			}
			if r := w.fb(t, id); r.status != "" || !r.claimed {
				t.Fatalf("claimed row: %+v; want pending and claimed", r)
			}
			if err := w.st.FinishPhoneFallback(w.ctx, c, true); err != nil {
				t.Fatal(err)
			}
			if r := w.fb(t, id); r.status != domain.PhoneFallbackDelivered || r.channel != w.slack || r.claimed {
				t.Fatalf("delivered: %+v", r)
			}
			// A delivered fallback is not sent again; the retry learns it was delivered (D20).
			again := w.claim(t, w.input(ev, w.slack, true, ann))
			if len(again.Claimed) != 0 || again.Delivered() != 1 || again.Busy {
				t.Fatalf("after delivered: %+v", again)
			}

			// failed, then the retry redoes it: claimed once more, and only once.
			ev = w.event(t)
			id = w.delivery(t, ev, ann, reason)
			c = w.claim(t, w.input(ev, w.slack, true, ann))
			if err := w.st.FinishPhoneFallback(w.ctx, c, false); err != nil {
				t.Fatal(err)
			}
			if r := w.fb(t, id); r.status != domain.PhoneFallbackFailed || r.channel != "" || r.claimed {
				t.Fatalf("failed: %+v", r)
			}
			redo := w.claim(t, w.input(ev, w.slack, true, ann))
			if len(redo.Claimed) != 1 || redo.Claimed[0].ID != id {
				t.Fatalf("the retry of a failed fallback: %+v", redo)
			}
			if second := w.claim(t, w.input(ev, w.slack, true, ann)); len(second.Claimed) != 0 || !second.Busy {
				t.Fatalf("a second sender while the redo is in flight: %+v; want busy, nothing claimed", second)
			}
			if err := w.st.FinishPhoneFallback(w.ctx, redo, true); err != nil {
				t.Fatal(err)
			}
			if r := w.fb(t, id); r.status != domain.PhoneFallbackDelivered || r.channel != w.slack {
				t.Fatalf("redone: %+v", r)
			}

			// unavailable: the sender read it as not live; or the store finds it disabled; or a phone
			// channel named by SQL (live by no reading).
			for _, c := range []struct {
				name          string
				fallback      string
				live          bool
				before, after string
			}{
				{"sender read not live", w.slack, false, "", ""},
				{"disabled at send", w.slack, true, `UPDATE notification_channels SET enabled = false WHERE id = '` + w.slack + `'`,
					`UPDATE notification_channels SET enabled = true WHERE id = '` + w.slack + `'`},
				{"a phone channel", w.phone(t, "Bob "+reason, ""), true, "", ""},
			} {
				if c.before != "" {
					w.exec(t, c.before)
				}
				ev := w.event(t)
				id := w.delivery(t, ev, ann, reason)
				got := w.claim(t, w.input(ev, c.fallback, c.live, ann))
				if c.after != "" {
					w.exec(t, c.after)
				}
				if len(got.Claimed) != 0 || got.Busy || len(got.Rows) != 1 || got.Rows[0].Status != domain.PhoneFallbackUnavailable {
					t.Fatalf("%s: %+v", c.name, got)
				}
				if r := w.fb(t, id); r.status != domain.PhoneFallbackUnavailable || r.claimed || r.channel != "" {
					t.Fatalf("%s: row %+v", c.name, r)
				}
			}

			// none: the channel names no fallback.
			ev = w.event(t)
			id = w.delivery(t, ev, ann, reason)
			got := w.claim(t, w.input(ev, "", false, ann))
			if len(got.Claimed) != 0 || len(got.Rows) != 1 || got.Rows[0].Status != domain.PhoneFallbackNone {
				t.Fatalf("none: %+v", got)
			}
			if r := w.fb(t, id); r.status != domain.PhoneFallbackNone || r.claimed {
				t.Fatalf("none: row %+v", r)
			}
		})
	}
}

// provider_unreachable (the event is retried for the phone) and not_deliverable (never a route) are not
// handed over, and neither is a phoned row nor one in flight: their fallback_status stays NULL.
func TestPhoneFallbackClaimNotHanded(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	for _, reason := range []string{domain.PhoneReasonProviderUnreachable, domain.PhoneReasonNotDeliverable,
		domain.PhoneReasonSent, domain.PhoneReasonSending, domain.PhoneReasonIncidentSettled} {
		ev := w.event(t)
		id := w.delivery(t, ev, ann, reason)
		for _, in := range []domain.PhoneFallbackClaimInput{w.input(ev, w.slack, true, ann), w.input(ev, "", false, ann)} {
			c := w.claim(t, in)
			if len(c.Claimed) != 0 || len(c.Rows) != 0 || c.Busy {
				t.Fatalf("%s: %+v; want nothing handed", reason, c)
			}
		}
		if r := w.fb(t, id); r != (fbRow{}) {
			t.Fatalf("%s: row %+v; want no fallback state", reason, r)
		}
	}
}

// Five phone channels of one event share one fallback: one claim holds all five rows, every row takes
// the one outcome, and the rows of another event or of a channel not asked for are untouched. A row
// without an event (a voice retry's, T8) is claimed by its id.
func TestPhoneFallbackClaimSharedRows(t *testing.T) {
	w := newFallbackWorld(t)
	ev, other := w.event(t), w.event(t)
	reasons := []string{domain.PhoneReasonStormLimited, domain.PhoneReasonQuietHoursDeferred, domain.PhoneReasonQuotaExceeded,
		domain.PhoneReasonQuietHoursDeferred, domain.PhoneReasonProviderRejected}
	var channels, ids []string
	for i, reason := range reasons {
		ch := w.phone(t, string(rune('E'-i)), w.slack) // names E, D, C, B, A
		channels = append(channels, ch)
		ids = append(ids, w.delivery(t, ev, ch, reason))
	}
	elsewhere := w.delivery(t, other, channels[0], domain.PhoneReasonStormLimited)
	notAsked := w.phone(t, "Z", w.slack)
	notAskedRow := w.delivery(t, ev, notAsked, domain.PhoneReasonStormLimited)

	c := w.claim(t, w.input(ev, w.slack, true, channels...))
	if len(c.Claimed) != 5 {
		t.Fatalf("claimed %d rows; want the five", len(c.Claimed))
	}
	got := []string{}
	for _, r := range c.Claimed {
		got = append(got, r.ID)
	}
	want := append([]string(nil), ids...)
	sort.Strings(want)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("claimed %v; want the five rows in id order %v", got, want)
		}
	}
	if err := w.st.FinishPhoneFallback(w.ctx, c, true); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if r := w.fb(t, id); r.status != domain.PhoneFallbackDelivered || r.channel != w.slack || r.claimed {
			t.Fatalf("row %s: %+v", id, r)
		}
	}
	for _, id := range []string{elsewhere, notAskedRow} {
		if r := w.fb(t, id); r != (fbRow{}) {
			t.Fatalf("a row not asked for was touched: %+v", r)
		}
	}

	retry := w.delivery(t, "", channels[0], domain.PhoneReasonOutcomeUnknown)
	byID := w.claim(t, domain.PhoneFallbackClaimInput{ProjectID: w.project, FallbackChannelID: w.slack, FallbackLive: true,
		DeliveryIDs: []string{retry}})
	if len(byID.Claimed) != 1 || byID.Claimed[0].ID != retry {
		t.Fatalf("by id: %+v", byID)
	}
}

// The claim is a compare-and-set: a fresh claim of another sender keeps this one away (busy, nothing
// written); a claim older than domain.PhoneFallbackClaimStaleAfter is taken over, and the outcome of the
// sender that lost it is then not recorded.
func TestPhoneFallbackClaimStale(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	ev := w.event(t)
	id := w.delivery(t, ev, ann, domain.PhoneReasonStormLimited)
	first := w.claim(t, w.input(ev, w.slack, true, ann))
	if busy := w.claim(t, w.input(ev, "", false, ann)); !busy.Busy || len(busy.Claimed) != 0 {
		t.Fatalf("a second sender: %+v; want busy", busy)
	}
	if r := w.fb(t, id); r.status != "" || !r.claimed {
		t.Fatalf("a busy claim wrote: %+v", r)
	}
	w.exec(t, `UPDATE phone_deliveries SET fallback_claimed_at = now() - make_interval(secs => $2) WHERE id = $1`,
		id, (domain.PhoneFallbackClaimStaleAfter + time.Second).Seconds())
	second := w.claim(t, w.input(ev, w.slack, true, ann))
	if len(second.Claimed) != 1 || second.Busy {
		t.Fatalf("a stale claim was not taken over: %+v", second)
	}
	if err := w.st.FinishPhoneFallback(w.ctx, first, false); err != nil {
		t.Fatal(err)
	}
	if r := w.fb(t, id); r.status != "" || !r.claimed {
		t.Fatalf("the outcome of a lost claim was recorded: %+v", r)
	}
	if err := w.st.FinishPhoneFallback(w.ctx, second, true); err != nil {
		t.Fatal(err)
	}
	if r := w.fb(t, id); r.status != domain.PhoneFallbackDelivered {
		t.Fatalf("the holder's outcome: %+v", r)
	}
}

// The fallback that took the message was deleted between the claim and the outcome (the phone channel
// named another one meanwhile, so the deletion is allowed): the rows are `delivered` with no channel.
// A project deleted meanwhile takes the rows with it: the outcome is nothing to record, not an error.
func TestPhoneFallbackFinishAfterDeletes(t *testing.T) {
	w := newFallbackWorld(t)
	other := w.textChannel(t, "other")
	ann := w.phone(t, "Ann", w.slack)
	ev := w.event(t)
	id := w.delivery(t, ev, ann, domain.PhoneReasonQuotaExceeded)
	c := w.claim(t, w.input(ev, w.slack, true, ann))
	w.exec(t, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, ann, other)
	if err := w.st.DeleteNotificationChannel(w.ctx, w.slack); err != nil {
		t.Fatalf("delete the old fallback: %v", err)
	}
	if err := w.st.FinishPhoneFallback(w.ctx, c, true); err != nil {
		t.Fatal(err)
	}
	if r := w.fb(t, id); r.status != domain.PhoneFallbackDelivered || r.channel != "" || r.claimed {
		t.Fatalf("delivered to a channel deleted since: %+v", r)
	}

	ev = w.event(t)
	w.delivery(t, ev, ann, domain.PhoneReasonQuotaExceeded)
	c = w.claim(t, w.input(ev, other, true, ann))
	if err := w.st.DeleteProject(w.ctx, w.org, w.project, fixtureActor); err != nil {
		t.Fatal(err)
	}
	if err := w.st.FinishPhoneFallback(w.ctx, c, true); err != nil {
		t.Fatalf("the outcome after the project was deleted: %v", err)
	}
	if got, err := w.st.ClaimPhoneFallback(w.ctx, w.input(ev, other, true, ann)); err != nil || len(got.Rows) != 0 {
		t.Fatalf("a claim after the project was deleted: %+v, %v", got, err)
	}
}

// The outcome of a message shared by several rows races the deletion of the fallback channel and of the
// project, on separate connections: the writer takes the project's and the channel's KEY SHARE before
// any delivery row, so neither side is a 40P01 victim, and nothing fails.
func TestPhoneFallbackFinishRacesDeletes(t *testing.T) {
	for _, what := range []string{"channel", "project"} {
		t.Run(what, func(t *testing.T) {
			for i := 0; i < 12; i++ {
				// One subtest per iteration: its world (and the store that truncated for it) closes
				// before the next one truncates, instead of staying open beside it (D-0294).
				t.Run(fmt.Sprintf("iteration %d", i), func(t *testing.T) {
					w := newFallbackWorld(t)
					other := w.textChannel(t, "other")
					ev := w.event(t)
					var channels []string
					for j := 0; j < 4; j++ {
						ch := w.phone(t, string(rune('A'+j)), w.slack)
						channels = append(channels, ch)
						w.delivery(t, ev, ch, domain.PhoneReasonStormLimited)
					}
					// Rows whose fallback this channel took earlier: the deletion SET-NULLs them in scan order.
					earlier := w.event(t)
					for _, ch := range channels {
						w.delivery(t, earlier, ch, domain.PhoneReasonQuietHoursDeferred)
					}
					prev := w.claim(t, w.input(earlier, w.slack, true, channels...))
					if err := w.st.FinishPhoneFallback(w.ctx, prev, true); err != nil {
						t.Fatal(err)
					}
					c := w.claim(t, w.input(ev, w.slack, true, channels...))
					w.exec(t, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE fallback_channel_id = $1`, w.slack, other)

					var wg sync.WaitGroup
					var finishErr, deleteErr error
					start := make(chan struct{})
					remove := func() {
						defer wg.Done()
						<-start
						if what == "channel" {
							deleteErr = w.st.DeleteNotificationChannel(w.ctx, w.slack)
						} else {
							deleteErr = w.st.deleteProjectOnce(w.ctx, w.org, w.project, fixtureActor)
						}
					}
					wg.Add(2)
					if i%2 == 1 {
						// Every other iteration the deletion starts while the writer holds the project and
						// the channel and has not yet locked a row — the interleaving a wrong order deadlocks.
						phoneFallbackFinishStep = func(string) {
							phoneFallbackFinishStep = nil
							go remove()
							close(start)
							time.Sleep(100 * time.Millisecond)
						}
						finishErr = w.st.FinishPhoneFallback(w.ctx, c, true)
						wg.Done()
					} else {
						go func() {
							defer wg.Done()
							<-start
							finishErr = w.st.FinishPhoneFallback(w.ctx, c, true)
						}()
						go remove()
						close(start)
					}
					wg.Wait()
					phoneFallbackFinishStep = nil
					for _, err := range []error{finishErr, deleteErr} {
						var pgErr *pgconn.PgError
						if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
							t.Fatalf("iteration %d: deadlock: %v", i, err)
						}
						if err != nil {
							t.Fatalf("iteration %d: %v", i, err)
						}
					}
					if what == "channel" {
						var n int
						if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM phone_deliveries
							 WHERE outbox_event_id = $1 AND fallback_status = 'delivered' AND fallback_channel_id IS NULL`, ev).Scan(&n); err != nil {
							t.Fatal(err)
						}
						if n != len(channels) {
							t.Fatalf("iteration %d: %d rows delivered with no channel; want %d", i, n, len(channels))
						}
					}
				})
			}
		})
	}
}

// §4.5: both delivery reads carry fallback_status (null on a phoned row) and the name, as it is at the
// read, of the channel that took the fallback (null when none did, or it is gone).
func TestPhoneFallbackReads(t *testing.T) {
	w := newFallbackWorld(t)
	ann := w.phone(t, "Ann", w.slack)
	m, err := w.st.CreateMonitor(w.ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: w.project, Name: "api",
		Type: domain.MonitorHTTP, Target: "https://api.example.com/", IntervalSeconds: 30, Region: "core", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	inc, err := w.st.OpenAutoIncidentForTest(w.ctx, domain.Incident{ProjectID: w.project, MonitorID: m.ID, Title: "down",
		Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
	if err != nil {
		t.Fatal(err)
	}
	row := func(reason string) string {
		id := w.delivery(t, w.event(t), ann, reason)
		w.exec(t, `UPDATE phone_deliveries SET incident_id = $2 WHERE id = $1`, id, inc.ID)
		return id
	}
	phoned := row(domain.PhoneReasonSent)
	delivered := row(domain.PhoneReasonStormLimited)
	failed := row(domain.PhoneReasonProviderRejected)
	pending := row(domain.PhoneReasonQuotaExceeded)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'delivered', fallback_channel_id = $2 WHERE id = $1`, delivered, w.slack)
	w.exec(t, `UPDATE phone_deliveries SET fallback_status = 'failed' WHERE id = $1`, failed)
	w.exec(t, `UPDATE notification_channels SET name = 'team now' WHERE id = $1`, w.slack)

	want := map[string][2]string{ // id → status, channel name ("" null)
		phoned: {"", ""}, delivered: {domain.PhoneFallbackDelivered, "team now"}, failed: {domain.PhoneFallbackFailed, ""},
		pending: {"", ""},
	}
	check := func(label string, views []domain.PhoneDeliveryView) {
		t.Helper()
		seen := 0
		for _, v := range views {
			wv, ok := want[v.ID]
			if !ok {
				continue
			}
			seen++
			if deref(v.FallbackStatus) != wv[0] || (v.FallbackStatus != nil) != (wv[0] != "") ||
				deref(v.FallbackChannelName) != wv[1] || (v.FallbackChannelName != nil) != (wv[1] != "") {
				t.Errorf("%s: row %s: status %v name %v; want %q %q", label, v.ID, v.FallbackStatus, v.FallbackChannelName, wv[0], wv[1])
			}
		}
		if seen != len(want) {
			t.Fatalf("%s: %d rows read; want %d", label, seen, len(want))
		}
	}
	incViews, err := w.st.ListIncidentPhoneDeliveries(w.ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	check("phone-activity", incViews)
	chViews, err := w.st.ListChannelPhoneDeliveries(w.ctx, ann, 50)
	if err != nil {
		t.Fatal(err)
	}
	check("phone-deliveries", chViews)

	// The channel that took it is gone: the name reads null (the key's SET NULL), the status stays.
	other := w.textChannel(t, "other")
	w.exec(t, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, ann, other)
	if err := w.st.DeleteNotificationChannel(w.ctx, w.slack); err != nil {
		t.Fatal(err)
	}
	want[delivered] = [2]string{domain.PhoneFallbackDelivered, ""}
	chViews, err = w.st.ListChannelPhoneDeliveries(w.ctx, ann, 50)
	if err != nil {
		t.Fatal(err)
	}
	check("after the fallback was deleted", chViews)
}
