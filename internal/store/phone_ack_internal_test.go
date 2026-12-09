package store

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2 — acknowledgement by phone, and every path that closes an ACK code: both acknowledge
// doors, the two resolve paths, the leader's 24 h pass (R16) and `cerbix reencrypt` (D35). The open
// codes are seeded by SQL (R41): the reservation that mints them is another task's. DB-gated; the
// concurrency cases run real transactions on separate pool connections.

// ackWorld is a phone world with a person who acknowledges.
type ackWorld struct {
	phoneDeliveryWorld
	user  string
	actor AuditActor
}

const ackPersonName = "Ada Lovelace"

func newAckWorld(t *testing.T) ackWorld {
	t.Helper()
	w := newPhoneDeliveryWorld(t)
	u := phoneUser(t, w.st, w.ctx, "ada@example.com")
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE users SET display_name = $2 WHERE id = $1`, u, ackPersonName); err != nil {
		t.Fatal(err)
	}
	return ackWorld{phoneDeliveryWorld: w, user: u, actor: AuditActor{ActorUserID: u, Label: "ada@example.com"}}
}

// ackCodeSeq hands out distinct six-digit codes, so no two seeded open codes collide on the
// (number_hash, ack_code) index.
var ackCodeSeq atomic.Int64

// ackSeed is one phone_deliveries row as a test needs it. An sms row carries a code (open unless
// closed is set); a voice row carries none.
type ackSeed struct {
	incidentID, monitorID, serviceID string
	monitorSeq                       int64
	voice, closed                    bool
	alertKind                        string
	reason                           string
	age                              time.Duration
}

func (w ackWorld) seed(t *testing.T, s ackSeed) string {
	t.Helper()
	kind := domain.ChannelSMS
	var code *string
	if s.voice {
		kind = domain.ChannelVoice
	} else {
		c := fmt.Sprintf("%06d", 100000+ackCodeSeq.Add(1)%900000)
		code = &c
	}
	if s.alertKind == "" {
		s.alertKind = domain.PhoneAlertMonitorDown
	}
	if s.reason == "" {
		s.reason = domain.PhoneReasonSent
	}
	var seq *int64
	if s.monitorSeq > 0 {
		seq = &s.monitorSeq
	}
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, incident_id, monitor_id, monitor_seq, service_id,
		     number_hash, number_masked, kind, alert_kind, reason, ack_code, ack_open, created_at, updated_at)
		VALUES ($1, $2, gen_random_uuid(), NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, NULLIF($6, '')::uuid,
		        'ack-test-hash', '+90•••••6869', $7, $8, $9, $10, $11,
		        now() - make_interval(secs => $12), now() - make_interval(secs => $12))
		RETURNING id::text`,
		w.project, w.channel, s.incidentID, s.monitorID, seq, s.serviceID, string(kind), s.alertKind, s.reason,
		code, code != nil && !s.closed, s.age.Seconds()).Scan(&id); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
	return id
}

// ackOf reads a row's code state: whether it has a code at all, and whether it is open.
func (w ackWorld) ackOf(t *testing.T, id string) (hasCode, open bool) {
	t.Helper()
	if err := w.st.pool.QueryRow(w.ctx, `SELECT ack_code IS NOT NULL, ack_open FROM phone_deliveries WHERE id = $1`,
		id).Scan(&hasCode, &open); err != nil {
		t.Fatalf("ack of %s: %v", id, err)
	}
	return hasCode, open
}

func (w ackWorld) wantOpen(t *testing.T, name, id string, want bool) {
	t.Helper()
	hasCode, open := w.ackOf(t, id)
	if !hasCode {
		t.Fatalf("%s: the code was cleared; closing keeps it (ack reads `closed`)", name)
	}
	if open != want {
		t.Fatalf("%s: ack_open = %v; want %v", name, open, want)
	}
}

func (w ackWorld) manual(t *testing.T, monitorID string) domain.Incident {
	t.Helper()
	return openManualFixture(t, w.st, w.ctx, domain.Incident{ProjectID: w.project, MonitorID: monitorID,
		Title: "manual", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor, Source: domain.SourceManual})
}

func (w ackWorld) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	return countSQL(t, w.st, w.ctx, sql, args...)
}

func (w ackWorld) ackAudits(t *testing.T) []string {
	t.Helper()
	rows, err := w.st.pool.Query(w.ctx, `SELECT target FROM audit_logs
		 WHERE org_id = $1 AND action = 'incident.acknowledge' ORDER BY created_at, id`, w.org)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

type phoneActionRow struct {
	projectID, incidentID, userID, deliveryID, action, via string
	minutes                                                *int
}

func (w ackWorld) actions(t *testing.T, incidentID string) []phoneActionRow {
	t.Helper()
	rows, err := w.st.pool.Query(w.ctx, `SELECT project_id::text, incident_id::text, COALESCE(user_id::text, ''),
		       COALESCE(delivery_id::text, ''), action, via, minutes
		  FROM phone_actions WHERE incident_id = $1 ORDER BY created_at, id`, incidentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []phoneActionRow
	for rows.Next() {
		var r phoneActionRow
		if err := rows.Scan(&r.projectID, &r.incidentID, &r.userID, &r.deliveryID, &r.action, &r.via, &r.minutes); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (w ackWorld) phoneAck(t *testing.T, incidentID, userID string, actor AuditActor, ref PhoneActionRef) IncidentAckResult {
	t.Helper()
	res, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, incidentID, userID, actor, ref)
	if err != nil {
		t.Fatalf("acknowledge by phone: %v", err)
	}
	return res
}

// §5.2 "the result must be told apart": acknowledged now; already acknowledged, and by whom; already
// resolved — and only the first writes (the audit row with `· via=`, the action row, the codes closed).
func TestAcknowledgeByPhoneOutcomes(t *testing.T) {
	w := newAckWorld(t)

	t.Run("open → acknowledged, audited with via=sms, one action row, its codes closed", func(t *testing.T) {
		inc := w.manual(t, "")
		d := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
		before := len(w.ackAudits(t))

		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: d})
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q; want %q", res.Outcome, IncidentAckAcknowledged)
		}
		if res.Incident.ID != inc.ID || res.Incident.AcknowledgedAt == nil || res.Incident.AcknowledgedBy != w.user {
			t.Fatalf("incident %+v; want it acknowledged by %s", res.Incident, w.user)
		}
		audits := w.ackAudits(t)
		if len(audits) != before+1 || audits[len(audits)-1] != "incident "+inc.ID+" · acknowledged · via=sms" {
			t.Fatalf("audit targets %q", audits)
		}
		acts := w.actions(t, inc.ID)
		want := phoneActionRow{projectID: w.project, incidentID: inc.ID, userID: w.user, deliveryID: d,
			action: domain.PhoneActionAck, via: domain.PhoneViaSMS}
		if len(acts) != 1 || acts[0].minutes != nil || acts[0].projectID != want.projectID ||
			acts[0].incidentID != want.incidentID || acts[0].userID != want.userID ||
			acts[0].deliveryID != want.deliveryID || acts[0].action != want.action || acts[0].via != want.via {
			t.Fatalf("actions %+v; want exactly %+v", acts, want)
		}
		w.wantOpen(t, "the replied-to code", d, false)

		t.Run("again → already_acknowledged with the first acknowledger's name, nothing written", func(t *testing.T) {
			other := phoneUser(t, w.st, w.ctx, "grace@example.com")
			later := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
			res2 := w.phoneAck(t, inc.ID, other, AuditActor{ActorUserID: other, Label: "grace@example.com"},
				PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: later})
			if res2.Outcome != IncidentAckAlreadyAcknowledged || res2.AcknowledgedByName != ackPersonName {
				t.Fatalf("outcome %q by %q; want %q by %q", res2.Outcome, res2.AcknowledgedByName,
					IncidentAckAlreadyAcknowledged, ackPersonName)
			}
			if res2.Incident.ID != inc.ID || !res2.Incident.UpdatedAt.Equal(res.Incident.UpdatedAt) ||
				res2.Incident.AcknowledgedBy != w.user {
				t.Fatalf("incident %+v changed by a refused acknowledgement", res2.Incident)
			}
			if n := len(w.ackAudits(t)); n != before+1 {
				t.Fatalf("audit rows %d; want %d", n, before+1)
			}
			if n := len(w.actions(t, inc.ID)); n != 1 {
				t.Fatalf("action rows %d; want 1", n)
			}
			// "Writes nothing" includes the code of the reply: the 24 h pass or the resolve closes it.
			w.wantOpen(t, "a code sent after the acknowledgement", later, true)
		})
	})

	t.Run("acknowledger deleted or nameless → name empty (R42)", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			mutate string
		}{
			{"deleted", `DELETE FROM users WHERE id = $1`},
			{"nameless", `UPDATE users SET display_name = '' WHERE id = $1`},
			{"display name is only an address", `UPDATE users SET display_name = '@example.com' WHERE id = $1`},
		} {
			t.Run(c.name, func(t *testing.T) {
				inc := w.manual(t, "")
				gone := phoneUser(t, w.st, w.ctx, "gone-"+strings.ReplaceAll(c.name, " ", "-")+"@example.com")
				w.phoneAck(t, inc.ID, gone, AuditActor{ActorUserID: gone, Label: "gone@example.com"},
					PhoneActionRef{Via: domain.PhoneViaVoice})
				if _, err := w.st.pool.Exec(w.ctx, c.mutate, gone); err != nil {
					t.Fatal(err)
				}
				res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS})
				if res.Outcome != IncidentAckAlreadyAcknowledged || res.AcknowledgedByName != "" {
					t.Fatalf("outcome %q by %q; want %q with no name", res.Outcome, res.AcknowledgedByName,
						IncidentAckAlreadyAcknowledged)
				}
			})
		}
	})

	t.Run("acknowledged_by that is no user id → name empty, no error", func(t *testing.T) {
		inc := w.manual(t, "")
		tok := AuditActor{ViaToken: true, Label: "token:pager-bot"}
		if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, inc.ID, "token:pager-bot", tok); err != nil {
			t.Fatal(err)
		}
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS})
		if res.Outcome != IncidentAckAlreadyAcknowledged || res.AcknowledgedByName != "" {
			t.Fatalf("outcome %q by %q; want %q with no name", res.Outcome, res.AcknowledgedByName,
				IncidentAckAlreadyAcknowledged)
		}
	})

	t.Run("resolved → already_resolved, nothing written", func(t *testing.T) {
		inc := w.manual(t, "")
		d := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
		if _, err := w.st.AddIncidentUpdateByPrincipal(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
			Status: domain.IncidentResolved, Body: "fixed", Author: "ops"}, w.actor); err != nil {
			t.Fatal(err)
		}
		// The code is closed by the resolve; reopen it to see the refused acknowledgement leave it.
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET ack_open = true WHERE id = $1`, d); err != nil {
			t.Fatal(err)
		}
		before := len(w.ackAudits(t))
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: d})
		if res.Outcome != IncidentAckAlreadyResolved || res.Incident.ID != inc.ID ||
			res.Incident.Status != domain.IncidentResolved || res.Incident.AcknowledgedAt != nil {
			t.Fatalf("outcome %q, incident %+v; want %q", res.Outcome, res.Incident, IncidentAckAlreadyResolved)
		}
		if n := len(w.ackAudits(t)); n != before {
			t.Fatalf("audit rows %d; want %d", n, before)
		}
		if n := len(w.actions(t, inc.ID)); n != 0 {
			t.Fatalf("action rows %d; want 0", n)
		}
		w.wantOpen(t, "a refused acknowledgement's code", d, true)
	})

	t.Run("via=voice: the call's row, no code on it", func(t *testing.T) {
		inc := w.manual(t, "")
		call := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep, voice: true})
		res := w.phoneAck(t, inc.ID, w.user, w.actor, PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: call})
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q", res.Outcome)
		}
		audits := w.ackAudits(t)
		if audits[len(audits)-1] != "incident "+inc.ID+" · acknowledged · via=voice" {
			t.Fatalf("audit target %q", audits[len(audits)-1])
		}
		acts := w.actions(t, inc.ID)
		if len(acts) != 1 || acts[0].via != domain.PhoneViaVoice || acts[0].deliveryID != call || acts[0].action != domain.PhoneActionAck {
			t.Fatalf("actions %+v", acts)
		}
	})

	t.Run("missing incident → ErrNotFound; an unknown via is refused before anything", func(t *testing.T) {
		if _, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, w.uuid(t), w.user, w.actor,
			PhoneActionRef{Via: domain.PhoneViaSMS}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing incident: %v; want ErrNotFound", err)
		}
		inc := w.manual(t, "")
		if _, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.user, w.actor,
			PhoneActionRef{Via: "web"}); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("via=web: %v; want a refusal", err)
		}
		got, err := w.st.GetIncident(w.ctx, inc.ID)
		if err != nil || got.AcknowledgedAt != nil {
			t.Fatalf("a refused via acknowledged the incident: %+v %v", got, err)
		}
	})
}

// R32: the API's door closes the codes too — the incident's rows and, for a monitor's
// auto-incident, the monitor's DOWN rows that never got an incident (D32's second lock).
func TestAcknowledgeClosesTheIncidentsCodes(t *testing.T) {
	w := newAckWorld(t)
	m := w.monitor(t, "ack-closes")
	other := w.monitor(t, "ack-other")
	w.setSeq(t, m, 3)
	earlierOutage := w.seed(t, ackSeed{monitorID: m, monitorSeq: 2})
	inc := w.openAuto(t, m)
	attached := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 3})
	step := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
	otherMonitor := w.seed(t, ackSeed{monitorID: other, monitorSeq: 1})
	elsewhere := w.manual(t, "")
	otherIncident := w.seed(t, ackSeed{incidentID: elsewhere.ID, alertKind: domain.PhoneAlertEscalationStep})

	if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, inc.ID, w.user, w.actor); err != nil {
		t.Fatal(err)
	}
	w.wantOpen(t, "the incident's DOWN row", attached, false)
	w.wantOpen(t, "the incident's escalation step", step, false)
	w.wantOpen(t, "the monitor's DOWN row sent before the incident", earlierOutage, false)
	w.wantOpen(t, "another monitor's DOWN row", otherMonitor, true)
	w.wantOpen(t, "another incident's row", otherIncident, true)

	t.Run("a manual incident on the monitor closes only its own rows", func(t *testing.T) {
		m2 := w.monitor(t, "ack-manual")
		unattached := w.seed(t, ackSeed{monitorID: m2, monitorSeq: 1})
		man := w.manual(t, m2)
		own := w.seed(t, ackSeed{incidentID: man.ID, alertKind: domain.PhoneAlertEscalationStep})
		if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, man.ID, w.user, w.actor); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "the manual incident's row", own, false)
		w.wantOpen(t, "the monitor's unattached DOWN row", unattached, true)
	})

	t.Run("a repeated acknowledgement closes nothing more", func(t *testing.T) {
		late := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
		if _, err := w.st.AcknowledgeIncidentByPrincipal(w.ctx, inc.ID, w.user, w.actor); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "a code sent after the acknowledgement", late, true)
	})
}

// P21: the DOWN SMS went out before the auto-incident opened, at an earlier outage of the same
// monitor, so it never got an incident_id — and the recovery (the system door's resolve) still
// closes its code. Another monitor's row is untouched; an update that does not resolve closes nothing.
func TestRecoveryClosesTheCodeOfARowSentBeforeTheIncident(t *testing.T) {
	w := newAckWorld(t)
	m := w.monitor(t, "recovery")
	other := w.monitor(t, "recovery-other")
	w.setSeq(t, m, 7)
	inc := w.openAuto(t, m)
	before := w.seed(t, ackSeed{monitorID: m, monitorSeq: 6})
	otherRow := w.seed(t, ackSeed{monitorID: other, monitorSeq: 1})
	own := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 7})

	if _, err := w.st.AddIncidentUpdateForTest(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentIdentified, Body: "still down", Author: "system"}); err != nil {
		t.Fatal(err)
	}
	w.wantOpen(t, "after an update that does not resolve", before, true)
	w.wantOpen(t, "the incident's own row after an update that does not resolve", own, true)

	if _, err := w.st.AddIncidentUpdateForTest(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
		Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
		t.Fatal(err)
	}
	w.wantOpen(t, "the row sent before the incident", before, false)
	w.wantOpen(t, "the incident's own row", own, false)
	w.wantOpen(t, "another monitor's row", otherRow, true)

	t.Run("a principal's resolve closes too", func(t *testing.T) {
		man := w.manual(t, "")
		d := w.seed(t, ackSeed{incidentID: man.ID, alertKind: domain.PhoneAlertEscalationStep})
		if _, err := w.st.AddIncidentUpdateByPrincipal(w.ctx, domain.IncidentUpdate{IncidentID: man.ID,
			Status: domain.IncidentResolved, Body: "fixed", Author: "ops"}, w.actor); err != nil {
			t.Fatal(err)
		}
		w.wantOpen(t, "a manual incident's row", d, false)
	})
}

// §5.2: the service incident's own close does not go through addIncidentUpdate, and closes its codes.
func TestResolveServiceIncidentTxClosesItsCodes(t *testing.T) {
	w := newAckWorld(t)
	var svc string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO services (project_id, slug, name)
		VALUES ($1, 'checkout', 'Checkout') RETURNING id::text`, w.project).Scan(&svc); err != nil {
		t.Fatal(err)
	}
	inc := openServiceFixture(t, w.st, w.ctx, w.project, svc, "checkout is down", domain.ImpactMajor)
	health := w.seed(t, ackSeed{incidentID: inc.ID, serviceID: svc, alertKind: domain.PhoneAlertServiceHealth})
	step := w.seed(t, ackSeed{incidentID: inc.ID, alertKind: domain.PhoneAlertEscalationStep})
	elsewhere := w.manual(t, "")
	otherRow := w.seed(t, ackSeed{incidentID: elsewhere.ID, alertKind: domain.PhoneAlertEscalationStep})

	tx, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(w.ctx) //nolint:errcheck
	did, err := resolveServiceIncidentTx(w.ctx, tx, nil, nil, svc, "the service recovered")
	if err != nil || !did {
		t.Fatalf("resolve: %v %v", did, err)
	}
	if err := tx.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.wantOpen(t, "the service alert's row", health, false)
	w.wantOpen(t, "the escalation step's row", step, false)
	w.wantOpen(t, "another incident's row", otherRow, true)
}

// R16: the leader's pass closes codes older than the limit — in batches, skipping a row another
// transaction holds (R15), never touching a young code, a closed one or a call.
func TestClosePhoneAckCodesAfter24h(t *testing.T) {
	w := newAckWorld(t)
	inc := w.manual(t, "")
	old := w.seed(t, ackSeed{incidentID: inc.ID, age: 25 * time.Hour})
	held := w.seed(t, ackSeed{incidentID: inc.ID, age: 25 * time.Hour})
	young := w.seed(t, ackSeed{incidentID: inc.ID, age: 23 * time.Hour})
	closedOld := w.seed(t, ackSeed{incidentID: inc.ID, age: 30 * time.Hour, closed: true})
	call := w.seed(t, ackSeed{incidentID: inc.ID, age: 30 * time.Hour, voice: true})
	// A batch and one more, so the pass must loop (1000 rows a batch).
	if _, err := w.st.pool.Exec(w.ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, number_hash, kind, alert_kind, reason, ack_code, ack_open, created_at)
		SELECT $1, $2, 'bulk-' || g, 'sms', 'monitor_down', 'sent', lpad(g::text, 6, '0'), true,
		       now() - interval '2 days'
		  FROM generate_series(1, 1001) g`, w.project, w.channel); err != nil {
		t.Fatal(err)
	}

	blocker := w.lockRow(t, held)
	n, err := w.st.ClosePhoneAckCodes(w.ctx, domain.PhoneAckCodeTTL)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1002 {
		t.Fatalf("closed %d; want 1002 (the bulk rows and the old one, not the held one)", n)
	}
	w.wantOpen(t, "an old code", old, false)
	w.wantOpen(t, "a held old code (skipped)", held, true)
	w.wantOpen(t, "a young code", young, true)
	w.wantOpen(t, "an already closed code", closedOld, false)
	if hasCode, open := w.ackOf(t, call); hasCode || open {
		t.Fatalf("a call row: code %v open %v", hasCode, open)
	}
	if left := w.count(t, `SELECT count(*) FROM phone_deliveries WHERE number_hash LIKE 'bulk-%' AND ack_open`); left != 0 {
		t.Fatalf("%d bulk codes left open", left)
	}

	if err := blocker.Rollback(w.ctx); err != nil {
		t.Fatal(err)
	}
	// A non-positive limit is the 24 hours of §5.2.
	n, err = w.st.ClosePhoneAckCodes(w.ctx, 0)
	if err != nil || n != 1 {
		t.Fatalf("second pass: %d %v; want 1", n, err)
	}
	w.wantOpen(t, "the formerly held code", held, false)
	w.wantOpen(t, "a young code after the second pass", young, true)
}

// Review Focus 2: the code-closing UPDATE against the D32 attachment and the reservation's re-arm,
// both of which hold delivery rows. With the rows locked in id order (R15) and the incident locked
// in a mode that a foreign-key check does not wait for, no round ends in 40P01.
func TestClosingAckCodesDoesNotDeadlockWithAttachment(t *testing.T) {
	w := newAckWorld(t)

	isDeadlock := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "40P01"
	}

	t.Run("a re-armed row joins the incident while it is acknowledged", func(t *testing.T) {
		m := w.monitor(t, "rearm-join")
		w.setSeq(t, m, 2)
		inc := w.openAuto(t, m)
		row := w.seed(t, ackSeed{monitorID: m, monitorSeq: 1})

		// The reservation's re-arm: the row locked first, then its incident_id set (a foreign-key
		// check on the incident).
		rearm := w.lockRow(t, row)
		done := make(chan error, 1)
		var res IncidentAckResult
		go func() {
			var err error
			res, err = w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.user, w.actor,
				PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: row})
			done <- err
		}()
		w.waitRowWaiters(t, rearm)
		if _, err := rearm.Exec(w.ctx, `UPDATE phone_deliveries SET incident_id = $2 WHERE id = $1`, row, inc.ID); err != nil {
			t.Fatalf("the re-arm's write: %v (deadlock: %v)", err, isDeadlock(err))
		}
		if err := rearm.Commit(w.ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("acknowledge: %v (deadlock: %v)", err, isDeadlock(err))
		}
		if res.Outcome != IncidentAckAcknowledged {
			t.Fatalf("outcome %q", res.Outcome)
		}
		w.wantOpen(t, "the re-armed row", row, false)
	})

	// An id-ordered multi-row writer holds the lower of two delivery rows and goes on to the higher
	// one; the acknowledgement's phone_actions row names `replied`, one of the two. Whatever the
	// acknowledgement holds while it waits for the writer, the writer must not need it.
	idOrderedWriterVsAck := func(t *testing.T, lower, higher, replied, incidentID string) {
		t.Helper()
		writer := w.lockRow(t, lower)
		done := make(chan error, 1)
		go func() {
			res, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, incidentID, w.user, w.actor,
				PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: replied})
			if err == nil && res.Outcome != IncidentAckAcknowledged {
				err = fmt.Errorf("outcome %q", res.Outcome)
			}
			done <- err
		}()
		w.waitAckWaitsOn(t, writer, done)
		if _, err := writer.Exec(w.ctx, `SELECT 1 FROM phone_deliveries WHERE id = $1 FOR UPDATE`, higher); err != nil {
			t.Fatalf("the writer's second row: %v (deadlock: %v)", err, isDeadlock(err))
		}
		if err := writer.Commit(w.ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("acknowledge: %v (deadlock: %v)", err, isDeadlock(err))
		}
	}

	// orderedPair seeds pairs until the first row's id is below the second's.
	orderedPair := func(t *testing.T, first, second func() string) (lo, hi string) {
		t.Helper()
		for i := 0; i < 64; i++ {
			lo, hi = first(), second()
			if lo < hi {
				return lo, hi
			}
		}
		t.Fatal("no ordered pair in 64 draws")
		return "", ""
	}

	t.Run("the attachment holds the lower DOWN row, the reply names the higher", func(t *testing.T) {
		m := w.monitor(t, "ordered-attach")
		w.setSeq(t, m, 3)
		inc := w.openAuto(t, m)
		down := func() string { return w.seed(t, ackSeed{monitorID: m, monitorSeq: 3}) }
		lo, hi := orderedPair(t, down, down)
		idOrderedWriterVsAck(t, lo, hi, hi, inc.ID)
		w.wantOpen(t, "the lower DOWN row", lo, false)
		w.wantOpen(t, "the replied-to DOWN row", hi, false)
	})

	t.Run("reencrypt holds the replied-to open code, which the acknowledgement closes", func(t *testing.T) {
		var svc string
		if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO services (project_id, slug, name)
			VALUES ($1, 'ordered-svc', 'Ordered') RETURNING id::text`, w.project).Scan(&svc); err != nil {
			t.Fatal(err)
		}
		inc := openServiceFixture(t, w.st, w.ctx, w.project, svc, "ordered is down", domain.ImpactMajor)
		// The replied-to row: a service alert sent before the incident, whose code no close of the
		// incident ends (§5.2 names only a monitor's unattached rows) — but the acknowledgement made
		// through it closes it (owner ruling on M1). The incident's own row is higher.
		replied, own := orderedPair(t,
			func() string {
				return w.seed(t, ackSeed{serviceID: svc, alertKind: domain.PhoneAlertServiceHealth})
			},
			func() string {
				return w.seed(t, ackSeed{incidentID: inc.ID, serviceID: svc, alertKind: domain.PhoneAlertServiceHealth})
			})
		idOrderedWriterVsAck(t, replied, own, replied, inc.ID)
		w.wantOpen(t, "the incident's own row", own, false)
		w.wantOpen(t, "the replied-to unattached row", replied, false)
	})

	t.Run("50 rounds: acknowledge vs attachment vs re-arm", func(t *testing.T) {
		// This subtest proves that no round deadlocks, not how fast fifty rounds run: on the store's 30 s
		// test context a loaded host ran out of time in round 39 (`store: commit acknowledge: timeout`,
		// iter-0232). The loop gets a context of its own that only stops a hang (sliceLoopContext).
		w := w
		w.ctx = sliceLoopContext(t)
		for round := 0; round < 50; round++ {
			m := w.monitor(t, fmt.Sprintf("dl-%02d", round))
			w.setSeq(t, m, 5)
			inc := w.openAuto(t, m)
			attachedA := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 5})
			attachedB := w.seed(t, ackSeed{incidentID: inc.ID, monitorID: m, monitorSeq: 5})
			// The monitor's two DOWN rows of this outage that no incident holds yet: the attachment
			// takes both, the acknowledgement closes both, the re-arm holds the higher one.
			downA := w.seed(t, ackSeed{monitorID: m, monitorSeq: 5})
			downB := w.seed(t, ackSeed{monitorID: m, monitorSeq: 5})
			if downB < downA {
				downA, downB = downB, downA
			}
			// The attachment's target: an incident of the monitor that is not its open auto-incident
			// (only the opener attaches in production, and the opener cannot insert while this one is
			// open — so the attachment is driven directly, with its own locks).
			target := w.manual(t, m)

			start := make(chan struct{})
			errs := make(chan error, 3)
			var wg sync.WaitGroup
			wg.Add(3)
			go func() { // the acknowledgement, by phone, closing both pairs
				defer wg.Done()
				<-start
				_, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, inc.ID, w.user, w.actor,
					PhoneActionRef{Via: domain.PhoneViaSMS, DeliveryID: downB})
				errs <- err
			}()
			go func() { // the D32 attachment of the monitor's DOWN rows
				defer wg.Done()
				<-start
				errs <- w.inTx(func(tx pgx.Tx) error {
					if err := lockPhoneMonitorTx(w.ctx, tx, m); err != nil {
						return err
					}
					return attachMonitorPhoneDeliveriesTx(w.ctx, tx, target.ID, m)
				})
			}()
			go func() { // a re-arm: the higher DOWN row locked, then pointed at the incident
				defer wg.Done()
				<-start
				errs <- w.inTx(func(tx pgx.Tx) error {
					if _, err := tx.Exec(w.ctx, `SELECT 1 FROM phone_deliveries WHERE id = $1 FOR UPDATE`, downB); err != nil {
						return err
					}
					_, err := tx.Exec(w.ctx, `UPDATE phone_deliveries SET incident_id = COALESCE(incident_id, $2::uuid)
						 WHERE id = $1`, downB, inc.ID)
					return err
				})
			}()
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("round %d: %v (deadlock: %v)", round, err, isDeadlock(err))
				}
			}
			w.wantOpen(t, "the incident's first row", attachedA, false)
			w.wantOpen(t, "the incident's second row", attachedB, false)
			// Each of the monitor's two DOWN rows is either closed, or still open because the
			// attachment gave it to the other incident before the acknowledgement looked.
			for name, id := range map[string]string{"downA": downA, "downB": downB} {
				var open bool
				var incidentID string
				if err := w.st.pool.QueryRow(w.ctx, `SELECT ack_open, COALESCE(incident_id::text, '')
					  FROM phone_deliveries WHERE id = $1`, id).Scan(&open, &incidentID); err != nil {
					t.Fatal(err)
				}
				if open && incidentID != target.ID {
					t.Fatalf("round %d: %s open with incident %q; want closed, or attached to %s", round, name, incidentID, target.ID)
				}
			}
		}
	})
}

// inTx runs fn in a transaction of its own and commits it.
func (w ackWorld) inTx(fn func(tx pgx.Tx) error) error {
	tx, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(w.ctx) //nolint:errcheck // no-op after commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(w.ctx)
}

// waitAckWaitsOn blocks until the acknowledgement waits for the writer's transaction; an
// acknowledgement that ends first fails the test with its answer.
func (w ackWorld) waitAckWaitsOn(t *testing.T, writer pgx.Tx, done chan error) {
	t.Helper()
	writerPID := backendPID(t, w.ctx, writer)
	deadline := time.Now().Add(lockWaitWithin)
	for {
		select {
		case err := <-done:
			t.Fatalf("the acknowledgement ended without waiting for the writer: %v", err)
		default:
		}
		got, err := lockWaitersBehind(w.ctx, w.st, writerPID, `l.locktype = 'transactionid'`)
		if err != nil {
			t.Fatal(err)
		}
		if got > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the acknowledgement does not wait for the writer")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
