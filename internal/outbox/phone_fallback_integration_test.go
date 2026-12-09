package outbox

// FR-041c §6.3 on PostgreSQL, end to end through the outbox worker, the real dispatcher and the real
// store: a phone delivery that was not phoned goes to its channel's fallback — for each reason handed
// over, with the fallback delivered, failed and then redone (only the fallback, once), unavailable
// (disabled, or a phone channel named by SQL) and named by nobody; five phone channels sharing one
// fallback make one message; a fallback that is also a direct recipient gets both; two workers whose
// leases overlap post once; and nothing of it reaches the incident's timeline or any public surface
// (P19).

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// fbHooks is a webhook endpoint by path: every body it received, and the status it answers (200 unless
// failing holds n, then 500 n times).
type fbHooks struct {
	mu      sync.Mutex
	bodies  map[string][]string
	failing map[string]int
	url     string
}

func newFBHooks(t *testing.T) *fbHooks {
	t.Helper()
	h := &fbHooks{bodies: map[string][]string{}, failing: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.bodies[r.URL.Path] = append(h.bodies[r.URL.Path], string(b))
		fail := h.failing[r.URL.Path] > 0
		if fail {
			h.failing[r.URL.Path]--
		}
		h.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

func (h *fbHooks) get(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.bodies[path]...)
}

func (h *fbHooks) fail(path string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failing[path] = n
}

func (p *phoneDB) webhookChannel(name, url string) string {
	p.t.Helper()
	ch, err := p.st.CreateNotificationChannel(p.ctx, domain.NotificationChannel{ProjectID: p.project,
		Type: domain.ChannelWebhook, Name: name, Enabled: true, Config: map[string]string{"url": url}})
	if err != nil {
		p.t.Fatal(err)
	}
	return ch.ID
}

// person is a project member with a verified number, and an sms or voice channel addressed to them.
func (p *phoneDB) person(name, number string, typ domain.ChannelType) (userID, channelID string) {
	p.t.Helper()
	u, err := p.st.CreateLocalUser(p.ctx, strings.ToLower(strings.ReplaceAll(name, " ", "."))+"@example.com", name, "x", false)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.st.CreateProjectMembership(p.ctx, p.project, u.ID, domain.RoleEditor, fixtureAuditActor); err != nil {
		p.t.Fatal(err)
	}
	_, code, err := p.st.SetUserPhone(p.ctx, u.ID, number, fixtureAuditActor)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.st.VerifyUserPhone(p.ctx, u.ID, code, fixtureAuditActor); err != nil {
		p.t.Fatal(err)
	}
	ch, err := p.st.CreatePhoneChannel(p.ctx, domain.NotificationChannel{ProjectID: p.project, Type: typ, Name: name,
		Recipient: domain.PhoneRecipientUser, RecipientUserID: u.ID, Enabled: true}, "", p.actor)
	if err != nil {
		p.t.Fatalf("user channel: %v", err)
	}
	return u.ID, ch.ID
}

func (p *phoneDB) setFallback(phoneChannel, fallback string) {
	p.t.Helper()
	if _, err := p.st.UpdatePhoneChannel(p.ctx, phoneChannel, store.PhoneChannelPatch{FallbackChannelID: &fallback}, p.actor, nil); err != nil {
		p.t.Fatalf("set the fallback: %v", err)
	}
}

// quietNow puts the user's quiet hours around the present moment.
func (p *phoneDB) quietNow(userID string) {
	p.t.Helper()
	now := time.Now().UTC()
	p.exec(`UPDATE user_phones SET quiet_hours = jsonb_build_object('tz', 'UTC', 'start', $2::text, 'end', $3::text) WHERE user_id = $1`,
		userID, now.Add(-time.Hour).Format("15:04"), now.Add(time.Hour).Format("15:04"))
}

// spendInstanceSMSQuota leaves the instance's SMS quota of this month spent: limit 1, used 1.
func (p *phoneDB) spendInstanceSMSQuota() {
	p.t.Helper()
	p.exec(`UPDATE instance_settings SET telephony = telephony || '{"configured": true, "quota_sms_segments": 1}' WHERE id = true`)
	p.exec(`INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		VALUES ('instance', '00000000-0000-0000-0000-000000000000', date_trunc('month', now() AT TIME ZONE 'UTC')::date, 'sms_segments', 1)
		ON CONFLICT (scope_kind, scope_id, month, kind) DO UPDATE SET used = 1`)
}

type fbState struct {
	reason, status, channel string
}

func (p *phoneDB) fbRows(eventID string) map[string]fbState {
	p.t.Helper()
	rs, err := p.conn.Query(p.ctx, `SELECT channel_id::text, reason, COALESCE(fallback_status, ''), COALESCE(fallback_channel_id::text, '')
		  FROM phone_deliveries WHERE outbox_event_id = $1`, eventID)
	if err != nil {
		p.t.Fatal(err)
	}
	defer rs.Close()
	out := map[string]fbState{}
	for rs.Next() {
		var ch string
		var s fbState
		if err := rs.Scan(&ch, &s.reason, &s.status, &s.channel); err != nil {
			p.t.Fatal(err)
		}
		out[ch] = s
	}
	return out
}

// fbReasonCase produces one reason handed over on the DOWN of a monitor linked to one phone channel.
type fbReasonCase struct {
	reason string
	// channel creates the phone channel the case pages (its number unique to the case) and returns its
	// id and the line its row is announced with in the fallback.
	channel func(p *phoneDB, n int) (id, line string)
	// before sets the conditions; run delivers the DOWN (and whatever must precede it), returning the
	// DOWN's event.
	before func(p *phoneDB)
	run    func(p *phoneDB, m domain.Monitor, phone string) string
}

func fbNumber(n int) string { return fmt.Sprintf("+1555010%04d", n) }

// fbDuty is a `number` sms channel whose number is verified by SQL: these tests make more channels
// than a sender may request verification codes for in an hour.
func fbDuty(p *phoneDB, n int) (string, string) {
	name := fmt.Sprintf("duty %d", n)
	ch, err := p.st.CreatePhoneChannel(p.ctx, domain.NotificationChannel{ProjectID: p.project, Type: domain.ChannelSMS,
		Name: name, Recipient: domain.PhoneRecipientNumber, Enabled: true}, fbNumber(n), p.actor)
	if err != nil {
		p.t.Fatalf("create duty channel: %v", err)
	}
	p.exec(`UPDATE notification_channels SET number_verified_at = now(), enabled = true WHERE id = $1`, ch.ID)
	return ch.ID, name
}

func fbLine(name, reason string) string {
	return telephony.FallbackLines([]telephony.FallbackEntry{{ChannelName: name, Reason: reason}})[0]
}

func fbDown(p *phoneDB, m domain.Monitor) string {
	e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
	p.deliver(e)
	return e
}

var fbReasonCases = []fbReasonCase{
	{reason: domain.PhoneReasonTelephonyDisabled,
		channel: func(p *phoneDB, n int) (string, string) {
			id, name := fbDuty(p, n)
			return id, fbLine(name, domain.PhoneReasonTelephonyDisabled)
		},
		before: func(p *phoneDB) { p.telephony(false, domain.TelephonyProviderTwilio) },
		run:    func(p *phoneDB, m domain.Monitor, _ string) string { return fbDown(p, m) }},
	{reason: domain.PhoneReasonVoiceUnsupportedByProvider,
		channel: func(p *phoneDB, n int) (string, string) {
			name := fmt.Sprintf("Voice Person %d", n)
			_, id := p.person(name, fbNumber(n), domain.ChannelVoice)
			return id, fbLine(name, domain.PhoneReasonVoiceUnsupportedByProvider)
		},
		before: func(p *phoneDB) { p.telephony(true, domain.TelephonyProviderGenericHTTP) },
		run:    func(p *phoneDB, m domain.Monitor, _ string) string { return fbDown(p, m) }},
	{reason: domain.PhoneReasonStormLimited,
		channel: func(p *phoneDB, n int) (string, string) {
			id, name := fbDuty(p, n)
			return id, fbLine(name, domain.PhoneReasonStormLimited)
		},
		before: func(p *phoneDB) { p.storm(1) },
		run: func(p *phoneDB, m domain.Monitor, phone string) string {
			control := fbDown(p, m) // phoned: the hour's one message for the monitor
			if rows := p.fbRows(control); rows[phone].reason != domain.PhoneReasonSent {
				p.t.Fatalf("control: %+v", rows)
			}
			return fbDown(p, m)
		}},
	{reason: domain.PhoneReasonQuotaExceeded,
		channel: func(p *phoneDB, n int) (string, string) {
			id, name := fbDuty(p, n)
			return id, fbLine(name, domain.PhoneReasonQuotaExceeded)
		},
		before: func(p *phoneDB) { p.spendInstanceSMSQuota() },
		run:    func(p *phoneDB, m domain.Monitor, _ string) string { return fbDown(p, m) }},
	{reason: domain.PhoneReasonQuietHoursDeferred,
		channel: func(p *phoneDB, n int) (string, string) {
			user, id := p.person(fmt.Sprintf("Sleeper %d", n), fbNumber(n), domain.ChannelSMS)
			p.quietNow(user)
			return id, telephony.FallbackQuietHoursLine
		},
		run: func(p *phoneDB, m domain.Monitor, _ string) string { return fbDown(p, m) }},
	{reason: domain.PhoneReasonProviderRejected,
		channel: func(p *phoneDB, n int) (string, string) {
			id, name := fbDuty(p, n)
			return id, fbLine(name, domain.PhoneReasonProviderRejected)
		},
		run: func(p *phoneDB, m domain.Monitor, _ string) string {
			p.provider.ScriptSMS(telephony.Result{Outcome: telephony.Rejected, HTTPStatus: 400, Code: "21211"})
			return fbDown(p, m)
		}},
	{reason: domain.PhoneReasonOutcomeUnknown,
		channel: func(p *phoneDB, n int) (string, string) {
			id, name := fbDuty(p, n)
			return id, fbLine(name, domain.PhoneReasonOutcomeUnknown)
		},
		run: func(p *phoneDB, m domain.Monitor, phone string) string {
			// A crashed attempt's `sending` row, met by the retry after 60 s: the retry closes it and hands
			// it over.
			e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
			targets, err := p.st.PhoneTargets(p.ctx, []string{phone})
			if err != nil || len(targets) != 1 {
				p.t.Fatalf("targets: %v %v", targets, err)
			}
			res, err := p.st.ReservePhoneDelivery(p.ctx, domain.PhoneReserveInput{ProjectID: p.project, ChannelID: phone,
				OutboxEventID: e, Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertMonitorDown, MonitorID: m.ID,
				MonitorSeq: m.StateSequence, Number: targets[0].Number})
			if err != nil {
				p.t.Fatal(err)
			}
			p.exec(`UPDATE phone_deliveries SET updated_at = now() - interval '70 seconds' WHERE id = $1`, res.ID)
			p.deliver(e)
			return e
		}},
}

// §11 "Fallback" and the mock's items: each reason handed over × {delivered; failed and then retried —
// only the fallback redone, once; unavailable — the fallback disabled, or a phone channel named by SQL;
// none}. The message is the reason's line, a line break and the DOWN's ordinary webhook text, in the
// DOWN's ordinary webhook body; the row records the outcome and, when delivered, the channel.
func TestPhoneFallbackOnPostgresEachReason(t *testing.T) {
	outcomes := []string{"delivered", "failed then retried", "unavailable: disabled", "unavailable: a phone channel", "none"}
	for _, c := range fbReasonCases {
		t.Run(c.reason, func(t *testing.T) {
			p := newPhoneDB(t)
			hooks := newFBHooks(t)
			type scenario struct {
				outcome, phone, line, fallback, path string
				m                                    domain.Monitor
			}
			var scenarios []scenario
			for i, outcome := range outcomes {
				s := scenario{outcome: outcome, path: fmt.Sprintf("/fb%d", i)}
				s.phone, s.line = c.channel(p, i+1)
				s.fallback = p.webhookChannel(fmt.Sprintf("team %d", i), hooks.url+s.path)
				switch outcome {
				case "none":
				case "unavailable: a phone channel":
					other, _ := fbDuty(p, 100+i)
					p.exec(`UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, s.phone, other)
				default:
					p.setFallback(s.phone, s.fallback)
				}
				if outcome == "unavailable: disabled" {
					p.exec(`UPDATE notification_channels SET enabled = false WHERE id = $1`, s.fallback)
				}
				s.m = p.monitor(fmt.Sprintf("api-%d", i), false, 2, s.phone)
				scenarios = append(scenarios, s)
			}
			if c.before != nil {
				c.before(p)
			}
			for _, s := range scenarios {
				t.Run(s.outcome, func(t *testing.T) {
					if s.outcome == "failed then retried" {
						hooks.fail(s.path, 1)
					}
					e := c.run(p, s.m, s.phone)
					calls := len(p.provider.Calls())
					row := p.fbRows(e)[s.phone]
					if row.reason != c.reason {
						t.Fatalf("row %+v; want the reason %s", row, c.reason)
					}
					wantStatus := map[string]string{"delivered": domain.PhoneFallbackDelivered,
						"failed then retried": domain.PhoneFallbackFailed, "unavailable: disabled": domain.PhoneFallbackUnavailable,
						"unavailable: a phone channel": domain.PhoneFallbackUnavailable, "none": domain.PhoneFallbackNone}[s.outcome]
					if row.status != wantStatus {
						t.Fatalf("fallback_status %q; want %q", row.status, wantStatus)
					}
					status, _ := p.status(e)
					if s.outcome == "failed then retried" {
						if status != "pending" {
							t.Fatalf("a failed fallback left the event %s; want it retried", status)
						}
						p.deliver(e)
						if n := len(p.provider.Calls()); n != calls {
							t.Fatalf("the retry phoned again: %d provider calls", n-calls)
						}
						row = p.fbRows(e)[s.phone]
						status, _ = p.status(e)
						if row.status != domain.PhoneFallbackDelivered || status != "delivered" {
							t.Fatalf("after the retry: row %+v event %s; want delivered", row, status)
						}
						p.deliver(e) // nothing left to do: not sent a third time
					} else if status != "delivered" {
						t.Fatalf("event %s; want delivered", status)
					}
					bodies := hooks.get(s.path)
					wantPosts := map[string]int{"delivered": 1, "failed then retried": 2}[s.outcome]
					if len(bodies) != wantPosts {
						t.Fatalf("%d posts to the fallback; want %d", len(bodies), wantPosts)
					}
					if wantPosts == 0 {
						if row.channel != "" {
							t.Fatalf("a channel recorded without a delivery: %+v", row)
						}
						return
					}
					if row.channel != s.fallback {
						t.Fatalf("the channel that took it %q; want %s", row.channel, s.fallback)
					}
					var body map[string]any
					if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &body); err != nil {
						t.Fatal(err)
					}
					wantText := s.line + "\n🔴 " + s.m.Name + " is DOWN."
					if body["text"] != wantText || body["event"] != "monitor.transition" || body["monitor_id"] != s.m.ID ||
						body["monitor"] != s.m.Name || body["project_id"] != p.project || body["up"] != false || len(body) != 6 {
						t.Fatalf("fallback body %s; want the DOWN's webhook body with text %q", bodies[len(bodies)-1], wantText)
					}
				})
			}
		})
	}
}

// provider_unreachable is not handed over — the event is retried for the phone — and neither is
// not_deliverable: no fallback state, nothing posted.
func TestPhoneFallbackOnPostgresNotHanded(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	fallback := p.webhookChannel("team", hooks.url+"/fb")
	duty, _ := fbDuty(p, 1)
	p.setFallback(duty, fallback)
	_, carol := func() (string, string) {
		u, err := p.st.CreateLocalUser(p.ctx, "carol@example.com", "Carol", "x", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.st.CreateProjectMembership(p.ctx, p.project, u.ID, domain.RoleEditor, fixtureAuditActor); err != nil {
			t.Fatal(err)
		}
		ch, err := p.st.CreatePhoneChannel(p.ctx, domain.NotificationChannel{ProjectID: p.project, Type: domain.ChannelSMS,
			Name: "carol", Recipient: domain.PhoneRecipientUser, RecipientUserID: u.ID, Enabled: true}, "", p.actor)
		if err != nil {
			t.Fatal(err)
		}
		return u.ID, ch.ID
	}()
	p.exec(`UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, carol, fallback)
	m := p.monitor("api", false, 2, duty, carol)
	p.provider.ScriptSMS(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
	e := fbDown(p, m)
	rows := p.fbRows(e)
	if rows[duty] != (fbState{reason: domain.PhoneReasonProviderUnreachable}) ||
		rows[carol] != (fbState{reason: domain.PhoneReasonNotDeliverable}) {
		t.Fatalf("rows %+v; want unreachable and not_deliverable with no fallback state", rows)
	}
	if n := len(hooks.get("/fb")); n != 0 {
		t.Fatalf("%d posts to the fallback; want none", n)
	}
	if status, _ := p.status(e); status != "pending" {
		t.Fatalf("event %s; want it retried for the unreachable phone", status)
	}
}

// Five phone channels of one monitor's DOWN share one fallback: ONE message, one quiet-hours line
// naming nobody, first (§6.3), the named lines in the order of the channels' names, then the DOWN's text; every
// row takes the outcome. The fallback is also a direct recipient of the DOWN: it gets the DOWN's own
// message beside the fallback's.
func TestPhoneFallbackOnPostgresSharedMessage(t *testing.T) {
	p := newPhoneDB(t)
	hooks := newFBHooks(t)
	fallback := p.webhookChannel("team", hooks.url+"/fb")
	var channels []string
	for i, name := range []string{"Carol", "alice", "Bob"} { // quota_exceeded: byte order Bob, Carol, alice
		id, _ := fbDuty(p, i+1)
		p.exec(`UPDATE notification_channels SET name = $2 WHERE id = $1`, id, name)
		p.setFallback(id, fallback)
		channels = append(channels, id)
	}
	for i, name := range []string{"Zed Sleeper", "Dan Sleeper"} { // quiet hours: one line, nobody named
		user, id := p.person(name, fbNumber(10+i), domain.ChannelSMS)
		p.quietNow(user)
		p.setFallback(id, fallback)
		channels = append(channels, id)
	}
	m := p.monitor("payments-api", false, 2, append(append([]string(nil), channels...), fallback)...)
	p.spendInstanceSMSQuota()
	e := fbDown(p, m)
	if status, _ := p.status(e); status != "delivered" {
		t.Fatalf("event %s", status)
	}
	bodies := hooks.get("/fb")
	if len(bodies) != 2 {
		t.Fatalf("%d posts to the fallback; want the DOWN's own message and ONE fallback message: %q", len(bodies), bodies)
	}
	down := "🔴 payments-api is DOWN."
	want := strings.Join([]string{
		telephony.FallbackQuietHoursLine,
		fbLine("Bob", domain.PhoneReasonQuotaExceeded),
		fbLine("Carol", domain.PhoneReasonQuotaExceeded),
		fbLine("alice", domain.PhoneReasonQuotaExceeded),
		down,
	}, "\n")
	texts := map[string]bool{}
	for _, b := range bodies {
		var body map[string]any
		if err := json.Unmarshal([]byte(b), &body); err != nil {
			t.Fatal(err)
		}
		if body["event"] != "monitor.transition" || body["monitor_id"] != m.ID || len(body) != 6 {
			t.Fatalf("body %s; want the DOWN's webhook shape", b)
		}
		texts[body["text"].(string)] = true
	}
	if !texts[down] || !texts[want] {
		t.Fatalf("texts %v; want the DOWN's %q and the fallback's\n%s", texts, down, want)
	}
	for _, l := range []string{"Zed", "Dan", "Sleeper"} {
		if strings.Contains(want, l) {
			t.Fatalf("a quiet-hours channel is named")
		}
	}
	rows := p.fbRows(e)
	for _, ch := range channels {
		if rows[ch].status != domain.PhoneFallbackDelivered || rows[ch].channel != fallback {
			t.Fatalf("row of %s: %+v; want delivered by the fallback", ch, rows[ch])
		}
	}
	if n := len(p.provider.Calls()); n != 0 {
		t.Fatalf("%d provider calls; want none", n)
	}
}

// Two workers whose leases overlap deliver the same event at once: the fallback is posted ONCE, both
// attempts phone nothing, and the event ends delivered.
func TestPhoneFallbackOnPostgresConcurrentWorkersPostOnce(t *testing.T) {
	for round := 0; round < 5; round++ {
		p := newPhoneDB(t)
		hooks := newFBHooks(t)
		fallback := p.webhookChannel("team", hooks.url+"/fb")
		var channels []string
		for i := 0; i < 3; i++ {
			id, _ := fbDuty(p, i+1)
			p.setFallback(id, fallback)
			channels = append(channels, id)
		}
		m := p.monitor("api", false, 2, channels...)
		p.spendInstanceSMSQuota()
		e := p.enqueue(domain.TopicMonitorTransition, downEvent(m), 0)
		var raw []byte
		if err := p.conn.QueryRow(p.ctx, `SELECT payload FROM outbox_events WHERE id = $1`, e).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		ev := domain.OutboxEvent{ID: e, Topic: domain.TopicMonitorTransition, Payload: raw, CreatedAt: time.Now()}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = p.w.deliver(p.ctx, p.ctx, ev)
			}()
		}
		close(start)
		wg.Wait()
		if n := len(hooks.get("/fb")); n != 1 {
			t.Fatalf("round %d: %d fallback posts (errors %v); want ONE", round, n, errs)
		}
		failed := 0
		for _, err := range errs {
			if err != nil {
				failed++
			}
		}
		rows := p.fbRows(e)
		for _, ch := range channels {
			if rows[ch].status != domain.PhoneFallbackDelivered {
				t.Fatalf("round %d: row %+v; want delivered", round, rows[ch])
			}
		}
		// The worker that lost the claim failed its attempt (a claim in flight, or a row it met being
		// written); a retry then finds everything done and posts nothing.
		if failed > 1 {
			t.Fatalf("round %d: both attempts failed: %v", round, errs)
		}
		if _, err := p.w.deliver(p.ctx, p.ctx, ev); err != nil {
			t.Fatalf("round %d: the retry: %v", round, err)
		}
		if n := len(hooks.get("/fb")); n != 1 || len(p.provider.Calls()) != 0 {
			t.Fatalf("round %d: after the retry %d posts, %d provider calls", round, n, len(p.provider.Calls()))
		}
	}
}

// P19 (D22): a delivery handed to a webhook fallback reaches that channel — an alert delivered to an
// operators' channel — and nothing else: incident_updates is unchanged, and the public page, its
// history, its feeds, the project's webhooks and every outbox payload carry none of its lines.
func TestPhoneFallbackOnPostgresNeverReachesTheTimeline(t *testing.T) {
	r := newTLRig(t)
	ada := r.person("ada.fallback@example.com", "Ada Fallback", "+447700900457")
	fallback := r.webhookChannel("team", r.hookURL+"/fallback")
	r.setFallback(ada.sms, fallback)
	if _, err := r.st.CreateWebhook(r.ctx, domain.Webhook{OrgID: r.org, ProjectID: r.project, URL: r.hookURL + "/project",
		Secret: "whs-" + strings.Repeat("x", 8), Enabled: true}, fixtureAuditActor); err != nil {
		t.Fatalf("project webhook: %v", err)
	}
	if _, err := r.st.CreateStatusPage(r.ctx, domain.StatusPage{OrgID: r.org, ProjectID: r.project, Slug: "status",
		Title: "Status", Visibility: domain.VisibilityPublic}, fixtureAuditActor); err != nil {
		t.Fatalf("status page: %v", err)
	}
	m := r.monitor("payments-api", true, 3)
	inc, err := testdb.OpenAutoIncident(r.ctx, r.conn, r.st, domain.Incident{ProjectID: r.project, MonitorID: m.ID,
		Title: "payments-api is down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "payments-api is down", "system")
	if err != nil {
		t.Fatalf("open incident: %v", err)
	}
	r.drainAll()
	timeline := func() []string {
		return r.list(`SELECT id::text || '|' || status || '|' || body || '|' || author FROM incident_updates
			WHERE incident_id = $1 ORDER BY created_at, id`, inc.ID)
	}
	before := timeline()

	r.storm(1)
	for i := 0; i < 2; i++ { // the second is storm-limited and handed to the fallback
		r.enqueue(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: inc.ID, MonitorID: m.ID,
			MonitorName: m.Name, SubjectName: m.Name, Step: 0, ChannelIDs: []string{ada.sms}}, 0)
		r.drainAll()
	}
	got := r.hooks.get("/fallback")
	if len(got) != 1 || !strings.Contains(got[0], "Not phoned via") {
		t.Fatalf("fallback posts %q; want the one handed delivery", got)
	}
	if after := timeline(); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Errorf("incident_updates changed by a fallback:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := r.st.AddIncidentUpdateByPrincipal(r.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: "Fixed.", Author: "operator"}, r.actor); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	r.drainAll()
	forbidden := []string{"📵", "Not phoned", "fallback", "too many phone alerts", ada.name}
	public := api.New(r.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).PublicRouter()
	read := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	surfaces := map[string]string{
		"public page":  read("/api/v1/public/status-pages/status"),
		"history":      read("/api/v1/public/status-pages/status/history"),
		"feed rss":     read("/api/v1/public/status-pages/status/feed"),
		"feed atom":    read("/api/v1/public/status-pages/status/feed?format=atom"),
		"feed json":    read("/api/v1/public/status-pages/status/feed?format=json"),
		"updates rows": strings.Join(timeline(), "\n"),
	}
	for name, body := range surfaces {
		if name != "updates rows" && !strings.Contains(body, inc.Title) {
			t.Errorf("%s does not show the incident at all — the check would prove nothing: %s", name, body)
		}
		if l := leaks(body, forbidden); len(l) > 0 {
			t.Errorf("%s carries %q: %s", name, l, body)
		}
	}
	project := r.hooks.get("/project")
	if len(project) < 2 {
		t.Fatalf("project webhooks %d; want the incident's open and resolve", len(project))
	}
	for i, body := range project {
		if l := leaks(body, forbidden); len(l) > 0 {
			t.Errorf("project webhook %d carries %q: %s", i, l, body)
		}
	}
	for _, payload := range r.list(`SELECT topic || ' ' || payload::text FROM outbox_events ORDER BY created_at, id`) {
		if l := leaks(payload, forbidden); len(l) > 0 {
			t.Errorf("an outbox payload carries %q: %s", l, payload)
		}
	}
}
