package store

import (
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.4, D17, D23, D24, D32 (P21 c) — quiet hours: the person's preference and the server's
// `active`, and the decision inside the reservation and the voice retry's claim: before the storm
// guard, for a `user` channel only, letting through only what D17 lets through, the rest
// `quiet_hours_deferred` with no slot and no code; a call or an SMS let through names its rule. DB-gated.

var (
	// qhNight is 22:00–07:00 UTC; qhNightAt is inside it, qhDayAt outside.
	qhNight   = domain.QuietHours{TZ: "UTC", Start: "22:00", End: "07:00"}
	qhNightAt = time.Date(2026, 1, 15, 3, 0, 0, 0, time.UTC)
	qhDayAt   = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
)

// pinQuietHoursClock judges quiet hours at *at until the test ends; the test may move *at.
func pinQuietHoursClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	clock := at
	quietHoursNow = func() time.Time { return clock }
	t.Cleanup(func() { quietHoursNow = nil })
	return &clock
}

func setQuietHours(t *testing.T, w phoneChannelWorld, userID string, q *domain.QuietHours) domain.UserPhone {
	t.Helper()
	p, err := w.st.SetUserPhonePreferences(w.ctx, userID, domain.UserPhonePreferences{SetQuietHours: true, QuietHours: q})
	if err != nil {
		t.Fatalf("set quiet hours %+v: %v", q, err)
	}
	return p
}

func wantQuietHours(t *testing.T, what string, got *domain.UserQuietHours, q *domain.QuietHours, active bool) {
	t.Helper()
	switch {
	case q == nil && got != nil:
		t.Fatalf("%s: quiet hours %+v, want none", what, *got)
	case q == nil:
	case got == nil:
		t.Fatalf("%s: no quiet hours, want %+v", what, *q)
	case got.QuietHours != *q || got.Active != active:
		t.Fatalf("%s: quiet hours %+v, want %+v active=%v", what, *got, *q, active)
	}
}

// §6.4 "They live with the number": set only while a number is stored, kept across its replacement,
// removed with it; a zone the database cannot load is refused (L9); a language write keeps them and a
// quiet-hours write keeps the language; null clears; not audited.
func TestQuietHoursLiveWithTheNumber(t *testing.T) {
	w := newPhoneChannelWorld(t)
	pinQuietHoursClock(t, qhNightAt)
	uid := phoneUser(t, w.st, w.ctx, "ada@example.com")
	if _, err := w.st.SetUserPhonePreferences(w.ctx, uid, domain.UserPhonePreferences{SetQuietHours: true,
		QuietHours: &qhNight}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("quiet hours without a number: %v, want ErrNotFound", err)
	}
	w.verifiedPhone(t, uid, pdNumber)
	audits := func() int {
		var n int
		if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM audit_logs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := audits()
	p := setQuietHours(t, w, uid, &qhNight)
	wantQuietHours(t, "the write's answer", p.QuietHours, &qhNight, true)
	got, err := w.st.GetUserPhone(w.ctx, uid)
	if err != nil || got == nil {
		t.Fatalf("get: %+v %v", got, err)
	}
	wantQuietHours(t, "the read", got.QuietHours, &qhNight, true)

	for _, tz := range []string{"Mars/Olympus_Mons", "UTC+3", "europe/berlin", "Europe/Berlin/"} {
		_, err := w.st.SetUserPhonePreferences(w.ctx, uid, domain.UserPhonePreferences{SetQuietHours: true,
			QuietHours: &domain.QuietHours{TZ: tz, Start: "23:00", End: "06:00"}})
		if !errors.Is(err, domain.ErrQuietHoursUnknownZone) {
			t.Fatalf("zone %q: %v, want ErrQuietHoursUnknownZone", tz, err)
		}
	}
	got, err = w.st.GetUserPhone(w.ctx, uid)
	if err != nil {
		t.Fatalf("GetUserPhone: %v", err)
	}
	wantQuietHours(t, "after the refused zones", got.QuietHours, &qhNight, true)

	lang := "de-DE"
	p, err = w.st.SetUserPhonePreferences(w.ctx, uid, domain.UserPhonePreferences{SetLanguage: true, Language: &lang})
	if err != nil {
		t.Fatal(err)
	}
	wantQuietHours(t, "a language write", p.QuietHours, &qhNight, true)
	berlin := domain.QuietHours{TZ: "Europe/Berlin", Start: "08:00", End: "09:00"}
	p = setQuietHours(t, w, uid, &berlin)
	if p.Language == nil || *p.Language != lang {
		t.Fatalf("a quiet-hours write changed the language: %v", p.Language)
	}
	wantQuietHours(t, "Berlin, not in force at 04:00 local", p.QuietHours, &berlin, false)
	if after := audits(); after != before {
		t.Fatalf("the preference writes wrote %d audit row(s); a person's own preference is not audited", after-before)
	}

	// Replacing the number keeps them, through the write and its verification.
	code := mustSetPhone(t, w.st, w.ctx, uid, pdOther)
	got, err = w.st.GetUserPhone(w.ctx, uid)
	if err != nil {
		t.Fatalf("GetUserPhone: %v", err)
	}
	wantQuietHours(t, "a replaced number", got.QuietHours, &berlin, false)
	v, err := w.st.VerifyUserPhone(w.ctx, uid, code, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	wantQuietHours(t, "the verification's answer", v.QuietHours, &berlin, false)
	replaced, _, err := w.st.SetUserPhone(w.ctx, uid, pdNumber, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	wantQuietHours(t, "the replacement's answer", replaced.QuietHours, &berlin, false)

	p = setQuietHours(t, w, uid, nil)
	wantQuietHours(t, "null clears", p.QuietHours, nil, false)
	if p.Language == nil || *p.Language != lang {
		t.Fatalf("clearing quiet hours changed the language: %v", p.Language)
	}

	// Removed with the number: a new number starts without them.
	setQuietHours(t, w, uid, &qhNight)
	if err := w.st.DeleteUserPhone(w.ctx, uid, fixtureActor); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM user_phones WHERE user_id = $1`, uid).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the number's row after DELETE: %d %v", rows, err)
	}
	// The person's codes of the hour are spent by now (3 per hour, R6); that limit is not under test.
	if _, err := w.st.pool.Exec(w.ctx, `DELETE FROM phone_verifications`); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := w.st.SetUserPhone(w.ctx, uid, pdNumber, fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	wantQuietHours(t, "a number stored after the delete", fresh.QuietHours, nil, false)
}

// §6.4: `active` is the server's, in wall-clock time — the start inclusive, the end exclusive, a window
// across midnight, and on a daylight-saving change an hour shorter (spring) or longer (autumn), as the
// clock on the wall is. Judged at fixed instants through the read the person gets, and minute by minute
// through the expression every judgement uses.
func TestQuietHoursActiveIsTheServersWallClock(t *testing.T) {
	w := newPhoneChannelWorld(t)
	uid := phoneUser(t, w.st, w.ctx, "ada@example.com")
	w.verifiedPhone(t, uid, pdNumber)
	clock := pinQuietHoursClock(t, qhNightAt)
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	berlin := domain.QuietHours{TZ: "Europe/Berlin", Start: "01:00", End: "04:00"}
	istanbul := domain.QuietHours{TZ: "Europe/Istanbul", Start: "09:00", End: "17:00"}
	cases := []struct {
		q    domain.QuietHours
		at   string
		want bool
	}{
		{qhNight, "2026-01-15T03:00:00Z", true},
		{qhNight, "2026-01-15T12:00:00Z", false},
		{qhNight, "2026-01-15T22:00:00Z", true},  // the start is in
		{qhNight, "2026-01-15T21:59:00Z", false}, // before it
		{qhNight, "2026-01-16T06:59:00Z", true},  // across midnight
		{qhNight, "2026-01-16T07:00:00Z", false}, // the end is out
		{istanbul, "2026-01-15T07:00:00Z", true}, // 10:00 local
		{istanbul, "2026-01-15T14:30:00Z", false},
		// Spring: 02:00 CET becomes 03:00 CEST at 01:00Z on 2026-03-29.
		{berlin, "2026-03-28T02:30:00Z", true},  // 03:30 CET, the day before
		{berlin, "2026-03-29T00:00:00Z", true},  // 01:00 CET
		{berlin, "2026-03-29T01:59:00Z", true},  // 03:59 CEST
		{berlin, "2026-03-29T02:00:00Z", false}, // 04:00 CEST
		{berlin, "2026-03-29T02:30:00Z", false}, // 04:30 CEST: the same instant as the day before, out now
		// Autumn: 03:00 CEST becomes 02:00 CET at 01:00Z on 2026-10-25.
		{berlin, "2026-10-24T02:30:00Z", false}, // 04:30 CEST, the day before
		{berlin, "2026-10-24T23:00:00Z", true},  // 01:00 CEST on the 25th
		{berlin, "2026-10-25T02:30:00Z", true},  // 03:30 CET
		{berlin, "2026-10-25T02:59:00Z", true},  // 03:59 CET
		{berlin, "2026-10-25T03:00:00Z", false}, // 04:00 CET
	}
	for _, c := range cases {
		setQuietHours(t, w, uid, &c.q)
		*clock = at(c.at)
		got, err := w.st.GetUserPhone(w.ctx, uid)
		if err != nil || got == nil || got.QuietHours == nil {
			t.Fatalf("read at %s: %+v %v", c.at, got, err)
		}
		if got.QuietHours.Active != c.want {
			t.Errorf("%s %s–%s at %s: active %v, want %v", c.q.TZ, c.q.Start, c.q.End, c.at, got.QuietHours.Active, c.want)
		}
	}

	// Minute by minute over each night: three hours on an ordinary night, two in spring, four in autumn.
	minutes := func(from string) int {
		t.Helper()
		var n int
		if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FILTER (WHERE `+
			quietHoursActiveSQL(`'{"tz":"Europe/Berlin","start":"01:00","end":"04:00"}'::jsonb`, "m")+`)
			  FROM generate_series($1::timestamptz, $1::timestamptz + interval '10 hours' - interval '1 minute',
			                       interval '1 minute') AS m`, at(from)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct {
		from string
		want int
	}{{"2026-03-21T20:00:00Z", 180}, {"2026-03-28T20:00:00Z", 120}, {"2026-10-24T20:00:00Z", 240}} {
		if got := minutes(c.from); got != c.want {
			t.Errorf("Berlin 01:00–04:00 the night from %s: %d minutes in force, want %d", c.from, got, c.want)
		}
	}
}

// qhWorld is a phone world where Ada, a member with a verified number, has her own SMS and voice
// channels, and a fixed number has a channel of each kind too.
type qhWorld struct {
	acWorld
	ada                        string
	adaSMS, adaVoice           string
	fixedSMS, fixedVoice       string
	monitorAuto, monitorNoAuto string
}

func newQhWorld(t *testing.T) qhWorld {
	t.Helper()
	ac := newAcWorld(t)
	in := inWorld{ac}
	w := qhWorld{acWorld: ac}
	w.ada = in.person(t, "ada@example.com", pdNumber)
	w.adaSMS = w.userChannel(t, domain.ChannelSMS, w.ada).ID
	w.adaVoice = w.userChannel(t, domain.ChannelVoice, w.ada).ID
	w.fixedSMS = w.numberChannel(t, domain.ChannelSMS, pdOther).ID
	w.fixedVoice = w.numberChannel(t, domain.ChannelVoice, pdOther).ID
	w.monitorAuto = w.monitor(t, "qh-auto")
	in.exec(t, `UPDATE monitors SET auto_incident = true WHERE id = $1`, w.monitorAuto)
	w.monitorNoAuto = w.monitor(t, "qh-plain")
	in.exec(t, `UPDATE monitors SET auto_incident = false WHERE id = $1`, w.monitorNoAuto)
	setQuietHours(t, w.phoneChannelWorld, w.ada, &qhNight)
	return w
}

func (w qhWorld) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	inWorld{w.acWorld}.exec(t, q, args...)
}

func (w qhWorld) projectDefault(t *testing.T, impact domain.IncidentImpact) {
	t.Helper()
	w.exec(t, `UPDATE projects SET default_incident_impact = $2 WHERE id = $1`, w.project, string(impact))
}

// incident is a fresh incident of the project with the given impact, basis (nil: none) and status.
func (w qhWorld) incident(t *testing.T, impact domain.IncidentImpact, basis *string, resolved bool) string {
	t.Helper()
	inc := openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, MonitorID: w.monitorNoAuto,
		Title: "qh", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
	status := string(domain.IncidentInvestigating)
	if resolved {
		status = "resolved"
	}
	w.exec(t, `UPDATE incidents SET impact = $2, impact_basis = $3::jsonb, status = $4::text,
		       resolved_at = CASE WHEN $4::text = 'resolved' THEN now() END WHERE id = $1`,
		inc.ID, string(impact), basis, status)
	return inc.ID
}

// serviceBasis is a service_mapping basis whose mapping grades down as downImpact.
func serviceBasis(downImpact string) *string {
	b := `{"source":"service_mapping","mapping":{"degraded":"minor","down":"` + downImpact +
		`","unknown":"none"},"state":"unknown","service":{"name":"Payments","slug":"payments"}}`
	return &b
}

// to is the alert in addressed to the channel: Ada's own (user mode) or the fixed number's.
func (w qhWorld) to(t *testing.T, in domain.PhoneReserveInput, kind domain.ChannelType, user bool) domain.PhoneReserveInput {
	t.Helper()
	in.ProjectID, in.OutboxEventID, in.Kind = w.project, w.uuid(t), kind
	switch {
	case user && kind == domain.ChannelSMS:
		in.ChannelID, in.UserID, in.Number = w.adaSMS, w.ada, pdNumber
	case user:
		in.ChannelID, in.UserID, in.Number = w.adaVoice, w.ada, pdNumber
	case kind == domain.ChannelSMS:
		in.ChannelID, in.UserID, in.Number = w.fixedSMS, "", pdOther
	default:
		in.ChannelID, in.UserID, in.Number = w.fixedVoice, "", pdOther
	}
	in.AckEligible = kind == domain.ChannelSMS && user && domain.PhoneAckKind(in.AlertKind)
	return in
}

func hasQuietNote(notes []string) bool {
	return slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, domain.PhoneNoteQuietHoursBrokenPrefix) })
}

// D17 rules 1–3, D23, D24 × {sms, voice} × {user, number}: during Ada's quiet hours her own channels
// deliver only what a rule lets through — a call and an SMS alike name the rule that let them through
// (§6.4, revision 15: `quiet_hours_broken` is for an SMS too) — and the rest is `quiet_hours_deferred`,
// final, with no code; a fixed number has no quiet hours; outside the window everything is sent as
// before.
func TestQuietHoursDecisionRules(t *testing.T) {
	w := newQhWorld(t)
	clock := pinQuietHoursClock(t, qhNightAt)

	type alert struct {
		name string
		in   func() domain.PhoneReserveInput
		rule string // "" — deferred
	}
	monitorDown := func(monitorID string) func() domain.PhoneReserveInput {
		return func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: monitorID, MonitorSeq: 1}
		}
	}
	service := func(state string, impact domain.IncidentImpact, basis *string, resolved bool) func() domain.PhoneReserveInput {
		return func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertServiceHealth, ServiceState: state,
				IncidentID: w.incident(t, impact, basis, resolved)}
		}
	}
	step := func(impact domain.IncidentImpact, n int) func() domain.PhoneReserveInput {
		return func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: n,
				IncidentID: w.incident(t, impact, nil, false)}
		}
	}
	withKind := func(kind string, f func() domain.PhoneReserveInput) func() domain.PhoneReserveInput {
		return func() domain.PhoneReserveInput { in := f(); in.AlertKind = kind; return in }
	}
	critical := w.incident(t, domain.ImpactCritical, serviceBasis("critical"), false)

	alerts := []alert{
		// Rule 1 for a monitor's DOWN: the project's default impact, the monitor opening its own incidents.
		{"monitor DOWN, auto-incident, project default critical", monitorDown(w.monitorAuto), domain.QuietHoursRuleCritical},
		{"service down, open critical incident", service("down", domain.ImpactCritical, serviceBasis("critical"), false), domain.QuietHoursRuleCritical},
		{"service down, open major incident", service("down", domain.ImpactMajor, serviceBasis("major"), false), ""},
		{"service down, resolved critical incident", service("down", domain.ImpactCritical, serviceBasis("critical"), true), ""},
		{"service down, no incident", func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertServiceHealth, ServiceState: "down"}
		}, ""},
		// Rule 3 (D23): unknown, the frozen mapping grades down as critical.
		{"service unknown, mapping down critical", service("unknown", domain.ImpactNone, serviceBasis("critical"), false), domain.QuietHoursRuleUnknownCritical},
		{"service unknown, mapping down major", service("unknown", domain.ImpactNone, serviceBasis("major"), false), ""},
		{"service unknown, incident without impact_basis", service("unknown", domain.ImpactNone, nil, false), ""},
		{"service down, mapping down critical but impact major", service("down", domain.ImpactMajor, serviceBasis("critical"), false), ""},
		{"service degraded, mapping down critical", service("degraded", domain.ImpactMinor, serviceBasis("critical"), false), ""},
		// Rule 2: an escalation step, whatever the impact — a repeat too; rule 1 is named first.
		{"escalation step, minor incident", step(domain.ImpactMinor, 1), domain.QuietHoursRuleEscalationStep},
		{"escalation step repeated, no impact", step(domain.ImpactNone, 4), domain.QuietHoursRuleEscalationStep},
		{"escalation step, critical incident", step(domain.ImpactCritical, 2), domain.QuietHoursRuleCritical},
		// Never: a recovery, a burn alert (D24).
		{"monitor recovered, critical incident", func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorRecovered, MonitorID: w.monitorAuto, IncidentID: critical}
		}, ""},
		{"service recovered, critical incident", withKind(domain.PhoneAlertServiceRecovered, func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{IncidentID: critical, ServiceState: "down"}
		}), ""},
		{"monitor burn", func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorBurn, MonitorID: w.monitorAuto}
		}, ""},
		{"service burn", func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertServiceBurn}
		}, ""},
	}

	check := func(label string, in domain.PhoneReserveInput, wantRule string, deferred bool) {
		t.Helper()
		res := w.reserve(t, in)
		row := w.row(t, res.ID)
		code, _ := w.ackOf(t, res.ID)
		if deferred {
			if res.Status != domain.PhoneReservationQuietHoursDeferred || res.Reason != domain.PhoneReasonQuietHoursDeferred ||
				row.reason != domain.PhoneReasonQuietHoursDeferred || res.AckCode != "" || code != "" || hasQuietNote(row.notes) {
				t.Errorf("%s: %+v row %s %v code %q; want quiet_hours_deferred, no code, no note", label, res, row.reason, row.notes, code)
			}
			return
		}
		if res.Status != domain.PhoneReservationProceed || row.reason != domain.PhoneReasonSending {
			t.Errorf("%s: %+v row %s; want proceed", label, res, row.reason)
			return
		}
		note := domain.PhoneNoteQuietHoursBroken(wantRule)
		switch {
		case wantRule != "" && !slices.Contains(row.notes, note):
			t.Errorf("%s: notes %v; want %s", label, row.notes, note)
		case wantRule == "" && hasQuietNote(row.notes):
			t.Errorf("%s: notes %v; want no quiet-hours note", label, row.notes)
		}
		w.finish(t, res.ID, domain.PhoneReasonSent)
	}

	for _, a := range alerts {
		for _, kind := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
			for _, user := range []bool{true, false} {
				for _, night := range []bool{true, false} {
					*clock = qhDayAt
					if night {
						*clock = qhNightAt
					}
					w.projectDefault(t, domain.ImpactCritical)
					label := a.name + " / " + string(kind) + map[bool]string{true: " / user", false: " / number"}[user] +
						map[bool]string{true: " / night", false: " / day"}[night]
					in := w.to(t, a.in(), kind, user)
					switch {
					case !user || !night:
						check(label, in, "", false)
					case a.rule == "":
						check(label, in, "", true)
					default:
						check(label, in, a.rule, false)
					}
				}
			}
		}
	}

	// Rule 1 for a monitor's DOWN needs both: the auto-incident switch and a critical default.
	*clock = qhNightAt
	for _, c := range []struct {
		name    string
		monitor string
		impact  domain.IncidentImpact
	}{
		{"auto-incident, project default major", w.monitorAuto, domain.ImpactMajor},
		{"no auto-incident, project default critical", w.monitorNoAuto, domain.ImpactCritical},
	} {
		w.projectDefault(t, c.impact)
		for _, kind := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
			check("monitor DOWN, "+c.name+" / "+string(kind), w.to(t, monitorDown(c.monitor)(), kind, true), "", true)
		}
	}
}

// §6.4 (revision 15): an SMS that buzzed through Ada's quiet hours carries `quiet_hours_broken:<rule>`
// for each rule of D17 that lets one through, BESIDE the notes its text already gave the row
// (`no_incident_ref`, `link_omitted`, §4.5) and still with its reply code (§5.2); the provider's answer
// merges its own notes in and the note stays; the same SMS outside the window carries no such note.
func TestQuietHoursSMSRangThroughNamesItsRule(t *testing.T) {
	w := newQhWorld(t)
	clock := pinQuietHoursClock(t, qhNightAt)
	w.projectDefault(t, domain.ImpactCritical)
	rules := []struct {
		rule string
		in   func() domain.PhoneReserveInput
	}{
		{domain.QuietHoursRuleCritical, func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: w.monitorAuto, MonitorSeq: 1}
		}},
		{domain.QuietHoursRuleEscalationStep, func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: 1,
				IncidentID: w.incident(t, domain.ImpactMinor, nil, false)}
		}},
		{domain.QuietHoursRuleUnknownCritical, func() domain.PhoneReserveInput {
			return domain.PhoneReserveInput{AlertKind: domain.PhoneAlertServiceHealth, ServiceState: "unknown",
				IncidentID: w.incident(t, domain.ImpactNone, serviceBasis("critical"), false)}
		}},
	}
	for _, r := range rules {
		for _, night := range []bool{true, false} {
			*clock = qhDayAt
			if night {
				*clock = qhNightAt
			}
			in := w.to(t, r.in(), domain.ChannelSMS, true)
			in.Notes = []string{domain.PhoneNoteNoIncidentRef, domain.PhoneNoteLinkOmitted}
			res := w.reserve(t, in)
			if res.Status != domain.PhoneReservationProceed {
				t.Fatalf("%s night=%v: %+v; want proceed", r.rule, night, res)
			}
			want := []string{domain.PhoneNoteNoIncidentRef, domain.PhoneNoteLinkOmitted}
			if night {
				want = append(want, domain.PhoneNoteQuietHoursBroken(r.rule))
			}
			if got := w.row(t, res.ID).notes; !slices.Equal(got, want) {
				t.Fatalf("%s night=%v: reserved notes %v; want %v", r.rule, night, got, want)
			}
			if in.AckEligible && res.AckCode == "" {
				t.Fatalf("%s night=%v: no reply code; the note must not take the code's place", r.rule, night)
			}
			if err := w.st.FinishPhoneDelivery(w.ctx, res.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent,
				HTTPStatus: 201, Notes: []string{domain.PhoneNoteLinkOmitted}}); err != nil {
				t.Fatal(err)
			}
			if got := w.row(t, res.ID).notes; !slices.Equal(got, want) {
				t.Fatalf("%s night=%v: notes after the answer %v; want %v", r.rule, night, got, want)
			}
		}
	}
}

// §6.4 on the event's retry: an SMS whose attempt went provider_unreachable is re-armed and judged
// again (retryPhoneDeliveryTx), and its notes are this attempt's — `quiet_hours_broken:<rule>` exactly
// once when this attempt is let through Ada's quiet hours by a rule, whether the first attempt already
// carried it (night, then night) or not (day, then night); none when this attempt is by day.
func TestQuietHoursSMSRearmedNamesItsRuleOnce(t *testing.T) {
	w := newQhWorld(t)
	clock := pinQuietHoursClock(t, qhNightAt)
	w.projectDefault(t, domain.ImpactCritical)
	note := domain.PhoneNoteQuietHoursBroken(domain.QuietHoursRuleCritical)
	for _, c := range []struct {
		name          string
		first, second time.Time
	}{
		{"night, then night", qhNightAt, qhNightAt},
		{"day, then night", qhDayAt, qhNightAt},
		{"night, then day", qhNightAt, qhDayAt},
	} {
		in := w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: w.monitorAuto, MonitorSeq: 1},
			domain.ChannelSMS, true)
		in.Notes = []string{domain.PhoneNoteLinkOmitted}
		*clock = c.first
		first := w.reserve(t, in)
		if first.Status != domain.PhoneReservationProceed {
			t.Fatalf("%s: first attempt %+v; want proceed", c.name, first)
		}
		w.finish(t, first.ID, domain.PhoneReasonProviderUnreachable)

		*clock = c.second
		again := w.reserve(t, in)
		if again.Status != domain.PhoneReservationProceed || again.ID != first.ID {
			t.Fatalf("%s: the event's retry %+v; want the same row re-armed (%s)", c.name, again, first.ID)
		}
		want := []string{domain.PhoneNoteLinkOmitted}
		if c.second.Equal(qhNightAt) {
			want = append(want, note)
		}
		row := w.row(t, again.ID)
		if !slices.Equal(row.notes, want) || row.reason != domain.PhoneReasonSending {
			t.Fatalf("%s: re-armed row %s notes %v; want sending with %v", c.name, row.reason, row.notes, want)
		}
		w.finish(t, again.ID, domain.PhoneReasonSent)
	}
}

// P21 (c), D17, D32: a monitor's DOWN is decided by the project's default impact and the monitor's
// auto-incident switch, never by the incident row — the same decision before the reconciler opens the
// incident and after, whatever impact that row carries.
func TestQuietHoursMonitorDownSameDecisionBeforeAndAfterItsIncident(t *testing.T) {
	w := newQhWorld(t)
	pinQuietHoursClock(t, qhNightAt)
	down := func() domain.PhoneReservation {
		in := w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: w.monitorAuto, MonitorSeq: 1},
			domain.ChannelVoice, true)
		res := w.reserve(t, in)
		if res.Status == domain.PhoneReservationProceed {
			w.finish(t, res.ID, domain.PhoneReasonSent)
		}
		return res
	}
	broken := func(res domain.PhoneReservation) bool {
		return res.Status == domain.PhoneReservationProceed &&
			slices.Contains(w.row(t, res.ID).notes, domain.PhoneNoteQuietHoursBroken(domain.QuietHoursRuleCritical))
	}

	w.projectDefault(t, domain.ImpactCritical)
	before := down()
	inc := w.openAuto(t, w.monitorAuto)
	// The row the reconciler opened says major (as if the default changed after it opened): not read.
	w.exec(t, `UPDATE incidents SET impact = 'major' WHERE id = $1`, inc.ID)
	after := down()
	if !broken(before) || !broken(after) || after.IncidentID != inc.ID || before.IncidentID != "" {
		t.Fatalf("project default critical: before %+v after %+v (incident %s); want both rung through as critical",
			before, after, inc.ID)
	}

	w.projectDefault(t, domain.ImpactMajor)
	w.exec(t, `UPDATE incidents SET impact = 'critical' WHERE id = $1`, inc.ID) // the row says critical: not read
	after = down()
	w.exec(t, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, inc.ID)
	before = down()
	if before.Status != domain.PhoneReservationQuietHoursDeferred || after.Status != domain.PhoneReservationQuietHoursDeferred {
		t.Fatalf("project default major: before %+v after %+v; want both deferred", before, after)
	}
}

// §6.3 "an alert that would not ring anyway reserves no slot": a deferred row holds no storm slot, so
// the next alert within the limit still rings; and a row met again by its event's retry
// (provider_unreachable) is judged again, quiet hours before the storm guard.
func TestQuietHoursDeferredSpendsNoStormSlot(t *testing.T) {
	w := newQhWorld(t)
	clock := pinQuietHoursClock(t, qhNightAt)
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1, PerNumberPerHour: 1})
	burn := func() domain.PhoneReserveInput {
		return w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorBurn, MonitorID: w.monitorAuto},
			domain.ChannelSMS, true)
	}
	for i := 0; i < 3; i++ {
		if res := w.reserve(t, burn()); res.Status != domain.PhoneReservationQuietHoursDeferred {
			t.Fatalf("deferred %d: %+v", i, res)
		}
	}
	*clock = qhDayAt
	first := w.reserve(t, burn())
	if first.Status != domain.PhoneReservationProceed {
		t.Fatalf("the first alert after three deferred ones, within a limit of one: %+v", first)
	}
	w.finish(t, first.ID, domain.PhoneReasonSent)
	if res := w.reserve(t, burn()); res.Status != domain.PhoneReservationStormLimited {
		t.Fatalf("the second, over the limit: %+v", res)
	}

	// A re-armed row: quiet hours are judged before the storm guard again — the window that began
	// meanwhile closes it `quiet_hours_deferred` (not storm_limited), with no code and no attempt.
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000})
	in := w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: w.monitorAuto, MonitorSeq: 1},
		domain.ChannelSMS, true)
	w.projectDefault(t, domain.ImpactMajor)
	res := w.reserve(t, in)
	if res.Status != domain.PhoneReservationProceed || res.AckCode == "" {
		t.Fatalf("by day: %+v", res)
	}
	w.finish(t, res.ID, domain.PhoneReasonProviderUnreachable)
	*clock = qhNightAt
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1, PerNumberPerHour: 1})
	again := w.reserve(t, in)
	row := w.row(t, res.ID)
	code, _ := w.ackOf(t, res.ID)
	if again.Status != domain.PhoneReservationQuietHoursDeferred || again.ID != res.ID ||
		row.reason != domain.PhoneReasonQuietHoursDeferred || row.attempts != 1 || code != "" {
		t.Fatalf("the event's retry at night: %+v row %s attempts %d code %q", again, row.reason, row.attempts, code)
	}
}

// §5.4, §6.3 "Which obstacle is named": a voice retry is judged route → telephony → quiet hours →
// storm, as a first delivery is; a retry closed by quiet hours is `quiet_hours_deferred` even when the
// storm guard would refuse it too; one let through names its rule.
func TestQuietHoursVoiceRetryOrder(t *testing.T) {
	w := newRtWorld(t)
	clock := pinQuietHoursClock(t, qhDayAt)
	mon := w.autoMonitor(t, "qh-retry")
	w.openAuto(t, mon)
	setQuietHours(t, w.phoneChannelWorld, w.ada, &qhNight)
	w.exec(t, `UPDATE projects SET default_incident_impact = 'major' WHERE id = $1`, w.project)
	roomy := domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	tight := domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1} // the first call holds the slot

	claimAt := func(label string, set func(), wantStatus domain.PhoneRetryClaimStatus, wantReason string, wantNotes ...string) {
		t.Helper()
		*clock = qhDayAt
		w.setStorm(t, roomy)
		parent, _ := w.scheduledCall(t, mon)
		*clock = qhNightAt
		set()
		c := w.claim(t, parent)
		w.telephony(t, true, domain.TelephonyProviderTwilio)
		w.setStorm(t, roomy)
		w.exec(t, `UPDATE projects SET default_incident_impact = 'major' WHERE id = $1`, w.project)
		kids := w.children(t, parent)
		wantRow := wantReason
		if wantStatus == domain.PhoneRetryProceed {
			wantRow = domain.PhoneReasonSending
		}
		if c.Status != wantStatus || c.Reason != wantReason || len(kids) != 1 || kids[0].reason != wantRow ||
			len(kids[0].notes) != len(wantNotes) || (len(wantNotes) > 0 && !slices.Equal(kids[0].notes, wantNotes)) {
			t.Fatalf("%s: claim %+v children %+v; want %s %q %v", label, c, kids, wantStatus, wantReason, wantNotes)
		}
		if c.Status == domain.PhoneRetryProceed {
			if err := w.st.FinishPhoneDelivery(w.ctx, c.ChildID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
				t.Fatal(err)
			}
		}
	}

	claimAt("telephony off and quiet hours", func() { w.telephony(t, false, domain.TelephonyProviderTwilio) },
		domain.PhoneRetryClosed, domain.PhoneReasonTelephonyDisabled)
	claimAt("quiet hours and the storm guard", func() { w.setStorm(t, tight) },
		domain.PhoneRetryClosed, domain.PhoneReasonQuietHoursDeferred)
	claimAt("quiet hours alone", func() {}, domain.PhoneRetryClosed, domain.PhoneReasonQuietHoursDeferred)
	claimAt("let through as critical, room in the storm guard",
		func() { w.exec(t, `UPDATE projects SET default_incident_impact = 'critical' WHERE id = $1`, w.project) },
		domain.PhoneRetryProceed, "", domain.PhoneNoteQuietHoursBroken(domain.QuietHoursRuleCritical))
	claimAt("let through as critical, the storm guard refuses",
		func() {
			w.exec(t, `UPDATE projects SET default_incident_impact = 'critical' WHERE id = $1`, w.project)
			w.setStorm(t, tight)
		},
		domain.PhoneRetryClosed, domain.PhoneReasonStormLimited, domain.PhoneNoteStormPerNumber)
	*clock = qhDayAt
	w.setStorm(t, roomy)
	parent, _ := w.scheduledCall(t, mon)
	w.setStorm(t, tight)
	if c := w.claim(t, parent); c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonStormLimited {
		t.Fatalf("by day, the storm guard alone: %+v", c)
	}
}

// FR-041c code review P3-1, §5.4, §6.3 "Which obstacle is named": a voice retry met by quiet hours, a
// full storm guard and a spent quota at once is closed by the earliest, quiet hours, and neither touches
// a quota counter — not `used`, not the refusal mark (refused_at), no row created — nor takes a storm
// slot. Lifted one at a time: without quiet hours the storm guard names it, the counters still as they
// were; without the storm guard too, the quota does, and marks the refusal on the instance's counter
// (§6.1: the project's minute is given back, its counter as it was). A quota judged before the others
// fails every step.
func TestPhoneVoiceRetryAllObstaclesAtOnce(t *testing.T) {
	w := newRtWorld(t)
	clock := pinQuietHoursClock(t, qhDayAt)
	mon := w.autoMonitor(t, "qh-storm-quota")
	w.openAuto(t, mon)
	setQuietHours(t, w.phoneChannelWorld, w.ada, &qhNight)
	w.exec(t, `UPDATE projects SET default_incident_impact = 'major' WHERE id = $1`, w.project) // no rule of D17 lets a DOWN through
	roomy := domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	full := domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1} // every earlier call holds a slot
	quota := func(limit *int) {
		t.Helper()
		w.exec(t, `UPDATE instance_settings SET telephony = telephony || jsonb_build_object('quota_call_minutes', $1::int)
			 WHERE id = true`, limit)
	}
	spent := 1

	type counterRow struct {
		scopeKind, scopeID, kind string
		month                    time.Time
		used                     int64
		refusedAt                *time.Time
	}
	counters := func() []counterRow {
		t.Helper()
		rows, err := w.st.pool.Query(w.ctx, `SELECT scope_kind, scope_id::text, kind, month, used, refused_at
			  FROM phone_quota_usage ORDER BY scope_kind, scope_id, kind, month`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []counterRow
		for rows.Next() {
			var r counterRow
			if err := rows.Scan(&r.scopeKind, &r.scopeID, &r.kind, &r.month, &r.used, &r.refusedAt); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	slots := func() int {
		t.Helper()
		var n int
		if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM phone_deliveries
			 WHERE reason IN ('sending', 'sent', 'provider_rejected', 'outcome_unknown')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// retry places a call by day with nothing in its way, lets it go unanswered (its minute given back),
	// sets the obstacles — quiet hours when night, the storm guard as storm, the instance's minutes
	// spent — and claims its due retry: the claim, the counters before and after, the slots before and
	// after.
	retry := func(label string, night bool, storm domain.TelephonyStorm) (domain.PhoneRetryClaim, []counterRow, []counterRow, int, int) {
		t.Helper()
		*clock = qhDayAt
		w.setStorm(t, roomy)
		quota(nil)
		parent, _ := w.scheduledCall(t, mon)
		if night {
			*clock = qhNightAt
		}
		w.setStorm(t, storm)
		quota(&spent)
		w.exec(t, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
			VALUES ('instance', $1, date_trunc('month', now() AT TIME ZONE 'UTC')::date, 'call_minutes', $2)
			ON CONFLICT (scope_kind, scope_id, month, kind) DO UPDATE SET used = EXCLUDED.used`,
			domain.PhoneQuotaInstanceScopeID, spent)
		before, slotsBefore := counters(), slots()
		c := w.claim(t, parent)
		kids := w.children(t, parent)
		if len(kids) != 1 || kids[0].reason != c.Reason {
			t.Fatalf("%s: claim %+v children %+v; want one child closed with the claim's reason", label, c, kids)
		}
		return c, before, counters(), slotsBefore, slots()
	}

	// All three at once: quiet hours, the earliest.
	c, before, after, s0, s1 := retry("all three", true, full)
	if c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonQuietHoursDeferred || len(c.Notes) != 0 {
		t.Fatalf("all three: %+v; want closed quiet_hours_deferred", c)
	}
	if !reflect.DeepEqual(before, after) || s0 != s1 {
		t.Fatalf("all three: counters %+v → %+v, slots %d → %d; want nothing taken", before, after, s0, s1)
	}

	// Quiet hours lifted: the storm guard.
	c, before, after, s0, s1 = retry("storm and quota", false, full)
	if c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonStormLimited ||
		!slices.Equal(c.Notes, []string{domain.PhoneNoteStormPerNumber}) {
		t.Fatalf("storm and quota: %+v; want closed storm_limited per number", c)
	}
	if !reflect.DeepEqual(before, after) || s0 != s1 {
		t.Fatalf("storm and quota: counters %+v → %+v, slots %d → %d; want nothing taken", before, after, s0, s1)
	}

	// The storm guard lifted too: the quota, its refusal marked on the instance's minutes.
	c, before, after, s0, s1 = retry("quota alone", false, roomy)
	if c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonQuotaExceeded ||
		!slices.Equal(c.Notes, []string{domain.PhoneNoteQuotaInstance}) {
		t.Fatalf("quota alone: %+v; want closed quota_exceeded naming the instance", c)
	}
	if s0 != s1 {
		t.Fatalf("quota alone: slots %d → %d; a refused retry holds none", s0, s1)
	}
	if len(before) != len(after) {
		t.Fatalf("quota alone: counters %+v → %+v", before, after)
	}
	for i, b := range before {
		a := after[i]
		instanceMinutes := b.scopeKind == domain.PhoneQuotaScopeInstance && b.kind == domain.PhoneQuotaCallMinutes
		if a.used != b.used || (a.refusedAt != nil) != (b.refusedAt != nil || instanceMinutes) {
			t.Fatalf("quota alone: counter %+v → %+v; want used unchanged, the refusal marked on the instance's minutes only", b, a)
		}
	}
}

// T5 review 1: a stored zone the database can no longer load (an OS tzdata update dropped it) fails
// OPEN — not in force: a delivery rings ("when in doubt, page"), with one warning naming the person;
// the owner's reads return the window with active false, so the person can see and change it; the
// number's writes and the preferences write still work; a voice retry is claimed.
func TestQuietHoursZoneTheDatabaseCannotLoadFailsOpen(t *testing.T) {
	w := newQhWorld(t)
	pinQuietHoursClock(t, qhNightAt)
	var logs strings.Builder
	w.st.logger = slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, nil))
	t.Cleanup(func() { w.st.logger = nil })
	gone := domain.QuietHours{TZ: "Mars/Gone", Start: "22:00", End: "07:00"}
	w.exec(t, `UPDATE user_phones SET quiet_hours = '{"tz":"Mars/Gone","start":"22:00","end":"07:00"}' WHERE user_id = $1`, w.ada)
	w.projectDefault(t, domain.ImpactMajor) // a DOWN that would be deferred in force

	for _, kind := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
		in := w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertMonitorDown, MonitorID: w.monitorAuto, MonitorSeq: 1},
			kind, true)
		res, err := w.st.ReservePhoneDelivery(w.ctx, in)
		if err != nil || res.Status != domain.PhoneReservationProceed || hasQuietNote(w.row(t, res.ID).notes) {
			t.Fatalf("%s under an unloadable zone: %+v %v; want proceed without a note", kind, res, err)
		}
		w.finish(t, res.ID, domain.PhoneReasonSent)
	}
	if !strings.Contains(logs.String(), w.ada) || !strings.Contains(logs.String(), "quiet") || strings.Contains(logs.String(), pdNumber[3:]) {
		t.Fatalf("the warning: %q; want one naming the person, never the number", logs.String())
	}

	got, err := w.st.GetUserPhone(w.ctx, w.ada)
	if err != nil || got == nil {
		t.Fatalf("the owner's read: %+v %v", got, err)
	}
	wantQuietHours(t, "the owner's read", got.QuietHours, &gone, false)
	lang := "de-DE"
	p, err := w.st.SetUserPhonePreferences(w.ctx, w.ada, domain.UserPhonePreferences{SetLanguage: true, Language: &lang})
	if err != nil {
		t.Fatalf("a language write: %v", err)
	}
	wantQuietHours(t, "a language write", p.QuietHours, &gone, false)
	replaced, _, err := w.st.SetUserPhone(w.ctx, w.ada, "+447700900123", fixtureActor)
	if err != nil {
		t.Fatalf("replacing the number: %v", err)
	}
	wantQuietHours(t, "replacing the number", replaced.QuietHours, &gone, false)
	p = setQuietHours(t, w.phoneChannelWorld, w.ada, &qhNight)
	wantQuietHours(t, "a new window", p.QuietHours, &qhNight, true)
}

func TestQuietHoursVoiceRetryUnderAnUnloadableZoneIsPlaced(t *testing.T) {
	w := newRtWorld(t)
	pinQuietHoursClock(t, qhNightAt)
	mon := w.autoMonitor(t, "qh-gone")
	w.openAuto(t, mon)
	w.exec(t, `UPDATE projects SET default_incident_impact = 'major' WHERE id = $1`, w.project)
	parent, _ := w.scheduledCall(t, mon)
	w.exec(t, `UPDATE user_phones SET quiet_hours = '{"tz":"Mars/Gone","start":"22:00","end":"07:00"}' WHERE user_id = $1`, w.ada)
	c, err := w.st.ClaimPhoneRetry(w.ctx, parent, w.target(t), domain.PhoneProviderUsed{})
	if err != nil || c.Status != domain.PhoneRetryProceed || len(c.Notes) != 0 {
		t.Fatalf("the retry under an unloadable zone: %+v %v; want placed", c, err)
	}
}

// T5 review 2: a service health alert whose event names no incident (the outbox's best-effort link
// failed) is judged by the service's open auto-incident, read in the transaction — rules 1 and 3.
func TestQuietHoursServiceAlertWithoutItsIncidentLinked(t *testing.T) {
	w := newQhWorld(t)
	pinQuietHoursClock(t, qhNightAt)
	svc := func(slug string) string {
		s, err := w.st.CreateService(w.ctx, domain.Service{ProjectID: w.project, Slug: slug, Name: slug})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	alert := func(serviceID, state string) domain.PhoneReservation {
		in := w.to(t, domain.PhoneReserveInput{AlertKind: domain.PhoneAlertServiceHealth, ServiceID: serviceID,
			ServiceState: state}, domain.ChannelVoice, true)
		res := w.reserve(t, in)
		if res.Status == domain.PhoneReservationProceed {
			w.finish(t, res.ID, domain.PhoneReasonSent)
		}
		return res
	}
	rang := func(res domain.PhoneReservation, rule string) bool {
		return res.Status == domain.PhoneReservationProceed &&
			slices.Contains(w.row(t, res.ID).notes, domain.PhoneNoteQuietHoursBroken(rule))
	}

	critical := svc("payments")
	openServiceFixture(t, w.st, w.ctx, w.project, critical, "payments down", domain.ImpactCritical)
	if res := alert(critical, "down"); !rang(res, domain.QuietHoursRuleCritical) {
		t.Fatalf("its open auto-incident is critical: %+v", res)
	}

	unknown := svc("search")
	inc := openServiceFixture(t, w.st, w.ctx, w.project, unknown, "search unknown", domain.ImpactCritical)
	w.exec(t, `UPDATE incidents SET impact = 'none' WHERE id = $1`, inc.ID) // the mapping says down → critical
	if res := alert(unknown, "unknown"); !rang(res, domain.QuietHoursRuleUnknownCritical) {
		t.Fatalf("unknown, its incident's mapping grades down critical: %+v", res)
	}

	major := svc("mail")
	openServiceFixture(t, w.st, w.ctx, w.project, major, "mail down", domain.ImpactMajor)
	if res := alert(major, "down"); res.Status != domain.PhoneReservationQuietHoursDeferred {
		t.Fatalf("its open auto-incident is major: %+v", res)
	}
	none := svc("cdn")
	if res := alert(none, "down"); res.Status != domain.PhoneReservationQuietHoursDeferred {
		t.Fatalf("no open auto-incident: %+v", res)
	}
	resolved := svc("dns")
	inc = openServiceFixture(t, w.st, w.ctx, w.project, resolved, "dns down", domain.ImpactCritical)
	w.exec(t, `UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, inc.ID)
	if res := alert(resolved, "down"); res.Status != domain.PhoneReservationQuietHoursDeferred {
		t.Fatalf("its critical auto-incident resolved: %+v", res)
	}
}

// syncWriter serializes writes to a strings.Builder for a logger.
type syncWriter struct {
	mu sync.Mutex
	w  *strings.Builder
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
