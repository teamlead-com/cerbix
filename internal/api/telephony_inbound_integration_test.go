package api_test

// FR-041b §5.1–§5.4, P10, P11, P21 on PostgreSQL: the TelephonyRouter over the REAL store and the REAL
// provider built from the stored settings (telephony.Service.CurrentInbound), signed as the provider
// signs. Every outcome of mock §6 (6n, 6o, 6q) the store decides, with the rows it leaves behind: the
// audit target `· via=sms|voice`, the phone_actions row only on a grant, nothing on a refusal.
//
// Each test runs in a database of its own (newVoiceCodeDB). No fixture holds a secret-shaped string.

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

type inDB struct {
	*voiceCodeDB
	m         *inboundCounter
	h         http.Handler // the TelephonyRouter
	app       http.Handler // the session API, for Regenerate URLs
	key       string
	project   string
	actor     store.AuditActor
	chen      string // the acknowledger of 6n's "Already acknowledged by Chen Li"
	numbers   int
	stamped   int       // deliveries given an explicit created_at, so their order is stated
	stampBase time.Time // the database's now() less one second, taken at the first stamp
}

func newInDB(t *testing.T) *inDB {
	t.Helper()
	d := &inDB{voiceCodeDB: newVoiceCodeDB(t), m: &inboundCounter{}}
	ts := inSettings()
	ts.Storm = domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	ts.Normalize()
	if err := d.st.SaveTelephonySettings(d.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatalf("save telephony settings: %v", err)
	}
	d.key = d.routeKey()
	handler := api.New(d.st, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithMetrics(d.m).
		WithTelephony(telephony.NewService(storeSettings{d.st}, nil)).
		WithSettings(settings.New(d.st, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600}, slog.New(slog.NewTextHandler(io.Discard, nil))))
	d.h, d.app = handler.TelephonyRouter(), handler.Router()

	org, err := d.st.CreateOrganization(d.ctx, "acme", "Acme Secret Org")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := d.st.CreateProject(d.ctx, org.ID, "hidden-proj", "Hidden Project Name")
	if err != nil {
		t.Fatal(err)
	}
	d.project = proj.ID
	d.actor = store.AuditActor{ActorUserID: d.admin.UserID, Label: "ga@example.com"}
	d.chen = d.user("chen@example.com", "Chen Li")
	return d
}

// routeKey is the instance's key, read from the settings' inbound URLs as an admin reads it.
func (d *inDB) routeKey() string {
	d.t.Helper()
	in, err := d.st.TelephonyInbound(d.ctx)
	if err != nil || in.SMSURL == nil {
		d.t.Fatalf("inbound: %+v %v", in, err)
	}
	return strings.TrimSuffix(strings.TrimPrefix(*in.SMSURL, inBase+"/api/v1/telephony/"), "/sms")
}

func (d *inDB) user(email, name string) string {
	d.t.Helper()
	u, err := d.st.CreateLocalUser(d.ctx, email, name, "x", false)
	if err != nil {
		d.t.Fatal(err)
	}
	return u.ID
}

func (d *inDB) nextNumber() string {
	d.numbers++
	return fmt.Sprintf("+141555501%02d", 10+d.numbers)
}

func (d *inDB) verify(uid, number string) {
	d.t.Helper()
	_, code, err := d.st.SetUserPhone(d.ctx, uid, number, fixtureAuditActor)
	if err != nil {
		d.t.Fatalf("set phone: %v", err)
	}
	if _, err := d.st.VerifyUserPhone(d.ctx, uid, code, fixtureAuditActor); err != nil {
		d.t.Fatalf("verify phone: %v", err)
	}
}

// inPerson is an editor of the project with a verified number and a user-bound SMS and voice channel.
type inPerson struct {
	id, number, sms, voice string
}

func (d *inDB) person(email, name string) inPerson {
	d.t.Helper()
	p := inPerson{id: d.user(email, name), number: d.nextNumber()}
	if _, err := d.st.CreateProjectMembership(d.ctx, d.project, p.id, domain.RoleEditor, fixtureAuditActor); err != nil {
		d.t.Fatal(err)
	}
	d.verify(p.id, p.number)
	p.sms = d.channel(domain.ChannelSMS, p.id)
	p.voice = d.channel(domain.ChannelVoice, p.id)
	return p
}

func (d *inDB) channel(typ domain.ChannelType, uid string) string {
	d.t.Helper()
	ch, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: typ,
		Name: string(typ) + " " + uid, Recipient: domain.PhoneRecipientUser, RecipientUserID: uid, Enabled: true}, "", d.actor)
	if err != nil {
		d.t.Fatalf("user channel: %v", err)
	}
	return ch.ID
}

// monitor is an auto-incident monitor named name, with an escalation ladder when ladder.
func (d *inDB) monitor(name string, ladder bool) string {
	d.t.Helper()
	m := domain.Monitor{RecoveryThreshold: 1, ProjectID: d.project, Name: name, Type: domain.MonitorHTTP,
		Target: "https://" + name + ".example.com/", IntervalSeconds: 30, Region: "core", Enabled: true, AutoIncident: true}
	if ladder {
		m.EscalationPolicyID = d.policy()
	}
	out, err := d.st.CreateMonitorWithLinksByPrincipal(d.ctx, m, store.MonitorLinks{}, d.actor)
	if err != nil {
		d.t.Fatalf("monitor: %v", err)
	}
	// In its first outage: the sequence this rig's DOWN carries (MonitorSeq 1), so an auto-incident
	// opened now is that DOWN's (D32 revision 14 attaches a row only to the incident of its own outage).
	d.exec(`UPDATE monitors SET state_sequence = 1 WHERE id = $1`, out.ID)
	return out.ID
}

func (d *inDB) policy() string {
	d.t.Helper()
	dutyCh, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: domain.ChannelSMS,
		Name: "ladder " + d.nextNumber(), Recipient: domain.PhoneRecipientNumber, Enabled: true}, d.nextNumber(), d.actor)
	if err != nil {
		d.t.Fatalf("ladder channel: %v", err)
	}
	p, err := d.st.CreateEscalationPolicy(d.ctx, domain.EscalationPolicy{ProjectID: d.project, Name: "ladder " + dutyCh.ID,
		Steps: []domain.EscalationStep{{AfterSeconds: 0, Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: dutyCh.ID}}}}})
	if err != nil {
		d.t.Fatalf("policy: %v", err)
	}
	return p.ID
}

func (d *inDB) service(slug string) string {
	d.t.Helper()
	s, err := d.st.CreateService(d.ctx, domain.Service{ProjectID: d.project, Slug: slug, Name: "The " + slug + " service"})
	if err != nil {
		d.t.Fatalf("service: %v", err)
	}
	return s.ID
}

// incident opens an auto-incident of the monitor. A service's escalation step in these tests names a
// monitor's incident: the reply names the row's subject, and the door acts on the incident the row names.
func (d *inDB) incident(monitorID, _ string) (id, ref string) {
	d.t.Helper()
	inc, err := testdb.OpenAutoIncident(d.ctx, d.conn, d.st, domain.Incident{ProjectID: d.project, MonitorID: monitorID,
		Title: "down", Status: domain.IncidentInvestigating, Source: domain.SourceAuto}, "down", "system")
	if err != nil {
		d.t.Fatalf("open incident: %v", err)
	}
	return inc.ID, d.ref(inc.ID)
}

func (d *inDB) ref(incidentID string) string {
	d.t.Helper()
	var ref string
	if err := d.conn.QueryRow(d.ctx, `SELECT ref FROM incidents WHERE id = $1`, incidentID).Scan(&ref); err != nil {
		d.t.Fatal(err)
	}
	return ref
}

func (d *inDB) exec(sql string, args ...any) {
	d.t.Helper()
	if _, err := d.conn.Exec(d.ctx, sql, args...); err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
}

func (d *inDB) uuid() string {
	d.t.Helper()
	var id string
	if err := d.conn.QueryRow(d.ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		d.t.Fatal(err)
	}
	return id
}

// alert is one delivery to p, sent: kind sms or voice; the subject a monitor (or a service); an
// escalation step names its incident. It returns the row and its ACK code ("" for a call).
func (d *inDB) alert(p inPerson, kind domain.ChannelType, alertKind, monitorID, serviceID, incidentID string) (string, string) {
	d.t.Helper()
	return d.alertOfOutage(p, kind, alertKind, monitorID, serviceID, incidentID, 1)
}

// alertOfOutage is alert with a monitor DOWN's outage stated: seq is the MonitorSeq the DOWN carries
// (the monitor's state_sequence must have reached it).
func (d *inDB) alertOfOutage(p inPerson, kind domain.ChannelType, alertKind, monitorID, serviceID, incidentID string,
	seq int64) (string, string) {
	d.t.Helper()
	ch := p.sms
	if kind == domain.ChannelVoice {
		ch = p.voice
	}
	in := domain.PhoneReserveInput{ProjectID: d.project, ChannelID: ch, OutboxEventID: d.uuid(), Kind: kind,
		AlertKind: alertKind, MonitorID: monitorID, ServiceID: serviceID, IncidentID: incidentID, UserID: p.id,
		Number: p.number, AckEligible: kind == domain.ChannelSMS}
	if alertKind == domain.PhoneAlertEscalationStep {
		in.EscalationStep = 1
	}
	if alertKind == domain.PhoneAlertMonitorDown {
		in.MonitorSeq = seq
	}
	r, err := d.st.ReservePhoneDelivery(d.ctx, in)
	if err != nil || r.Status != domain.PhoneReservationProceed {
		d.t.Fatalf("reserve: %+v %v", r, err)
	}
	if kind == domain.ChannelSMS && r.AckCode == "" {
		d.t.Fatalf("an actionable user-bound SMS got no code: %+v", r)
	}
	if err := d.st.FinishPhoneDelivery(d.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		d.t.Fatalf("finish: %v", err)
	}
	// created_at is stated, never waited for: each delivery is one millisecond after the one before it,
	// so "newest first" reads the same on any machine. The base is the database's now(), taken once, one
	// second back: every stamp stays now-like and none is later than anything the test does after its
	// first delivery.
	if d.stamped == 0 {
		if err := d.conn.QueryRow(d.ctx, `SELECT now() - interval '1 second'`).Scan(&d.stampBase); err != nil {
			d.t.Fatal(err)
		}
	}
	d.stamped++
	d.exec(`UPDATE phone_deliveries SET created_at = $2::timestamptz + $3 * interval '1 millisecond' WHERE id = $1`,
		r.ID, d.stampBase, d.stamped)
	return r.ID, r.AckCode
}

// down is a monitor DOWN SMS to p about monitorID.
func (d *inDB) down(p inPerson, monitorID string) (string, string) {
	d.t.Helper()
	return d.alert(p, domain.ChannelSMS, domain.PhoneAlertMonitorDown, monitorID, "", "")
}

func (d *inDB) send(from, text string) string {
	d.t.Helper()
	return smsReply(d.t, sendInbound(d.h, inReq{form: sms(from, text)}, d.key))
}

func (d *inDB) press(deliveryID, digits string) string {
	d.t.Helper()
	rec := sendInbound(d.h, inReq{route: "/voice/gather?d=" + deliveryID,
		form: url.Values{"Digits": {digits}, "CallSid": {"CA" + strings.Repeat("0f", 16)}}}, d.key)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != inTwiML {
		d.t.Fatalf("keypress = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	return rec.Body.String()
}

// say is the TwiML answer of one spoken sentence.
func say(text, language string) string {
	return `<Response><Say language="` + language + `">` + text + `</Say></Response>`
}

// audits are the targets of the action's audit rows, oldest first.
func (d *inDB) audits(action string) []string {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx, `SELECT target FROM audit_logs WHERE action = $1 ORDER BY created_at, id`, action)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// actions are the incident's phone_actions as "action via minutes delivery", oldest first.
func (d *inDB) actions(incidentID string) []string {
	d.t.Helper()
	rows, err := d.conn.Query(d.ctx, `SELECT action, via, COALESCE(minutes, 0), COALESCE(delivery_id::text, '')
		FROM phone_actions WHERE incident_id = $1 ORDER BY created_at, id`, incidentID)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var action, via, delivery string
		var minutes int
		if err := rows.Scan(&action, &via, &minutes, &delivery); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %d %s", action, via, minutes, delivery))
	}
	return out
}

func (d *inDB) totalWrites() int {
	d.t.Helper()
	return d.count(`SELECT count(*)::int FROM phone_actions`) + d.count(`SELECT count(*)::int FROM audit_logs
		WHERE action IN ('incident.acknowledge', 'incident.snooze')`) +
		d.count(`SELECT count(*)::int FROM incidents WHERE acknowledged_at IS NOT NULL OR escalation_snoozed_at IS NOT NULL`)
}

func (d *inDB) acknowledgeAs(incidentID, userID string) {
	d.t.Helper()
	d.exec(`UPDATE incidents SET acknowledged_at = now(), acknowledged_by = $2 WHERE id = $1`, incidentID, userID)
}

// resolve settles the incident by hand, as a resolve racing the reply leaves it: its codes stay open.
func (d *inDB) resolve(incidentID string) {
	d.t.Helper()
	d.exec(`UPDATE incidents SET status = 'resolved', resolved_at = now() WHERE id = $1`, incidentID)
}

// §5.1: Regenerate URLs replaces the key in one transaction — the old one selects nothing at once.
func TestRegeneratedKeyRefusesTheOldOne(t *testing.T) {
	d := newInDB(t)
	p := d.person("ada@example.com", "Ada Park")
	old := d.key
	if rec := sendInbound(d.h, inReq{form: sms(p.number, "hello")}, old); rec.Code != http.StatusOK {
		t.Fatalf("the current key: %d", rec.Code)
	}
	rec := do(d.app, d.admin, http.MethodPost, "/api/v1/settings/telephony/regenerate-routes", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body.String())
	}
	d.key = d.routeKey()
	if d.key == old {
		t.Fatal("the key did not change")
	}
	rec = sendInbound(d.h, inReq{form: sms(p.number, "hello")}, old)
	if rec.Code != http.StatusForbidden || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
		t.Errorf("the old key after a regenerate = %d %s, want the 403", rec.Code, rec.Body.String())
	}
	if rec := sendInbound(d.h, inReq{form: sms(p.number, "hello")}, d.key); rec.Code != http.StatusOK {
		t.Errorf("the new key: %d", rec.Code)
	}
}

// §5.2, P11: a number that is nobody's current verified number gets no reply of any kind — a stranger,
// the shared duty phone of a number channel, a person whose number was removed or replaced after the
// code was sent — and a code issued to a number while someone else held it is not open for its present
// holder.
func TestSMSStrangerGetsNothing(t *testing.T) {
	d := newInDB(t)
	mon := d.monitor("payments-api", true)
	inc, _ := d.incident(mon, "")
	ada := d.person("ada@example.com", "Ada Park")
	_, adaCode := d.down(ada, mon)
	bob := d.person("bob@example.com", "Bob Stone")
	_, bobCode := d.down(bob, mon)

	duty := d.nextNumber()
	if _, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: domain.ChannelSMS,
		Name: "duty phone", Recipient: domain.PhoneRecipientNumber, Enabled: true}, duty, d.actor); err != nil {
		t.Fatal(err)
	}

	if got := d.send("+14155550199", "ACK "+adaCode); got != "" {
		t.Errorf("a stranger got %q", got)
	}
	if got := d.send(duty, "ACK"); got != "" {
		t.Errorf("the duty phone got %q", got)
	}
	if err := d.st.DeleteUserPhone(d.ctx, ada.id, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	if got := d.send(ada.number, "ACK "+adaCode); got != "" {
		t.Errorf("a removed number got %q", got)
	}
	// Bob replaces his number; Carol verifies Bob's old one and replies with Bob's code.
	d.verify(bob.id, d.nextNumber())
	if got := d.send(bob.number, "ACK "+bobCode); got != "" {
		t.Errorf("a replaced number got %q", got)
	}
	if d.m.last() != "sms/stranger" {
		t.Errorf("metric = %q, want sms/stranger", d.m.last())
	}
	carol := d.user("carol@example.com", "Carol")
	if _, err := d.st.CreateProjectMembership(d.ctx, d.project, carol, domain.RoleEditor, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	d.verify(carol, bob.number)
	if got := d.send(bob.number, "ACK "+bobCode); got != "No open alert for this number." {
		t.Errorf("the number's new holder with its old holder's code got %q", got)
	}
	if n := d.totalWrites(); n != 0 {
		t.Errorf("%d writes", n)
	}
	if n := d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_at IS NULL`, inc); n != 1 {
		t.Error("the incident was acknowledged")
	}
}

// Mock 6n: every outcome of ACK, with the rows each leaves.
func TestSMSAckOutcomes(t *testing.T) {
	d := newInDB(t)

	// Acknowledged, by code: audit `· via=sms`, one phone action, the code closed.
	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	inc, ref := d.incident(mon, "")
	row, code := d.down(ada, mon)
	if got, want := d.send(ada.number, "ACK "+code), "Acknowledged: incident "+ref+" payments-api."; got != want {
		t.Errorf("ACK <code> = %q, want %q", got, want)
	}
	if got, want := d.audits("incident.acknowledge"), []string{"incident " + inc + " · acknowledged · via=sms"}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("audit = %v, want %v", got, want)
	}
	if got, want := d.actions(inc), []string{"ack sms 0 " + row}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}
	if n := d.count(`SELECT count(*)::int FROM incidents WHERE id = $1 AND acknowledged_by = $2`, inc, ada.id); n != 1 {
		t.Error("the incident is not acknowledged by the person")
	}
	if n := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE id = $1 AND NOT ack_open`, row); n != 1 {
		t.Error("the code is still open")
	}
	if d.m.last() != "sms/acknowledged" {
		t.Errorf("metric = %q", d.m.last())
	}

	// One open code: the code may be left out — "ack", lower case, trimmed.
	bea := d.person("bea@example.com", "Bea")
	mon2 := d.monitor("auth-api", true)
	inc2, ref2 := d.incident(mon2, "")
	d.down(bea, mon2)
	if got, want := d.send(bea.number, "  ack \n"), "Acknowledged: incident "+ref2+" auth-api."; got != want {
		t.Errorf("ack alone = %q, want %q", got, want)
	}

	// Already acknowledged — and by whom; then by someone without a name. Nothing written.
	cid := d.person("cid@example.com", "Cid")
	mon3 := d.monitor("search-api", true)
	inc3, ref3 := d.incident(mon3, "")
	_, code3 := d.down(cid, mon3)
	d.acknowledgeAs(inc3, d.chen)
	before := d.totalWrites()
	if got, want := d.send(cid.number, "ACK "+code3), "Already acknowledged by Chen Li: incident "+ref3+" search-api."; got != want {
		t.Errorf("already acknowledged = %q, want %q", got, want)
	}
	d.exec(`UPDATE incidents SET acknowledged_by = 'gone' WHERE id = $1`, inc3)
	if got, want := d.send(cid.number, "ACK "+code3), "Already acknowledged: incident "+ref3+" search-api."; got != want {
		t.Errorf("already acknowledged by nobody named = %q, want %q", got, want)
	}
	if d.totalWrites() != before || len(d.actions(inc3)) != 0 {
		t.Error("already acknowledged wrote")
	}

	// Already resolved: an escalation step names its own incident, resolved meanwhile.
	dan := d.person("dan@example.com", "Dan")
	mon4 := d.monitor("ledger-api", true)
	inc4, ref4 := d.incident(mon4, "")
	_, code4 := d.alert(dan, domain.ChannelSMS, domain.PhoneAlertEscalationStep, mon4, "", inc4)
	d.resolve(inc4)
	before = d.totalWrites()
	if got, want := d.send(dan.number, "ACK "+code4), "Already resolved: incident "+ref4+" ledger-api."; got != want {
		t.Errorf("already resolved = %q, want %q", got, want)
	}
	if d.totalWrites() != before {
		t.Error("already resolved wrote")
	}

	// Nothing to acknowledge: the monitor has no open incident.
	eve := d.person("eve@example.com", "Eve")
	mon5 := d.monitor("quiet-api", true)
	_, code5 := d.down(eve, mon5)
	if got, want := d.send(eve.number, "ACK "+code5), "Nothing to acknowledge: quiet-api has no open incident."; got != want {
		t.Errorf("nothing to acknowledge = %q, want %q", got, want)
	}

	// Several open codes, a service named as its alert names it; then five.
	fay := d.person("fay@example.com", "Fay")
	mon6 := d.monitor("pay-api", true)
	inc6, ref6 := d.incident(mon6, "")
	svc := d.service("checkout")
	inc7, ref7 := d.incident(d.monitor("checkout-backend", true), "") // the service row names its own incident (an escalation step)
	_, code6 := d.down(fay, mon6)
	_, code7 := d.alert(fay, domain.ChannelSMS, domain.PhoneAlertEscalationStep, "", svc, inc7)
	want := "2 open: ACK " + code7 + " service checkout, ACK " + code6 + " pay-api"
	if got := d.send(fay.number, "ACK"); got != want {
		t.Errorf("two open = %q, want %q", got, want)
	}
	if len(d.actions(inc6))+len(d.actions(inc7)) != 0 {
		t.Error("a list reply acknowledged")
	}
	if got, want := d.send(fay.number, "ACK "+code7), "Acknowledged: incident "+ref7+" service checkout."; got != want {
		t.Errorf("ACK the service's code = %q, want %q", got, want)
	}
	_ = ref6

	gus := d.person("gus@example.com", "Gus")
	var codes []string
	for _, name := range []string{"m-one", "m-two", "m-three", "m-four", "m-five"} {
		m := d.monitor(name, false)
		d.incident(m, "")
		_, c := d.down(gus, m)
		codes = append(codes, c)
	}
	want = "5 open: ACK " + codes[4] + " m-five, ACK " + codes[3] + " m-four, ACK " + codes[2] + " m-three and 2 more"
	if got := d.send(gus.number, "ACK"); got != want {
		t.Errorf("five open = %q, want %q", got, want)
	}

	// A code that is not open for this number counts as a wrong code; no code at all.
	wrong := "100000"
	for _, c := range codes {
		if c == wrong {
			wrong = "100001"
		}
	}
	if got, want := d.send(gus.number, "ACK "+wrong), "ACK "+wrong+": no open alert has this code."; got != want {
		t.Errorf("wrong code = %q, want %q", got, want)
	}
	if d.m.last() != "sms/wrong_code" {
		t.Errorf("metric = %q", d.m.last())
	}
	hal := d.person("hal@example.com", "Hal")
	if got, want := d.send(hal.number, "ACK"), "No open alert for this number."; got != want {
		t.Errorf("no open code = %q, want %q", got, want)
	}

	// Permission gone (P11): only that, no project name; nothing written.
	ivy := d.person("ivy@example.com", "Ivy")
	mon8 := d.monitor("cart-api", true)
	inc8, ref8 := d.incident(mon8, "")
	_, code8 := d.down(ivy, mon8)
	d.exec(`DELETE FROM memberships WHERE user_id = $1`, ivy.id)
	before = d.totalWrites()
	got := d.send(ivy.number, "ACK "+code8)
	if want := "Not acknowledged: you may no longer acknowledge incident " + ref8 + " cart-api."; got != want {
		t.Errorf("permission gone = %q, want %q", got, want)
	}
	for _, leak := range []string{"Hidden", "hidden-proj", "Acme"} {
		if strings.Contains(got, leak) {
			t.Errorf("permission gone names %q", leak)
		}
	}
	if d.totalWrites() != before || len(d.actions(inc8)) != 0 {
		t.Error("permission gone wrote")
	}
	if got := d.audits("incident.acknowledge"); len(got) != 3 {
		t.Errorf("audit rows = %v, want the three acknowledgements", got)
	}
	_ = inc2
}

// P21, 6l-1: a code sent before the incident opened points at the monitor; the incident is found when
// the reply arrives.
func TestSMSAckBeforeAndAfterTheIncidentOpened(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	row, code := d.down(ada, mon)
	if got, want := d.send(ada.number, "ACK "+code), "Nothing to acknowledge: payments-api has no open incident."; got != want {
		t.Errorf("before the incident = %q, want %q", got, want)
	}
	if d.m.last() != "sms/no_incident" {
		t.Errorf("metric = %q", d.m.last())
	}
	if n := d.totalWrites(); n != 0 {
		t.Errorf("%d writes before the incident", n)
	}
	inc, ref := d.incident(mon, "")
	if got, want := d.send(ada.number, "ACK "+code), "Acknowledged: incident "+ref+" payments-api."; got != want {
		t.Errorf("after the incident = %q, want %q", got, want)
	}
	if got, want := d.actions(inc), []string{"ack sms 0 " + row}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}
}

// Mock 6o: every outcome of SNOOZE, with the rows each leaves.
func TestSMSSnoozeOutcomes(t *testing.T) {
	d := newInDB(t)

	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	inc, ref := d.incident(mon, "")
	row, code := d.down(ada, mon)
	// Minutes out of range or not a number, with exactly one code open: the example names it.
	for _, text := range []string{"SNOOZE 240", "SNOOZE 0", "SNOOZE " + code + " abc", "snooze 12345", "SNOOZE 1000"} {
		if got, want := d.send(ada.number, text), "SNOOZE takes 1 to 120 minutes, e.g. SNOOZE "+code+" 45"; got != want {
			t.Errorf("%q = %q, want %q", text, got, want)
		}
		if d.m.last() != "sms/minutes_invalid" {
			t.Errorf("%q metric = %q", text, d.m.last())
		}
	}
	if n := d.totalWrites(); n != 0 {
		t.Errorf("the range reply wrote %d", n)
	}
	if got, want := d.send(ada.number, "SNOOZE "+code+" 45"), "Snoozed for 45 minutes: incident "+ref+" payments-api."; got != want {
		t.Errorf("SNOOZE <code> 45 = %q, want %q", got, want)
	}
	if got, want := d.audits("incident.snooze"), []string{"incident " + inc + " · snoozed 45m · via=sms"}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("audit = %v, want %v", got, want)
	}
	if got, want := d.actions(inc), []string{"snooze sms 45 " + row}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}
	if d.m.last() != "sms/snoozed" {
		t.Errorf("metric = %q", d.m.last())
	}
	// One open code, no minutes: 30; one minute reads "1 minute".
	if got, want := d.send(ada.number, "snooze"), "Snoozed for 30 minutes: incident "+ref+" payments-api."; got != want {
		t.Errorf("snooze = %q, want %q", got, want)
	}
	if got, want := d.send(ada.number, "SNOOZE 1"), "Snoozed for 1 minute: incident "+ref+" payments-api."; got != want {
		t.Errorf("SNOOZE 1 = %q, want %q", got, want)
	}

	// Shortened by the 4 h limit, then the limit used up (nothing written).
	bea := d.person("bea@example.com", "Bea")
	mon2 := d.monitor("auth-api", true)
	inc2, ref2 := d.incident(mon2, "")
	_, code2 := d.down(bea, mon2)
	d.exec(`UPDATE incidents SET escalation_paused_total = interval '3 hours 48 minutes' WHERE id = $1`, inc2)
	if got, want := d.send(bea.number, "SNOOZE 60"), "Snoozed for 12 minutes - the 4 hour limit is reached: incident "+ref2+" auth-api."; got != want {
		t.Errorf("shortened = %q, want %q", got, want)
	}
	if got := d.audits("incident.snooze"); got[len(got)-1] != "incident "+inc2+" · snoozed 12m · via=sms" {
		t.Errorf("shortened audit = %v", got)
	}
	if d.m.last() != "sms/snooze_shortened" {
		t.Errorf("metric = %q", d.m.last())
	}
	// Revision 12 (§5.3, Q8): the cap counts pause(now) - the settled total plus the ELAPSED part of a
	// running snooze, never its planned end - so right after the shortened snooze its unelapsed
	// minutes are still free. Pin the pair so the elapsed part is known: 3 h 47 m 30 s settled and a
	// snooze that began 5 minutes ago with 7 to run leave 7 m 29 s (whole minutes: 7) of the cap.
	d.exec(`UPDATE incidents SET escalation_paused_total = interval '3 hours 47 minutes 30 seconds',
	        escalation_snoozed_at = now() - interval '5 minutes',
	        escalation_snoozed_until = now() + interval '7 minutes' WHERE id = $1`, inc2)
	if got, want := d.send(bea.number, "SNOOZE "+code2+" 30"), "Snoozed for 7 minutes - the 4 hour limit is reached: incident "+ref2+" auth-api."; got != want {
		t.Errorf("rest of the cap = %q, want %q", got, want)
	}
	if d.m.last() != "sms/snooze_shortened" {
		t.Errorf("rest of the cap metric = %q", d.m.last())
	}
	// The limit truly used up: the whole cap settled, nothing running. Nothing is written.
	d.exec(`UPDATE incidents SET escalation_paused_total = interval '4 hours',
	        escalation_snoozed_at = NULL, escalation_snoozed_until = NULL WHERE id = $1`, inc2)
	before := d.totalWrites()
	if got, want := d.send(bea.number, "SNOOZE "+code2+" 30"), "Not snoozed: incident "+ref2+" has used its 4 hour snooze limit."; got != want {
		t.Errorf("limit used up = %q, want %q", got, want)
	}
	if d.totalWrites() != before || d.m.last() != "sms/snooze_limit" {
		t.Errorf("limit used up wrote, or metric %q", d.m.last())
	}

	// No ladder.
	cid := d.person("cid@example.com", "Cid")
	mon3 := d.monitor("search-api", false)
	_, ref3 := d.incident(mon3, "")
	_, code3 := d.down(cid, mon3)
	before = d.totalWrites()
	if got, want := d.send(cid.number, "SNOOZE "+code3+" 30"), "Not snoozed: no escalation is scheduled for incident "+ref3+"."; got != want {
		t.Errorf("no ladder = %q, want %q", got, want)
	}
	if d.totalWrites() != before || d.m.last() != "sms/snooze_no_ladder" {
		t.Errorf("no ladder wrote, or metric %q", d.m.last())
	}

	// Already acknowledged, already resolved, nothing to snooze.
	dan := d.person("dan@example.com", "Dan")
	mon4 := d.monitor("ledger-api", true)
	inc4, ref4 := d.incident(mon4, "")
	_, code4 := d.down(dan, mon4)
	d.acknowledgeAs(inc4, d.chen)
	if got, want := d.send(dan.number, "SNOOZE "+code4+" 30"), "Not snoozed: incident "+ref4+" is already acknowledged by Chen Li."; got != want {
		t.Errorf("already acknowledged = %q, want %q", got, want)
	}
	eve := d.person("eve@example.com", "Eve")
	mon5 := d.monitor("cart-api", true)
	inc5, ref5 := d.incident(mon5, "")
	_, code5 := d.alert(eve, domain.ChannelSMS, domain.PhoneAlertEscalationStep, mon5, "", inc5)
	d.resolve(inc5)
	if got, want := d.send(eve.number, "SNOOZE "+code5+" 30"), "Not snoozed: incident "+ref5+" is already resolved."; got != want {
		t.Errorf("already resolved = %q, want %q", got, want)
	}
	fay := d.person("fay@example.com", "Fay")
	mon6 := d.monitor("quiet-api", true)
	_, code6 := d.down(fay, mon6)
	if got, want := d.send(fay.number, "SNOOZE "+code6+" 30"), "Nothing to snooze: quiet-api has no open incident."; got != want {
		t.Errorf("nothing to snooze = %q, want %q", got, want)
	}

	// Several open codes: the list, nothing snoozed; a wrong code; no open code — also for bad minutes.
	gus := d.person("gus@example.com", "Gus")
	mon7 := d.monitor("pay-api", true)
	d.incident(mon7, "")
	svc := d.service("checkout")
	inc8, _ := d.incident(d.monitor("checkout-backend", true), "") // the service row names its own incident (an escalation step)
	_, code7 := d.down(gus, mon7)
	_, code8 := d.alert(gus, domain.ChannelSMS, domain.PhoneAlertEscalationStep, "", svc, inc8)
	if got, want := d.send(gus.number, "SNOOZE 45"), "2 open: SNOOZE "+code8+" service checkout, SNOOZE "+code7+" pay-api"; got != want {
		t.Errorf("several open = %q, want %q", got, want)
	}
	wrong := "999999"
	if wrong == code7 || wrong == code8 {
		wrong = "999998"
	}
	if got, want := d.send(gus.number, "SNOOZE "+wrong+" 30"), "SNOOZE "+wrong+": no open alert has this code."; got != want {
		t.Errorf("wrong code = %q, want %q", got, want)
	}
	hal := d.person("hal@example.com", "Hal")
	for _, text := range []string{"SNOOZE", "SNOOZE 45", "SNOOZE 240", "SNOOZE 0"} {
		if got, want := d.send(hal.number, text), "No open alert for this number."; got != want {
			t.Errorf("none open, %q = %q, want %q", text, got, want)
		}
	}

	// Permission gone: only that; nothing written.
	ivy := d.person("ivy@example.com", "Ivy")
	mon9 := d.monitor("feed-api", true)
	_, ref9 := d.incident(mon9, "")
	_, code9 := d.down(ivy, mon9)
	d.exec(`DELETE FROM memberships WHERE user_id = $1`, ivy.id)
	before = d.totalWrites()
	if got, want := d.send(ivy.number, "SNOOZE "+code9+" 30"), "Not snoozed: you may no longer snooze incident "+ref9+" feed-api."; got != want {
		t.Errorf("permission gone = %q, want %q", got, want)
	}
	if d.totalWrites() != before {
		t.Error("permission gone wrote")
	}
}

// Mock 6q: the answer to each key; the number changed during the call; a call to a number channel.
func TestGatherKeys(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	inc, _ := d.incident(mon, "")
	call, _ := d.alert(ada, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", "")

	if got := d.press(call, "3"); got != say("Goodbye.", "en-US") {
		t.Errorf("key 3 = %s", got)
	}
	if got := d.press(call, "#"); got != say("Goodbye.", "en-US") {
		t.Errorf("key # = %s", got)
	}
	if n := d.totalWrites(); n != 0 {
		t.Errorf("another key wrote %d", n)
	}
	if got := d.press(call, "2"); got != say("Snoozed for 30 minutes.", "en-US") {
		t.Errorf("key 2 = %s", got)
	}
	if got := d.audits("incident.snooze"); len(got) != 1 || got[0] != "incident "+inc+" · snoozed 30m · via=voice" {
		t.Errorf("snooze audit = %v", got)
	}
	if _, err := d.st.SetUserPhoneLanguage(d.ctx, ada.id, strp("de-DE")); err != nil {
		t.Fatal(err)
	}
	if got := d.press(call, "1"); got != say("Acknowledged.", "de-DE") {
		t.Errorf("key 1 in the person's language = %s", got)
	}
	if got := d.audits("incident.acknowledge"); len(got) != 1 || got[0] != "incident "+inc+" · acknowledged · via=voice" {
		t.Errorf("acknowledge audit = %v", got)
	}
	if got, want := d.actions(inc), []string{"snooze voice 30 " + call, "ack voice 0 " + call}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}
	if got := d.press(call, "1"); got != say("Already acknowledged by Ada Park.", "de-DE") {
		t.Errorf("key 1 again = %s", got)
	}
	if got := d.press(call, "2"); got != say("Not snoozed. Already acknowledged by Ada Park.", "de-DE") {
		t.Errorf("key 2 after the acknowledgement = %s", got)
	}

	// A call to a number channel offers no keys: Goodbye, nothing written.
	before := d.totalWrites()
	mon2 := d.monitor("auth-api", true)
	inc2, _ := d.incident(mon2, "")
	dutyCh, err := d.st.CreatePhoneChannel(d.ctx, domain.NotificationChannel{ProjectID: d.project, Type: domain.ChannelVoice,
		Name: "duty voice", Recipient: domain.PhoneRecipientNumber, Enabled: true}, d.nextNumber(), d.actor)
	if err != nil {
		t.Fatal(err)
	}
	r, err := d.st.ReservePhoneDelivery(d.ctx, domain.PhoneReserveInput{ProjectID: d.project, ChannelID: dutyCh.ID,
		OutboxEventID: d.uuid(), Kind: domain.ChannelVoice, AlertKind: domain.PhoneAlertMonitorDown, MonitorID: mon2,
		MonitorSeq: 1, Number: d.nextNumber()})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.press(r.ID, "1"); got != say("Goodbye.", "en-US") {
		t.Errorf("number mode = %s", got)
	}
	if got := d.press(d.uuid(), "1"); got != say("Goodbye.", "en-US") {
		t.Errorf("an unknown d = %s", got)
	}
	if got := d.press("not-a-uuid", "1"); got != say("Goodbye.", "en-US") {
		t.Errorf("a malformed d = %s", got)
	}
	if d.totalWrites() != before || len(d.actions(inc2)) != 0 {
		t.Error("a call without keys wrote")
	}

	// The number changed during the call: Goodbye, nothing written.
	bea := d.person("bea@example.com", "Bea")
	call2, _ := d.alert(bea, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon2, "", "")
	d.verify(bea.id, d.nextNumber())
	if got := d.press(call2, "1"); got != say("Goodbye.", "en-US") {
		t.Errorf("number changed, key 1 = %s", got)
	}
	if got := d.press(call2, "2"); got != say("Goodbye.", "en-US") {
		t.Errorf("number changed, key 2 = %s", got)
	}
	if d.m.last() != "gather/number_not_current" {
		t.Errorf("metric = %q", d.m.last())
	}
	if d.totalWrites() != before {
		t.Error("a keypress from a number no longer current wrote")
	}

	// Permission gone; no open incident.
	cid := d.person("cid@example.com", "Cid")
	call3, _ := d.alert(cid, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon2, "", "")
	d.exec(`DELETE FROM memberships WHERE user_id = $1`, cid.id)
	if got := d.press(call3, "1"); got != say("You may no longer acknowledge this incident.", "en-US") {
		t.Errorf("permission gone, key 1 = %s", got)
	}
	if got := d.press(call3, "2"); got != say("Not snoozed. You may no longer snooze this incident.", "en-US") {
		t.Errorf("permission gone, key 2 = %s", got)
	}
	dan := d.person("dan@example.com", "Dan")
	mon3 := d.monitor("quiet-api", true)
	call4, _ := d.alert(dan, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon3, "", "")
	if got := d.press(call4, "1"); got != say("There is nothing to acknowledge.", "en-US") {
		t.Errorf("no incident, key 1 = %s", got)
	}
	if got := d.press(call4, "2"); got != say("Not snoozed. There is nothing to snooze.", "en-US") {
		t.Errorf("no incident, key 2 = %s", got)
	}
	if d.totalWrites() != before {
		t.Error("a refused keypress wrote")
	}
}

// §5.1, §5.4: a status callback stores the status and never changes the reason; a call's no-answer
// schedules the one retry.
func TestStatusNeverChangesReasonAndSchedulesRetry(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Park")
	mon := d.monitor("payments-api", true)
	d.incident(mon, "")
	call, _ := d.alert(ada, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", "")
	msg, _ := d.down(ada, mon)

	post := func(id string, form url.Values) {
		t.Helper()
		rec := sendInbound(d.h, inReq{route: "/status?d=" + id, form: form}, d.key)
		if rec.Code != http.StatusOK || rec.Body.String() != inEmpty || rec.Header().Get("Content-Type") != inTwiML {
			t.Fatalf("status = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
	post(call, url.Values{"CallStatus": {"no-answer"}, "CallDuration": {"0"}, "CallSid": {"CA" + strings.Repeat("0f", 16)}})
	var reason, status string
	var retry *time.Time
	var dur *int
	if err := d.conn.QueryRow(d.ctx, `SELECT reason, COALESCE(callback_status, ''), retry_at, duration_s FROM phone_deliveries WHERE id = $1`,
		call).Scan(&reason, &status, &retry, &dur); err != nil {
		t.Fatal(err)
	}
	if reason != domain.PhoneReasonSent || status != "no-answer" || retry == nil || dur == nil || *dur != 0 {
		t.Errorf("the call after no-answer: reason %q status %q retry %v duration %v", reason, status, retry, dur)
	}
	if d.m.last() != "status/recorded" {
		t.Errorf("metric = %q", d.m.last())
	}

	post(msg, url.Values{"MessageStatus": {"undelivered"}, "ErrorCode": {"30003"}, "MessageSid": {"SM" + strings.Repeat("0f", 16)}})
	var code *string
	if err := d.conn.QueryRow(d.ctx, `SELECT reason, COALESCE(callback_status, ''), retry_at, provider_code FROM phone_deliveries WHERE id = $1`,
		msg).Scan(&reason, &status, &retry, &code); err != nil {
		t.Fatal(err)
	}
	if reason != domain.PhoneReasonSent || status != "undelivered" || retry != nil || code == nil || *code != "30003" {
		t.Errorf("the message after undelivered: reason %q status %q retry %v code %v", reason, status, retry, code)
	}

	before := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE callback_status IS NOT NULL`)
	post(d.uuid(), url.Values{"CallStatus": {"busy"}})
	post("not-a-uuid", url.Values{"CallStatus": {"busy"}})
	if after := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE callback_status IS NOT NULL`); after != before {
		t.Errorf("an unknown d wrote: %d → %d", before, after)
	}
}

// §11 "Backend of FR-041b" (revision 12): a bare ACK, SNOOZE and SNOOZE 45 with three open codes of
// one incident — its DOWN alert and two escalation steps — act once, on the newest delivery; with
// codes of two incidents they list them and write nothing. Minutes out of range with several codes
// open name no code; a wrong code with bad minutes is a wrong code.
func TestSMSBareCommandActsOnTheNewestCodeOfOneIncident(t *testing.T) {
	d := newInDB(t)
	three := func(p inPerson, name string) (inc, ref, newest string) {
		t.Helper()
		mon := d.monitor(name, true)
		inc, ref = d.incident(mon, "")
		d.down(p, mon)
		d.alert(p, domain.ChannelSMS, domain.PhoneAlertEscalationStep, mon, "", inc)
		newest, _ = d.alert(p, domain.ChannelSMS, domain.PhoneAlertEscalationStep, mon, "", inc)
		return inc, ref, newest
	}

	ada := d.person("ada@example.com", "Ada Park")
	inc, ref, newest := three(ada, "payments-api")
	if got, want := d.send(ada.number, "ACK"), "Acknowledged: incident "+ref+" payments-api."; got != want {
		t.Errorf("bare ACK, three codes of one incident = %q, want %q", got, want)
	}
	if got, want := d.actions(inc), []string{"ack sms 0 " + newest}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want one, on the newest delivery %v", got, want)
	}
	if got := d.audits("incident.acknowledge"); len(got) != 1 {
		t.Errorf("audit = %v, want one acknowledgement", got)
	}
	if n := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE user_id = $1 AND ack_open`, ada.id); n != 0 {
		t.Errorf("%d codes still open after the acknowledgement", n)
	}

	bea := d.person("bea@example.com", "Bea")
	inc2, ref2, newest2 := three(bea, "auth-api")
	if got, want := d.send(bea.number, "SNOOZE"), "Snoozed for 30 minutes: incident "+ref2+" auth-api."; got != want {
		t.Errorf("bare SNOOZE = %q, want %q", got, want)
	}
	if got, want := d.send(bea.number, "SNOOZE 45"), "Snoozed for 45 minutes: incident "+ref2+" auth-api."; got != want {
		t.Errorf("SNOOZE 45 = %q, want %q", got, want)
	}
	if got, want := d.actions(inc2), []string{"snooze sms 30 " + newest2, "snooze sms 45 " + newest2}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("phone actions = %v, want %v", got, want)
	}

	// Codes of two incidents: listed, nothing written — ACK, SNOOZE and SNOOZE 45 alike.
	cid := d.person("cid@example.com", "Cid")
	monA, monB := d.monitor("cart-api", true), d.monitor("feed-api", true)
	incA, _ := d.incident(monA, "")
	incB, _ := d.incident(monB, "")
	_, codeA := d.down(cid, monA)
	_, codeB := d.alert(cid, domain.ChannelSMS, domain.PhoneAlertEscalationStep, monB, "", incB)
	before := d.totalWrites()
	for _, text := range []string{"ACK", "SNOOZE", "SNOOZE 45"} {
		verb := strings.Fields(text)[0]
		if got, want := d.send(cid.number, text), "2 open: "+verb+" "+codeB+" feed-api, "+verb+" "+codeA+" cart-api"; got != want {
			t.Errorf("two incidents, %q = %q, want %q", text, got, want)
		}
	}
	if d.totalWrites() != before || len(d.actions(incA))+len(d.actions(incB)) != 0 {
		t.Error("a list reply wrote")
	}

	// Bad minutes with several codes open: the range and the form, no code named.
	for _, text := range []string{"SNOOZE 240", "SNOOZE " + codeA + " abc"} {
		got := d.send(cid.number, text)
		if want := "Minutes must be 1-120. Reply SNOOZE <code> <minutes>."; got != want {
			t.Errorf("several open, %q = %q, want %q", text, got, want)
		}
		if strings.Contains(got, codeA) || strings.Contains(got, codeB) {
			t.Errorf("several open, %q names a code: %q", text, got)
		}
		if d.m.last() != "sms/minutes_invalid" {
			t.Errorf("several open, %q metric = %q", text, d.m.last())
		}
	}
	// ... and a wrong code with bad minutes is a wrong code, counted as one.
	wrong := "999999"
	if wrong == codeA || wrong == codeB {
		wrong = "999998"
	}
	if got, want := d.send(cid.number, "SNOOZE "+wrong+" 240"), "SNOOZE "+wrong+": no open alert has this code."; got != want {
		t.Errorf("wrong code with bad minutes = %q, want %q", got, want)
	}
	if d.m.last() != "sms/wrong_code" {
		t.Errorf("wrong code with bad minutes metric = %q", d.m.last())
	}
	if d.totalWrites() != before {
		t.Error("a bad-minutes reply wrote")
	}
}

// §5.2 (revision 12): permission withdrawn and no open incident — the reply, and the spoken answer, a
// person with the permission gets; no project name; nothing written.
func TestPermissionWithdrawnAndNoOpenIncident(t *testing.T) {
	d := newInDB(t)
	ivy := d.person("ivy@example.com", "Ivy")
	mon := d.monitor("quiet-api", true)
	_, code := d.down(ivy, mon)
	call, _ := d.alert(ivy, domain.ChannelVoice, domain.PhoneAlertMonitorDown, mon, "", "")
	d.exec(`DELETE FROM memberships WHERE user_id = $1`, ivy.id)
	for text, want := range map[string]string{
		"ACK " + code:            "Nothing to acknowledge: quiet-api has no open incident.",
		"ACK":                    "Nothing to acknowledge: quiet-api has no open incident.",
		"SNOOZE " + code + " 30": "Nothing to snooze: quiet-api has no open incident.",
		"SNOOZE":                 "Nothing to snooze: quiet-api has no open incident.",
	} {
		got := d.send(ivy.number, text)
		if got != want {
			t.Errorf("%q = %q, want %q", text, got, want)
		}
		for _, leak := range []string{"Hidden", "hidden-proj", "Acme"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q names %q", text, leak)
			}
		}
	}
	if got := d.press(call, "1"); got != say("There is nothing to acknowledge.", "en-US") {
		t.Errorf("key 1 = %s", got)
	}
	if got := d.press(call, "2"); got != say("Not snoozed. There is nothing to snooze.", "en-US") {
		t.Errorf("key 2 = %s", got)
	}
	if n := d.totalWrites(); n != 0 {
		t.Errorf("%d writes", n)
	}
}
