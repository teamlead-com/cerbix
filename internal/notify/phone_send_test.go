package notify

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041a Task 12: what the outbox worker needs of DeliverPhone beyond Task 11 — D18's voice column,
// the count of phone routes for an alert that is not phoned — and the five findings of the Task 11
// review that live in the code the worker calls.

// D18: a recovery is an SMS only. A voice channel in the recipient set is not handed it — no row, no
// call — but it IS a route by rule 1, so Resolved counts it (D31: Resolved follows rule 1 and nothing
// else); otherwise a service's recovered close with a voice recipient would report that recipient as
// missing.
func TestDeliverPhoneSkipsVoiceForAnSMSOnlyKind(t *testing.T) {
	for _, kind := range []telephony.AlertKind{telephony.KindMonitorRecovered, telephony.KindServiceRecovered} {
		t.Run(string(kind), func(t *testing.T) {
			sms := smsTarget("c1", numA)
			voice := voiceTarget("c2", "u2", numB)
			voiceOff := domain.PhoneTarget{ChannelID: "c3", ProjectID: "p1", Kind: domain.ChannelVoice,
				Recipient: domain.PhoneRecipientUser, UserID: "u3", NotRouteReason: domain.DeliverableNoVerifiedNumber}
			st := newPhoneStore(sms, voice, voiceOff)
			p := telephony.NewFakeProvider()
			d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())
			alert := telephony.PhoneAlert{Kind: kind, SubjectName: "checkout", ProjectName: "prod"}

			res, err := d.DeliverPhone(context.Background(), []string{"c1", "c2", "c3"}, alert,
				domain.PhoneEventRef{OutboxEventID: "ev1"})
			if err != nil {
				t.Fatal(err)
			}
			if calls := p.Calls(); len(calls) != 1 || calls[0].Kind != "sms" {
				t.Fatalf("provider calls = %+v; want the one SMS", calls)
			}
			if len(st.reserved) != 1 || st.reserved[0].ChannelID != "c1" || len(st.unsent) != 0 {
				t.Fatalf("reserved %+v unsent %+v; want only the sms channel handed the alert", st.reserved, st.unsent)
			}
			if want := (domain.ChannelDelivery{Requested: 3, Resolved: 2, Delivered: 1}); res != want {
				t.Fatalf("delivery = %+v; want %+v", res, want)
			}
		})
	}
}

// PhoneRoutes counts the phone routes among a set without handing anybody anything: what a service
// alert that D18 does not phone (a burn CLEAR, a close that is not a recovery) adds to Resolved.
func TestPhoneRoutes(t *testing.T) {
	unreadable := smsTarget("c4", "")
	unreadable.NumberErr = errors.New("store: open the number of phone channel c4: authentication failed")
	st := newPhoneStore(
		smsTarget("c1", numA),
		voiceTarget("c2", "u2", numB),
		domain.PhoneTarget{ChannelID: "c3", ProjectID: "p1", Kind: domain.ChannelSMS, Recipient: domain.PhoneRecipientUser,
			UserID: "u3", NotRouteReason: domain.DeliverableRecipientNotEligible},
		unreadable,
		// FR-041c: off with telephony but kept a route by its live fallback; and the same reason with
		// no live fallback, which is no route.
		domain.PhoneTarget{ChannelID: "c5", ProjectID: "p1", Kind: domain.ChannelSMS, Recipient: domain.PhoneRecipientNumber,
			Number: numA, NotRouteReason: domain.DeliverableTelephonyDisabled, ViaFallback: true, FallbackChannelID: "f1", FallbackLive: true},
		domain.PhoneTarget{ChannelID: "c6", ProjectID: "p1", Kind: domain.ChannelSMS, Recipient: domain.PhoneRecipientNumber,
			Number: numB, NotRouteReason: domain.DeliverableTelephonyDisabled, FallbackChannelID: "f1"},
	)
	p := telephony.NewFakeProvider()
	src := enabledTelephony(p)
	d := New(st, nil).WithPhone(st, src, nil, discardLogger())
	n, err := d.PhoneRoutes(context.Background(), []string{"c1", "c2", "c3", "c4", "c5", "c6", "slack1"})
	if err != nil || n != 4 {
		t.Fatalf("PhoneRoutes = %d, %v; want 4 (c3 and c6 are no route; the unreadable number and c5, a route "+
			"through its fallback, are)", n, err)
	}
	if len(p.Calls()) != 0 || len(st.reserved) != 0 || len(st.unsent) != 0 || src.built.Load() != 0 {
		t.Fatal("counting the routes delivered something")
	}

	// Unwired: nothing to count without a phone channel; an error, never a silent zero, with one.
	none := &fakeStore{channels: []domain.NotificationChannel{{ID: "s1", Type: domain.ChannelSlack, Enabled: true}}}
	if n, err := New(none, nil).PhoneRoutes(context.Background(), []string{"s1"}); n != 0 || err != nil {
		t.Fatalf("unwired, no phone channel: %d, %v", n, err)
	}
	withPhone := &fakeStore{channels: []domain.NotificationChannel{{ID: "p1", Type: domain.ChannelSMS, Enabled: true}}}
	if _, err := New(withPhone, nil).PhoneRoutes(context.Background(), []string{"p1"}); err == nil {
		t.Fatal("unwired with a phone channel: no error")
	}
}

// Task 11 review, finding 1: a target whose number cannot be opened fails its own channel — an error,
// so the event is retried; no reservation and no row — while the other channel is phoned once.
func TestDeliverPhoneUnreadableNumberFailsOnlyItsChannel(t *testing.T) {
	broken := voiceTarget("c2", "u2", "")
	broken.NumberErr = errors.New("store: open the number of phone channel c2: authentication failed")
	st := newPhoneStore(smsTarget("c1", numA), broken)
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	d := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger())

	res, err := d.DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent)
	if err == nil || !strings.Contains(err.Error(), "channel c2") || strings.Contains(err.Error(), "channel c1") {
		t.Fatalf("err = %v; want an error for c2 alone", err)
	}
	if calls := p.Calls(); len(calls) != 1 || calls[0].To != numA {
		t.Fatalf("provider calls = %+v; want c1 phoned", calls)
	}
	if len(st.reserved) != 1 || st.reserved[0].ChannelID != "c1" || len(st.unsent) != 0 {
		t.Fatalf("reserved %+v unsent %+v; want c1 reserved and no row for c2", st.reserved, st.unsent)
	}
	// c2 is a route by configuration: counted in Resolved (rule 1), not delivered.
	if want := (domain.ChannelDelivery{Requested: 2, Resolved: 2, Delivered: 1}); res != want {
		t.Fatalf("delivery = %+v; want %+v", res, want)
	}
	if len(m.deliveries) != 1 || m.deliveries["sms|fake|sent"] != 1 {
		t.Fatalf("metrics %v; want only c1's sent", m.deliveries)
	}
}

// Task 11 review, finding 2: the first attempt phoned the channel, a webhook failed the event, and
// before the retry the recipient stopped being a route. The retry writes nothing (the row exists) and
// must still report the person as reached.
func TestDeliverPhoneUnsentRetryCountsAnEarlierSentRow(t *testing.T) {
	gone := domain.PhoneTarget{ChannelID: "c1", ProjectID: "p1", Kind: domain.ChannelSMS,
		Recipient: domain.PhoneRecipientUser, UserID: "u1", NotRouteReason: domain.DeliverableRecipientNotEligible}
	st := newPhoneStore(gone)
	st.unsentExisting["c1"] = domain.PhoneReasonSent
	m := &phoneMetrics{}
	d := New(st, nil).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), m, discardLogger())
	res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, stepEvent)
	if err != nil {
		t.Fatal(err)
	}
	if want := (domain.ChannelDelivery{Requested: 1, Resolved: 0, Delivered: 1}); res != want {
		t.Fatalf("delivery = %+v; want %+v (no route now, reached on the earlier attempt)", res, want)
	}
	if len(m.deliveries) != 0 {
		t.Fatalf("metrics %v; want none: nothing was written", m.deliveries)
	}

	// An earlier row that is not `sent` is not delivered.
	st = newPhoneStore(gone)
	st.unsentExisting["c1"] = domain.PhoneReasonProviderRejected
	d = New(st, nil).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	if res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, stepEvent); err != nil || res.Delivered != 0 {
		t.Fatalf("over a rejected row: %+v, %v", res, err)
	}
}

// Task 11 review, finding 3: the database says a voice channel is a route (the provider was switched to
// Twilio), but this replica's settings snapshot still builds a provider without voice. That is not a
// refusal to record as final: it is provider_unreachable, and the event is retried after the snapshot
// refreshes. No request is made.
func TestDeliverPhoneVoiceUnderASnapshotWithoutVoiceIsRetried(t *testing.T) {
	st := newPhoneStore(voiceTarget("c1", "u1", numA))
	p := telephony.NewFakeProvider()
	p.SetSupportsVoice(false)
	m := &phoneMetrics{}
	d := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger())
	res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, stepEvent)
	if err == nil {
		t.Fatal("err = nil; want provider_unreachable so the outbox retries")
	}
	if got := st.finished["c1"].Reason; got != domain.PhoneReasonProviderUnreachable {
		t.Fatalf("finished %q; want %q", got, domain.PhoneReasonProviderUnreachable)
	}
	if len(p.Calls()) != 0 {
		t.Fatal("a request was made")
	}
	if want := (domain.ChannelDelivery{Requested: 1, Resolved: 1}); res != want {
		t.Fatalf("delivery = %+v; want %+v", res, want)
	}
}

// Task 11 review, finding 4: a reservation status this code does not know (a later part's) is an error,
// never an existing final row counted silently.
func TestDeliverPhoneUnknownReservationStatusFails(t *testing.T) {
	st := newPhoneStore(smsTarget("c1", numA))
	st.reserveStatus["c1"] = domain.PhoneReservationStatus("a_later_parts_status")
	p := telephony.NewFakeProvider()
	d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())
	res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, stepEvent)
	if err == nil || !strings.Contains(err.Error(), "a_later_parts_status") {
		t.Fatalf("err = %v; want an error naming the status", err)
	}
	if len(p.Calls()) != 0 || res.Delivered != 0 {
		t.Fatalf("calls %d, delivery %+v", len(p.Calls()), res)
	}
}

// leakyStore answers every channel read of notify.Store with a phone channel among Slack ones. When a
// method is added to notify.Store this stops compiling; the method added here then makes
// TestDispatchStoreFiltersEveryChannelRead fail until dispatchStore filters it too.
type leakyStore struct{}

func leakyChannels() []domain.NotificationChannel {
	return []domain.NotificationChannel{
		{ID: "slack1", Type: domain.ChannelSlack, Enabled: true},
		{ID: "sms1", Type: domain.ChannelSMS, Enabled: true},
		{ID: "voice1", Type: domain.ChannelVoice, Enabled: true},
	}
}

func (leakyStore) ListEnabledChannelsForMonitor(context.Context, string) ([]domain.NotificationChannel, error) {
	return leakyChannels(), nil
}
func (leakyStore) ListEnabledChannelsByProject(context.Context, string) ([]domain.NotificationChannel, error) {
	return leakyChannels(), nil
}
func (leakyStore) EnabledChannelsByIDs(context.Context, []string) ([]domain.NotificationChannel, error) {
	return leakyChannels(), nil
}

// Task 11 review, finding 7: every read of notify.Store that returns channels is filtered by
// dispatchStore, found by reflection over the interface rather than listed by hand, so a fourth read
// cannot hand a text path a phone channel unnoticed.
func TestDispatchStoreFiltersEveryChannelRead(t *testing.T) {
	channelType := reflect.TypeOf(domain.NotificationChannel{})
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	iface := reflect.TypeOf((*Store)(nil)).Elem()
	ds := reflect.ValueOf(&dispatchStore{Store: leakyStore{}})
	checked := 0
	for i := 0; i < iface.NumMethod(); i++ {
		m := iface.Method(i)
		returnsChannels := false
		for o := 0; o < m.Type.NumOut(); o++ {
			out := m.Type.Out(o)
			if out == channelType || (out.Kind() == reflect.Slice && out.Elem() == channelType) {
				returnsChannels = true
			}
		}
		if !returnsChannels {
			continue
		}
		args := make([]reflect.Value, m.Type.NumIn())
		for a := range args {
			if in := m.Type.In(a); in == ctxType {
				args[a] = reflect.ValueOf(context.Background())
			} else {
				args[a] = reflect.Zero(in)
			}
		}
		for _, out := range ds.MethodByName(m.Name).Call(args) {
			var chs []domain.NotificationChannel
			switch v := out.Interface().(type) {
			case []domain.NotificationChannel:
				chs = v
			case domain.NotificationChannel:
				chs = []domain.NotificationChannel{v}
			default:
				continue
			}
			for _, ch := range chs {
				if domain.IsPhoneChannelType(ch.Type) {
					t.Errorf("dispatchStore.%s hands a text path the %s channel %s: override it in dispatchStore",
						m.Name, ch.Type, ch.ID)
				}
			}
			if len(chs) == 0 {
				t.Errorf("dispatchStore.%s returned no channel: the leaky store's Slack channel must pass", m.Name)
			}
		}
		checked++
	}
	if checked < 3 {
		t.Fatalf("checked %d channel reads; notify.Store has at least three", checked)
	}
}

// ---- FR-041b §4.4, §5.1, D33: the message carries its code and its callbacks, rendered after the
// reservation that issued them.

// activeInbound is an inbound path in force (§5.1). The route key is built at run time.
func activeInbound() domain.PhoneInboundRoute {
	return domain.PhoneInboundRoute{Active: true, BaseURL: "https://cerbix.example/", RouteKey: strings.Repeat("rk", 11)}
}

func userSMSTarget(id, userID, number string) domain.PhoneTarget {
	return domain.PhoneTarget{ChannelID: id, ProjectID: "p1", Kind: domain.ChannelSMS,
		Recipient: domain.PhoneRecipientUser, UserID: userID, Number: number}
}

func callsTo(p *telephony.FakeProvider) map[string]telephony.FakeCall {
	out := map[string]telephony.FakeCall{}
	for _, c := range p.Calls() {
		out[c.To] = c
	}
	return out
}

func reservedFor(st *phoneStore, channelID string) []domain.PhoneReserveInput {
	var out []domain.PhoneReserveInput
	for _, in := range st.reserved {
		if in.ChannelID == channelID {
			out = append(out, in)
		}
	}
	return out
}

// A user-bound SMS of an actionable kind ends with the code the reservation issued — SNOOZE named
// beside ACK when the subject has a ladder — and carries its row's status callback; a call asks for
// keys 1 and 2 in a Gather posting to its row's `d`, carries its row's status callback, and no code.
func TestDeliverPhoneSendsTheCodeAndTheCallbacks(t *testing.T) {
	st := newPhoneStore(userSMSTarget("c1", "u1", numA), voiceTarget("c2", "u2", numB))
	st.rowID["c1"], st.rowID["c2"] = "row-sms", "row-call"
	st.ackCode["c1"], st.ackCode["c2"] = "482193", "482193" // the call's is ignored: a call carries none
	st.ladder["c1"], st.ladder["c2"] = true, true
	st.inbound = activeInbound()
	p := telephony.NewFakeProvider()
	d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())

	res, err := d.DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent)
	if err != nil || res.Delivered != 2 {
		t.Fatalf("DeliverPhone = %+v, %v", res, err)
	}
	base := "https://cerbix.example/api/v1/telephony/" + strings.Repeat("rk", 11)
	got := callsTo(p)
	sms, call := got[numA], got[numB]
	if !strings.HasSuffix(sms.Body, " ACK or SNOOZE 482193") {
		t.Fatalf("sms = %q; want it to end with the code and SNOOZE", sms.Body)
	}
	if sms.StatusCallback != base+"/status?d=row-sms" {
		t.Fatalf("sms StatusCallback = %q", sms.StatusCallback)
	}
	if !strings.Contains(call.Body, `<Gather numDigits="1" action="`+base+`/voice/gather?d=row-call">`) ||
		!strings.Contains(call.Body, "Press 1 to acknowledge. Press 2 to snooze for 30 minutes.") {
		t.Fatalf("call TwiML = %q; want a keyed Gather posting to its own row", call.Body)
	}
	if strings.Contains(call.Body, "482193") {
		t.Fatalf("call TwiML = %q carries a code", call.Body)
	}
	if call.StatusCallback != base+"/status?d=row-call" {
		t.Fatalf("call StatusCallback = %q", call.StatusCallback)
	}
	if in := reservedFor(st, "c1"); len(in) != 1 || !in[0].AckEligible {
		t.Fatalf("sms reservation %+v; want it ack-eligible", in)
	}

	// Without a ladder: ACK alone, and key 1 alone.
	st2 := newPhoneStore(userSMSTarget("c1", "u1", numA), voiceTarget("c2", "u2", numB))
	st2.ackCode["c1"] = "482193"
	st2.inbound = activeInbound()
	p2 := telephony.NewFakeProvider()
	if _, err := New(st2, nil).WithPhone(st2, enabledTelephony(p2), nil, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent); err != nil {
		t.Fatal(err)
	}
	got = callsTo(p2)
	if b := got[numA].Body; !strings.HasSuffix(b, " ACK 482193") || strings.Contains(b, "SNOOZE") {
		t.Fatalf("sms without a ladder = %q", b)
	}
	if b := got[numB].Body; !strings.Contains(b, "Press 1 to acknowledge.") || strings.Contains(b, "Press 2") {
		t.Fatalf("call without a ladder = %q", b)
	}
}

// P9: no ACK text and no keypress prompt without an active inbound path and a user-bound delivery of
// an actionable kind — and then the text and the request are part (a)'s, byte for byte (P14), even
// when the store hands a code back.
func TestDeliverPhoneOffersNothingWithoutInboundOrUser(t *testing.T) {
	burn := telephony.PhoneAlert{Kind: telephony.KindMonitorBurn, SubjectName: "payments-api", ProjectName: "prod",
		BurnRate: 14.4, Window: "1h"}
	recovered := telephony.PhoneAlert{Kind: telephony.KindMonitorRecovered, SubjectName: "payments-api",
		ProjectName: "prod", IncidentRef: "X7K2P9QM", PublicBaseURL: "https://cerbix.example"}
	cases := []struct {
		name     string
		alert    telephony.PhoneAlert
		inbound  domain.PhoneInboundRoute
		sms      domain.PhoneTarget
		voice    *domain.PhoneTarget
		eligible bool // what the SMS reservation says
		callback bool // a status callback is set (inbound active)
	}{
		{name: "inbound inactive", alert: stepAlert, sms: userSMSTarget("c1", "u1", numA),
			voice: ptr(voiceTarget("c2", "u2", numB)), eligible: true},
		{name: "number channel", alert: stepAlert, inbound: activeInbound(), sms: smsTarget("c1", numA),
			voice: ptr(domain.PhoneTarget{ChannelID: "c2", ProjectID: "p1", Kind: domain.ChannelVoice,
				Recipient: domain.PhoneRecipientNumber, Number: numB}), callback: true},
		{name: "recovery", alert: recovered, inbound: activeInbound(), sms: userSMSTarget("c1", "u1", numA),
			callback: true},
		{name: "burn", alert: burn, inbound: activeInbound(), sms: userSMSTarget("c1", "u1", numA),
			voice: ptr(voiceTarget("c2", "u2", numB)), callback: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			targets := []domain.PhoneTarget{c.sms}
			ids := []string{"c1"}
			if c.voice != nil {
				targets, ids = append(targets, *c.voice), append(ids, "c2")
			}
			st := newPhoneStore(targets...)
			st.rowID["c1"], st.rowID["c2"] = "row-sms", "row-call"
			st.ackCode["c1"], st.ackCode["c2"] = "482193", "482193" // a store that answered wrongly
			st.ladder["c1"], st.ladder["c2"] = true, true
			st.inbound = c.inbound
			p := telephony.NewFakeProvider()
			src := enabledTelephony(p)
			src.ts.SMSMaxSegments = 2
			if _, err := New(st, nil).WithPhone(st, src, nil, discardLogger()).
				DeliverPhone(context.Background(), ids, c.alert, stepEvent); err != nil {
				t.Fatal(err)
			}
			got := callsTo(p)
			want, err := telephony.RenderSMS(c.alert, telephony.EncodingTransliterate, src.ts.SMSMaxSegments)
			if err != nil {
				t.Fatal(err)
			}
			if got[numA].Body != want.Text {
				t.Fatalf("sms = %q; want part (a)'s %q", got[numA].Body, want.Text)
			}
			if in := reservedFor(st, "c1"); len(in) != 1 || in[0].AckEligible != c.eligible {
				t.Fatalf("sms reservation %+v; want AckEligible %v", in, c.eligible)
			}
			wantCB := map[bool]string{true: c.inbound.StatusURL("row-sms")}[c.callback]
			if got[numA].StatusCallback != wantCB {
				t.Fatalf("sms StatusCallback = %q; want %q", got[numA].StatusCallback, wantCB)
			}
			if c.voice == nil {
				return
			}
			if call := got[numB]; call.Body != telephony.RenderVoice(c.alert, "en-US") {
				t.Fatalf("call = %q; want part (a)'s", call.Body)
			}
			wantCB = map[bool]string{true: c.inbound.StatusURL("row-call")}[c.callback]
			if got[numB].StatusCallback != wantCB {
				t.Fatalf("call StatusCallback = %q; want %q", got[numB].StatusCallback, wantCB)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// §5.2 rev 11: a call carries no code, so its reservation is never ack-eligible; a user-bound SMS of
// the same alert is.
func TestDeliverPhoneMarksCallsNotAckEligible(t *testing.T) {
	st := newPhoneStore(userSMSTarget("c1", "u1", numA), voiceTarget("c2", "u2", numB))
	st.inbound = activeInbound()
	p := telephony.NewFakeProvider()
	src := enabledTelephony(p)
	src.ts.SMSMaxSegments = 2
	if _, err := New(st, nil).WithPhone(st, src, nil, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent); err != nil {
		t.Fatal(err)
	}
	if in := reservedFor(st, "c2"); len(in) != 1 || in[0].AckEligible {
		t.Fatalf("voice reservation %+v; want AckEligible false", in)
	}
	if in := reservedFor(st, "c1"); len(in) != 1 || !in[0].AckEligible {
		t.Fatalf("sms reservation %+v; want AckEligible true", in)
	}
	// Eligible, inbound active, but the store issued no code (AckCode ""): part (a)'s text.
	want, err := telephony.RenderSMS(stepAlert, telephony.EncodingTransliterate, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := callsTo(p)[numA].Body; got != want.Text {
		t.Fatalf("sms without a code = %q; want part (a)'s %q", got, want.Text)
	}
}

// §4.4 "the row records link_omitted": a code-eligible SMS whose link does not fit even without a code
// records the note at the reservation, as part (a) did — so a row closed before the answer is stored
// (a crash, outcome_unknown; a Finish meeting a closed row) still says the text went without its link.
func TestDeliverPhoneRecordsLinkOmittedAtTheReservation(t *testing.T) {
	long := telephony.PhoneAlert{Kind: telephony.KindEscalationStep, Step: 2, SubjectName: strings.Repeat("payments ", 20),
		ProjectName: "prod", IncidentRef: "X7K2P9QM", PublicBaseURL: "https://cerbix.example/" + strings.Repeat("x", 120)}
	for _, c := range []struct {
		name    string
		inbound domain.PhoneInboundRoute
		code    string
	}{
		{"inbound inactive", domain.PhoneInboundRoute{}, ""},
		{"inbound active", activeInbound(), "482193"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newPhoneStore(userSMSTarget("c1", "u1", numA))
			st.inbound, st.ackCode["c1"] = c.inbound, c.code
			st.finishErr["c1"] = domain.ErrPhoneDeliveryClosed // the answer is never stored
			p := telephony.NewFakeProvider()
			src := enabledTelephony(p)
			src.ts.SMSMaxSegments = 1
			if _, err := New(st, nil).WithPhone(st, src, nil, discardLogger()).
				DeliverPhone(context.Background(), []string{"c1"}, long, stepEvent); err != nil {
				t.Fatal(err)
			}
			in := reservedFor(st, "c1")
			if len(in) != 1 || !in[0].AckEligible || !contains(in[0].Notes, domain.PhoneNoteLinkOmitted) {
				t.Fatalf("reservation %+v; want an eligible row that records link_omitted", in)
			}
			if body := callsTo(p)[numA].Body; strings.Contains(body, "/i/X7K2P9QM") {
				t.Fatalf("sms %q carries the link", body)
			}
		})
	}
}

// D33: a retried event re-arms the same row, which keeps its code (R7) — the second attempt sends the
// same text with the same `d`.
func TestDeliverPhoneRetryReusesTheRowAndCode(t *testing.T) {
	st := newPhoneStore(userSMSTarget("c1", "u1", numA), voiceTarget("c2", "u2", numB))
	st.rowID["c1"], st.rowID["c2"] = "row-sms", "row-call"
	st.ackCode["c1"] = "482193"
	st.inbound = activeInbound()
	p := telephony.NewFakeProvider()
	p.ScriptSMS(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
	p.ScriptCall(telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503})
	d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())

	if _, err := d.DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent); err == nil {
		t.Fatal("the first attempt was unreachable; want an error that retries the event")
	}
	if _, err := d.DeliverPhone(context.Background(), []string{"c1", "c2"}, stepAlert, stepEvent); err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	var sms, calls []telephony.FakeCall
	for _, c := range p.Calls() {
		if c.Kind == "sms" {
			sms = append(sms, c)
		} else {
			calls = append(calls, c)
		}
	}
	if len(sms) != 2 || sms[0] != sms[1] || !strings.HasSuffix(sms[0].Body, " ACK 482193") ||
		sms[0].StatusCallback != st.inbound.StatusURL("row-sms") {
		t.Fatalf("sms attempts = %+v; want the same text, code and row twice", sms)
	}
	if len(calls) != 2 || calls[0] != calls[1] || !strings.Contains(calls[0].Body, "/voice/gather?d=row-call") {
		t.Fatalf("call attempts = %+v; want the same keyed call to the same row twice", calls)
	}
	if st.finished["c1"].Reason != domain.PhoneReasonSent || st.finished["c2"].Reason != domain.PhoneReasonSent {
		t.Fatalf("finished = %+v", st.finished)
	}
}

// R9: the SMS is validated before the reservation and rendered for real after it; a failure of the
// second render finishes the row provider_unreachable without a call — never a `sending` row left to
// rot into outcome_unknown — and the event is retried. The error names no code.
func TestDeliverPhoneRenderFailureLeavesNoSendingRow(t *testing.T) {
	st := newPhoneStore(userSMSTarget("c1", "u1", numA))
	st.ackCode["c1"] = "48219x" // what no store issues: only the second render can fail on it
	st.inbound = activeInbound()
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	_, err := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1"}, stepAlert, stepEvent)
	if err == nil {
		t.Fatal("want an error that retries the event")
	}
	if strings.Contains(err.Error(), "48219") {
		t.Fatalf("error %q names the code", err)
	}
	if len(st.reserved) != 1 || len(p.Calls()) != 0 {
		t.Fatalf("reserved %d, provider calls %d; want one reservation and no call", len(st.reserved), len(p.Calls()))
	}
	if got := st.finished["c1"]; got.Reason != domain.PhoneReasonProviderUnreachable {
		t.Fatalf("finished = %+v; want provider_unreachable", got)
	}
	if m.deliveries["sms|fake|provider_unreachable"] != 1 {
		t.Fatalf("metrics = %v", m.deliveries)
	}
}

// §5.2 revision 12: the name the coded SMS carried — after normalisation, transliteration or not, and
// shortening, without "service " — is handed to the store with the provider's answer, from the text
// actually sent; a message that carries no code hands none (only a coded SMS gets replies).
func TestDeliverPhoneRecordsTheSubjectTheCodedSMSCarried(t *testing.T) {
	long := stepAlert
	long.SubjectName = "payments-api-eu-central-1-primary-card-authorisation-gateway"
	long.ProjectName = "production-europe-central-cluster-tenant-acme-retail-division-b"
	cyr := stepAlert
	cyr.SubjectName, cyr.IsService = "Платёжный шлюз", true
	cases := []struct {
		name     string
		alert    telephony.PhoneAlert
		encoding string
		segments int
		code     string
		inbound  domain.PhoneInboundRoute
		want     string
	}{
		{name: "shortened", alert: long, encoding: domain.TelephonySMSTransliterate, segments: 1, code: "482193",
			inbound: activeInbound(), want: "payments-..."},
		{name: "whole", alert: stepAlert, encoding: domain.TelephonySMSTransliterate, segments: 2, code: "482193",
			inbound: activeInbound(), want: "payments-api"},
		{name: "transliterated", alert: cyr, encoding: domain.TelephonySMSTransliterate, segments: 2, code: "482193",
			inbound: activeInbound(), want: "Platezhnyy shlyuz"},
		{name: "unicode, as written", alert: cyr, encoding: domain.TelephonySMSUnicode, segments: 2, code: "482193",
			inbound: activeInbound(), want: "Платёжный шлюз"},
		{name: "no code issued", alert: long, encoding: domain.TelephonySMSTransliterate, segments: 1,
			inbound: activeInbound()},
		{name: "inbound inactive", alert: long, encoding: domain.TelephonySMSTransliterate, segments: 1, code: "482193"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := newPhoneStore(userSMSTarget("c1", "u1", numA), voiceTarget("c2", "u2", numB))
			st.ackCode["c1"], st.ackCode["c2"] = c.code, c.code
			st.inbound = c.inbound
			p := telephony.NewFakeProvider()
			src := enabledTelephony(p)
			src.ts.SMSEncoding, src.ts.SMSMaxSegments = c.encoding, c.segments
			if _, err := New(st, nil).WithPhone(st, src, nil, discardLogger()).
				DeliverPhone(context.Background(), []string{"c1", "c2"}, c.alert, stepEvent); err != nil {
				t.Fatal(err)
			}
			if got := st.finished["c1"].Subject; got != c.want {
				t.Fatalf("sms finished with subject %q; want %q (text %q)", got, c.want, callsTo(p)[numA].Body)
			}
			if c.want != "" && !strings.Contains(callsTo(p)[numA].Body, " "+c.want+" ") {
				t.Fatalf("text %q does not carry %q", callsTo(p)[numA].Body, c.want)
			}
			if got := st.finished["c2"].Subject; got != "" {
				t.Fatalf("a call finished with subject %q; a call carries no code", got)
			}
		})
	}
}
