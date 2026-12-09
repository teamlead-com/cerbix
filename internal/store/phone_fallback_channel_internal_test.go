package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.3 "On the channel" — a phone channel's fallback in the store: who writes it (the phone
// writers, under the lock order of the T1 review), what it may name (an enabled non-phone channel of
// the same project), the 409 that keeps a fallback from being deleted, the tenancy of the reference,
// the words of D27's barrier under a project's own block (§6.5), and the real 409s of the settings
// saves now that the route predicate reads the block (D31 rule 1).

func (w phoneChannelWorld) slack(t *testing.T, project, name string, enabled bool) domain.NotificationChannel {
	t.Helper()
	ch, err := w.st.CreateNotificationChannel(w.ctx, domain.NotificationChannel{ProjectID: project, Type: domain.ChannelSlack,
		Name: name, Config: map[string]string{"url": "https://hooks.example/" + name}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		if err := w.st.SetNotificationChannelEnabled(w.ctx, ch.ID, false); err != nil {
			t.Fatal(err)
		}
		ch.Enabled = false
	}
	return ch
}

func (w phoneChannelWorld) createWithFallback(typ domain.ChannelType, recipient, fallback string) (domain.NotificationChannel, error) {
	return w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.project, Type: typ, Name: "pager " + recipient,
		Recipient: domain.PhoneRecipientUser, RecipientUserID: recipient, Enabled: true,
		FallbackChannelID: domain.NullableID{Present: fallback != "", ID: fallback}}, "", w.actor)
}

func (w phoneChannelWorld) storedFallback(t *testing.T, id string) string {
	t.Helper()
	var fb *string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT fallback_channel_id::text FROM notification_channels WHERE id = $1`, id).Scan(&fb); err != nil {
		t.Fatal(err)
	}
	return deref(fb)
}

func (w phoneChannelWorld) channelCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM notification_channels`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantFallbackDTO(t *testing.T, label string, ch domain.NotificationChannel, id string, live bool) {
	t.Helper()
	if want := (domain.NullableID{Present: true, ID: id}); ch.FallbackChannelID != want {
		t.Fatalf("%s: fallback_channel_id = %+v, want %+v", label, ch.FallbackChannelID, want)
	}
	if ch.FallbackLive == nil || *ch.FallbackLive != live {
		t.Fatalf("%s: fallback_live = %v, want %v", label, ch.FallbackLive, live)
	}
}

// §6.3: create and patch take fallback_channel_id — any enabled non-phone channel of the project; an
// explicit clear removes it, an absent field keeps it; everything else is refused with its reason and
// writes nothing. The audit stays notification_channel.update with the channel's target (no number,
// no fallback). Setting a fallback is not enabling: it needs no telephony.
func TestPhoneFallbackWrite(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	team := w.slack(t, w.project, "team", true)
	ops := w.slack(t, w.project, "ops", true)
	off := w.slack(t, w.project, "off", false)
	otherProj, err := w.st.CreateProject(w.ctx, w.org, "other", "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign := w.slack(t, otherProj.ID, "foreign", true)
	other := w.userChannel(t, domain.ChannelVoice, alice)

	ch, err := w.createWithFallback(domain.ChannelSMS, alice, team.ID)
	if err != nil {
		t.Fatalf("create with a fallback: %v", err)
	}
	wantFallbackDTO(t, "created", ch, team.ID, true)
	if got := w.storedFallback(t, ch.ID); got != team.ID {
		t.Fatalf("stored fallback = %q", got)
	}

	refusals := []struct {
		name     string
		fallback string
		want     error
	}{
		{"disabled", off.ID, domain.ErrPhoneFallbackDisabled},
		{"a phone channel", other.ID, domain.ErrPhoneFallbackIsPhone},
		{"another project's", foreign.ID, domain.ErrPhoneFallbackNotFound},
		{"unknown", "1b4e28ba-2fa1-11d2-883f-0016d3cca427", domain.ErrPhoneFallbackNotFound},
		{"malformed", "not-a-uuid", domain.ErrPhoneFallbackNotFound},
	}
	for _, r := range refusals {
		before := w.channelCount(t)
		if _, err := w.createWithFallback(domain.ChannelSMS, alice, r.fallback); !errors.Is(err, r.want) {
			t.Fatalf("create with %s fallback: %v, want %v", r.name, err, r.want)
		}
		if w.channelCount(t) != before {
			t.Fatalf("create with %s fallback wrote a channel", r.name)
		}
		if _, err := w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr(r.fallback)}); !errors.Is(err, r.want) {
			t.Fatalf("patch to %s fallback: %v, want %v", r.name, err, r.want)
		}
		if got := w.storedFallback(t, ch.ID); got != team.ID {
			t.Fatalf("a refused patch (%s) changed the fallback to %q", r.name, got)
		}
	}
	if _, err := w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr(ch.ID)}); !errors.Is(err, domain.ErrPhoneFallbackIsPhone) {
		t.Fatalf("patch to itself: %v, want ErrPhoneFallbackIsPhone", err)
	}

	audits := len(w.audits(t, auditPhoneChannelUpdate))
	w.telephony(t, false, domain.TelephonyProviderTwilio) // a fallback needs no telephony
	got, err := w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr(ops.ID)})
	if err != nil {
		t.Fatalf("patch to another fallback: %v", err)
	}
	wantFallbackDTO(t, "patched", got, ops.ID, true)
	if a := w.audits(t, auditPhoneChannelUpdate); len(a) != audits+1 || a[len(a)-1] != "channel "+ch.ID+" · sms" {
		t.Fatalf("audit = %v, want one more notification_channel.update with the channel's target", a)
	}
	// Telephony is off and the fallback is live: a route through its fallback.
	if d := got.Deliverable; d == nil || !d.Route || d.Via != domain.DeliverableViaFallback || d.Reason != domain.DeliverableTelephonyDisabled {
		t.Fatalf("deliverable = %+v, want a route via its fallback with telephony_disabled", d)
	}
	// Absent keeps.
	got, err = w.patch(ch.ID, PhoneChannelPatch{Name: ptr("renamed")})
	if err != nil {
		t.Fatal(err)
	}
	wantFallbackDTO(t, "renamed", got, ops.ID, true)
	// "" clears.
	got, err = w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr("")})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	wantFallbackDTO(t, "cleared", got, "", false)
	if d := got.Deliverable; d == nil || d.Route || d.Via != "" || d.Reason != domain.DeliverableTelephonyDisabled {
		t.Fatalf("deliverable after clearing = %+v, want no route with telephony_disabled", d)
	}
	// Clearing what is not set changes nothing and is not refused.
	if _, err := w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr("")}); err != nil {
		t.Fatalf("clear again: %v", err)
	}

	// A disabled named fallback reads not live; a channel of the four other types carries neither field.
	if _, err := w.patch(ch.ID, PhoneChannelPatch{FallbackChannelID: ptr(team.ID)}); err != nil {
		t.Fatal(err)
	}
	if err := w.st.SetNotificationChannelEnabled(w.ctx, team.ID, false); err != nil {
		t.Fatalf("disabling a fallback is not refused (PLAN L8): %v", err)
	}
	wantFallbackDTO(t, "fallback disabled", w.get(t, ch.ID), team.ID, false)
	if s := w.get(t, ops.ID); s.FallbackChannelID.Present || s.FallbackLive != nil {
		t.Fatalf("a Slack channel carries fallback fields: %+v", s)
	}
}

// §6.3: a channel that is a fallback is not deleted — 409 fallback_in_use with the phone channels it
// backs, by name, and nothing changes. Once nobody names it, it goes. Deleting the project is not
// refused: every channel goes with it.
func TestDeleteFallbackChannelIsRefused(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	team := w.slack(t, w.project, "team", true)
	lone := w.slack(t, w.project, "lone", true)
	b, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.project, Type: domain.ChannelSMS, Name: "b pager",
		Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true,
		FallbackChannelID: domain.NullableID{Present: true, ID: team.ID}}, "", w.actor)
	if err != nil {
		t.Fatal(err)
	}
	a, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.project, Type: domain.ChannelVoice, Name: "a pager",
		Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true,
		FallbackChannelID: domain.NullableID{Present: true, ID: team.ID}}, "", w.actor)
	if err != nil {
		t.Fatal(err)
	}

	err = w.st.DeleteNotificationChannel(w.ctx, team.ID)
	var inUse *domain.FallbackInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("delete a fallback: %v, want FallbackInUseError", err)
	}
	want := []domain.ChannelRef{{ID: a.ID, Name: "a pager"}, {ID: b.ID, Name: "b pager"}}
	if !reflect.DeepEqual(inUse.PhoneChannels, want) {
		t.Fatalf("phone_channels = %+v, want %+v", inUse.PhoneChannels, want)
	}
	if got := w.get(t, team.ID); !got.Enabled {
		t.Fatal("the refused delete changed the channel")
	}
	if w.storedFallback(t, a.ID) != team.ID || w.storedFallback(t, b.ID) != team.ID {
		t.Fatal("the refused delete took a fallback")
	}
	// A channel nobody names goes as before.
	if err := w.st.DeleteNotificationChannel(w.ctx, lone.ID); err != nil {
		t.Fatalf("delete an unnamed channel: %v", err)
	}
	// Once nobody names it, it goes.
	for _, id := range []string{a.ID, b.ID} {
		if _, err := w.patch(id, PhoneChannelPatch{FallbackChannelID: ptr("")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.st.DeleteNotificationChannel(w.ctx, team.ID); err != nil {
		t.Fatalf("delete after clearing: %v", err)
	}

	// The project's deletion is not refused.
	ops := w.slack(t, w.project, "ops", true)
	if _, err := w.patch(a.ID, PhoneChannelPatch{FallbackChannelID: ptr(ops.ID)}); err != nil {
		t.Fatal(err)
	}
	if err := w.st.DeleteProject(w.ctx, w.org, w.project, fixtureActor); err != nil {
		t.Fatalf("delete the project: %v", err)
	}
	var left int
	if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM notification_channels WHERE project_id = $1`, w.project).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d channels outlived their project", left)
	}
}

// PLAN T1 review: a PATCH that sets a fallback races the fallback's DELETE. The PATCH locks the
// target FOR KEY SHARE, the DELETE locks it FOR UPDATE and only then reads who names it: either the
// PATCH commits first and the DELETE answers 409 naming it, or the DELETE commits first and the PATCH
// is refused as naming no channel — never a 500, a deadlock, or a phone channel whose fallback
// vanished without the 409.
func TestPhoneFallbackPatchRacesTheTargetsDelete(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	phone := w.userChannel(t, domain.ChannelSMS, alice)
	sawPatch, sawDelete := false, false
	for i := 0; i < 40; i++ {
		target := w.slack(t, w.project, fmt.Sprintf("team-%d", i), true)
		if _, err := w.patch(phone.ID, PhoneChannelPatch{FallbackChannelID: ptr("")}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var perr, derr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, perr = w.patch(phone.ID, PhoneChannelPatch{FallbackChannelID: ptr(target.ID)})
		}()
		go func() { defer wg.Done(); <-start; derr = w.st.DeleteNotificationChannel(w.ctx, target.ID) }()
		close(start)
		wg.Wait()
		var inUse *domain.FallbackInUseError
		switch {
		case perr == nil && errors.As(derr, &inUse):
			sawPatch = true
			if len(inUse.PhoneChannels) != 1 || inUse.PhoneChannels[0].ID != phone.ID {
				t.Fatalf("round %d: 409 lists %+v", i, inUse.PhoneChannels)
			}
			if w.storedFallback(t, phone.ID) != target.ID {
				t.Fatalf("round %d: the patch won but the fallback is %q", i, w.storedFallback(t, phone.ID))
			}
		case derr == nil && errors.Is(perr, domain.ErrPhoneFallbackNotFound):
			sawDelete = true
			if got := w.storedFallback(t, phone.ID); got != "" {
				t.Fatalf("round %d: the delete won but the fallback is %q", i, got)
			}
		default:
			raceOutcome(t, i, "patch", perr, domain.ErrPhoneFallbackNotFound)
			raceOutcome(t, i, "delete", derr)
			t.Fatalf("round %d: patch %v, delete %v — neither order", i, perr, derr)
		}
	}
	t.Logf("patch first: %v, delete first: %v", sawPatch, sawDelete)
}

// PLAN T1 review (reproduced deadlock): a PATCH that sets a fallback against DeleteProject. The PATCH
// takes the project FOR KEY SHARE before the phone channel's row, so the deletion — which holds the
// project and then deletes the target and SETs NULL on the phone row — never meets a PATCH that holds
// the phone row and waits for the target. The same for a phone channel's DELETE (whose delivery rows
// are locked in id order) and a fallback's DELETE.
func TestPhoneFallbackWritesDoNotDeadlockWithDeleteProject(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	for i := 0; i < 45; i++ {
		proj, err := w.st.CreateProject(w.ctx, w.org, fmt.Sprintf("race-%d", i), fmt.Sprintf("Race %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.st.CreateProjectMembership(w.ctx, proj.ID, alice, domain.RoleEditor, fixtureActor); err != nil {
			t.Fatal(err)
		}
		pw := w
		pw.project = proj.ID
		target := pw.slack(t, proj.ID, "team", true)
		phone := pw.userChannel(t, domain.ChannelSMS, alice)
		var writer func() error
		var label string
		switch i % 3 {
		case 0:
			label = "patch fallback"
			writer = func() error {
				_, err := pw.patch(phone.ID, PhoneChannelPatch{FallbackChannelID: ptr(target.ID)})
				return err
			}
		case 1:
			label = "delete phone channel"
			for j := 0; j < 6; j++ {
				exec(t, w.st, w.ctx, `INSERT INTO phone_deliveries (project_id, channel_id, number_hash, number_masked, kind,
				        alert_kind, reason) VALUES ($1, $2, 'h', '+1•••••0147', 'sms', 'monitor_down', 'sent')`, proj.ID, phone.ID)
			}
			writer = func() error { return w.st.DeletePhoneChannel(w.ctx, phone.ID, w.actor, nil) }
		default:
			// Delivery rows whose fallback the target took: its DELETE sets them NULL while the project's
			// cascade deletes them.
			label = "delete fallback"
			for j := 0; j < 6; j++ {
				exec(t, w.st, w.ctx, `INSERT INTO phone_deliveries (project_id, channel_id, number_hash, number_masked, kind,
				        alert_kind, reason, fallback_status, fallback_channel_id)
				    VALUES ($1, $2, 'h', '+1•••••0147', 'sms', 'monitor_down', 'telephony_disabled', 'delivered', $3)`,
					proj.ID, phone.ID, target.ID)
			}
			writer = func() error { return w.st.DeleteNotificationChannel(w.ctx, target.ID) }
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var werr, derr error
		wg.Add(2)
		go func() { defer wg.Done(); <-start; werr = writer() }()
		go func() { defer wg.Done(); <-start; derr = w.st.deleteProjectOnce(w.ctx, w.org, proj.ID, fixtureActor) }()
		close(start)
		wg.Wait()
		raceOutcome(t, i, label, werr, ErrNotFound, domain.ErrPhoneFallbackNotFound)
		raceOutcome(t, i, "delete project", derr)
	}
}

// T2 review: a phone channel's DELETE locks its delivery rows in id order before the DELETE cascades
// into them, as every multi-row writer of phone_deliveries does — here against the removal of the
// project's block, which closes the codes issued through it row by row in id order.
func TestDeletePhoneChannelDoesNotDeadlockWithTheBlocksCodeClosing(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, twilioTS(true, tsAuthToken))
	for i := 0; i < 30; i++ {
		if err := w.save(w.project, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
			t.Fatal(err)
		}
		var ch string
		if err := w.st.pool.QueryRow(w.ctx, `
			INSERT INTO notification_channels (project_id, type, name, recipient, number_enc, number_hash, number_masked)
			VALUES ($1, 'sms', 'pager', 'number', 'enc', $2, '+1•••••0147') RETURNING id::text`, w.project, fmt.Sprintf("hash-%d", i)).Scan(&ch); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 12; j++ {
			exec(t, w.st, w.ctx, `INSERT INTO phone_deliveries (project_id, channel_id, number_hash, number_masked, kind, alert_kind,
			        reason, ack_code, ack_open, provider_scope)
			    VALUES ($1, $2, $3, '+1•••••0147', 'sms', 'monitor_down', 'sent', $4, true, 'project')`,
				w.project, ch, fmt.Sprintf("h-%d-%d", i, j), fmt.Sprintf("%06d", i*100+j))
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var rerr, derr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			rerr = w.st.DeleteProjectTelephony(w.ctx, w.project, domain.TelephonySaveOptions{ConfirmUnroutable: true}, w.actor)
		}()
		go func() { defer wg.Done(); <-start; derr = w.st.DeletePhoneChannel(w.ctx, ch, w.actor, nil) }()
		close(start)
		wg.Wait()
		raceOutcome(t, i, "remove block", rerr)
		raceOutcome(t, i, "delete phone channel", derr)
	}
}

// The tenancy of the reference (cross-contract-conformance §5, `phone-channel-fallback`): the store
// refuses a fallback of another project as one that does not exist, and the schema's composite key
// refuses a direct write that names one.
func TestPhoneFallbackRejectsForeignProjectReferences(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	otherProj, err := w.st.CreateProject(w.ctx, w.org, "foreign", "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreign := w.slack(t, otherProj.ID, "foreign", true)
	own := w.slack(t, w.project, "own", true)
	phone := w.userChannel(t, domain.ChannelSMS, alice)

	if _, err := w.createWithFallback(domain.ChannelVoice, alice, foreign.ID); !errors.Is(err, domain.ErrPhoneFallbackNotFound) {
		t.Fatalf("create naming another project's channel: %v", err)
	}
	if _, err := w.patch(phone.ID, PhoneChannelPatch{FallbackChannelID: ptr(foreign.ID)}); !errors.Is(err, domain.ErrPhoneFallbackNotFound) {
		t.Fatalf("patch naming another project's channel: %v", err)
	}
	_, err = w.st.pool.Exec(w.ctx, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, phone.ID, foreign.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != "notification_channels_fallback_fkey" {
		t.Fatalf("direct write naming another project's channel: %v, want 23503 on notification_channels_fallback_fkey", err)
	}
	if _, err := w.patch(phone.ID, PhoneChannelPatch{FallbackChannelID: ptr(own.ID)}); err != nil {
		t.Fatalf("own project's channel: %v", err)
	}
	// The send path reads the reference only inside the project: a live fallback is one of its own.
	targets, err := w.st.PhoneTargets(w.ctx, []string{phone.ID})
	if err != nil || len(targets) != 1 || targets[0].FallbackChannelID != own.ID || !targets[0].FallbackLive {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
}

// §6.5 "Words": D27's refusal under a project's own block does not say whose switch or whose provider
// it is; while the instance's own switch is off, or with no block, the instance's words stand.
func TestPhoneBarrierWordsUnderAProjectsBlock(t *testing.T) {
	pw := newPhoneChannelWorld(t)
	w := projectTelephonyWorld{st: pw.st, ctx: pw.ctx, c: pw.c, org: pw.org, project: pw.project, actor: pw.actor}
	alice := pw.member(t, "alice@example.com", domain.RoleEditor)
	pw.verifiedPhone(t, alice, phoneA)
	create := func(typ domain.ChannelType) error {
		_, err := pw.st.CreatePhoneChannel(pw.ctx, domain.NotificationChannel{ProjectID: pw.project, Type: typ,
			Name: "c", Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true}, "", pw.actor)
		return err
	}
	expect := func(label string, err, is error, words string) {
		t.Helper()
		if !errors.Is(err, is) || err.Error() != words {
			t.Fatalf("%s: %v; want %q (errors.Is %v)", label, err, words, is)
		}
	}
	const (
		projectOff   = "phone alerts are off for this project"
		projectVoice = "the provider in use cannot place calls; a voice channel cannot be created or enabled"
	)
	// No block: the instance's words.
	pw.telephony(t, false, domain.TelephonyProviderTwilio)
	expect("no block, instance off", create(domain.ChannelSMS), domain.ErrPhoneTelephonyDisabled, domain.ErrPhoneTelephonyDisabled.Error())
	pw.telephony(t, true, domain.TelephonyProviderGenericHTTP)
	expect("no block, instance generic_http", create(domain.ChannelVoice), domain.ErrPhoneVoiceUnsupported, domain.ErrPhoneVoiceUnsupported.Error())

	// The block switched off, the instance on.
	pw.telephony(t, true, domain.TelephonyProviderTwilio)
	sms := pw.userChannel(t, domain.ChannelSMS, alice)
	if _, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if err := w.save(pw.project, twilioBlockPT(false, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	expect("block off: create", create(domain.ChannelSMS), domain.ErrPhoneTelephonyDisabled, projectOff)
	_, err := pw.patch(sms.ID, PhoneChannelPatch{Enabled: ptr(true)})
	expect("block off: enable", err, domain.ErrPhoneTelephonyDisabled, projectOff)

	// The block's provider cannot call, the instance's can.
	if err := w.save(pw.project, genericBlockPT(true, nil), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	expect("generic_http block: voice", create(domain.ChannelVoice), domain.ErrPhoneVoiceUnsupported, projectVoice)

	// The instance's switch is the master switch: off, its own words stand, block or not.
	pw.telephony(t, false, domain.TelephonyProviderTwilio)
	expect("instance off under a block", create(domain.ChannelSMS), domain.ErrPhoneTelephonyDisabled, domain.ErrPhoneTelephonyDisabled.Error())
}

// T2 review: the 409 of §4.1 against the real predicate, now that it reads the project's block —
// for a project's save and removal, and for the instance's save.
func TestTelephonySavesAnswerServicesWithoutRouteThroughTheBlock(t *testing.T) {
	type fixture struct {
		w      projectTelephonyWorld
		pw     phoneChannelWorld
		person string
	}
	setup := func(t *testing.T) fixture {
		w := newProjectTelephonyWorld(t)
		w.instance(t, twilioTS(true, tsAuthToken))
		pw := phoneChannelWorld{st: w.st, ctx: w.ctx, c: w.c, org: w.org, project: w.project, actor: w.actor}
		admin := phoneUser(t, w.st, w.ctx, "orgadmin@example.com")
		if _, err := w.st.CreateMembership(w.ctx, domain.Membership{UserID: admin, OrgID: w.org, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		pw.admin, pw.actor = admin, AuditActor{ActorUserID: admin, Label: "orgadmin@example.com"}
		pw.verifiedPhone(t, admin, phoneA)
		return fixture{w: w, pw: pw, person: admin}
	}
	// pagingWith gives project a paging service whose only route is a phone channel of typ, with a
	// fallback when given.
	pagingWith := func(t *testing.T, f fixture, project, slug string, typ domain.ChannelType, fallback string) domain.NotificationChannel {
		t.Helper()
		svc, err := f.w.st.CreateService(f.w.ctx, domain.Service{ProjectID: project, Slug: slug, Name: strings.ToUpper(slug)})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, f.w.st, f.w.ctx, `UPDATE services SET owns_paging = true WHERE id = $1`, svc.ID)
		pw := f.pw
		pw.project = project
		ch, err := pw.st.CreatePhoneChannel(pw.ctx, domain.NotificationChannel{ProjectID: project, Type: typ, Name: slug + " pager",
			Recipient: domain.PhoneRecipientUser, RecipientUserID: f.person, Enabled: true,
			FallbackChannelID: domain.NullableID{Present: fallback != "", ID: fallback}}, "", pw.actor)
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	expect409 := func(t *testing.T, label string, err error, want ...domain.ServiceWithoutRoute) {
		t.Helper()
		var sw *domain.ServicesWithoutRouteError
		if len(want) == 0 {
			if err != nil {
				t.Fatalf("%s: %v, want no 409", label, err)
			}
			return
		}
		if !errors.As(err, &sw) {
			t.Fatalf("%s: err = %v, want ServicesWithoutRouteError", label, err)
		}
		if sw.Total != len(want) || !reflect.DeepEqual(sw.Services, want) {
			t.Fatalf("%s: services = %v (total %d), want %v", label, sw.Services, sw.Total, want)
		}
	}
	svc := func(project, slug string) domain.ServiceWithoutRoute {
		return domain.ServiceWithoutRoute{Project: project, Service: strings.ToUpper(slug), Slug: slug}
	}
	none := domain.TelephonySaveOptions{}
	confirm := domain.TelephonySaveOptions{ConfirmUnroutable: true}

	t.Run("block switched off", func(t *testing.T) {
		f := setup(t)
		pagingWith(t, f, f.w.project, "pay-sms", domain.ChannelSMS, "")
		pagingWith(t, f, f.w.other, "bill-sms", domain.ChannelSMS, "")
		expect409(t, "block on", f.w.save(f.w.project, twilioBlockPT(true, tsAuthToken), none))
		expect409(t, "block off", f.w.save(f.w.project, twilioBlockPT(false, ""), none), svc("Payments", "pay-sms"))
		if pt, _ := f.w.get(t, f.w.project); !pt.Enabled {
			t.Fatal("the 409 switched the block off")
		}
		expect409(t, "nothing changes", f.w.save(f.w.project, twilioBlockPT(true, ""), none))
		expect409(t, "block off, confirmed", f.w.save(f.w.project, twilioBlockPT(false, ""), confirm))
		// Already unroutable: switching it off again loses nothing more.
		expect409(t, "block off again", f.w.save(f.w.project, twilioBlockPT(false, ""), none))
	})

	t.Run("a live fallback keeps the route", func(t *testing.T) {
		f := setup(t)
		team := f.pw.slack(t, f.w.project, "team", true)
		pagingWith(t, f, f.w.project, "pay-sms", domain.ChannelSMS, team.ID)
		expect409(t, "block on", f.w.save(f.w.project, twilioBlockPT(true, tsAuthToken), none))
		expect409(t, "block off with a live fallback", f.w.save(f.w.project, twilioBlockPT(false, ""), none))
		var route bool
		if err := f.w.st.pool.QueryRow(f.w.ctx, `SELECT `+routableProjectChannelsSQL+` FROM services s WHERE s.slug = 'pay-sms'`).Scan(&route); err != nil || !route {
			t.Fatalf("the service is not routable with a live fallback: %v %v", route, err)
		}
	})

	t.Run("block twilio to generic_http with a voice-only service", func(t *testing.T) {
		f := setup(t)
		pagingWith(t, f, f.w.project, "pay-voice", domain.ChannelVoice, "")
		pagingWith(t, f, f.w.other, "bill-voice", domain.ChannelVoice, "")
		expect409(t, "block on", f.w.save(f.w.project, twilioBlockPT(true, tsAuthToken), none))
		expect409(t, "to generic_http", f.w.save(f.w.project, genericBlockPT(true, nil), none), svc("Payments", "pay-voice"))
		mg := twilioBlockPT(true, "")
		mg.Twilio.From = testMessagingServiceSID
		expect409(t, "MG from on the block", f.w.save(f.w.project, mg, none), svc("Payments", "pay-voice"))
		expect409(t, "to generic_http, confirmed", f.w.save(f.w.project, genericBlockPT(true, nil), confirm))
	})

	t.Run("removing the block while the instance is generic_http or off", func(t *testing.T) {
		f := setup(t)
		pagingWith(t, f, f.w.project, "pay-voice", domain.ChannelVoice, "")
		expect409(t, "block on", f.w.save(f.w.project, twilioBlockPT(true, tsAuthToken), none))
		f.w.instance(t, genericTS(true, nil))
		remove := func(opts domain.TelephonySaveOptions) error {
			return f.w.st.DeleteProjectTelephony(f.w.ctx, f.w.project, opts, f.w.actor)
		}
		expect409(t, "remove under generic_http", remove(none), svc("Payments", "pay-voice"))
		if _, ok := f.w.row(t, f.w.project); !ok {
			t.Fatal("the 409 removed the block")
		}
		// The instance off is the master switch: the block's project is already unroutable, and
		// removing the block loses nothing more.
		f.w.instance(t, twilioTS(false, ""))
		expect409(t, "remove under an instance switched off", remove(none))
	})

	t.Run("the instance's save and the projects with their own block", func(t *testing.T) {
		f := setup(t)
		pagingWith(t, f, f.w.project, "pay-voice", domain.ChannelVoice, "")
		pagingWith(t, f, f.w.other, "bill-voice", domain.ChannelVoice, "")
		expect409(t, "block on", f.w.save(f.w.project, twilioBlockPT(true, tsAuthToken), none))
		save := func(ts domain.TelephonySettings) error {
			return f.w.st.SaveTelephonySettings(f.w.ctx, ts, none, fixtureActor)
		}
		// generic_http for the instance: Billing (on the instance's provider) loses its voice route;
		// Payments calls through its own Twilio block and is not listed.
		expect409(t, "instance to generic_http", save(genericTS(true, nil)), svc("Billing", "bill-voice"))
		// Off: the master switch — Payments too.
		expect409(t, "instance off", save(twilioTS(false, "")), svc("Billing", "bill-voice"), svc("Payments", "pay-voice"))
	})
}

// T3 review: a PATCH that carries the channel's CURRENT fallback unchanged — what a read-modify-write
// client sends — changes nothing about the fallback: a rename is not refused because the fallback was
// disabled since, and a pause stays possible without an eligible recipient, with or without that
// field; clearing the fallback is part of a pure pause too.
func TestPhoneFallbackPatchOfTheCurrentValueIsNoOp(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	team := w.slack(t, w.project, "team", true)
	ch, err := w.createWithFallback(domain.ChannelSMS, alice, team.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.SetNotificationChannelEnabled(w.ctx, team.ID, false); err != nil {
		t.Fatal(err)
	}
	got, err := w.patch(ch.ID, PhoneChannelPatch{Name: ptr("renamed"), FallbackChannelID: ptr(team.ID)})
	if err != nil {
		t.Fatalf("rename carrying the current (now disabled) fallback: %v", err)
	}
	wantFallbackDTO(t, "renamed", got, team.ID, false)

	// The recipient loses access: a pause carrying the current fallback, and a pause that clears it.
	exec(t, w.st, w.ctx, `DELETE FROM memberships WHERE user_id = $1`, alice)
	if _, err := w.patch(ch.ID, PhoneChannelPatch{Name: ptr("x")}); !errors.Is(err, domain.ErrPhoneRecipientNotEligible) {
		t.Fatalf("a rename of an ineligible recipient's channel: %v, want ErrPhoneRecipientNotEligible", err)
	}
	if _, err := w.patch(ch.ID, PhoneChannelPatch{Enabled: ptr(false), FallbackChannelID: ptr(team.ID)}); err != nil {
		t.Fatalf("a pause carrying the current fallback: %v", err)
	}
	got, err = w.patch(ch.ID, PhoneChannelPatch{Enabled: ptr(false), FallbackChannelID: ptr("")})
	if err != nil {
		t.Fatalf("a pause that clears the fallback: %v", err)
	}
	wantFallbackDTO(t, "paused and cleared", got, "", false)
}

// T3 review: a fallback that is itself a phone channel — the writers refuse it, the schema does not
// (its CHECK restricts only the referencing row), so it is written by hand — is not live: the channel
// is not a route through it, and the send path reads it as not live.
func TestPhoneFallbackThatIsAPhoneChannelIsNotLive(t *testing.T) {
	w := newPhoneRouteWorld(t)
	alice := w.member(t, "alice@example.com", domain.RoleEditor)
	w.verifiedPhone(t, alice, phoneA)
	other := w.userChannel(t, domain.ChannelVoice, alice)
	ch := w.userChannel(t, domain.ChannelSMS, alice)
	exec(t, w.st, w.ctx, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, ch.ID, other.ID)
	w.telephony(t, false, domain.TelephonyProviderTwilio)

	got := w.get(t, ch.ID)
	wantFallbackDTO(t, "phone fallback", got, other.ID, false)
	wantDeliverable(t, "phone fallback", got, domain.DeliverableTelephonyDisabled)
	if schedule, project := w.halves(t); schedule || project {
		t.Fatalf("halves = %v %v, want no route", schedule, project)
	}
	targets, err := w.st.PhoneTargets(w.ctx, []string{ch.ID})
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets %v %v", targets, err)
	}
	if tg := targets[0]; tg.FallbackLive || tg.ViaFallback || tg.RouteByConfiguration() || tg.FallbackChannelID != other.ID {
		t.Fatalf("target = live %v via %v route %v fallback %q", tg.FallbackLive, tg.ViaFallback, tg.RouteByConfiguration(), tg.FallbackChannelID)
	}
}

// T3 review (reproduced 40P01): every phone channel writer audits in its transaction, and the audit
// row's foreign key takes the organization FOR KEY SHARE. DeleteOrganization holds the organization FOR
// UPDATE while its cascade waits for the project and the channel the writer holds; a writer that met
// the organization only at its audit row closed the cycle. Each writer is held right before its audit
// row until the deletion waits on a lock, then let go: both must finish.
func TestPhoneChannelWritersDoNotDeadlockWithDeleteOrganization(t *testing.T) {
	w := newPhoneChannelWorld(t)
	alice := phoneUser(t, w.st, w.ctx, "alice@example.com")
	w.verifiedPhone(t, alice, phoneA)
	type writer struct {
		name string
		run  func(pw phoneChannelWorld, phone, target string) error
	}
	// The verify writer's channel and code are made before the writer is held (their create audits too).
	var numID, numCode string
	writers := []writer{
		{"create", func(pw phoneChannelWorld, _, target string) error {
			_, err := pw.createWithFallback(domain.ChannelSMS, alice, target)
			return err
		}},
		{"fallback patch", func(pw phoneChannelWorld, phone, target string) error {
			_, err := pw.patch(phone, PhoneChannelPatch{FallbackChannelID: ptr(target)})
			return err
		}},
		{"name patch", func(pw phoneChannelWorld, phone, _ string) error {
			_, err := pw.patch(phone, PhoneChannelPatch{Name: ptr("renamed")})
			return err
		}},
		{"delete", func(pw phoneChannelWorld, phone, _ string) error {
			return pw.st.DeletePhoneChannel(pw.ctx, phone, pw.actor, nil)
		}},
		{"verify", func(pw phoneChannelWorld, _, _ string) error {
			_, err := pw.st.VerifyChannelNumber(pw.ctx, numID, numCode, pw.actor)
			return err
		}},
	}
	for _, wr := range writers {
		for i := 0; i < 3; i++ {
			label := fmt.Sprintf("%s round %d", wr.name, i)
			org, err := w.st.CreateOrganization(w.ctx, fmt.Sprintf("o-%s-%d", strings.ReplaceAll(wr.name, " ", "-"), i), "Org")
			if err != nil {
				t.Fatal(err)
			}
			proj, err := w.st.CreateProject(w.ctx, org.ID, "p", "P")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.CreateMembership(w.ctx, domain.Membership{UserID: alice, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
				t.Fatal(err)
			}
			pw := w
			pw.org, pw.project = org.ID, proj.ID
			target := pw.slack(t, proj.ID, "team", true)
			phone := pw.userChannel(t, domain.ChannelSMS, alice)
			if wr.name == "verify" {
				numID = pw.numberChannel(t, domain.ChannelSMS, "+15550100777").ID
				if _, numCode, err = pw.st.SendChannelVerificationCode(pw.ctx, numID, pw.admin); err != nil {
					t.Fatal(err)
				}
			}

			deleted := make(chan error, 1)
			phoneChannelBeforeAudit = func(ctx context.Context, tx pgx.Tx) error {
				phoneChannelBeforeAudit = nil
				go func() { deleted <- w.st.deleteOrganizationOnce(w.ctx, org.ID, fixtureActor) }()
				waitForPhoneLockWait(t, w, label, backendPID(t, ctx, tx), "true")
				return nil
			}
			werr := wr.run(pw, phone.ID, target.ID)
			phoneChannelBeforeAudit = nil
			derr := <-deleted
			raceOutcome(t, i, label+" writer", werr)
			raceOutcome(t, i, label+" delete organization", derr)
		}
	}
}
