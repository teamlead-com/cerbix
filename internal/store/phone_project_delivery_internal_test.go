package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.5, §6.2, §5.1, PLAN L1 — a delivery through its project's EFFECTIVE configuration, on
// PostgreSQL: the reservation reads the project's own block FOR SHARE and records the account it went
// through (provider_scope), issues its code and its callbacks under the project's route key, bounds the
// storm count — over every project's rows of the number — by the reserving project's limit, and refuses
// to send through a provider built from another configuration than the one it reads; the voice retry's
// claim does the same; a callback is recorded only on the route of the account that sent the row; the
// leader's stale sweep labels a row by its account.

const (
	ppNumber = "+15550100001"
	ppBase   = "https://cerbix.example"
)

// ppAccount is a Twilio account SID made of one repeated hex digit, so no fixture holds a real-looking
// one: the instance's is "a…", a project block's "b…".
func ppAccount(digit string) string { return "AC" + strings.Repeat(digit, 32) }

type projectDeliveryWorld struct {
	st       *Store
	ctx      context.Context
	org      string
	withBlk  string // a project with its own block
	plain    string // a project on the instance's provider
	user     string
	chBlk    string // the user's SMS channel in withBlk
	chPlain  string // the user's SMS channel in plain
	voiceBlk string // the user's voice channel in withBlk
	actor    AuditActor
}

func newProjectDeliveryWorld(t *testing.T) projectDeliveryWorld {
	t.Helper()
	st, ctx, _ := telephonyStore(t)
	inst := domain.TelephonySettings{Enabled: true, Provider: domain.TelephonyProviderTwilio, PublicBaseURL: ppBase,
		Twilio: domain.TelephonyTwilio{AccountSID: ppAccount("a"), AuthToken: "instance-token", From: "+15005550006"}}
	inst.Normalize()
	if err := st.SaveTelephonySettings(ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatalf("instance save: %v", err)
	}
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateProject(ctx, org.ID, "billing", "Billing")
	if err != nil {
		t.Fatal(err)
	}
	admin := phoneUser(t, st, ctx, "admin@example.com")
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w := projectDeliveryWorld{st: st, ctx: ctx, org: org.ID, withBlk: a.ID, plain: b.ID,
		actor: AuditActor{ActorUserID: admin, Label: "admin@example.com"}}
	w.user = phoneUser(t, st, ctx, "pat@example.com")
	for _, p := range []string{a.ID, b.ID} {
		if _, err := st.CreateProjectMembership(ctx, p, w.user, domain.RoleEditor, fixtureActor); err != nil {
			t.Fatal(err)
		}
	}
	code := mustSetPhone(t, st, ctx, w.user, ppNumber)
	if _, err := st.VerifyUserPhone(ctx, w.user, code, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w.chBlk = w.channel(t, a.ID, domain.ChannelSMS)
	w.voiceBlk = w.channel(t, a.ID, domain.ChannelVoice)
	w.chPlain = w.channel(t, b.ID, domain.ChannelSMS)
	w.saveBlock(t, ppBlock(true, 0))
	return w
}

func (w projectDeliveryWorld) channel(t *testing.T, projectID string, typ domain.ChannelType) string {
	t.Helper()
	ch, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: projectID, Type: typ,
		Name: string(typ) + " pat", Recipient: domain.PhoneRecipientUser, RecipientUserID: w.user, Enabled: true}, "", w.actor)
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	return ch.ID
}

// ppBlock is withBlk's block: Twilio under account "b…", enabled or not, with a per-number storm
// limit (0: empty — the instance's, §6.5) and an empty per-incident one.
func ppBlock(enabled bool, perNumber int) domain.ProjectTelephony {
	pt := domain.ProjectTelephony{Enabled: enabled, Provider: domain.TelephonyProviderTwilio,
		Twilio:        domain.TelephonyTwilio{AccountSID: ppAccount("b"), AuthToken: "project-token", From: "+15005550007"},
		VoiceLanguage: "de-DE", Storm: domain.TelephonyStorm{PerNumberPerHour: perNumber}}
	pt.Normalize()
	return pt
}

func (w projectDeliveryWorld) saveBlock(t *testing.T, pt domain.ProjectTelephony) {
	t.Helper()
	if err := w.st.SaveProjectTelephony(w.ctx, w.withBlk, pt, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
		t.Fatalf("save block: %v", err)
	}
}

// used is the configuration a provider of projectID built NOW would be built from.
func (w projectDeliveryWorld) used(t *testing.T, projectID string) domain.PhoneProviderUsed {
	t.Helper()
	eff, err := w.st.ProjectTelephonyEffective(w.ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	return eff.Used()
}

func (w projectDeliveryWorld) uuid(t *testing.T) string {
	t.Helper()
	var id string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// step is a user-bound escalation-step SMS of a fresh event to the user on channel of projectID: no
// incident, so it carries a code and only the number's storm bound applies.
func (w projectDeliveryWorld) step(t *testing.T, projectID, channel string, used domain.PhoneProviderUsed) domain.PhoneReserveInput {
	t.Helper()
	return domain.PhoneReserveInput{ProjectID: projectID, ChannelID: channel, OutboxEventID: w.uuid(t),
		Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: 1, UserID: w.user,
		Number: ppNumber, AckEligible: true, Provider: used}
}

func (w projectDeliveryWorld) scope(t *testing.T, id string) string {
	t.Helper()
	var s string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT provider_scope FROM phone_deliveries WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (w projectDeliveryWorld) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := w.st.pool.QueryRow(w.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (w projectDeliveryWorld) keys(t *testing.T) (instance, project string) {
	t.Helper()
	var err error
	if instance, err = instanceRouteKeyTx(w.ctx, w.st.pool); err != nil {
		t.Fatal(err)
	}
	if project, err = projectRouteKeyTx(w.ctx, w.st.pool, w.withBlk); err != nil {
		t.Fatal(err)
	}
	if instance == "" || project == "" || instance == project {
		t.Fatalf("route keys: instance %q, project %q", instance, project)
	}
	return instance, project
}

// §6.5, PLAN L1: a delivery of a project with its own block records `project`, carries the project's
// route key in its callbacks and issues its code (inbound active under the block); one of a project on
// the instance's provider records `instance` under the instance's key — exactly as before FR-041c.
func TestReservationThroughTheProjectsEffectiveConfiguration(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	instKey, projKey := w.keys(t)

	blk, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil || blk.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve through the block: %+v %v", blk, err)
	}
	if got := w.scope(t, blk.ID); got != domain.PhoneProviderScopeProject {
		t.Fatalf("provider_scope = %q, want project", got)
	}
	if blk.AckCode == "" || !blk.Inbound.Active || blk.Inbound.RouteKey != projKey ||
		!strings.Contains(blk.Inbound.StatusURL(blk.ID), "/api/v1/telephony/"+projKey+"/status?d=") {
		t.Fatalf("a block's delivery: code %q, inbound %+v; want a code under the project's key", blk.AckCode, blk.Inbound)
	}

	plain, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.plain, w.chPlain, w.used(t, w.plain)))
	if err != nil || plain.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve through the instance: %+v %v", plain, err)
	}
	if got := w.scope(t, plain.ID); got != domain.PhoneProviderScopeInstance {
		t.Fatalf("provider_scope = %q, want instance", got)
	}
	if plain.AckCode == "" || plain.Inbound.RouteKey != instKey {
		t.Fatalf("the instance's delivery: code %q, inbound %+v; want a code under the instance's key", plain.AckCode, plain.Inbound)
	}

	// A block whose provider has no inbound issues no code and carries no callback URL; its row is
	// still the project's account's.
	g := domain.ProjectTelephony{Enabled: true, Provider: domain.TelephonyProviderGenericHTTP,
		GenericHTTP: domain.TelephonyGenericHTTP{Method: "POST", URL: "https://sms.example/send",
			ContentType: "application/json", BodyTemplate: `{"to":"{{to}}","text":"{{text}}"}`}}
	g.Normalize()
	w.saveBlock(t, g)
	gen, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil || gen.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve through a gateway block: %+v %v", gen, err)
	}
	if gen.AckCode != "" || gen.Inbound.Active || w.scope(t, gen.ID) != domain.PhoneProviderScopeProject {
		t.Fatalf("a gateway block's delivery: code %q, inbound %+v, scope %q", gen.AckCode, gen.Inbound, w.scope(t, gen.ID))
	}
}

// §6.5: a provider built from one configuration never sends through another. A block saved — created,
// changed or removed — between the provider's build and the reservation refuses the send with
// domain.ErrPhoneProviderChanged and writes nothing; the event's retry builds again.
func TestReservationRefusesAProviderBuiltFromAnotherConfiguration(t *testing.T) {
	w := newProjectDeliveryWorld(t)

	stale := w.used(t, w.withBlk)
	w.saveBlock(t, ppBlock(true, 7)) // a later save of the same block
	in := w.step(t, w.withBlk, w.chBlk, stale)
	if _, err := w.st.ReservePhoneDelivery(w.ctx, in); !errors.Is(err, domain.ErrPhoneProviderChanged) {
		t.Fatalf("a provider built before the block's last save: %v, want ErrPhoneProviderChanged", err)
	}
	if n := w.count(t, `SELECT count(*) FROM phone_deliveries WHERE outbox_event_id = $1`, in.OutboxEventID); n != 0 {
		t.Fatalf("the refused reservation wrote %d rows", n)
	}

	// The instance's provider while the project has a block: refused too.
	inst := w.step(t, w.withBlk, w.chBlk, domain.PhoneProviderUsed{Scope: domain.PhoneProviderScopeInstance})
	if _, err := w.st.ReservePhoneDelivery(w.ctx, inst); !errors.Is(err, domain.ErrPhoneProviderChanged) {
		t.Fatalf("the instance's provider for a project with a block: %v", err)
	}

	// Built now, it proceeds; then the block is removed before the event's retry re-arms the row.
	in.Provider = w.used(t, w.withBlk)
	r, err := w.st.ReservePhoneDelivery(w.ctx, in)
	if err != nil || r.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve: %+v %v", r, err)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonProviderUnreachable}); err != nil {
		t.Fatal(err)
	}
	built := in.Provider
	if err := w.st.DeleteProjectTelephony(w.ctx, w.withBlk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.ReservePhoneDelivery(w.ctx, in); !errors.Is(err, domain.ErrPhoneProviderChanged) {
		t.Fatalf("a re-arm through a removed block: %v", err)
	}
	var reason string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT reason FROM phone_deliveries WHERE id = $1`, r.ID).Scan(&reason); err != nil || reason != domain.PhoneReasonProviderUnreachable {
		t.Fatalf("the refused re-arm changed the row: %q %v", reason, err)
	}
	// Rebuilt — the instance's account now — the re-arm proceeds and records the instance's scope.
	in.Provider = w.used(t, w.withBlk)
	if in.Provider.Same(built) || in.Provider.ScopeOrInstance() != domain.PhoneProviderScopeInstance {
		t.Fatalf("after the removal the project uses %+v", in.Provider)
	}
	again, err := w.st.ReservePhoneDelivery(w.ctx, in)
	if err != nil || again.Status != domain.PhoneReservationProceed || again.ID != r.ID {
		t.Fatalf("re-arm: %+v %v", again, err)
	}
	if got := w.scope(t, r.ID); got != domain.PhoneProviderScopeInstance {
		t.Fatalf("the re-armed row's provider_scope = %q, want instance (this attempt's account)", got)
	}
}

// §6.2 last bullet: the COUNT is over every slot-holding row of the number, across projects; the LIMIT
// is that of the project whose delivery is being reserved — the block's own for a project with one.
func TestStormLimitOfTheReservingProjectOverACountAcrossProjects(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	w.saveBlock(t, ppBlock(true, 2)) // 2 per number per hour for the block's project; the instance's is 20

	for i := 0; i < 2; i++ {
		r, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.plain, w.chPlain, w.used(t, w.plain)))
		if err != nil || r.Status != domain.PhoneReservationProceed {
			t.Fatalf("the other project's delivery %d: %+v %v", i, r, err)
		}
	}
	limited, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil || limited.Status != domain.PhoneReservationStormLimited {
		t.Fatalf("the block's project over its own limit with the other project's rows: %+v %v", limited, err)
	}
	var notes []string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT notes FROM phone_deliveries WHERE id = $1`, limited.ID).Scan(&notes); err != nil ||
		len(notes) != 1 || notes[0] != domain.PhoneNoteStormPerNumber {
		t.Fatalf("notes = %v %v", notes, err)
	}
	if got := w.scope(t, limited.ID); got != domain.PhoneProviderScopeProject {
		t.Fatalf("the storm-limited row's provider_scope = %q", got)
	}
	// The other project still has the instance's 20.
	ok, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.plain, w.chPlain, w.used(t, w.plain)))
	if err != nil || ok.Status != domain.PhoneReservationProceed {
		t.Fatalf("the instance's limit for the other project: %+v %v", ok, err)
	}
}

// §6.5 (revision 15): a storm limit the block leaves empty is the instance's, read at delivery — not a
// default of the block's own. A project whose block leaves both empty is bounded by the instance's
// per-number limit set low; the instance's limit raised, the next delivery passes, the block untouched.
func TestStormLimitEmptyInTheBlockIsTheInstancesAtDelivery(t *testing.T) {
	w := newProjectDeliveryWorld(t) // withBlk's block: both storm limits empty
	setInstanceStorm := func(perNumber int) {
		t.Helper()
		if _, err := w.st.pool.Exec(w.ctx, `UPDATE instance_settings
			   SET telephony = jsonb_set(telephony, '{storm}', jsonb_build_object(
			       'per_incident_per_hour', 100, 'per_number_per_hour', $1::int))
			 WHERE id = true`, perNumber); err != nil {
			t.Fatal(err)
		}
	}
	readBlock := func() (time.Time, domain.TelephonyStorm) {
		t.Helper()
		var at time.Time
		var storm domain.TelephonyStorm
		if err := w.st.pool.QueryRow(w.ctx, `SELECT updated_at, (telephony->'storm'->>'per_incident_per_hour')::int,
			       (telephony->'storm'->>'per_number_per_hour')::int
			  FROM project_telephony WHERE project_id = $1`, w.withBlk).Scan(&at, &storm.PerIncidentPerHour, &storm.PerNumberPerHour); err != nil {
			t.Fatal(err)
		}
		return at, storm
	}
	blockAt, blockStorm := readBlock()
	if blockStorm != (domain.TelephonyStorm{}) {
		t.Fatalf("the block's stored storm = %+v, want both empty (0)", blockStorm)
	}
	reserve := func(label string, want domain.PhoneReservationStatus) domain.PhoneReservation {
		t.Helper()
		r, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
		if err != nil || r.Status != want {
			t.Fatalf("%s: %+v %v, want %s", label, r, err, want)
		}
		return r
	}

	setInstanceStorm(2)
	reserve("first under the instance's 2", domain.PhoneReservationProceed)
	reserve("second under the instance's 2", domain.PhoneReservationProceed)
	limited := reserve("third under the instance's 2", domain.PhoneReservationStormLimited)
	var notes []string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT notes FROM phone_deliveries WHERE id = $1`, limited.ID).Scan(&notes); err != nil ||
		len(notes) != 1 || notes[0] != domain.PhoneNoteStormPerNumber {
		t.Fatalf("notes = %v %v", notes, err)
	}

	// The instance's limit raised: the next delivery passes, without the block being saved again.
	setInstanceStorm(3)
	reserve("third under the instance's 3", domain.PhoneReservationProceed)
	reserve("fourth under the instance's 3", domain.PhoneReservationStormLimited)
	if at, storm := readBlock(); !at.Equal(blockAt) || storm != blockStorm {
		t.Fatalf("the block changed: %s %+v, was %s %+v", at, storm, blockAt, blockStorm)
	}

	// A limit the block sets is its own, whatever the instance's.
	w.saveBlock(t, ppBlock(true, 5))
	reserve("fourth under the block's 5", domain.PhoneReservationProceed)
	reserve("fifth under the block's 5", domain.PhoneReservationProceed)
	reserve("sixth under the block's 5", domain.PhoneReservationStormLimited)
}

// holdReservationAt makes the reservation of eventID stop at step until release is called. release is
// idempotent and also runs at cleanup, so a test that fails while a reservation is held never leaves
// it — and the suite — waiting. Tests that set it must not run in parallel (phoneReserveStep).
func holdReservationAt(t *testing.T, eventID, step string) (held <-chan struct{}, release func()) {
	t.Helper()
	h, r := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(r) }) }
	phoneReserveStep = func(id, s string) {
		if id == eventID && s == step {
			holdOnce.Do(func() { close(h); <-r })
		}
	}
	t.Cleanup(func() {
		release()
		phoneReserveStep = nil
	})
	return h, release
}

// waitHeld waits for a held reservation to reach its step, failing (and so releasing it) after 15 s.
func waitHeld(t *testing.T, held <-chan struct{}) {
	t.Helper()
	select {
	case <-held:
	case <-time.After(15 * time.Second):
		t.Fatal("the reservation never reached its held step")
	}
}

// T2 review: the reservation reads the block FOR SHARE before any delivery row, so a removal of the
// block that runs while a reservation holds it waits for it — and then closes the code that reservation
// issued through the block, in the same transaction that takes the block's route key.
func TestBlockRemovalWaitsForAReservationAndClosesItsCode(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	in := w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk))

	held, release := holdReservationAt(t, in.OutboxEventID, "incident_locked")

	resCh := make(chan domain.PhoneReservation, 1)
	errCh := make(chan error, 2)
	go func() {
		r, err := w.st.ReservePhoneDelivery(w.ctx, in)
		errCh <- err
		resCh <- r
	}()
	waitHeld(t, held)
	removed := make(chan error, 1)
	go func() {
		removed <- w.st.DeleteProjectTelephony(w.ctx, w.withBlk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
	}()
	select {
	case err := <-removed:
		t.Fatalf("the removal did not wait for the reservation holding the block: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-errCh; err != nil {
		t.Fatalf("reserve: %v", err)
	}
	r := <-resCh
	if r.Status != domain.PhoneReservationProceed || r.AckCode == "" {
		t.Fatalf("reservation: %+v", r)
	}
	if err := <-removed; err != nil {
		t.Fatalf("remove: %v", err)
	}
	if n := w.count(t, `SELECT count(*) FROM phone_deliveries WHERE id = $1 AND ack_open`, r.ID); n != 0 {
		t.Fatal("the code issued through the removed block is still open")
	}
	if n := w.count(t, `SELECT count(*) FROM telephony_routes WHERE scope = 'project' AND project_id = $1`, w.withBlk); n != 0 {
		t.Fatal("the removed block's route key is still there")
	}
}

// §5.4 with §6.5: the voice retry's claim reads the parent's project's configuration under its locks —
// its storm limits, its account and its route — refuses a provider built from another (nothing
// claimed), and records the child's account.
func TestVoiceRetryClaimThroughTheProjectsBlock(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	_, projKey := w.keys(t)
	var incID string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'manual') RETURNING id::text`, w.withBlk).Scan(&incID); err != nil {
		t.Fatal(err)
	}
	in := domain.PhoneReserveInput{ProjectID: w.withBlk, ChannelID: w.voiceBlk, OutboxEventID: w.uuid(t),
		Kind: domain.ChannelVoice, AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: 1, IncidentID: incID,
		UserID: w.user, Number: ppNumber, Provider: w.used(t, w.withBlk)}
	r, err := w.st.ReservePhoneDelivery(w.ctx, in)
	if err != nil || r.Status != domain.PhoneReservationProceed {
		t.Fatalf("reserve: %+v %v", r, err)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	targets, err := w.st.PhoneTargets(w.ctx, []string{w.voiceBlk})
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets: %+v %v", targets, err)
	}

	stale := domain.PhoneProviderUsed{Scope: domain.PhoneProviderScopeInstance}
	if _, err := w.st.ClaimPhoneRetry(w.ctx, r.ID, targets[0], stale); !errors.Is(err, domain.ErrPhoneProviderChanged) {
		t.Fatalf("a claim with the instance's provider for a block's project: %v", err)
	}
	if n := w.count(t, `SELECT count(*) FROM phone_deliveries WHERE retry_of = $1`, r.ID); n != 0 {
		t.Fatal("the refused claim wrote a child")
	}
	claim, err := w.st.ClaimPhoneRetry(w.ctx, r.ID, targets[0], w.used(t, w.withBlk))
	if err != nil || claim.Status != domain.PhoneRetryProceed {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	if got := w.scope(t, claim.ChildID); got != domain.PhoneProviderScopeProject {
		t.Fatalf("the child's provider_scope = %q", got)
	}
	if claim.Inbound.RouteKey != projKey || !strings.Contains(claim.Inbound.GatherURL(claim.ChildID), projKey) {
		t.Fatalf("the retry's inbound = %+v; want the project's key", claim.Inbound)
	}
}

// PLAN L1, FR-041c R21: a status callback is recorded only on the route of the account that sent the
// row — the instance's route for an instance row of any project, a project's route for its own
// project's rows sent through its block; on any other route nothing is written.
func TestCallbackRecordedOnlyOnTheRouteOfTheRowsAccount(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	instKey, projKey := w.keys(t)
	instRoute := domain.TelephonyRoute{Key: instKey, Scope: domain.TelephonyRouteScopeInstance}
	projRoute := domain.TelephonyRoute{Key: projKey, Scope: domain.TelephonyRouteScopeProject, ProjectID: w.withBlk}
	otherRoute := domain.TelephonyRoute{Key: "x", Scope: domain.TelephonyRouteScopeProject, ProjectID: w.plain}

	blk, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.plain, w.chPlain, w.used(t, w.plain)))
	if err != nil {
		t.Fatal(err)
	}
	status := func(id string) string {
		var s *string
		if err := w.st.pool.QueryRow(w.ctx, `SELECT callback_status FROM phone_deliveries WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s == nil {
			return ""
		}
		return *s
	}
	for _, c := range []struct {
		name  string
		id    string
		route domain.TelephonyRoute
		found bool
	}{
		{"block row on the instance's route", blk.ID, instRoute, false},
		{"block row on another project's route", blk.ID, otherRoute, false},
		{"instance row on the block's route", plain.ID, projRoute, false},
		{"block row on its project's route", blk.ID, projRoute, true},
		{"instance row on the instance's route", plain.ID, instRoute, true},
	} {
		before := status(c.id)
		res, err := w.st.RecordPhoneCallback(w.ctx, c.id, c.route, domain.PhoneCallback{Status: "delivered"})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if res.Found != c.found {
			t.Fatalf("%s: found %v, want %v", c.name, res.Found, c.found)
		}
		if got := status(c.id); (got == "delivered") != c.found && before == "" {
			t.Fatalf("%s: callback_status %q", c.name, got)
		}
	}
}

// §6.5, PLAN L1: the codes and the action target carry the row's account, which the inbound handlers
// match against the route (domain.TelephonyRoute.Covers) — and a code the instance's account issued to
// a project that gained a block afterwards stays the instance's.
func TestOpenCodesAndActionTargetCarryTheRowsAccount(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	if err := w.st.DeleteProjectTelephony(w.ctx, w.withBlk, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor); err != nil {
		t.Fatal(err)
	}
	before, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil || before.AckCode == "" {
		t.Fatalf("an instance code of the project: %+v %v", before, err)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, before.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		t.Fatal(err)
	}
	w.saveBlock(t, ppBlock(true, 0)) // the project gains its block: the instance's code stays open
	after, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil || after.AckCode == "" {
		t.Fatalf("a block's code: %+v %v", after, err)
	}
	if err := w.st.FinishPhoneDelivery(w.ctx, after.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
		t.Fatal(err)
	}
	sender, ok, err := w.st.VerifiedPhoneSender(w.ctx, ppNumber)
	if err != nil || !ok {
		t.Fatalf("sender: %v %v", ok, err)
	}
	codes, err := w.st.OpenPhoneAckCodes(w.ctx, sender)
	if err != nil {
		t.Fatal(err)
	}
	scopes := map[string]string{}
	for _, c := range codes {
		scopes[c.DeliveryID] = c.ProviderScope
	}
	if scopes[before.ID] != domain.PhoneProviderScopeInstance || scopes[after.ID] != domain.PhoneProviderScopeProject {
		t.Fatalf("open codes' accounts = %v", scopes)
	}
	target, err := w.st.PhoneActionTarget(w.ctx, after.ID)
	if err != nil || target.ProviderScope != domain.PhoneProviderScopeProject || target.ProjectID != w.withBlk {
		t.Fatalf("action target: %+v %v", target, err)
	}
}

// D33's leader sweep labels a closed row with the provider of the account it went through (§9 metric
// cerbix_phone_deliveries_total{provider}): the block's for a project row, the instance's otherwise.
func TestStaleSweepLabelsARowByItsAccount(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	g := domain.ProjectTelephony{Enabled: true, Provider: domain.TelephonyProviderGenericHTTP,
		GenericHTTP: domain.TelephonyGenericHTTP{Method: "POST", URL: "https://sms.example/send",
			ContentType: "application/json", BodyTemplate: `{"to":"{{to}}","text":"{{text}}"}`}}
	g.Normalize()
	w.saveBlock(t, g)
	blk, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.withBlk, w.chBlk, w.used(t, w.withBlk)))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := w.st.ReservePhoneDelivery(w.ctx, w.step(t, w.plain, w.chPlain, w.used(t, w.plain)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET updated_at = now() - interval '5 minutes'
		 WHERE id = ANY($1::uuid[])`, []string{blk.ID, plain.ID}); err != nil {
		t.Fatal(err)
	}
	closed, err := w.st.CloseStalePhoneDeliveries(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]int{}
	for _, c := range closed {
		labels[c.Provider]++
	}
	if len(closed) != 2 || labels[domain.TelephonyProviderGenericHTTP] != 1 || labels[domain.TelephonyProviderTwilio] != 1 {
		t.Fatalf("closed rows' labels = %v (%d rows); want one generic_http (the block's), one twilio (the instance's)", labels, len(closed))
	}
}

// PLAN L14 in the store: a quota limit the write does not name keeps what the save's own transaction
// locked — the instance's four and a block's own pair; a named nil clears it.
func TestSavesKeepAQuotaLimitTheyDoNotName(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	n := func(v int) *int { return &v }

	inst, err := w.st.GetTelephonySettings(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	inst.QuotaSMSSegments, inst.QuotaCallMinutes = n(100), n(10)
	inst.ProjectQuotaSMSSegments, inst.ProjectQuotaCallMinutes = n(50), n(5)
	if err := w.st.SaveTelephonySettings(w.ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	inst.QuotaSMSSegments, inst.QuotaCallMinutes, inst.ProjectQuotaSMSSegments, inst.ProjectQuotaCallMinutes = nil, nil, nil, n(6)
	keep := domain.TelephonySaveOptions{ConfirmUnroutable: true,
		KeepQuota: domain.TelephonyQuotaKeep{SMSSegments: true, ProjectSMSSegments: true}}
	if err := w.st.SaveTelephonySettings(w.ctx, inst, keep, fixtureActor); err != nil {
		t.Fatal(err)
	}
	got, err := w.st.GetTelephonySettings(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.QuotaSMSSegments == nil || *got.QuotaSMSSegments != 100 || got.QuotaCallMinutes != nil ||
		got.ProjectQuotaSMSSegments == nil || *got.ProjectQuotaSMSSegments != 50 ||
		got.ProjectQuotaCallMinutes == nil || *got.ProjectQuotaCallMinutes != 6 {
		t.Fatalf("instance quotas after a write naming two of four = %v %v %v %v; want 100 kept, call cleared, 50 kept, 6 set",
			got.QuotaSMSSegments, got.QuotaCallMinutes, got.ProjectQuotaSMSSegments, got.ProjectQuotaCallMinutes)
	}

	pt := ppBlock(true, 0)
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = n(30), n(3)
	w.saveBlock(t, pt)
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = nil, nil
	if err := w.st.SaveProjectTelephony(w.ctx, w.withBlk, pt, domain.TelephonySaveOptions{ConfirmUnroutable: true,
		KeepQuota: domain.TelephonyQuotaKeep{CallMinutes: true}}, w.actor); err != nil {
		t.Fatal(err)
	}
	b, ok, err := w.st.GetProjectTelephony(w.ctx, w.withBlk)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if b.QuotaSMSSegments != nil || b.QuotaCallMinutes == nil || *b.QuotaCallMinutes != 3 {
		t.Fatalf("block quotas = %v %v; want sms cleared, minutes 3 kept", b.QuotaSMSSegments, b.QuotaCallMinutes)
	}
}

// T4 review: every reservation takes its project FOR KEY SHARE before it reads the project's block FOR
// SHARE (phone_effective.go), also on a path that locks no incident (a call, no code). A deletion of
// the project — or of its organization — locks the project FOR UPDATE and then cascades into the
// block; were the block read first and the project asked for only by the insert's foreign-key check,
// the two would wait for each other (40P01). With the key share first the deletion waits for the
// reservation, which commits first.
func TestReservationHoldsTheProjectBeforeItsBlockAgainstDeletes(t *testing.T) {
	for _, c := range []struct {
		name string
		del  func(w projectDeliveryWorld) error
	}{
		{"DeleteProject", func(w projectDeliveryWorld) error {
			return w.st.deleteProjectOnce(w.ctx, w.org, w.withBlk, fixtureActor)
		}},
		{"DeleteOrganization", func(w projectDeliveryWorld) error { return w.st.deleteOrganizationOnce(w.ctx, w.org, fixtureActor) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newProjectDeliveryWorld(t)
			in := domain.PhoneReserveInput{ProjectID: w.withBlk, ChannelID: w.voiceBlk, OutboxEventID: w.uuid(t),
				Kind: domain.ChannelVoice, AlertKind: domain.PhoneAlertEscalationStep, EscalationStep: 1, UserID: w.user,
				Number: ppNumber, Provider: w.used(t, w.withBlk)}
			held, release := holdReservationAt(t, in.OutboxEventID, "config_read")

			reserved := make(chan error, 1)
			go func() {
				_, err := w.st.ReservePhoneDelivery(w.ctx, in)
				reserved <- err
			}()
			waitHeld(t, held)
			deleted := make(chan error, 1)
			go func() { deleted <- c.del(w) }()
			select {
			case err := <-deleted:
				t.Fatalf("the deletion did not wait for the reservation holding the project: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			release()
			var resErr, delErr error
			for _, ch := range []chan error{reserved, deleted} {
				select {
				case err := <-ch:
					if ch == reserved {
						resErr = err
					} else {
						delErr = err
					}
				case <-time.After(30 * time.Second):
					t.Fatal("the reservation or the deletion never ended")
				}
			}
			if resErr != nil && !errors.Is(resErr, domain.ErrPhoneChannelGone) {
				t.Fatalf("reservation: %v; want it committed first (or the channel gone)", resErr)
			}
			if delErr != nil {
				t.Fatalf("%s: %v", c.name, delErr)
			}
			if n := w.count(t, `SELECT count(*) FROM projects WHERE id = $1`, w.withBlk); n != 0 {
				t.Fatal("the project survived its deletion")
			}
		})
	}
}
