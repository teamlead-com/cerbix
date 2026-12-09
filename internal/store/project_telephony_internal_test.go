package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// FR-041c §6.5 — a project's own telephony block in the store: its document and secrets (AEAD-bound
// to the project), the 409 of §4.1 restricted to the project, its audit rows, its route key and the
// codes issued through it, reencrypt, the effective configuration, the D27 barrier that reads it, and
// the lock order of its writers against DeleteProject and the phone channel writers.

const ptHeaderVal = "project-gateway-header-plaintext"

type projectTelephonyWorld struct {
	st      *Store
	ctx     context.Context
	c       *secret.Cipher
	org     string
	project string
	name    string
	other   string // a second project of the same organization
	actor   AuditActor
}

func newProjectTelephonyWorld(t *testing.T) projectTelephonyWorld {
	t.Helper()
	st, ctx, c := telephonyStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateProject(ctx, org.ID, "billing", "Billing")
	if err != nil {
		t.Fatal(err)
	}
	admin := phoneUser(t, st, ctx, "padmin@example.com")
	return projectTelephonyWorld{st: st, ctx: ctx, c: c, org: org.ID, project: proj.ID, name: proj.Name, other: other.ID,
		actor: AuditActor{ActorUserID: admin, Label: "padmin@example.com"}}
}

// instance saves the instance's group (confirmed: the tests below do not exercise its 409).
func (w projectTelephonyWorld) instance(t *testing.T, ts domain.TelephonySettings) {
	t.Helper()
	if err := w.st.SaveTelephonySettings(w.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatalf("instance save: %v", err)
	}
}

func (w projectTelephonyWorld) save(projectID string, pt domain.ProjectTelephony, opts domain.TelephonySaveOptions) error {
	return w.st.SaveProjectTelephony(w.ctx, projectID, pt, opts, w.actor)
}

func twilioBlockPT(enabled bool, token string) domain.ProjectTelephony {
	pt := domain.ProjectTelephony{
		Enabled: enabled, Provider: domain.TelephonyProviderTwilio,
		Twilio: domain.TelephonyTwilio{AccountSID: tsAccountSID, AuthToken: token, From: "+15005550007"},
	}
	pt.Normalize()
	return pt
}

func genericBlockPT(enabled bool, headers map[string]string) domain.ProjectTelephony {
	g := genericTS(enabled, headers)
	pt := domain.ProjectTelephony{Enabled: enabled, Provider: g.Provider, GenericHTTP: g.GenericHTTP}
	pt.Normalize()
	return pt
}

type ptRow struct {
	doc           string
	enabled       bool
	provider      string
	canPlaceCalls bool
}

func (w projectTelephonyWorld) row(t *testing.T, projectID string) (ptRow, bool) {
	t.Helper()
	var r ptRow
	err := w.st.pool.QueryRow(w.ctx, `SELECT telephony::text, enabled, COALESCE(provider, ''), can_place_calls
		  FROM project_telephony WHERE project_id = $1`, projectID).Scan(&r.doc, &r.enabled, &r.provider, &r.canPlaceCalls)
	if noRows(err) {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func (w projectTelephonyWorld) get(t *testing.T, projectID string) (domain.ProjectTelephony, bool) {
	t.Helper()
	pt, ok, err := w.st.GetProjectTelephony(w.ctx, projectID)
	if err != nil {
		t.Fatalf("get project telephony: %v", err)
	}
	return pt, ok
}

func (w projectTelephonyWorld) routeKey(t *testing.T, projectID string) string {
	t.Helper()
	var key string
	err := w.st.pool.QueryRow(w.ctx, `SELECT route_key FROM telephony_routes WHERE scope = 'project' AND project_id = $1`,
		projectID).Scan(&key)
	if noRows(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return key
}

type ptAudit struct {
	action, target, org string
}

func (w projectTelephonyWorld) audits(t *testing.T) []ptAudit {
	t.Helper()
	rows, err := w.st.pool.Query(w.ctx, `SELECT action, target, COALESCE(org_id::text, '') FROM audit_logs
		 WHERE action LIKE 'project.telephony.%' ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []ptAudit
	for rows.Next() {
		var a ptAudit
		if err := rows.Scan(&a.action, &a.target, &a.org); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// codeRow seeds a delivery row of projectID with an open ACK code, sent through scope's account.
func (w projectTelephonyWorld) codeRow(t *testing.T, projectID, scope, code string) string {
	t.Helper()
	var ch string
	if err := w.st.pool.QueryRow(w.ctx, `
		INSERT INTO notification_channels (project_id, type, name, recipient, number_enc, number_hash, number_masked)
		VALUES ($1, 'sms', 'pager-'||$2, 'number', 'enc', 'hash-'||$2, '+1•••••0147') RETURNING id::text`,
		projectID, code).Scan(&ch); err != nil {
		t.Fatalf("channel: %v", err)
	}
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `
		INSERT INTO phone_deliveries (project_id, channel_id, number_hash, number_masked, kind, alert_kind, reason,
		                              ack_code, ack_open, provider_scope)
		VALUES ($1, $2, 'hash-'||$4, '+1•••••0147', 'sms', 'monitor_down', 'sent', $4, true, $3) RETURNING id::text`,
		projectID, ch, scope, code).Scan(&id); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	return id
}

func (w projectTelephonyWorld) ackOpen(t *testing.T, id string) bool {
	t.Helper()
	var open bool
	if err := w.st.pool.QueryRow(w.ctx, `SELECT ack_open FROM phone_deliveries WHERE id = $1`, id).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

// ── the document and its secrets ───────────────────────────────────────────────────────────────────

func TestProjectTelephonyAbsentIsNoBlock(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	if _, ok := w.get(t, w.project); ok {
		t.Fatal("a project that never saved a block has one")
	}
	if _, ok, err := w.st.GetProjectTelephony(w.ctx, "not-a-uuid"); ok || err != nil {
		t.Fatalf("a malformed id: ok %v, %v", ok, err)
	}
	if _, err := w.st.ProjectTelephonyEffective(w.ctx, "1b4e28ba-2fa1-11d2-883f-0016d3cca427"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("effective of an unknown project: %v", err)
	}
	if err := w.save("1b4e28ba-2fa1-11d2-883f-0016d3cca427", twilioBlockPT(false, tsAuthToken), domain.TelephonySaveOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("save to an unknown project: %v", err)
	}
	if err := w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{}, w.actor); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete of an absent block: %v", err)
	}
	if n := len(w.audits(t)); n != 0 {
		t.Fatalf("refusals wrote %d audit rows", n)
	}
}

func TestProjectTelephonyRoundTripEncryptionAndBinding(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	pt := twilioBlockPT(true, tsAuthToken)
	pt.GenericHTTP = genericBlockPT(false, map[string]string{"X-Api-Key": ptHeaderVal}).GenericHTTP
	pt.VoiceLanguage, pt.SMSEncoding, pt.SMSMaxSegments = "tr-TR", domain.TelephonySMSUnicode, 3
	pt.Storm = domain.TelephonyStorm{PerIncidentPerHour: 2, PerNumberPerHour: 7}
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = ptr(500), nil
	if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
		t.Fatalf("save: %v", err)
	}
	row, ok := w.row(t, w.project)
	if !ok || !row.enabled || row.provider != "twilio" || !row.canPlaceCalls {
		t.Fatalf("typed columns = %+v", row)
	}
	if strings.Contains(row.doc, tsAuthToken) || strings.Contains(row.doc, ptHeaderVal) || strings.Contains(row.doc, "X-Api-Key") ||
		strings.Contains(row.doc, "public_base_url") {
		t.Fatalf("the document holds a secret in clear or a public_base_url: %s", row.doc)
	}
	// Each ciphertext is bound to the project and to its own field.
	var doc map[string]any
	_ = json.Unmarshal([]byte(row.doc), &doc)
	tokEnc, _ := doc["twilio_auth_token_enc"].(string)
	if pt, err := w.c.DecryptBytes(tokEnc, secret.CanonicalAAD("project_telephony", w.project, "twilio.auth_token")); err != nil || string(pt) != tsAuthToken {
		t.Fatalf("the token is not bound to (project, field): %v", err)
	}
	for _, wrong := range [][]byte{
		secret.CanonicalAAD("project_telephony", w.other, "twilio.auth_token"),
		secret.CanonicalAAD("project_telephony", w.project, "generic_http.headers"),
		secret.CanonicalAAD("instance_settings", "telephony", "twilio.auth_token"),
	} {
		if _, err := w.c.DecryptBytes(tokEnc, wrong); err == nil {
			t.Fatal("the token opens under another binding")
		}
	}

	got, ok := w.get(t, w.project)
	if !ok || got.Twilio.AuthToken != tsAuthToken || got.GenericHTTP.Headers["X-Api-Key"] != ptHeaderVal ||
		got.AuthTokenUnreadable || got.HeadersUnreadable || got.VoiceLanguage != "tr-TR" || got.SMSMaxSegments != 3 ||
		got.SMSEncoding != domain.TelephonySMSUnicode || got.Storm.PerNumberPerHour != 7 ||
		got.QuotaSMSSegments == nil || *got.QuotaSMSSegments != 500 || got.QuotaCallMinutes != nil {
		t.Fatalf("read back = %+v", got)
	}
	if _, ok := w.get(t, w.other); ok {
		t.Fatal("the other project gained a block")
	}

	// A ciphertext moved to another project's row does not open there (AEAD binding, D29).
	if err := w.save(w.other, genericBlockPT(false, nil), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE project_telephony
		   SET telephony = telephony || jsonb_build_object('twilio_auth_token_enc', $1::text) WHERE project_id = $2`,
		tokEnc, w.other); err != nil {
		t.Fatal(err)
	}
	moved, _ := w.get(t, w.other)
	if !moved.AuthTokenUnreadable || moved.Twilio.AuthToken != "" || moved.HeadersUnreadable {
		t.Fatalf("a moved ciphertext: token %q unreadable %v", moved.Twilio.AuthToken, moved.AuthTokenUnreadable)
	}
	// One unreadable secret leaves the rest of the block readable.
	if moved.Provider != domain.TelephonyProviderGenericHTTP {
		t.Fatalf("the moved block = %+v", moved)
	}
}

func TestProjectTelephonyBlankKeepsAndHeadersClear(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	pt := twilioBlockPT(true, tsAuthToken)
	pt.GenericHTTP = genericBlockPT(false, map[string]string{"X-Api-Key": ptHeaderVal}).GenericHTTP
	if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	// Blank token, no headers: both kept.
	blank := twilioBlockPT(true, "")
	blank.SMSMaxSegments = 4
	if err := w.save(w.project, blank, domain.TelephonySaveOptions{}); err != nil {
		t.Fatalf("blank save: %v", err)
	}
	got, _ := w.get(t, w.project)
	if got.Twilio.AuthToken != tsAuthToken || got.GenericHTTP.Headers["X-Api-Key"] != ptHeaderVal || got.SMSMaxSegments != 4 {
		t.Fatalf("after a blank save = %+v", got)
	}
	// headers_clear together with new headers is refused, nothing written.
	conflict := twilioBlockPT(true, "")
	conflict.GenericHTTP.Headers = map[string]string{"X-New": "v"}
	if err := w.save(w.project, conflict, domain.TelephonySaveOptions{HeadersClear: true}); !errors.Is(err, domain.ErrTelephonyHeadersConflict) {
		t.Fatalf("clear with headers: %v", err)
	}
	// headers_clear removes them; the token stays.
	if err := w.save(w.project, twilioBlockPT(true, ""), domain.TelephonySaveOptions{HeadersClear: true}); err != nil {
		t.Fatal(err)
	}
	got, _ = w.get(t, w.project)
	if got.HeadersStored() || got.Twilio.AuthToken != tsAuthToken {
		t.Fatalf("after headers_clear = %+v", got)
	}
	// A new token replaces the old one.
	if err := w.save(w.project, twilioBlockPT(true, tsAuthToken+"-2"), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ = w.get(t, w.project); got.Twilio.AuthToken != tsAuthToken+"-2" {
		t.Fatalf("new token = %q", got.Twilio.AuthToken)
	}
	// An enabled Twilio block needs a token: the first save of another project without one is refused.
	if err := w.save(w.other, twilioBlockPT(true, ""), domain.TelephonySaveOptions{}); !errors.Is(err, domain.ErrInvalidTelephonySettings) {
		t.Fatalf("enabled twilio without a token: %v", err)
	}
	if _, ok := w.row(t, w.other); ok {
		t.Fatal("a refused save wrote a block")
	}
}

// D29: no at-rest key, no block — whatever the save carries. A removal stores nothing, so it is not
// refused.
func TestProjectTelephonyRefusedWithoutTheKey(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	if err := w.save(w.project, genericBlockPT(false, nil), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	w.st.WithCipher(nil)
	for _, pt := range []domain.ProjectTelephony{twilioBlockPT(true, tsAuthToken), genericBlockPT(false, nil)} {
		if err := w.save(w.other, pt, domain.TelephonySaveOptions{}); !errors.Is(err, domain.ErrEncryptionKeyMissing) {
			t.Fatalf("save without a key: %v", err)
		}
	}
	if _, ok := w.row(t, w.other); ok {
		t.Fatal("a refused save wrote a block")
	}
	if err := w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{}, w.actor); err != nil {
		t.Fatalf("removal without a key: %v", err)
	}
}

// §4.1/§6.1: a quota limit of 0 is refused, null is no limit; the store judges a block it is handed.
func TestProjectTelephonyValidation(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	for _, mod := range []func(*domain.ProjectTelephony){
		func(p *domain.ProjectTelephony) { p.QuotaSMSSegments = ptr(0) },
		func(p *domain.ProjectTelephony) { p.QuotaCallMinutes = ptr(0) },
		func(p *domain.ProjectTelephony) { p.Storm.PerIncidentPerHour = -2 },
	} {
		pt := twilioBlockPT(true, tsAuthToken)
		mod(&pt)
		if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); !errors.Is(err, domain.ErrInvalidTelephonySettings) {
			t.Fatalf("invalid block: %v", err)
		}
	}
	if _, ok := w.row(t, w.project); ok {
		t.Fatal("an invalid block was written")
	}
	pt := twilioBlockPT(true, tsAuthToken)
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = ptr(1), nil
	if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
		t.Fatalf("quota 1 and null: %v", err)
	}
}

// ── audit ──────────────────────────────────────────────────────────────────────────────────────────

func TestProjectTelephonyAudit(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, withBase(twilioTS(true, tsAuthToken), "https://cerbix.example"))
	pt := twilioBlockPT(true, tsAuthToken)
	pt.GenericHTTP = genericBlockPT(false, map[string]string{"X-Api-Key": ptHeaderVal}).GenericHTTP
	pt.QuotaCallMinutes = ptr(30)
	if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	pt.QuotaCallMinutes = ptr(60) // a quota change is a save like any other
	if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	key := w.routeKey(t, w.project)
	if _, err := w.st.RegenerateProjectTelephonyRoutes(w.ctx, w.project, w.actor); err != nil {
		t.Fatal(err)
	}
	fresh := w.routeKey(t, w.project)
	if err := w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{}, w.actor); err != nil {
		t.Fatal(err)
	}
	want := []ptAudit{
		{"project.telephony.update", "telephony · project Payments", w.org},
		{"project.telephony.update", "telephony · project Payments", w.org},
		{"project.telephony.routes.regenerate", "telephony routes · project Payments", w.org},
		{"project.telephony.delete", "telephony · project Payments", w.org},
	}
	got := w.audits(t)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("audit rows = %+v\nwant %+v", got, want)
	}
	var actors int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'project.telephony.%'
		  AND actor_user_id = $1`, w.actor.ActorUserID).Scan(&actors); err != nil || actors != 4 {
		t.Fatalf("rows attributed to the actor: %d, %v", actors, err)
	}
	for _, a := range got {
		for _, leak := range []string{tsAuthToken, ptHeaderVal, tsAccountSID, "+15005550007", key, fresh, w.project} {
			if strings.Contains(a.target, leak) {
				t.Fatalf("audit target %q carries %q", a.target, leak)
			}
		}
	}
	// An unattributed write is refused before anything is written.
	if err := w.st.SaveProjectTelephony(w.ctx, w.project, pt, domain.TelephonySaveOptions{}, AuditActor{Label: "x"}); err == nil {
		t.Fatal("an unattributed save was accepted")
	}
	if _, ok := w.row(t, w.project); ok {
		t.Fatal("an unattributed save wrote a block")
	}
}

// ── the 409 of §4.1, restricted to the project ────────────────────────────────────────────────────

// routeLoss runs, inside the save's or the removal's transaction, after the write and before the
// routability is read again — a loss is simulated here by switching the instance's telephony off in
// the same transaction: every project's phone-only services lose their route, and only the saved
// project's may be listed.
func withRouteLoss(t *testing.T) {
	t.Helper()
	projectTelephonyBeforeAfter = func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE instance_settings SET telephony_enabled = false WHERE id = true`)
		return err
	}
	t.Cleanup(func() { projectTelephonyBeforeAfter = nil })
}

func TestProjectTelephonyServicesWithoutRoute(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, twilioTS(true, tsAuthToken))
	// Payments: two paging services whose only route is a phone, and one that does not page. Billing:
	// a phone-only paging service of its own.
	phoneOnly := func(projectID, slug string) {
		svc, err := w.st.CreateService(w.ctx, domain.Service{ProjectID: projectID, Slug: slug, Name: strings.ToUpper(slug)})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, w.st, w.ctx, `UPDATE services SET owns_paging = $2 WHERE id = $1`, svc.ID, slug != "quiet")
	}
	phoneOnly(w.project, "zeta")
	phoneOnly(w.project, "alpha")
	phoneOnly(w.project, "quiet")
	phoneOnly(w.other, "billing-pager")
	for i, p := range []string{w.project, w.other} {
		exec(t, w.st, w.ctx, `INSERT INTO notification_channels
			  (project_id, type, name, enabled, recipient, number_enc, number_hash, number_masked, number_verified_at)
			VALUES ($1, 'sms', 'duty', true, 'number', 'enc', $2, '+1•••••0147', now())`, p, fmt.Sprintf("hash-%d", i))
	}
	withRouteLoss(t)

	expect409 := func(label string, do func(opts domain.TelephonySaveOptions) error) {
		t.Helper()
		before, beforeOK := w.row(t, w.project)
		audits := len(w.audits(t))
		err := do(domain.TelephonySaveOptions{})
		var sw *domain.ServicesWithoutRouteError
		if !errors.As(err, &sw) {
			t.Fatalf("%s: err = %v, want ServicesWithoutRouteError", label, err)
		}
		want := []domain.ServiceWithoutRoute{
			{Project: "Payments", Service: "ALPHA", Slug: "alpha"},
			{Project: "Payments", Service: "ZETA", Slug: "zeta"},
		}
		if sw.Total != 2 || !reflect.DeepEqual(sw.Services, want) {
			t.Fatalf("%s: services = %v (total %d), want only Payments' %v", label, sw.Services, sw.Total, want)
		}
		after, afterOK := w.row(t, w.project)
		if beforeOK != afterOK || before != after || len(w.audits(t)) != audits {
			t.Fatalf("%s: the 409 wrote something: %+v %v -> %+v %v; audits %d -> %d", label, before, beforeOK, after, afterOK, audits, len(w.audits(t)))
		}
		if on, err := w.st.TelephonyEnabled(w.ctx); err != nil {
			t.Fatalf("%s: TelephonyEnabled: %v", label, err)
		} else if !on {
			t.Fatalf("%s: the 409 did not roll its transaction back", label)
		}
	}
	// An ENABLED block: since T3 a disabled one takes the routes by itself (D31 rule 1), and this test is
	// about the simulated loss and its restriction to the project — the real one is
	// TestTelephonySavesAnswerServicesWithoutRouteThroughTheBlock's.
	save := func(opts domain.TelephonySaveOptions) error {
		return w.save(w.project, twilioBlockPT(true, tsAuthToken), opts)
	}
	expect409("first save", save)
	// Confirmed, it is saved.
	if err := save(domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatalf("confirmed save: %v", err)
	}
	if _, ok := w.row(t, w.project); !ok {
		t.Fatal("the confirmed save wrote no block")
	}
	exec(t, w.st, w.ctx, `UPDATE instance_settings SET telephony_enabled = true WHERE id = true`)
	expect409("second save", save)
	remove := func(opts domain.TelephonySaveOptions) error {
		return w.st.DeleteProjectTelephony(w.ctx, w.project, opts, w.actor)
	}
	expect409("removal", remove)
	if err := remove(domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatalf("confirmed removal: %v", err)
	}
	if _, ok := w.row(t, w.project); ok {
		t.Fatal("the confirmed removal left the block")
	}

	// Without the simulated loss nothing is listed: a save that changes no route answers no 409.
	projectTelephonyBeforeAfter = nil
	exec(t, w.st, w.ctx, `UPDATE instance_settings SET telephony_enabled = true WHERE id = true`)
	if err := save(domain.TelephonySaveOptions{}); err != nil {
		t.Fatalf("a save that changes no route: %v", err)
	}
}

// ── the route key and the codes issued through it ───────────────────────────────────────────────────

func TestProjectTelephonyRouteKey(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, withBase(twilioTS(true, tsAuthToken), "https://cerbix.example"))
	instanceKey, _ := instanceRouteKeyTx(w.ctx, w.st.pool)

	// No block, no project key; regenerate has nothing to replace.
	if _, err := w.st.RegenerateProjectTelephonyRoutes(w.ctx, w.project, w.actor); !errors.Is(err, ErrTelephonyNotConfigured) {
		t.Fatalf("regenerate without a block: %v", err)
	}
	// A generic_http block has no inbound: no key.
	if err := w.save(w.project, genericBlockPT(true, nil), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if k := w.routeKey(t, w.project); k != "" {
		t.Fatalf("a generic_http block holds a key %q", k)
	}
	if _, err := w.st.RegenerateProjectTelephonyRoutes(w.ctx, w.project, w.actor); !errors.Is(err, ErrTelephonyNotConfigured) {
		t.Fatalf("regenerate under generic_http: %v", err)
	}
	// The first save of a provider with inbound creates the key; later saves keep it — disabled too.
	if err := w.save(w.project, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	key := w.routeKey(t, w.project)
	if !routeKeyShape.MatchString(key) || key == instanceKey {
		t.Fatalf("project key = %q (instance %q)", key, instanceKey)
	}
	for _, pt := range []domain.ProjectTelephony{twilioBlockPT(true, ""), twilioBlockPT(false, "")} {
		if err := w.save(w.project, pt, domain.TelephonySaveOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := w.routeKey(t, w.project); got != key {
			t.Fatalf("a save changed the key: %q -> %q", key, got)
		}
	}
	r, err := w.st.TelephonyRouteByKey(w.ctx, key)
	if err != nil || r.Scope != domain.TelephonyRouteScopeProject || r.ProjectID != w.project {
		t.Fatalf("route by key = %+v, %v", r, err)
	}
	in, err := w.st.ProjectTelephonyInbound(w.ctx, w.project)
	if err != nil || in.State != domain.TelephonyInboundTelephonyDisabled || in.SMSURL == nil ||
		*in.SMSURL != "https://cerbix.example/api/v1/telephony/"+key+"/sms" {
		t.Fatalf("project inbound (block off) = %+v, %v", in, err)
	}
	if err := w.save(w.project, twilioBlockPT(true, ""), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if in, err := w.st.ProjectTelephonyInbound(w.ctx, w.project); err != nil {
		t.Fatalf("ProjectTelephonyInbound: %v", err)
	} else if in.State != domain.TelephonyInboundActive {
		t.Fatalf("project inbound (block on) = %+v", in)
	}

	// Regenerate: a new key, the old one selects nothing, the answer is built from the new one; the
	// instance's key and the other project are untouched.
	in, err = w.st.RegenerateProjectTelephonyRoutes(w.ctx, w.project, w.actor)
	fresh := w.routeKey(t, w.project)
	if err != nil || fresh == key || in.SMSURL == nil || !strings.Contains(*in.SMSURL, fresh) || in.State != domain.TelephonyInboundActive {
		t.Fatalf("regenerate = %+v, %v (key %q -> %q)", in, err, key, fresh)
	}
	if _, err := w.st.TelephonyRouteByKey(w.ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old key still selects: %v", err)
	}
	if got, _ := instanceRouteKeyTx(w.ctx, w.st.pool); got != instanceKey {
		t.Fatal("a project's regenerate changed the instance's key")
	}

	// Switching to generic_http deletes the key and closes the codes issued through it — this
	// project's project-scope rows — and nothing else.
	through := w.codeRow(t, w.project, domain.PhoneProviderScopeProject, "111111")
	viaInstance := w.codeRow(t, w.project, domain.PhoneProviderScopeInstance, "222222")
	otherProject := w.codeRow(t, w.other, domain.PhoneProviderScopeProject, "333333")
	if err := w.save(w.project, genericBlockPT(true, nil), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if k := w.routeKey(t, w.project); k != "" {
		t.Fatalf("generic_http kept the key %q", k)
	}
	if _, err := w.st.TelephonyRouteByKey(w.ctx, fresh); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the deleted key still selects: %v", err)
	}
	if w.ackOpen(t, through) || !w.ackOpen(t, viaInstance) || !w.ackOpen(t, otherProject) {
		t.Fatalf("after generic_http: through-block open %v, through-instance open %v, other project open %v",
			w.ackOpen(t, through), w.ackOpen(t, viaInstance), w.ackOpen(t, otherProject))
	}

	// Back to Twilio: a new key; removing the block deletes it and closes its codes the same way.
	if err := w.save(w.project, twilioBlockPT(true, ""), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	again := w.routeKey(t, w.project)
	if again == "" || again == fresh {
		t.Fatalf("the key after switching back = %q", again)
	}
	through2 := w.codeRow(t, w.project, domain.PhoneProviderScopeProject, "444444")
	if err := w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{}, w.actor); err != nil {
		t.Fatal(err)
	}
	if k := w.routeKey(t, w.project); k != "" {
		t.Fatalf("removal kept the key %q", k)
	}
	if w.ackOpen(t, through2) || !w.ackOpen(t, viaInstance) || !w.ackOpen(t, otherProject) {
		t.Fatal("removal closed the wrong codes")
	}
	if _, err := w.st.ProjectTelephonyInbound(w.ctx, w.project); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inbound without a block: %v", err)
	}
	var routes int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM telephony_routes`).Scan(&routes); err != nil || routes != 1 {
		t.Fatalf("routes left = %d, %v; want the instance's only", routes, err)
	}
}

// ── reencrypt ──────────────────────────────────────────────────────────────────────────────────────

func TestReencryptCoversProjectTelephony(t *testing.T) {
	st, ctx := outboxTestStore(t)
	keyA, keyB := randKey(t), randKey(t)
	cA, _ := secret.New(keyA)
	st.WithCipher(cA)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	actor := AuditActor{ActorUserID: phoneUser(t, st, ctx, "re@example.com"), Label: "re"}
	pt := twilioBlockPT(true, tsAuthToken)
	pt.GenericHTTP = genericBlockPT(false, map[string]string{"X-Api-Key": ptHeaderVal}).GenericHTTP
	// §6.5: an empty storm limit (0, the instance's) survives the rewrite as 0.
	pt.Storm = domain.TelephonyStorm{PerIncidentPerHour: 0, PerNumberPerHour: 4}
	if err := st.SaveProjectTelephony(ctx, proj.ID, pt, domain.TelephonySaveOptions{}, actor); err != nil {
		t.Fatal(err)
	}
	cB, _ := secret.New(keyB)
	st.WithCipher(cB)
	if got, _, err := st.GetProjectTelephony(ctx, proj.ID); err != nil {
		t.Fatalf("GetProjectTelephony: %v", err)
	} else if !got.AuthTokenUnreadable || !got.HeadersUnreadable {
		t.Fatal("key B alone opened secrets sealed under key A")
	}
	rotated, _ := secret.New(keyB, keyA)
	st.WithCipher(rotated)

	// A write between reencrypt's read and its compare-and-set makes it read again, not lose it.
	interleaved := 0
	reencryptProjectTelephonyBeforeWrite = func(ctx context.Context, projectID string) {
		if interleaved > 0 {
			return
		}
		interleaved++
		if _, err := st.pool.Exec(ctx, `UPDATE project_telephony
			   SET telephony = jsonb_set(telephony, '{sms_max_segments}', '3') WHERE project_id = $1`, projectID); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { reencryptProjectTelephonyBeforeWrite = nil })
	if _, err := st.ReencryptSecrets(ctx); err != nil {
		t.Fatalf("reencrypt: %v", err)
	}
	if interleaved != 1 {
		t.Fatalf("the interleaved write ran %d time(s)", interleaved)
	}
	st.WithCipher(cB)
	got, _, err := st.GetProjectTelephony(ctx, proj.ID)
	if err != nil || got.AuthTokenUnreadable || got.HeadersUnreadable || got.Twilio.AuthToken != tsAuthToken ||
		got.GenericHTTP.Headers["X-Api-Key"] != ptHeaderVal || got.SMSMaxSegments != 3 ||
		got.Storm != (domain.TelephonyStorm{PerIncidentPerHour: 0, PerNumberPerHour: 4}) {
		t.Fatalf("after reencrypt, read with B alone = %+v, %v", got, err)
	}
	st.WithCipher(cA)
	if got, _, err := st.GetProjectTelephony(ctx, proj.ID); err != nil {
		t.Fatalf("GetProjectTelephony: %v", err)
	} else if !got.AuthTokenUnreadable {
		t.Fatal("the old key still opens the rewritten token")
	}

	// Every attempt lost: an error naming the attempts, never success.
	st.WithCipher(rotated)
	writes := 0
	reencryptProjectTelephonyBeforeWrite = func(ctx context.Context, projectID string) {
		writes++
		if _, err := st.pool.Exec(ctx, `UPDATE project_telephony
			   SET telephony = jsonb_set(telephony, '{sms_max_segments}', to_jsonb($1::int)) WHERE project_id = $2`,
			writes%3+1, projectID); err != nil {
			t.Error(err)
		}
	}
	err = st.reencryptProjectTelephonySecrets(ctx)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("each of %d attempts", reencryptTelephonyAttempts)) {
		t.Fatalf("every attempt lost: %v", err)
	}
	reencryptProjectTelephonyBeforeWrite = nil

	// A corrupted secret is an error naming the field, never skipped.
	if _, err := st.pool.Exec(ctx, `UPDATE project_telephony
		   SET telephony = jsonb_set(telephony, '{twilio_auth_token_enc}', '"v1:not-a-ciphertext"') WHERE project_id = $1`,
		proj.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.reencryptProjectTelephonySecrets(ctx); err == nil || !strings.Contains(err.Error(), telephonyFieldAuthToken) {
		t.Fatalf("a corrupted token: %v", err)
	}
}

// ── the effective configuration and the D27 barrier ───────────────────────────────────────────────

// §6.5, D31 rule 1, as the store reads it — the domain's answer over the stored documents, and the
// barrier's over the typed columns (the generated can_place_calls included) must agree on every row
// of the table: {instance off, on} × {no block, block off, block on} × {twilio, twilio with a
// Messaging Service SID as from, generic_http}.
func TestProjectTelephonyEffectiveTable(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	type provider struct {
		name     string
		instance func(enabled bool) domain.TelephonySettings
		block    func(enabled bool) domain.ProjectTelephony
		canCall  bool
	}
	providers := []provider{
		{"twilio", func(on bool) domain.TelephonySettings { return twilioTS(on, tsAuthToken) },
			func(on bool) domain.ProjectTelephony { return twilioBlockPT(on, tsAuthToken) }, true},
		{"twilio MG", func(on bool) domain.TelephonySettings {
			ts := twilioTS(on, tsAuthToken)
			ts.Twilio.From = testMessagingServiceSID
			return ts
		}, func(on bool) domain.ProjectTelephony {
			b := twilioBlockPT(on, tsAuthToken)
			b.Twilio.From = testMessagingServiceSID
			return b
		}, false},
		{"generic_http", func(on bool) domain.TelephonySettings { return genericTS(on, nil) },
			func(on bool) domain.ProjectTelephony { return genericBlockPT(on, nil) }, false},
	}
	for _, instOn := range []bool{false, true} {
		for _, blockState := range []string{"none", "off", "on"} {
			for _, p := range providers {
				label := fmt.Sprintf("instance on %v / block %s / %s", instOn, blockState, p.name)
				if blockState == "none" {
					w.instance(t, p.instance(instOn))
					if _, ok := w.row(t, w.project); ok {
						if err := w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					w.instance(t, twilioTS(instOn, tsAuthToken))
					if err := w.save(w.project, p.block(blockState == "on"), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
						t.Fatalf("%s: save: %v", label, err)
					}
				}
				wantEnabled := instOn && blockState != "off"
				wantCall := wantEnabled && p.canCall
				wantScope := domain.PhoneProviderScopeInstance
				if blockState != "none" {
					wantScope = domain.PhoneProviderScopeProject
				}
				eff, err := w.st.ProjectTelephonyEffective(w.ctx, w.project)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if eff.Enabled != wantEnabled || eff.CanCall != wantCall || eff.ProviderScope != wantScope || eff.OwnBlock != (blockState != "none") {
					t.Errorf("%s: effective enabled %v can_call %v scope %q own %v; want %v %v %q", label,
						eff.Enabled, eff.CanCall, eff.ProviderScope, eff.OwnBlock, wantEnabled, wantCall, wantScope)
				}
				// The barrier reads the typed columns; it must say the same.
				var gateOn, gateCalls bool
				err = pgx.BeginFunc(w.ctx, w.st.pool, func(tx pgx.Tx) error {
					var gerr error
					gateOn, gateCalls, gerr = telephonyGateTx(w.ctx, tx, w.project)
					return gerr
				})
				if err != nil {
					t.Fatalf("%s: gate: %v", label, err)
				}
				if gateOn != wantEnabled || (gateOn && gateCalls) != wantCall {
					t.Errorf("%s: gate enabled %v calls %v; want %v %v", label, gateOn, gateCalls, wantEnabled, wantCall)
				}
				// The other project, with no block, follows the instance alone.
				if eff, err := w.st.ProjectTelephonyEffective(w.ctx, w.other); err != nil {
					t.Fatalf("ProjectTelephonyEffective: %v", err)
				} else if eff.OwnBlock || eff.Enabled != instOn {
					t.Errorf("%s: the other project = %+v", label, eff)
				}
			}
		}
	}
}

// D27 with a block (§6.5): a phone channel is created or enabled only while telephony is in effect
// for ITS project, and a voice channel only while the effective provider can call.
func TestProjectTelephonyBarrier(t *testing.T) {
	pw := newPhoneChannelWorld(t) // instance on, Twilio, can call
	w := projectTelephonyWorld{st: pw.st, ctx: pw.ctx, c: pw.c, org: pw.org, project: pw.project, actor: pw.actor}
	alice := pw.member(t, "alice@example.com", domain.RoleEditor)
	pw.verifiedPhone(t, alice, "+12025550123")
	create := func(typ domain.ChannelType) error {
		_, err := pw.st.CreatePhoneChannel(pw.ctx, domain.NotificationChannel{ProjectID: pw.project, Type: typ,
			Name: "c " + string(typ), Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true}, "", pw.actor)
		return err
	}
	// A disabled block switches its project off though the instance is on.
	if err := w.save(pw.project, twilioBlockPT(false, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	if err := create(domain.ChannelSMS); !errors.Is(err, domain.ErrPhoneTelephonyDisabled) {
		t.Fatalf("create under a disabled block: %v", err)
	}
	// An enabled generic_http block: SMS yes, voice no — though the instance's Twilio can call.
	if err := w.save(pw.project, genericBlockPT(true, nil), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	sms := pw.userChannel(t, domain.ChannelSMS, alice)
	if err := create(domain.ChannelVoice); !errors.Is(err, domain.ErrPhoneVoiceUnsupported) {
		t.Fatalf("voice under a generic_http block: %v", err)
	}
	// An enabled Twilio block whose instance is off: the instance is the master switch.
	if err := w.save(pw.project, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	voice := pw.userChannel(t, domain.ChannelVoice, alice)
	if _, err := pw.patch(voice.ID, PhoneChannelPatch{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	pw.telephony(t, false, domain.TelephonyProviderTwilio)
	if err := create(domain.ChannelSMS); !errors.Is(err, domain.ErrPhoneTelephonyDisabled) {
		t.Fatalf("create under an enabled block, instance off: %v", err)
	}
	if _, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(true)}); !errors.Is(err, domain.ErrPhoneTelephonyDisabled) {
		t.Fatalf("enable under an enabled block, instance off: %v", err)
	}
	// Instance back on: enabling follows the block — voice refused under a Messaging Service SID.
	pw.telephony(t, true, domain.TelephonyProviderTwilio)
	mg := twilioBlockPT(true, "")
	mg.Twilio.From = testMessagingServiceSID
	if err := w.save(pw.project, mg, domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.patch(voice.ID, PhoneChannelPatch{Enabled: ptr(true)}); !errors.Is(err, domain.ErrPhoneVoiceUnsupported) {
		t.Fatalf("enable voice under an MG block: %v", err)
	}
	if ch, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(true)}); err != nil || !ch.Enabled {
		t.Fatalf("enable sms under an MG block: %v", err)
	}
	// A pause is never refused.
	if _, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(false)}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	// Without a block the instance decides, as before.
	if err := w.st.DeleteProjectTelephony(pw.ctx, pw.project, domain.TelephonySaveOptions{ConfirmUnroutable: true}, pw.actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.patch(voice.ID, PhoneChannelPatch{Enabled: ptr(true)}); err != nil {
		t.Fatalf("enable voice with no block under the instance's Twilio: %v", err)
	}
}

// ── lock order ─────────────────────────────────────────────────────────────────────────────────────

func raceOutcome(t *testing.T, round int, label string, err error, allowed ...error) {
	t.Helper()
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
	case isDeadlock(err):
		t.Fatalf("round %d: %s deadlocked: %v", round, label, err)
	case errors.As(err, &pgErr):
		t.Fatalf("round %d: %s answered a raw database error %s: %v", round, label, pgErr.Code, err)
	default:
		for _, a := range allowed {
			if errors.Is(err, a) {
				return
			}
		}
		t.Fatalf("round %d: %s: %v", round, label, err)
	}
}

// A block save that closes codes, its removal and its regenerate, each against DeleteProject: the
// writers take the project row first, so the cascade of the deletion (which deletes delivery rows in
// scan order) never meets a writer holding one of them while waiting for the project.
func TestProjectTelephonyWritersDoNotDeadlockWithDeleteProject(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, twilioTS(true, tsAuthToken))
	for i := 0; i < 30; i++ {
		proj, err := w.st.CreateProject(w.ctx, w.org, fmt.Sprintf("race-%d", i), fmt.Sprintf("Race %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := w.save(proj.ID, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 4; j++ {
			w.codeRow(t, proj.ID, domain.PhoneProviderScopeProject, fmt.Sprintf("%06d", i*10+j))
		}
		var writer func() error
		switch i % 3 {
		case 0:
			writer = func() error {
				return w.save(proj.ID, genericBlockPT(true, nil), domain.TelephonySaveOptions{ConfirmUnroutable: true})
			}
		case 1:
			writer = func() error {
				return w.st.DeleteProjectTelephony(w.ctx, proj.ID, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
			}
		default:
			writer = func() error {
				_, err := w.st.RegenerateProjectTelephonyRoutes(w.ctx, proj.ID, w.actor)
				return err
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var werr, derr error
		wg.Add(2)
		go func() { defer wg.Done(); <-start; werr = writer() }()
		go func() { defer wg.Done(); <-start; derr = w.st.deleteProjectOnce(w.ctx, w.org, proj.ID, fixtureActor) }()
		close(start)
		wg.Wait()
		raceOutcome(t, i, "block writer", werr, ErrNotFound, ErrTelephonyNotConfigured)
		raceOutcome(t, i, "delete project", derr)
	}
}

// A block save against the D27 barrier of a phone channel create and enable, and an enable against
// DeleteProject: the barrier takes the project row before the instance's and the block's, and an
// enable takes it before the channel's row — the order every writer of the project row keeps.
func TestProjectTelephonyBarrierDoesNotDeadlock(t *testing.T) {
	pw := newPhoneChannelWorld(t)
	w := projectTelephonyWorld{st: pw.st, ctx: pw.ctx, c: pw.c, org: pw.org, project: pw.project, actor: pw.actor}
	alice := pw.member(t, "alice@example.com", domain.RoleEditor)
	pw.verifiedPhone(t, alice, "+12025550123")
	setup := pw
	for i := 0; i < 30; i++ {
		// Each round has a budget of its own (phoneRaceRound): the setup's context, which
		// outboxTestStore gives 30 s for the whole test, ran out on a loaded machine part way through
		// the rounds — a timeout no round caused.
		pw, w, cancel := phoneRaceRound(setup, w)
		if err := w.save(pw.project, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
			t.Fatal(err)
		}
		ch := pw.userChannel(t, domain.ChannelSMS, alice)
		if _, err := pw.patch(ch.ID, PhoneChannelPatch{Enabled: ptr(false)}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		run := func(k int, f func() error) {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; errs[k] = f() }()
		}
		run(0, func() error {
			return w.save(pw.project, twilioBlockPT(i%2 == 0, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true})
		})
		run(1, func() error {
			_, err := pw.st.CreatePhoneChannel(pw.ctx, domain.NotificationChannel{ProjectID: pw.project, Type: domain.ChannelSMS,
				Name: fmt.Sprintf("n%d", i), Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true}, "", pw.actor)
			return err
		})
		run(2, func() error { _, err := pw.patch(ch.ID, PhoneChannelPatch{Enabled: ptr(true)}); return err })
		close(start)
		wg.Wait()
		for k, label := range []string{"block save", "create", "enable"} {
			raceOutcome(t, i, label, errs[k], domain.ErrPhoneTelephonyDisabled)
		}
		cancel()
	}

	// Enable against DeleteProject, each round in a project of its own.
	for i := 0; i < 30; i++ {
		pw, _, cancel := phoneRaceRound(setup, w)
		proj, err := pw.st.CreateProject(pw.ctx, pw.org, fmt.Sprintf("del-%d", i), fmt.Sprintf("Del %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pw.st.CreateProjectMembership(pw.ctx, proj.ID, alice, domain.RoleEditor, fixtureActor); err != nil {
			t.Fatal(err)
		}
		ch, err := pw.st.CreatePhoneChannel(pw.ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelSMS,
			Name: "d", Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: false}, "", pw.actor)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var eerr, derr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, eerr = pw.patch(ch.ID, PhoneChannelPatch{Enabled: ptr(true)})
		}()
		go func() {
			defer wg.Done()
			<-start
			derr = pw.st.deleteProjectOnce(pw.ctx, pw.org, proj.ID, fixtureActor)
		}()
		close(start)
		wg.Wait()
		raceOutcome(t, i, "enable", eerr, ErrNotFound)
		raceOutcome(t, i, "delete project", derr)
		cancel()
	}
}

// phoneRaceRoundBudget bounds one round of a phone race test — every request of the round, not the
// test: a round that hangs still fails, and a long test on a loaded machine does not (iter-0232
// round 5). A deadlock is PostgreSQL's 40P01 within its deadlock_timeout either way.
const phoneRaceRoundBudget = 30 * time.Second

// phoneRaceRound returns the worlds with a context of the round's own, and its cancel.
func phoneRaceRound(pw phoneChannelWorld, w projectTelephonyWorld) (phoneChannelWorld, projectTelephonyWorld, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), phoneRaceRoundBudget)
	pw.ctx, w.ctx = ctx, ctx
	return pw, w, cancel
}

// T2 review: every block writer audits in its transaction, and the audit row's foreign key takes FOR
// KEY SHARE on the organization. DeleteOrganization holds that row FOR UPDATE while its cascade waits
// for the project's; a writer that held the project and only then met the organization closed the
// cycle (40P01). Each writer is held inside its transaction, after its project lock, until the
// deletion is waiting on a lock — then let go: it must finish, and so must the deletion.
func TestProjectTelephonyWritersDoNotDeadlockWithDeleteOrganization(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, twilioTS(true, tsAuthToken))
	waitForWaiter := func(label string, writerPID int) {
		t.Helper()
		deadline := time.Now().Add(lockWaitWithin)
		for {
			// The writer under test holds the lock, stopped in its transaction by a step hook that
			// hands the probe its transaction: the deletion must wait behind THAT backend.
			n, err := lockWaitersBehind(w.ctx, w.st, writerPID, "true")
			if err != nil {
				t.Errorf("%s: read pg_locks: %v", label, err)
				return
			}
			if n > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%s: the deletion never waited", label)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	writers := []struct {
		name string
		run  func(projectID string) error
	}{
		{"save", func(p string) error {
			return w.save(p, genericBlockPT(true, nil), domain.TelephonySaveOptions{ConfirmUnroutable: true})
		}},
		{"removal", func(p string) error {
			return w.st.DeleteProjectTelephony(w.ctx, p, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
		}},
		{"regenerate", func(p string) error {
			_, err := w.st.RegenerateProjectTelephonyRoutes(w.ctx, p, w.actor)
			return err
		}},
	}
	for _, wr := range writers {
		for i := 0; i < 4; i++ {
			label := fmt.Sprintf("%s round %d", wr.name, i)
			org, err := w.st.CreateOrganization(w.ctx, fmt.Sprintf("o-%s-%d", wr.name, i), "Org")
			if err != nil {
				t.Fatal(err)
			}
			proj, err := w.st.CreateProject(w.ctx, org.ID, "p", "P")
			if err != nil {
				t.Fatal(err)
			}
			if err := w.save(proj.ID, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
				t.Fatal(err)
			}
			w.codeRow(t, proj.ID, domain.PhoneProviderScopeProject, fmt.Sprintf("%06d", 500000+i))

			deleted := make(chan error, 1)
			projectTelephonyBeforeAfter = func(ctx context.Context, tx pgx.Tx) error {
				go func() { deleted <- w.st.deleteOrganizationOnce(w.ctx, org.ID, fixtureActor) }()
				waitForWaiter(label, backendPID(t, ctx, tx))
				return nil
			}
			werr := wr.run(proj.ID)
			projectTelephonyBeforeAfter = nil
			derr := <-deleted
			raceOutcome(t, i, label+" writer", werr)
			raceOutcome(t, i, label+" delete organization", derr)
		}
	}
}
