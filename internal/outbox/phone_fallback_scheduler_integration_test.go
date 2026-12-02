package outbox

// FR-041c §5.4, §6.3, owner answers O1 and O2, PLAN L15 on PostgreSQL, through the real dispatcher and
// store: a voice retry's row closed with a reason handed over goes to the fallback as its own message,
// rendered from the ORIGINAL outbox event byte for byte — a monitor's DOWN, a service alert, an escalation
// step — or, the event purged, the lines and the incident's link; and the leader's sweep hands, once and
// final, the rows no outbox attempt will come back to (a dead-lettered event's, a delivered event's whose
// sender died, a row the stale pass closed outcome_unknown), never a row of an event still pending or
// one another sender holds; two leaders, or a leader and a late outbox attempt, post once; a project
// without a phone channel gives the sweep nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
)

// voiceDuty is a `number` voice channel whose number is verified by SQL.
func voiceDuty(p *phoneDB, n int) (string, string) {
	name := fmt.Sprintf("night line %d", n)
	ch, err := p.st.CreatePhoneChannel(p.ctx, domain.NotificationChannel{ProjectID: p.project, Type: domain.ChannelVoice,
		Name: name, Recipient: domain.PhoneRecipientNumber, Enabled: true}, fbNumber(n), p.actor)
	if err != nil {
		p.t.Fatalf("create voice channel: %v", err)
	}
	p.exec(`UPDATE notification_channels SET number_verified_at = now(), enabled = true WHERE id = $1`, ch.ID)
	return ch.ID, name
}

// incident opens a manual incident of the project and returns its id and reference.
func (p *phoneDB) incident() (string, string) {
	p.t.Helper()
	inc, err := p.st.CreateIncidentByPrincipal(p.ctx, domain.Incident{ProjectID: p.project, Title: "outage",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual},
		domain.ImpactBasisManual, "opened", "alice", p.actor)
	if err != nil {
		p.t.Fatalf("incident: %v", err)
	}
	var ref string
	if err := p.conn.QueryRow(p.ctx, `SELECT ref FROM incidents WHERE id = $1`, inc.ID).Scan(&ref); err != nil {
		p.t.Fatal(err)
	}
	return inc.ID, ref
}

// firstCall is the event's voice row for channel — written by the outbox's delivery, or by SQL when the
// event does not phone — made a due retry of incident.
func (p *phoneDB) firstCall(event, channel, incident string) string {
	p.t.Helper()
	var id string
	err := p.conn.QueryRow(p.ctx, `SELECT id::text FROM phone_deliveries WHERE outbox_event_id = $1 AND channel_id = $2`,
		event, channel).Scan(&id)
	if err != nil {
		if err := p.conn.QueryRow(p.ctx, `INSERT INTO phone_deliveries (project_id, channel_id, outbox_event_id, kind, alert_kind, reason)
			VALUES ($1, $2, $3, 'voice', 'escalation_step', 'sent') RETURNING id::text`, p.project, channel, event).Scan(&id); err != nil {
			p.t.Fatalf("first call: %v", err)
		}
	}
	p.exec(`UPDATE phone_deliveries SET incident_id = $2, reason = 'sent', retry_at = now() - interval '1 second',
		retry_claimed_at = NULL WHERE id = $1`, id, incident)
	return id
}

func (p *phoneDB) retryChild(parent string) (id, reason, status, channel string) {
	p.t.Helper()
	if err := p.conn.QueryRow(p.ctx, `SELECT id::text, reason, COALESCE(fallback_status, ''), COALESCE(fallback_channel_id::text, '')
		  FROM phone_deliveries WHERE retry_of = $1`, parent).Scan(&id, &reason, &status, &channel); err != nil {
		p.t.Fatalf("retry child of %s: %v", parent, err)
	}
	return id, reason, status, channel
}

// sameBodyWithText says whether got is want's JSON body with only its `text` replaced by text — the same
// keys, the same values, and the same bytes once the text is put in.
func sameBodyWithText(t *testing.T, got, want, text string) {
	t.Helper()
	var g, w map[string]any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("fallback body %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("ordinary body %s: %v", want, err)
	}
	w["text"] = text
	raw, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(raw) {
		t.Fatalf("fallback body\n %s\nwant the ordinary body with the lines in its text\n %s", got, raw)
	}
}

// O1, §5.4: per topic, a voice retry closed `telephony_disabled` (its channel kept a route by its live
// fallback) is handed to the fallback as its own message: the reason's line, then the ORIGINAL event's
// ordinary text exactly as the fallback channel received it as a direct recipient, in that event's body.
// With the event purged, the lines and the incident's link only.
func TestPhoneFallbackOfAVoiceRetryOnPostgres(t *testing.T) {
	type topicCase struct {
		name string
		// deliver enqueues and delivers the event to the voice channel and the webhook as recipients, and
		// returns its id.
		deliver func(p *phoneDB, voice, hook string) string
	}
	cases := []topicCase{
		{"monitor DOWN", func(p *phoneDB, voice, hook string) string {
			m := p.monitor("payments-api", false, 2, voice, hook)
			return fbDown(p, m)
		}},
		{"service alert", func(p *phoneDB, voice, hook string) string {
			e := p.enqueue(domain.TopicServiceAlert, domain.ServiceAlert{ServiceID: "00000000-0000-0000-0000-0000000000aa",
				ProjectID: p.project, ServiceName: "checkout", ServiceSlug: "checkout", Signal: domain.ServiceSignalHealth,
				Firing: false, CloseReason: domain.CloseRecovered, Recipients: []string{hook, voice}}, 0)
			p.deliver(e)
			return e
		}},
		{"escalation step", func(p *phoneDB, voice, hook string) string {
			inc, _ := p.incident()
			e := p.enqueue(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: inc, SubjectName: "payments-api",
				MonitorName: "payments-api", Step: 1, ChannelIDs: []string{hook, voice}}, 0)
			p.deliver(e)
			return e
		}},
	}
	for _, c := range cases {
		for _, purged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s purged=%v", c.name, purged), func(t *testing.T) {
				p := newPhoneDB(t)
				hooks := newFBHooks(t)
				hook := p.webhookChannel("team", hooks.url+"/team")
				voice, name := voiceDuty(p, 1)
				p.setFallback(voice, hook)
				e := c.deliver(p, voice, hook)
				if status, _ := p.status(e); status != "delivered" {
					t.Fatalf("the event %s", status)
				}
				ordinary := hooks.get("/team")
				if len(ordinary) != 1 {
					t.Fatalf("%d posts to the webhook as a direct recipient; want the event's one", len(ordinary))
				}
				inc, ref := p.incident()
				parent := p.firstCall(e, voice, inc)
				if purged {
					p.exec(`DELETE FROM outbox_events WHERE id = $1`, e)
				}
				p.telephony(false, domain.TelephonyProviderTwilio) // the channel stays a route through its fallback
				calls := len(p.provider.Calls())
				if n, err := p.d.RetryDuePhoneCalls(p.ctx); err != nil || n != 1 {
					t.Fatalf("retry pass: %d %v; want the one child", n, err)
				}
				if len(p.provider.Calls()) != calls {
					t.Fatal("the retry called the provider")
				}
				child, reason, status, took := p.retryChild(parent)
				if reason != domain.PhoneReasonTelephonyDisabled || status != domain.PhoneFallbackDelivered || took != hook {
					t.Fatalf("child %s: %s / %s / %s; want telephony_disabled delivered by the webhook", child, reason, status, took)
				}
				posts := hooks.get("/team")
				if len(posts) != 2 {
					t.Fatalf("%d posts; want the ordinary message and ONE fallback message", len(posts))
				}
				line := fbLine(name, domain.PhoneReasonTelephonyDisabled)
				if purged {
					var got map[string]any
					if err := json.Unmarshal([]byte(posts[1]), &got); err != nil {
						t.Fatal(err)
					}
					if got["text"] != line+"\nhttps://cerbix.example/i/"+ref || got["event"] != "escalation" || len(got) != 2 {
						t.Fatalf("purged: %s; want the line and the incident's link", posts[1])
					}
					return
				}
				var first map[string]any
				if err := json.Unmarshal([]byte(ordinary[0]), &first); err != nil {
					t.Fatal(err)
				}
				sameBodyWithText(t, posts[1], ordinary[0], line+"\n"+first["text"].(string))

				// Final: the pass again, the sweep — nothing more.
				p.exec(`UPDATE phone_deliveries SET updated_at = now() - interval '1 hour' WHERE id = $1`, child)
				if _, err := p.d.RetryDuePhoneCalls(p.ctx); err != nil {
					t.Fatal(err)
				}
				if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 {
					t.Fatalf("sweep after: %d %v", n, err)
				}
				if got := hooks.get("/team"); len(got) != 2 {
					t.Fatalf("%d posts after; want no more", len(got))
				}
			})
		}
	}
}

// §5.4: a retry's fallback that fails is final — `failed`, never posted again, by the retry pass or the
// sweep; a retry closed with no live fallback is `none` or `unavailable`, and the sweep leaves it so.
func TestPhoneFallbackOfAVoiceRetryFinalOnPostgres(t *testing.T) {
	for _, outcome := range []string{"failed", "none", "unavailable"} {
		t.Run(outcome, func(t *testing.T) {
			p := newPhoneDB(t)
			hooks := newFBHooks(t)
			hook := p.webhookChannel("team", hooks.url+"/team")
			voice, _ := voiceDuty(p, 1)
			p.storm(1) // the first call is the incident's hour's one: the retry is storm_limited
			switch outcome {
			case "failed":
				p.setFallback(voice, hook)
				hooks.fail("/team", 100)
			case "unavailable":
				p.setFallback(voice, hook)
				p.exec(`UPDATE notification_channels SET enabled = false WHERE id = $1`, hook)
			}
			inc, _ := p.incident()
			e := p.enqueue(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: inc, SubjectName: "api",
				Step: 1, ChannelIDs: []string{voice}}, 0)
			p.deliver(e)
			parent := p.firstCall(e, voice, inc)
			if _, err := p.d.RetryDuePhoneCalls(p.ctx); err != nil {
				t.Fatalf("retry pass: %v", err)
			}
			child, reason, status, _ := p.retryChild(parent)
			if reason != domain.PhoneReasonStormLimited || status != outcome {
				t.Fatalf("child: %s / %s; want storm_limited and %s", reason, status, outcome)
			}
			posts := len(hooks.get("/team"))
			p.exec(`UPDATE phone_deliveries SET updated_at = now() - interval '1 hour', created_at = now() - interval '1 hour' WHERE id = $1`, child)
			for i := 0; i < 2; i++ {
				if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 {
					t.Fatalf("sweep: %d %v; want nothing", n, err)
				}
			}
			if got := len(hooks.get("/team")); got != posts {
				t.Fatalf("%d posts after the sweep; want %d", got, posts)
			}
			if _, _, status, _ := p.retryChild(parent); status != outcome {
				t.Fatalf("after the sweep: %s", status)
			}
		})
	}
}

// sweepRow writes a row of event for channel closed with reason, its fallback state set, aged past the
// sweep's margin.
func (p *phoneDB) sweepRow(event, channel, reason, status string) string {
	p.t.Helper()
	var id string
	if err := p.conn.QueryRow(p.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, kind, alert_kind, reason, fallback_status, created_at, updated_at)
		VALUES ($1, $2, NULLIF($3, '')::uuid, 'sms', 'monitor_down', $4, NULLIF($5, ''), now() - interval '10 minutes', now() - interval '5 minutes')
		RETURNING id::text`, p.project, channel, event, reason, status).Scan(&id); err != nil {
		p.t.Fatalf("sweep row: %v", err)
	}
	return id
}

func (p *phoneDB) fbOf(id string) (status, channel string) {
	p.t.Helper()
	if err := p.conn.QueryRow(p.ctx, `SELECT COALESCE(fallback_status, ''), COALESCE(fallback_channel_id::text, '')
		  FROM phone_deliveries WHERE id = $1`, id).Scan(&status, &channel); err != nil {
		p.t.Fatal(err)
	}
	return status, channel
}

// L15: the sweep hands, once, a dead-lettered event's rows never judged and failed by the outbox — one
// message, their lines and the DOWN's text — and a delivered event's row its sender left unjudged; it
// leaves a pending event's row and a row with a fresh claim alone; a second pass posts nothing.
func TestPhoneFallbackSweepOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	fallback := p.webhookChannel("team", hooks.url+"/fb")
	var duty []string
	var names []string
	for i := 0; i < 5; i++ {
		id, name := fbDuty(p, i+1)
		p.setFallback(id, fallback)
		duty, names = append(duty, id), append(names, name)
	}
	m := p.monitor("payments-api", false, 2)
	dead := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	delivered := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	pending := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	p.exec(`UPDATE outbox_events SET status = 'dead' WHERE id = $1`, dead)
	p.exec(`UPDATE outbox_events SET status = 'delivered' WHERE id = $1`, delivered)
	deadNull := p.sweepRow(dead, duty[0], domain.PhoneReasonStormLimited, "")
	deadFailed := p.sweepRow(dead, duty[1], domain.PhoneReasonQuotaExceeded, domain.PhoneFallbackFailed)
	deliveredNull := p.sweepRow(delivered, duty[2], domain.PhoneReasonProviderRejected, "")
	pendingNull := p.sweepRow(pending, duty[3], domain.PhoneReasonStormLimited, "")
	fresh := p.sweepRow(dead, duty[4], domain.PhoneReasonStormLimited, "")
	p.exec(`UPDATE phone_deliveries SET fallback_claimed_at = now() WHERE id = $1`, fresh)

	n, err := p.d.SweepPhoneFallbacks(p.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 3 {
		t.Fatalf("sweep judged %d rows; want the three no attempt comes back to", n)
	}
	posts := hooks.get("/fb")
	if len(posts) != 2 {
		t.Fatalf("%d posts; want one per event: %q", len(posts), posts)
	}
	texts := map[string]bool{}
	for _, b := range posts {
		var body map[string]any
		if err := json.Unmarshal([]byte(b), &body); err != nil {
			t.Fatal(err)
		}
		if body["event"] != "monitor.transition" || body["monitor_id"] != m.ID || len(body) != 6 {
			t.Fatalf("body %s; want the DOWN's webhook body", b)
		}
		texts[body["text"].(string)] = true
	}
	down := "🔴 payments-api is DOWN."
	wantDead := strings.Join([]string{fbLine(names[0], domain.PhoneReasonStormLimited),
		fbLine(names[1], domain.PhoneReasonQuotaExceeded), down}, "\n")
	wantDelivered := fbLine(names[2], domain.PhoneReasonProviderRejected) + "\n" + down
	if !texts[wantDead] || !texts[wantDelivered] {
		t.Fatalf("texts %v; want\n%s\nand\n%s", texts, wantDead, wantDelivered)
	}
	for _, id := range []string{deadNull, deadFailed, deliveredNull} {
		if status, ch := p.fbOf(id); status != domain.PhoneFallbackDelivered || ch != fallback {
			t.Fatalf("row %s: %s by %q; want delivered by the fallback", id, status, ch)
		}
	}
	for _, id := range []string{pendingNull, fresh} {
		if status, _ := p.fbOf(id); status != "" {
			t.Fatalf("row %s: %s; want it untouched", id, status)
		}
	}
	if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 || len(hooks.get("/fb")) != 2 {
		t.Fatalf("a second pass: %d %v, %d posts", n, err, len(hooks.get("/fb")))
	}
	// A fallback that fails on the sweep is final: `failed`, spent, never posted again.
	gone := p.sweepRow(p.newEventID(), duty[0], domain.PhoneReasonStormLimited, "")
	hooks.fail("/fb", 100)
	if _, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	before := len(hooks.get("/fb"))
	if status, _ := p.fbOf(gone); status != domain.PhoneFallbackFailed {
		t.Fatalf("a failed sweep: %s", status)
	}
	if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 || len(hooks.get("/fb")) != before {
		t.Fatalf("a spent row swept again: %d %v", n, err)
	}
}

func (p *phoneDB) newEventID() string {
	p.t.Helper()
	var id string
	if err := p.conn.QueryRow(p.ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		p.t.Fatal(err)
	}
	return id
}

// O2: a voice retry's call whose answer was never recorded is closed outcome_unknown by the leader's
// stale pass (D33); once its margin has passed the sweep hands it, once, with the "possibly not phoned"
// line and the first call's event.
func TestPhoneFallbackOfAStaleRetryOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	fallback := p.webhookChannel("team", hooks.url+"/fb")
	voice, name := voiceDuty(p, 1)
	p.setFallback(voice, fallback)
	inc, _ := p.incident()
	step := domain.EscalationStepAlert{IncidentID: inc, SubjectName: "payments-api", Step: 1, ChannelIDs: []string{voice}}
	e := p.enqueue(domain.TopicEscalationStep, step, 0)
	p.deliver(e)
	parent := p.firstCall(e, voice, inc)
	var child string
	if err := p.conn.QueryRow(p.ctx, `INSERT INTO phone_deliveries (project_id, channel_id, incident_id, kind, alert_kind, reason, retry_of, updated_at)
		VALUES ($1, $2, $3, 'voice', 'escalation_step', 'sending', $4, now() - interval '70 seconds') RETURNING id::text`,
		p.project, voice, inc, parent).Scan(&child); err != nil {
		t.Fatal(err)
	}
	p.exec(`UPDATE phone_deliveries SET retry_at = NULL, retry_claimed_at = now() WHERE id = $1`, parent)
	closed, err := p.st.CloseStalePhoneDeliveries(p.ctx)
	if err != nil || len(closed) != 1 {
		t.Fatalf("stale pass: %+v %v", closed, err)
	}
	if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 {
		t.Fatalf("within the margin: %d %v; want nothing yet", n, err)
	}
	p.exec(`UPDATE phone_deliveries SET updated_at = now() - interval '3 minutes' WHERE id = $1`, child)
	for i := 0; i < 2; i++ {
		if _, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil {
			t.Fatal(err)
		}
	}
	posts := hooks.get("/fb")
	if len(posts) != 1 {
		t.Fatalf("%d posts; want ONE", len(posts))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(posts[0]), &body); err != nil {
		t.Fatal(err)
	}
	if want := fbLine(name, domain.PhoneReasonOutcomeUnknown) + "\n" + step.Message(); body["text"] != want {
		t.Fatalf("text %q; want %q", body["text"], want)
	}
	if status, ch := p.fbOf(child); status != domain.PhoneFallbackDelivered || ch != fallback {
		t.Fatalf("child: %s %s", status, ch)
	}
}

// Two leaders' sweeps at once, and a sweep beside a late outbox attempt of the same (dead) event: the
// fallback is posted ONCE.
func TestPhoneFallbackSweepPostsOnceOnPostgres(t *testing.T) {
	for _, rival := range []string{"two leaders", "a late outbox attempt"} {
		t.Run(rival, func(t *testing.T) {
			for round := 0; round < 5; round++ {
				p := newPhoneDB(t)
				hooks := newFBHooks(t)
				fallback := p.webhookChannel("team", hooks.url+"/fb")
				var rows []string
				m := p.monitor("api", false, 2)
				e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
				for i := 0; i < 3; i++ {
					id, _ := fbDuty(p, i+1)
					p.setFallback(id, fallback)
					if err := p.st.LinkMonitorChannel(p.ctx, m.ID, id); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, p.sweepRow(e, id, domain.PhoneReasonStormLimited, ""))
				}
				p.exec(`UPDATE outbox_events SET status = 'dead' WHERE id = $1`, e)
				var raw []byte
				if err := p.conn.QueryRow(p.ctx, `SELECT payload FROM outbox_events WHERE id = $1`, e).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				other := notify.New(p.st, nil).WithPhone(p.st, &rigTelephony{provider: p.provider, ts: domain.TelephonySettings{
					Configured: true, Enabled: true, Provider: domain.TelephonyProviderTwilio}}, nil, nil)
				var wg sync.WaitGroup
				start := make(chan struct{})
				errs := make([]error, 2)
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, errs[0] = p.d.SweepPhoneFallbacks(p.ctx)
				}()
				go func() {
					defer wg.Done()
					<-start
					if rival == "two leaders" {
						_, errs[1] = other.SweepPhoneFallbacks(p.ctx)
						return
					}
					_, errs[1] = p.w.deliver(p.ctx, p.ctx, domain.OutboxEvent{ID: e, Topic: domain.TopicMonitorTransition,
						Payload: raw, CreatedAt: time.Now()})
				}()
				close(start)
				wg.Wait()
				if errs[0] != nil {
					t.Fatalf("round %d: the sweep: %v", round, errs[0])
				}
				if n := len(hooks.get("/fb")); n != 1 {
					t.Fatalf("round %d: %d fallback posts (errors %v); want ONE", round, n, errs)
				}
				for _, id := range rows {
					if status, _ := p.fbOf(id); status != domain.PhoneFallbackDelivered {
						t.Fatalf("round %d: row %s %s; want delivered", round, id, status)
					}
				}
			}
		})
	}
}

// P14: a project without a phone channel gives the sweep nothing — dead, delivered and pending events
// of every phoned topic, text channels only — and nothing of it changes.
func TestPhoneFallbackSweepIgnoresAProjectWithoutPhoneOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	hook := p.webhookChannel("team", hooks.url+"/team")
	m := p.monitor("api", false, 2, hook)
	for _, status := range []string{"dead", "delivered", "pending"} {
		e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
		p.exec(`UPDATE outbox_events SET status = $2 WHERE id = $1`, e, status)
		e = p.enqueue(domain.TopicEscalationStep, domain.EscalationStepAlert{SubjectName: "api", Step: 1, ChannelIDs: []string{hook}}, 0)
		p.exec(`UPDATE outbox_events SET status = $2 WHERE id = $1`, e, status)
	}
	snapshot := func() string {
		var s string
		if err := p.conn.QueryRow(p.ctx, `SELECT COALESCE(string_agg(id::text || status || attempts::text || updated_at::text, ',' ORDER BY id), '')
			FROM outbox_events`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snapshot()
	if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 0 {
		t.Fatalf("sweep: %d %v; want nothing", n, err)
	}
	if after := snapshot(); after != before || len(hooks.get("/team")) != 0 || len(p.provider.Calls()) != 0 {
		t.Fatal("the sweep touched a project without a phone channel")
	}
	var rows int
	if err := p.conn.QueryRow(p.ctx, `SELECT count(*) FROM phone_deliveries`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d phone rows, %v", rows, err)
	}
}

// T8 review (major): a sweep whose post is cut short by the leader stepping down leaves the row due —
// no outcome, no claim — and the next pass delivers it; nothing is spent.
func TestPhoneFallbackSweepCutShortStaysDueOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	ctx, cancel := context.WithTimeout(p.ctx, time.Minute)
	defer cancel()
	var cut atomic.Bool
	cut.Store(true)
	var delivered atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cut.Load() {
			cancel() // step-down while the post is in flight
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		delivered.Add(1)
	}))
	t.Cleanup(srv.Close)
	fallback := p.webhookChannel("team", srv.URL+"/fb")
	duty, _ := fbDuty(p, 1)
	p.setFallback(duty, fallback)
	m := p.monitor("api", false, 2)
	e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	p.exec(`UPDATE outbox_events SET status = 'dead' WHERE id = $1`, e)
	row := p.sweepRow(e, duty, domain.PhoneReasonStormLimited, "")
	if _, err := p.d.SweepPhoneFallbacks(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if status, _ := p.fbOf(row); status != "" {
		t.Fatalf("a post cut short by the step-down left %q; want the row unjudged", status)
	}
	due, err := p.st.DuePhoneFallbacks(p.ctx, 10)
	if err != nil || len(due) != 1 || due[0].ID != row {
		t.Fatalf("due after the cut: %+v %v; want the row", due, err)
	}
	cut.Store(false)
	if n, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil || n != 1 || delivered.Load() != 1 {
		t.Fatalf("the next pass: %d %v, %d posts", n, err, delivered.Load())
	}
	if status, ch := p.fbOf(row); status != domain.PhoneFallbackDelivered || ch != fallback {
		t.Fatalf("after the next pass: %s %s", status, ch)
	}
}

// T8 review (minor): a backlog over the sweep's limit — two events of 30 rows each, all naming one
// fallback — is still one message per event: a batch never cuts an event in two. Each message holds
// ten lines and counts the other twenty (§6.3, at most ten lines): a cut event would count fewer.
func TestPhoneFallbackSweepBacklogOnPostgres(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	fallback := p.webhookChannel("team", hooks.url+"/fb")
	m := p.monitor("api", false, 2)
	events := []string{p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0), p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)}
	for _, e := range events {
		p.exec(`UPDATE outbox_events SET status = 'dead' WHERE id = $1`, e)
	}
	for i := 0; i < 30; i++ {
		id, _ := fbDuty(p, i+1)
		p.exec(`UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, id, fallback)
		for _, e := range events {
			p.sweepRow(e, id, domain.PhoneReasonStormLimited, "")
		}
	}
	for pass := 0; pass < 3; pass++ {
		if _, err := p.d.SweepPhoneFallbacks(p.ctx); err != nil {
			t.Fatal(err)
		}
	}
	posts := hooks.get("/fb")
	if len(posts) != 2 {
		t.Fatalf("%d messages; want one per event", len(posts))
	}
	for _, b := range posts {
		if n := strings.Count(b, "Not phoned via"); n != 10 || !strings.Contains(b, "and 20 more phone channels were not phoned.") {
			t.Fatalf("a message with %d lines: %s; want ten of the event's 30 and the other 20 counted", n, b)
		}
	}
}
