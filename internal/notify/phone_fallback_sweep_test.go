package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §5.4, §6.3, owner answers O1 and O2, PLAN L15 — a fallback sent from outside the outbox: a
// voice retry's row closed with a reason handed over, or refused by the provider, goes to its channel's
// fallback as its own message, final; the message repeats the ORIGINAL event's ordinary text (read
// from the stored event), or — the event gone — carries the lines and the incident's link only; and the
// leader's sweep hands every due row once, one message per event and fallback, a retry's row alone.

// stepSource is a stored escalation step, as PhoneFallbackSource reads it.
var fbStep = domain.EscalationStepAlert{IncidentID: "inc1", MonitorID: "m1", MonitorName: "payments-api", Step: 1,
	ChannelIDs: []string{"v1"}}

func stepSource(t *testing.T) domain.PhoneFallbackSource {
	t.Helper()
	raw, err := json.Marshal(fbStep)
	if err != nil {
		t.Fatal(err)
	}
	return domain.PhoneFallbackSource{EventFound: true, Topic: domain.TopicEscalationStep, Payload: raw, IncidentRef: "X7K2P9QM"}
}

// slackFallback is a live Slack fallback "fb" posting to srv.
func slackFallback(st *phoneStore, url string) {
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelSlack,
		Name: "team", Enabled: true, Config: map[string]string{"url": url}}}
}

func textOf(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if len(m) != 1 {
		t.Fatalf("body %s; want Slack's {text}", body)
	}
	return m["text"]
}

// A voice retry's row closed with each reason handed over — or refused by the provider when called —
// × {delivered, failed, none, unavailable}: a final claim of the child alone, by id; one message, the
// reason's line and the original step's text; a failure recorded and not tried again; nothing posted
// for none or unavailable.
func TestRetryHandsItsRowToTheFallback(t *testing.T) {
	type handed struct {
		reason string
		claim  domain.PhoneRetryClaim
		answer *telephony.Result // the provider's answer to a Proceed claim
	}
	closed := func(reason string) handed {
		return handed{reason: reason, claim: domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: reason}}
	}
	cases := []handed{
		closed(domain.PhoneReasonTelephonyDisabled),
		closed(domain.PhoneReasonVoiceUnsupportedByProvider),
		closed(domain.PhoneReasonQuietHoursDeferred),
		closed(domain.PhoneReasonStormLimited),
		closed(domain.PhoneReasonQuotaExceeded),
		{reason: domain.PhoneReasonProviderRejected, claim: proceedClaim("child-1"),
			answer: &telephony.Result{Outcome: telephony.Rejected, HTTPStatus: 400, Code: "13224"}},
	}
	for _, c := range cases {
		for _, outcome := range []string{"delivered", "failed", "none", "unavailable"} {
			t.Run(c.reason+"/"+outcome, func(t *testing.T) {
				var slack posted
				srv := slack.server(t)
				if outcome == "failed" {
					slack.status = http.StatusInternalServerError
				}
				target := voiceTarget("v1", "u1", numA)
				target.FallbackChannelID, target.FallbackLive = "fb", true
				switch outcome {
				case "none":
					target.FallbackChannelID, target.FallbackLive = "", false
				case "unavailable":
					target.FallbackLive = false
				}
				st := newPhoneStore(target)
				slackFallback(st, srv.URL)
				st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
				st.claims["p1"] = c.claim
				st.fbSources = map[string]domain.PhoneFallbackSource{"child-1": stepSource(t)}
				p := telephony.NewFakeProvider()
				if c.answer != nil {
					p.ScriptCall(*c.answer)
				}
				d := New(st, srv.Client()).WithPhone(st, enabledTelephony(p), nil, discardLogger())
				if _, err := d.RetryDuePhoneCalls(context.Background()); err != nil {
					t.Fatalf("retry pass: %v", err)
				}
				if len(st.fbClaims) != 1 {
					t.Fatalf("claims %+v; want one for the child", st.fbClaims)
				}
				in := st.fbClaims[0]
				if !reflect.DeepEqual(in.DeliveryIDs, []string{"child-1"}) || in.OutboxEventID != "" || len(in.ChannelIDs) != 0 ||
					!in.Final || in.ProjectID != "p1" || in.FallbackChannelID != target.FallbackChannelID {
					t.Fatalf("claim %+v; want the child alone, by id, final", in)
				}
				bodies := slack.all()
				switch outcome {
				case "none", "unavailable":
					if len(bodies) != 0 || len(st.fbFinished) != 0 {
						t.Fatalf("%d posts, outcomes %+v; want nothing sent", len(bodies), st.fbFinished)
					}
					want := map[string]string{"none": domain.PhoneFallbackNone, "unavailable": domain.PhoneFallbackUnavailable}[outcome]
					if st.fbStatus["v1"] != want {
						t.Fatalf("fallback_status %q; want %q", st.fbStatus["v1"], want)
					}
					return
				}
				if len(bodies) != 1 {
					t.Fatalf("%d posts; want ONE message", len(bodies))
				}
				line := telephony.FallbackLines([]telephony.FallbackEntry{{ChannelName: "name v1", ChannelID: "v1", Reason: c.reason}})
				if want := strings.Join(append(line, fbStep.Message()), "\n"); textOf(t, bodies[0]) != want {
					t.Fatalf("message %q\nwant %q", textOf(t, bodies[0]), want)
				}
				if len(st.fbFinished) != 1 || st.fbFinished[0].delivered != (outcome == "delivered") {
					t.Fatalf("outcomes %+v; want %s recorded", st.fbFinished, outcome)
				}
			})
		}
	}
}

// What a voice retry's row is not handed for: a settled incident, a channel that is no route, a call
// the provider took, a provider not reached (final for a retry, P8, and never handed over), no child.
func TestRetryNotHandedToTheFallback(t *testing.T) {
	for _, c := range []struct {
		name   string
		claim  domain.PhoneRetryClaim
		answer telephony.Result
	}{
		{"incident settled", domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: domain.PhoneReasonIncidentSettled}, telephony.Result{}},
		{"not deliverable", domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: domain.PhoneReasonNotDeliverable}, telephony.Result{}},
		{"sent", proceedClaim("child-1"), telephony.Result{Outcome: telephony.Sent, HTTPStatus: 201}},
		{"unreachable", proceedClaim("child-1"), telephony.Result{Outcome: telephony.Unreachable, HTTPStatus: 503}},
		{"no incident", domain.PhoneRetryClaim{Status: domain.PhoneRetryNoIncident}, telephony.Result{}},
		{"abandoned", domain.PhoneRetryClaim{Status: domain.PhoneRetryAbandoned}, telephony.Result{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			target := voiceTarget("v1", "u1", numA)
			target.FallbackChannelID, target.FallbackLive = "fb", true
			st := newPhoneStore(target)
			st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
			st.claims["p1"] = c.claim
			p := telephony.NewFakeProvider()
			if c.answer.Outcome != "" {
				p.ScriptCall(c.answer)
			}
			if _, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger()).
				RetryDuePhoneCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(st.fbClaims) != 0 {
				t.Fatalf("claims %+v; want none", st.fbClaims)
			}
		})
	}
}

// O1: the message is the ORIGINAL event's ordinary text as its own text channels received it — a
// monitor's DOWN keeps its webhook body with the lines inside `text` — and, the event gone or its
// monitor deleted, the lines and the incident's link alone: no link without a base URL or an incident.
// A source that cannot be read sends nothing and claims nothing: the sweep takes the row later.
func TestFallbackMessageFromTheOriginalEvent(t *testing.T) {
	mon := domain.Monitor{ID: "m1", Name: "payments-api", ProjectID: "p1"}
	down := domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusUp, Cur: domain.StatusDown, Seq: 2}
	raw, err := json.Marshal(down)
	if err != nil {
		t.Fatal(err)
	}
	line := telephony.FallbackLines([]telephony.FallbackEntry{{ChannelName: "name v1", ChannelID: "v1",
		Reason: domain.PhoneReasonStormLimited}})[0]
	for _, c := range []struct {
		name      string
		src       domain.PhoneFallbackSource
		base      string
		webhook   bool
		wantText  string
		wantEvent string
	}{
		{name: "monitor DOWN to a webhook", webhook: true, base: "https://cerbix.example",
			src:      domain.PhoneFallbackSource{EventFound: true, Topic: domain.TopicMonitorTransition, Payload: raw, Monitor: &mon, IncidentRef: "X7K2P9QM"},
			wantText: line + "\n" + transitionText(mon, false, nil), wantEvent: "monitor.transition"},
		{name: "purged, with a base and an incident", base: "https://cerbix.example/",
			src:      domain.PhoneFallbackSource{IncidentRef: "X7K2P9QM"},
			wantText: line + "\nhttps://cerbix.example/i/X7K2P9QM"},
		{name: "monitor deleted", base: "https://cerbix.example",
			src:      domain.PhoneFallbackSource{EventFound: true, Topic: domain.TopicMonitorTransition, Payload: raw, IncidentRef: "X7K2P9QM"},
			wantText: line + "\nhttps://cerbix.example/i/X7K2P9QM"},
		{name: "purged, no base", src: domain.PhoneFallbackSource{IncidentRef: "X7K2P9QM"}, wantText: line},
		{name: "purged, no incident", base: "https://cerbix.example", src: domain.PhoneFallbackSource{}, wantText: line},
		{name: "purged, a base that cannot carry a link", base: "https://cerbix .example",
			src: domain.PhoneFallbackSource{IncidentRef: "X7K2P9QM"}, wantText: line},
	} {
		t.Run(c.name, func(t *testing.T) {
			var hook posted
			srv := hook.server(t)
			target := voiceTarget("v1", "u1", numA)
			target.FallbackChannelID, target.FallbackLive = "fb", true
			st := newPhoneStore(target)
			typ := domain.ChannelSlack
			if c.webhook {
				typ = domain.ChannelWebhook
			}
			st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: typ,
				Name: "team", Enabled: true, Config: map[string]string{"url": srv.URL}}}
			st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
			st.claims["p1"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: domain.PhoneReasonStormLimited}
			st.fbSources = map[string]domain.PhoneFallbackSource{"child-1": c.src}
			d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
			if c.base != "" {
				d.WithPhoneFallbackLinks(func() string { return c.base })
			}
			if _, err := d.RetryDuePhoneCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			bodies := hook.all()
			if len(bodies) != 1 {
				t.Fatalf("%d posts; want one", len(bodies))
			}
			if !c.webhook {
				if got := textOf(t, bodies[0]); got != c.wantText {
					t.Fatalf("text %q\nwant %q", got, c.wantText)
				}
				return
			}
			_, wantBody, _, err := renderTransition(st.fakeStore.byID["fb"], mon, false, c.wantText)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(bodies[0], &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(wantBody, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) || got["event"] != c.wantEvent {
				t.Fatalf("body %s\nwant %s", bodies[0], wantBody)
			}
		})
	}

	t.Run("source unreadable", func(t *testing.T) {
		target := voiceTarget("v1", "u1", numA)
		target.FallbackChannelID, target.FallbackLive = "fb", true
		st := newPhoneStore(target)
		st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
		st.claims["p1"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: domain.PhoneReasonStormLimited}
		st.fbSourceErr = errors.New("planted")
		_, err := New(st, nil).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger()).
			RetryDuePhoneCalls(context.Background())
		if err == nil || !strings.Contains(err.Error(), "planted") {
			t.Fatalf("err %v; want the source's error", err)
		}
		if len(st.fbClaims) != 0 {
			t.Fatalf("claims %+v; want none: the sweep takes the row later", st.fbClaims)
		}
	})
}

// The sweep (L15, O2): one FINAL message per event and fallback — the event's rows that name the same
// fallback share it — and a voice retry's row alone; each message rendered from its row's source; the
// count is the rows judged; an unreadable list is the pass's error; nothing due, nothing read.
func TestSweepPhoneFallbacks(t *testing.T) {
	var slack posted
	srv := slack.server(t)
	st := newPhoneStore()
	slackFallback(st, srv.URL)
	rows := []struct{ id, ch, reason string }{
		{"e1-a", "a", domain.PhoneReasonStormLimited}, {"e1-b", "b", domain.PhoneReasonQuotaExceeded},
		{"e1-c", "c", domain.PhoneReasonOutcomeUnknown}, {"r1", "d", domain.PhoneReasonOutcomeUnknown},
		{"r2", "e", domain.PhoneReasonProviderRejected},
	}
	for _, r := range rows {
		st.deliveryCh[r.id] = r.ch
		st.setRowReason(r.ch, r.reason)
	}
	st.fbDue = []domain.PhoneFallbackDue{
		{ID: "e1-a", ProjectID: "p1", ChannelID: "a", OutboxEventID: "e1", FallbackChannelID: "fb", FallbackLive: true},
		{ID: "e1-b", ProjectID: "p1", ChannelID: "b", OutboxEventID: "e1", FallbackChannelID: "fb", FallbackLive: true},
		{ID: "e1-c", ProjectID: "p1", ChannelID: "c", OutboxEventID: "e1", FallbackChannelID: "", FallbackLive: false},
		{ID: "r1", ProjectID: "p1", ChannelID: "d", FallbackChannelID: "fb", FallbackLive: true},
		{ID: "r2", ProjectID: "p1", ChannelID: "e", FallbackChannelID: "fb", FallbackLive: true},
	}
	src := stepSource(t)
	st.fbSources = map[string]domain.PhoneFallbackSource{"e1-a": src, "e1-b": src, "e1-c": src, "r1": src,
		"r2": {IncidentRef: "X7K2P9QM"}}
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger()).
		WithPhoneFallbackLinks(func() string { return "https://cerbix.example" })
	n, err := d.SweepPhoneFallbacks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("SweepPhoneFallbacks = %d; want the five rows judged", n)
	}
	var got []string
	for _, c := range st.fbClaims {
		if !c.Final || c.OutboxEventID != "" || len(c.ChannelIDs) != 0 || c.ProjectID != "p1" {
			t.Fatalf("claim %+v; want a final claim by row ids", c)
		}
		ids := append([]string(nil), c.DeliveryIDs...)
		sort.Strings(ids)
		got = append(got, c.FallbackChannelID+":"+strings.Join(ids, ","))
	}
	sort.Strings(got)
	if want := []string{":e1-c", "fb:e1-a,e1-b", "fb:r1", "fb:r2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claims %v; want %v", got, want)
	}
	texts := map[string]bool{}
	for _, b := range slack.all() {
		texts[textOf(t, b)] = true
	}
	lines := func(entries ...telephony.FallbackEntry) []string { return telephony.FallbackLines(entries) }
	want := map[string]bool{
		strings.Join(append(lines(telephony.FallbackEntry{ChannelName: "name a", ChannelID: "a", Reason: domain.PhoneReasonStormLimited},
			telephony.FallbackEntry{ChannelName: "name b", ChannelID: "b", Reason: domain.PhoneReasonQuotaExceeded}), fbStep.Message()), "\n"): true,
		strings.Join(append(lines(telephony.FallbackEntry{ChannelName: "name d", ChannelID: "d", Reason: domain.PhoneReasonOutcomeUnknown}),
			fbStep.Message()), "\n"): true,
		strings.Join(append(lines(telephony.FallbackEntry{ChannelName: "name e", ChannelID: "e", Reason: domain.PhoneReasonProviderRejected}),
			"https://cerbix.example/i/X7K2P9QM"), "\n"): true,
	}
	if !reflect.DeepEqual(texts, want) {
		t.Fatalf("messages %v\nwant %v", texts, want)
	}

	// Nothing due: nothing claimed, nothing read.
	st2 := newPhoneStore()
	st2.fbSourceErr = errors.New("must not be read")
	if n, err := New(st2, nil).WithPhone(st2, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger()).
		SweepPhoneFallbacks(context.Background()); n != 0 || err != nil || len(st2.fbClaims) != 0 {
		t.Fatalf("nothing due: %d %v %+v", n, err, st2.fbClaims)
	}
	// An unreadable list is the pass's error; without WithPhone there is nothing to sweep.
	st2.fbDueErr = errors.New("planted")
	if _, err := New(st2, nil).WithPhone(st2, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger()).
		SweepPhoneFallbacks(context.Background()); err == nil {
		t.Fatal("an unreadable list was not an error")
	}
	if n, err := New(st2, nil).SweepPhoneFallbacks(context.Background()); n != 0 || err != nil {
		t.Fatalf("unwired: %d %v", n, err)
	}
}

// sweepOne is a store with one due retry row "r1" of channel "a" handed over storm_limited, naming the
// fallback fb (of type typ, posting to url).
func sweepOne(t *testing.T, typ domain.ChannelType, url string) *phoneStore {
	t.Helper()
	st := newPhoneStore()
	cfg := map[string]string{"url": url}
	if typ == domain.ChannelEmail {
		cfg = map[string]string{"smtp_host": "mail.example", "smtp_port": "25", "from": "cerbix@example.com", "to": "ops@example.com"}
	}
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: typ, Name: "team",
		Enabled: true, Config: cfg}}
	st.deliveryCh["r1"] = "a"
	st.setRowReason("a", domain.PhoneReasonStormLimited)
	st.fbDue = []domain.PhoneFallbackDue{{ID: "r1", ProjectID: "p1", ChannelID: "a", FallbackChannelID: "fb", FallbackLive: true}}
	st.fbSources = map[string]domain.PhoneFallbackSource{"r1": stepSource(t)}
	return st
}

// T8 review (major, b): a final message is not started without the time its channel needs — 10 s for a
// post, 40 s for an email (a 10 s dial and a 30 s session) — and a group skipped so is not claimed: its
// rows stay due. With the time, an email fallback is delivered.
func TestSweepNeedsTheChannelsTime(t *testing.T) {
	var mails int
	orig := sendMailFunc
	sendMailFunc = func(context.Context, string, smtp.Auth, string, []string, []byte) error { mails++; return nil }
	t.Cleanup(func() { sendMailFunc = orig })
	var slack posted
	srv := slack.server(t)
	for _, c := range []struct {
		name   string
		typ    domain.ChannelType
		left   time.Duration
		posted bool
	}{
		{"webhook with 5 s left", domain.ChannelSlack, 5 * time.Second, false},
		{"webhook with 12 s left", domain.ChannelSlack, 12 * time.Second, true},
		{"email with 30 s left", domain.ChannelEmail, 30 * time.Second, false},
		{"email with 45 s left", domain.ChannelEmail, 45 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			mails = 0
			before := len(slack.all())
			st := sweepOne(t, c.typ, srv.URL)
			d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
			ctx, cancel := context.WithTimeout(context.Background(), c.left)
			defer cancel()
			n, err := d.SweepPhoneFallbacks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			sent := mails + len(slack.all()) - before
			if !c.posted {
				if n != 0 || sent != 0 || len(st.fbClaims) != 0 {
					t.Fatalf("judged %d, sent %d, claims %+v; want the group skipped, unclaimed", n, sent, st.fbClaims)
				}
				return
			}
			if n != 1 || sent != 1 || len(st.fbFinished) != 1 || !st.fbFinished[0].delivered {
				t.Fatalf("judged %d, sent %d, outcomes %+v; want it delivered", n, sent, st.fbFinished)
			}
		})
	}
}

// T8 review (major, a): a final message cut short by the sender's own deadline or step-down — not
// refused by the channel — is not spent: its rows are given back unjudged, due on the next pass. A
// channel's own refusal under the same pass stays a final failure.
func TestFinalFallbackCutShortIsReleased(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel() // the leader steps down while the post is in flight
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second): // the client has gone; the server may not have noticed
		}
	}))
	t.Cleanup(srv.Close)
	st := sweepOne(t, domain.ChannelSlack, srv.URL)
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	if _, err := d.SweepPhoneFallbacks(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(st.fbFinished) != 0 || !reflect.DeepEqual(st.fbReleased, []string{"a"}) || st.fbStatus["a"] != "" {
		t.Fatalf("outcomes %+v, released %v, status %q; want the row given back unjudged", st.fbFinished, st.fbReleased, st.fbStatus["a"])
	}

	var refusing posted
	refusing.status = http.StatusInternalServerError
	srv2 := refusing.server(t)
	st = sweepOne(t, domain.ChannelSlack, srv2.URL)
	d = New(st, srv2.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	if _, err := d.SweepPhoneFallbacks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(st.fbReleased) != 0 || len(st.fbFinished) != 1 || st.fbFinished[0].delivered {
		t.Fatalf("released %v, outcomes %+v; want the channel's refusal recorded, final", st.fbReleased, st.fbFinished)
	}
}

// T8 review (major): the retry pass's hand-over does not spend a row because the call took the pass's
// time — without the channel's time left it is not started, and the leader's sweep takes the row. The
// pass has the time of a claim (phoneRetryClaimNeeds, code review P3-4) and not that of an email.
func TestRetryHandOverNeedsTheChannelsTime(t *testing.T) {
	var mails int
	orig := sendMailFunc
	sendMailFunc = func(context.Context, string, smtp.Auth, string, []string, []byte) error { mails++; return nil }
	t.Cleanup(func() { sendMailFunc = orig })
	target := voiceTarget("v1", "u1", numA)
	target.FallbackChannelID, target.FallbackLive = "fb", true
	st := newPhoneStore(target)
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelEmail,
		Name: "team", Enabled: true, Config: map[string]string{"smtp_host": "mail.example", "smtp_port": "25",
			"from": "cerbix@example.com", "to": "ops@example.com"}}}
	st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
	st.claims["p1"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1", Reason: domain.PhoneReasonStormLimited}
	st.fbSources = map[string]domain.PhoneFallbackSource{"child-1": stepSource(t)}
	d := New(st, nil).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	left := (phoneRetryClaimNeeds + phoneFallbackMailBudget) / 2
	if left < phoneRetryClaimNeeds+time.Second || left > phoneFallbackMailBudget-time.Second {
		t.Fatalf("no room between a claim's %s and a mail's %s", phoneRetryClaimNeeds, phoneFallbackMailBudget)
	}
	ctx, cancel := context.WithTimeout(context.Background(), left)
	defer cancel()
	if n, err := d.RetryDuePhoneCalls(ctx); err != nil || n != 1 || len(st.claimed) != 1 {
		t.Fatalf("retry pass: %d %v, claims %+v; want the parent claimed and closed", n, err, st.claimed)
	}
	if len(st.fbClaims) != 0 || mails != 0 {
		t.Fatalf("claims %+v, %d mails; want the hand-over left to the sweep", st.fbClaims, mails)
	}
}

// FR-041c code review P2-3, §5.4, §6.3: the pass that closes a voice retry has the time its slowest
// fallback needs. Within the leader's bound of one retry pass (domain.PhoneRetryPassTimeout), a retry
// closed by an obstacle — or refused by the provider when called — hands its row to an email fallback in
// that same pass: the mail is sent and the row records `delivered`. A bound below the mail's budget
// would leave every such mail to the sweep, minutes later.
func TestRetryPassHasTheTimeOfAnEmailFallback(t *testing.T) {
	// The slowest parent, every bounded step before its mail starts (the fake provider and store answer
	// at once, so the run below cannot show them): the reads and the claim, then the call
	// (phoneRetryClaimNeeds); the call's record; the fallback's source read; the fallback channel's read
	// and its claim, under one record timer; then the mail. Its final record has a context of its own.
	slowest := phoneRetryClaimNeeds + phoneRecordTimeout + phoneRecordTimeout + phoneRecordTimeout + phoneFallbackMailBudget
	if slowest != 65*time.Second {
		t.Fatalf("the slowest parent takes %s; domain.PhoneRetryPassTimeout's comment says 65 s", slowest)
	}
	if domain.PhoneRetryPassTimeout < slowest {
		t.Fatalf("a retry pass of %s; its slowest parent takes %s", domain.PhoneRetryPassTimeout, slowest)
	}
	cases := []struct {
		reason string
		claim  domain.PhoneRetryClaim
		answer *telephony.Result
	}{
		{domain.PhoneReasonQuietHoursDeferred, domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1",
			Reason: domain.PhoneReasonQuietHoursDeferred}, nil},
		{domain.PhoneReasonStormLimited, domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1",
			Reason: domain.PhoneReasonStormLimited, Notes: []string{domain.PhoneNoteStormPerNumber}}, nil},
		{domain.PhoneReasonQuotaExceeded, domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1",
			Reason: domain.PhoneReasonQuotaExceeded, Notes: []string{domain.PhoneNoteQuotaInstance}}, nil},
		{domain.PhoneReasonProviderRejected, proceedClaim("child-1"),
			&telephony.Result{Outcome: telephony.Rejected, HTTPStatus: 400, Code: "13224"}},
	}
	for _, c := range cases {
		t.Run(c.reason, func(t *testing.T) {
			var mails []string
			orig := sendMailFunc
			sendMailFunc = func(_ context.Context, _ string, _ smtp.Auth, _ string, _ []string, msg []byte) error {
				mails = append(mails, string(msg))
				return nil
			}
			t.Cleanup(func() { sendMailFunc = orig })
			target := voiceTarget("v1", "u1", numA)
			target.FallbackChannelID, target.FallbackLive = "fb", true
			st := newPhoneStore(target)
			st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelEmail,
				Name: "team", Enabled: true, Config: map[string]string{"smtp_host": "mail.example", "smtp_port": "25",
					"from": "cerbix@example.com", "to": "ops@example.com"}}}
			st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1", ProjectID: "p1"}}
			st.claims["p1"] = c.claim
			st.fbSources = map[string]domain.PhoneFallbackSource{"child-1": stepSource(t)}
			p := telephony.NewFakeProvider()
			if c.answer != nil {
				p.ScriptCall(*c.answer)
			}
			d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())
			ctx, cancel := context.WithTimeout(context.Background(), domain.PhoneRetryPassTimeout)
			defer cancel()
			if n, err := d.RetryDuePhoneCalls(ctx); err != nil || n != 1 {
				t.Fatalf("retry pass: %d %v; want the one child, no error", n, err)
			}
			if len(mails) != 1 || !strings.Contains(mails[0], "Not phoned") {
				t.Fatalf("%d mails %q; want the fallback mailed in the pass that closed the retry", len(mails), mails)
			}
			if len(st.fbClaims) != 1 || !st.fbClaims[0].Final || len(st.fbFinished) != 1 || !st.fbFinished[0].delivered ||
				st.fbStatus["v1"] != domain.PhoneFallbackDelivered {
				t.Fatalf("claims %+v, outcomes %+v, fallback_status %q; want the child's fallback delivered",
					st.fbClaims, st.fbFinished, st.fbStatus["v1"])
			}
		})
	}
}
