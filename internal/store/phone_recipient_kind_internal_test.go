package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §4.5, owner ruling 2026-11-20: every phone delivery the two reads return names its recipient
// kind — `user` (a person's own verified number) or `number` (a fixed number, which names nobody, D13)
// — as it was AT THE SEND. The rows here are written by the write paths themselves (the reservation,
// the unsent record, the voice retry's claim), not seeded, so the test reads what production leaves.
//
// The row's own user_id cannot decide it: a voice retry claimed while its `user` channel is switched
// off is written by ClaimPhoneRetry with the target the pass read — none, since PhoneTargets skips a
// disabled channel — so that row names nobody, yet it was a `user` delivery. The kind is the channel's
// `recipient`, which is fixed at creation (ErrPhoneRecipientFixed; no statement writes the column
// after the INSERT) and which every row reads through its channel (channel_id NOT NULL, ON DELETE
// CASCADE): the channel's recipient now IS the recipient at the send.
func TestPhoneDeliveryRecipientKindIsTheChannelsAsOfTheSend(t *testing.T) {
	w := newRtWorld(t) // Ada, with a verified number and her own voice channel; w.channel is a fixed number
	mon := w.autoMonitor(t, "kinds")
	inc := w.openAuto(t, mon)
	adaSMS := w.userChannel(t, domain.ChannelSMS, w.ada)
	carol := w.member(t, "carol@example.com", domain.RoleEditor) // no verified number
	carolSMS := w.userChannel(t, domain.ChannelSMS, carol)

	step := func(channel, user, number string) domain.PhoneReserveInput {
		return domain.PhoneReserveInput{ProjectID: w.project, ChannelID: channel, OutboxEventID: w.uuid(t),
			Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertEscalationStep, IncidentID: inc.ID,
			EscalationStep: 1, UserID: user, Number: number}
	}
	fixed := w.reserve(t, step(w.channel, "", pdNumber))
	own := w.reserve(t, step(adaSMS.ID, w.ada, pdNumber))

	// Closed before any number was read: Carol has none (R9).
	unsent := step(carolSMS.ID, carol, "")
	unsent.Notes = []string{domain.PhoneNoteNoVerifiedNumber}
	if _, _, err := w.st.RecordUnsentPhoneDelivery(w.ctx, unsent, domain.PhoneReasonNotDeliverable); err != nil {
		t.Fatal(err)
	}
	var unsentID string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT id::text FROM phone_deliveries WHERE outbox_event_id = $1`,
		unsent.OutboxEventID).Scan(&unsentID); err != nil {
		t.Fatal(err)
	}

	// Refused by the storm guard, to the fixed number and to Ada's.
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1})
	fixedStorm := w.reserve(t, step(w.channel, "", pdNumber))
	ownStorm := w.reserve(t, step(adaSMS.ID, w.ada, pdNumber))
	if fixedStorm.Status != domain.PhoneReservationStormLimited || ownStorm.Status != domain.PhoneReservationStormLimited {
		t.Fatalf("storm rows: %+v %+v; want both storm_limited", fixedStorm, ownStorm)
	}
	w.setStorm(t, domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000})

	// Ada's call goes unanswered; her channel is switched off before its retry falls due. The pass reads
	// no target (a disabled channel is skipped) and the claim closes the retry with that empty target.
	call, _ := w.scheduledCall(t, mon)
	w.exec(t, `UPDATE notification_channels SET enabled = false WHERE id = $1`, w.voice)
	if ts, err := w.st.PhoneTargets(w.ctx, []string{w.voice}); err != nil || len(ts) != 0 {
		t.Fatalf("targets of the switched-off channel = %v, %v; want none", ts, err)
	}
	claim, err := w.st.ClaimPhoneRetry(w.ctx, call, domain.PhoneTarget{}, domain.PhoneProviderUsed{})
	if err != nil || claim.Status != domain.PhoneRetryClosed || claim.ChildID == "" {
		t.Fatalf("claim = %+v, %v; want a closed retry row", claim, err)
	}

	userIDOf := func(id string) *string {
		t.Helper()
		var u *string
		if err := w.st.pool.QueryRow(w.ctx, `SELECT user_id::text FROM phone_deliveries WHERE id = $1`, id).Scan(&u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	// What the column says, for the record: set on Ada's and Carol's rows, NULL on the fixed number's —
	// and NULL on the retry, a `user` delivery. The column alone would call it `number`.
	for _, id := range []string{own.ID, ownStorm.ID, unsentID, call} {
		if userIDOf(id) == nil {
			t.Fatalf("row %s of a user channel has no user_id", id)
		}
	}
	for _, id := range []string{fixed.ID, fixedStorm.ID, claim.ChildID} {
		if u := userIDOf(id); u != nil {
			t.Fatalf("row %s: user_id = %s; want NULL", id, *u)
		}
	}

	want := map[string]string{
		fixed.ID:      domain.PhoneRecipientNumber,
		fixedStorm.ID: domain.PhoneRecipientNumber,
		own.ID:        domain.PhoneRecipientUser,
		ownStorm.ID:   domain.PhoneRecipientUser,
		unsentID:      domain.PhoneRecipientUser,
		call:          domain.PhoneRecipientUser,
		claim.ChildID: domain.PhoneRecipientUser,
	}
	check := func(label string) {
		t.Helper()
		incViews, err := w.st.ListIncidentPhoneDeliveries(w.ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		var chanViews []domain.PhoneDeliveryView
		for _, ch := range []string{w.channel, adaSMS.ID, carolSMS.ID, w.voice} {
			v, err := w.st.ListChannelPhoneDeliveries(w.ctx, ch, 50)
			if err != nil {
				t.Fatal(err)
			}
			chanViews = append(chanViews, v...)
		}
		for name, views := range map[string][]domain.PhoneDeliveryView{"incident list": incViews, "channel lists": chanViews} {
			if len(views) != len(want) {
				t.Fatalf("%s, %s: %d rows; want %d", label, name, len(views), len(want))
			}
			for _, v := range views {
				if v.RecipientKind != want[v.ID] {
					t.Errorf("%s, %s: row %s (%s, %s) recipient_kind = %q; want %q", label, name, v.ID, v.ChannelName,
						v.Reason, v.RecipientKind, want[v.ID])
				}
				js, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(js), `"recipient_kind":"`+want[v.ID]+`"`) {
					t.Errorf("%s, %s: delivery JSON %s lacks recipient_kind %q", label, name, js, want[v.ID])
				}
			}
		}
	}
	check("at the send")

	// Ada is deleted: her channels survive, disabled, naming nobody (recipient_user_id NULL); her
	// deliveries stay `user` deliveries.
	if err := w.st.DeleteUser(w.ctx, w.ada, fixtureActor); err != nil {
		t.Fatal(err)
	}
	check("after Ada's deletion")
}

// The read above relies on a channel's recipient mode being the one it had at every send: no store
// statement may rewrite `notification_channels.recipient` once the channel exists (UpdatePhoneChannel
// refuses the change: TestPhoneChannelRecipientModeIsFixed). A statement added later that
// sets it would silently rewrite the kind of every past delivery of the channel; this fails first.
func TestNoStoreStatementRewritesAChannelsRecipientMode(t *testing.T) {
	setsRecipient := regexp.MustCompile("(?is)UPDATE\\s+notification_channels\\b[^`]*?[\\s,(]recipient\\s*=")
	if !setsRecipient.MatchString("UPDATE notification_channels SET name = $2, recipient = $3 WHERE id = $1") ||
		setsRecipient.MatchString("UPDATE notification_channels SET recipient_user_id = NULL WHERE id = $1") {
		t.Fatal("the guard's pattern does not tell the mode from the user column")
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if loc := setsRecipient.FindIndex(src); loc != nil {
			t.Errorf("%s: a statement rewrites a channel's recipient mode: %q", f, src[loc[0]:loc[1]])
		}
	}

	// The same holds for a migration numbered after 00121 (the last that may touch the column):
	// an UPDATE ... SET recipient, or an ALTER TABLE notification_channels naming `recipient`
	// (not `recipient_user_id`, which \b keeps apart), would rewrite or reshape past modes.
	migUpdate := regexp.MustCompile(`(?is)UPDATE\s+notification_channels\b[^;]*?[\s,(]recipient\s*=`)
	migAlter := regexp.MustCompile(`(?is)ALTER\s+TABLE\s+(?:ONLY\s+)?notification_channels\b[^;]*?\brecipient\b`)
	if !migUpdate.MatchString("UPDATE notification_channels SET recipient = 'user' WHERE true;") ||
		migUpdate.MatchString("UPDATE notification_channels SET recipient_user_id = NULL;") ||
		!migAlter.MatchString("ALTER TABLE notification_channels DROP COLUMN recipient;") ||
		migAlter.MatchString("ALTER TABLE notification_channels ADD COLUMN recipient_user_id uuid;") {
		t.Fatal("the migration guard's patterns do not tell the mode from the user column")
	}
	migs, err := filepath.Glob("migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range migs {
		var n int
		if _, err := fmt.Sscanf(filepath.Base(f), "%d_", &n); err != nil || n <= 121 {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range []*regexp.Regexp{migUpdate, migAlter} {
			if loc := re.FindIndex(src); loc != nil {
				t.Errorf("%s: a migration after 00121 writes a channel's recipient mode: %q", f, src[loc[0]:loc[1]])
			}
		}
	}
}
