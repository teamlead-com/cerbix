package notify

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041b §5.4, P8, R23–R25: the voice retry as the leader runs it — due parents, each target read
// before its claim, the claim committed (by the store) before the call, the call keyed to the CHILD
// row, the answer stored on the child, and every child row this pass wrote counted.

// proceedClaim is a claim the store committed as Proceed for child, user-bound, with a ladder and an
// active inbound path.
func proceedClaim(child string) domain.PhoneRetryClaim {
	return domain.PhoneRetryClaim{Status: domain.PhoneRetryProceed, ChildID: child,
		AlertKind: domain.PhoneAlertEscalationStep, Step: 2, SubjectName: "payments-api", ProjectName: "prod",
		IncidentRef: "X7K2P9QM", HasLadder: true, UserBound: true, Inbound: activeInbound()}
}

func TestRetryDuePhoneCallsPlacesOneCall(t *testing.T) {
	proceed := voiceTarget("v1", "u1", numA)
	proceed.Language = "tr-TR"
	st := newPhoneStore(proceed, voiceTarget("v2", "u2", numB), voiceTarget("v3", "u3", numC))
	st.due = []domain.PhoneRetryDue{
		{ParentID: "p-proceed", ChannelID: "v1"},
		{ParentID: "p-settled", ChannelID: "v2"},
		{ParentID: "p-taken", ChannelID: "v3"},
		{ParentID: "p-noinc", ChannelID: "v3"},
		{ParentID: "p-off", ChannelID: "v-disabled", ProjectID: "p1"}, // PhoneTargets no longer lists it
	}
	st.claims["p-proceed"] = proceedClaim("child-1")
	st.claims["p-settled"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-2",
		Reason: domain.PhoneReasonIncidentSettled}
	st.claims["p-taken"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryNotClaimed}
	st.claims["p-noinc"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryNoIncident}
	st.claims["p-off"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-5",
		Reason: domain.PhoneReasonNotDeliverable}
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	d := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger())

	n, err := d.RetryDuePhoneCalls(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("RetryDuePhoneCalls = %d; want the three child rows this pass wrote", n)
	}
	calls := p.Calls()
	if len(calls) != 1 {
		t.Fatalf("provider calls = %+v; want exactly the Proceed one", calls)
	}
	c := calls[0]
	in := activeInbound()
	want := telephony.RenderVoice(telephony.PhoneAlert{Kind: telephony.KindEscalationStep, Step: 2,
		SubjectName: "payments-api", ProjectName: "prod", IncidentRef: "X7K2P9QM",
		Keys: &telephony.VoiceKeys{GatherURL: in.GatherURL("child-1"), Snooze: true}}, "tr-TR")
	if c.Kind != "voice" || c.To != numA || c.Body != want {
		t.Fatalf("call = %+v; want %q to the parent's number", c, want)
	}
	if c.StatusCallback != in.StatusURL("child-1") || !strings.Contains(c.Body, "/voice/gather?d=child-1") {
		t.Fatalf("call callbacks = %q / %q; want the child's d", c.StatusCallback, c.Body)
	}
	if got := st.finished["v1"]; got.Reason != domain.PhoneReasonSent || got.Ref == "" {
		t.Fatalf("child finished %+v; want the provider's answer on it", got)
	}
	if len(st.finished) != 1 {
		t.Fatalf("finished %+v; want only the child that was called", st.finished)
	}
	// Each claim got the parent's channel as PhoneTargets read it — the zero target for a channel no
	// longer listed (the claim reads its verdict itself).
	byParent := map[string]domain.PhoneTarget{}
	for _, a := range st.claimed {
		byParent[a.parentID] = a.target
	}
	if len(st.claimed) != 5 || byParent["p-proceed"].Number != numA || byParent["p-settled"].ChannelID != "v2" ||
		byParent["p-off"] != (domain.PhoneTarget{}) {
		t.Fatalf("claims = %+v", st.claimed)
	}
	if m.deliveries["voice|fake|sent"] != 1 || m.deliveries["voice|twilio|incident_settled"] != 1 ||
		m.deliveries["voice|twilio|not_deliverable"] != 1 || len(m.deliveries) != 3 {
		t.Fatalf("metrics = %v; want every final child counted, incident_settled included", m.deliveries)
	}

	// A number channel's retry, or one with inbound not active, is part (a)'s call: no keys, no
	// callback when inactive.
	for _, c := range []struct {
		name  string
		claim func(*domain.PhoneRetryClaim)
		cb    bool
	}{
		{"number channel", func(c *domain.PhoneRetryClaim) { c.UserBound = false }, true},
		{"inbound inactive", func(c *domain.PhoneRetryClaim) { c.Inbound = domain.PhoneInboundRoute{} }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newPhoneStore(voiceTarget("v1", "u1", numA))
			st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}}
			cl := proceedClaim("child-1")
			c.claim(&cl)
			st.claims["p1"] = cl
			p := telephony.NewFakeProvider()
			if _, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger()).
				RetryDuePhoneCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := telephony.RenderVoice(telephony.PhoneAlert{Kind: telephony.KindEscalationStep, Step: 2,
				SubjectName: "payments-api", ProjectName: "prod", IncidentRef: "X7K2P9QM"}, "en-US")
			calls := p.Calls()
			wantCB := map[bool]string{true: activeInbound().StatusURL("child-1")}[c.cb]
			if len(calls) != 1 || calls[0].Body != want || calls[0].StatusCallback != wantCB {
				t.Fatalf("calls = %+v; want part (a)'s call with callback %q", calls, wantCB)
			}
		})
	}
}

// §6.2: a retry the storm guard closes is counted as a delivery's storm refusal is —
// cerbix_phone_quota_events_total{scope=storm,kind=voice,event=exceeded} — beside its row's reason.
func TestRetryDuePhoneCallsCountsTheStormGuard(t *testing.T) {
	st := newPhoneStore(voiceTarget("v1", "u1", numA))
	st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}}
	st.claims["p1"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-1",
		Reason: domain.PhoneReasonStormLimited, Notes: []string{domain.PhoneNoteStormPerNumber}}
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	n, err := New(st, nil).WithPhone(st, enabledTelephony(p), m, discardLogger()).RetryDuePhoneCalls(context.Background())
	if err != nil || n != 1 || len(p.Calls()) != 0 {
		t.Fatalf("RetryDuePhoneCalls = %d, %v, calls %d", n, err, len(p.Calls()))
	}
	if m.quota["storm|voice|exceeded"] != 1 || m.deliveries["voice|twilio|storm_limited"] != 1 {
		t.Fatalf("quota %v deliveries %v; want the storm refusal counted", m.quota, m.deliveries)
	}
}

// Without WithPhone there is nothing to read: no work, no error.
func TestRetryDuePhoneCallsUnwired(t *testing.T) {
	if n, err := New(&fakeStore{}, nil).RetryDuePhoneCalls(context.Background()); n != 0 || err != nil {
		t.Fatalf("RetryDuePhoneCalls = %d, %v", n, err)
	}
}

// P3: no number in any log line or the returned error, over every path of the pass that logs or
// fails.
func TestRetryDuePhoneCallsKeepsNumbersOutOfLogs(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	unreadable := voiceTarget("v5", "u5", "")
	unreadable.NumberErr = errors.New("store: open the number of phone channel v5: authentication failed")
	nums := []string{numA, numB, numC, "+905551110001"}
	st := newPhoneStore(voiceTarget("v1", "u1", nums[0]), voiceTarget("v2", "u2", nums[1]),
		voiceTarget("v3", "u3", nums[2]), voiceTarget("v4", "u4", nums[3]), unreadable)
	st.due = []domain.PhoneRetryDue{
		{ParentID: "p1", ChannelID: "v1"}, {ParentID: "p2", ChannelID: "v2"}, {ParentID: "p3", ChannelID: "v3"},
		{ParentID: "p4", ChannelID: "v4"}, {ParentID: "p5", ChannelID: "v5"},
	}
	st.claims["p1"] = proceedClaim("child-1") // rejected
	st.claims["p2"] = proceedClaim("child-2") // unreachable
	st.claims["p3"] = proceedClaim("child-3") // closed meanwhile
	st.claims["p4"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryClosed, ChildID: "child-4",
		Reason: domain.PhoneReasonStormLimited, Notes: []string{domain.PhoneNoteStormPerNumber}}
	st.claimErr["p5"] = errors.New("store: claim phone retry: authentication failed")
	st.finishErr["v3"] = domain.ErrPhoneDeliveryClosed
	p := &scriptedCalls{FakeProvider: telephony.NewFakeProvider(), results: map[string]telephony.Result{
		nums[0]: {Outcome: telephony.Rejected, HTTPStatus: 400, Code: "21211"},
		nums[1]: {Outcome: telephony.Unreachable, TransportClass: "connection refused"},
	}}
	_, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, logger).RetryDuePhoneCalls(context.Background())
	if err == nil {
		t.Fatal("a failed claim must be reported")
	}
	// A pass whose targets cannot be read, and one whose due list cannot be read.
	st2 := newPhoneStore()
	st2.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}}
	st2.targetsErr = errors.New("store: phone targets: boom")
	_, err2 := New(st2, nil).WithPhone(st2, enabledTelephony(p), nil, logger).RetryDuePhoneCalls(context.Background())
	if err2 == nil {
		t.Fatal("a failed target read must be reported")
	}

	if logs.Len() == 0 {
		t.Fatal("nothing was logged; the test would prove nothing")
	}
	out := logs.String() + err.Error() + err2.Error()
	for _, n := range nums {
		if strings.Contains(out, n[len(n)-7:]) {
			t.Fatalf("a number in the output:\n%s", out)
		}
	}
	for _, id := range []string{"child-1", "child-2", "child-3"} {
		if !strings.Contains(logs.String(), id) {
			t.Fatalf("no log line names %s:\n%s", id, logs.String())
		}
	}
}

// scriptedCalls answers calls per destination; every other number gets the fake's default.
type scriptedCalls struct {
	*telephony.FakeProvider
	results map[string]telephony.Result
}

func (s *scriptedCalls) PlaceCall(ctx context.Context, to, twiml string, opt telephony.SendOptions) telephony.Result {
	if r, ok := s.results[to]; ok {
		return r
	}
	return s.FakeProvider.PlaceCall(ctx, to, twiml, opt)
}

// §5.4 "Not later than 10 minutes": a retry the store abandoned — not placed 10 minutes after its
// retry_at, its number unreadable on every pass or no leader running — places no call, writes no
// child, is no error, counts cerbix_phone_voice_retries_total{result="abandoned"} once, and leaves one
// Warn line naming only the delivery: no number, no mask, no hash, and not the target's error.
func TestRetryDuePhoneCallsAbandonedPlacesNoCall(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	unreadable := voiceTarget("v1", "u1", "")
	unreadable.NumberErr = errors.New("store: open the number of phone channel v1: authentication failed")
	readable := voiceTarget("v2", "u2", numB)
	st := newPhoneStore(unreadable, readable)
	st.due = []domain.PhoneRetryDue{{ParentID: "p-unreadable", ChannelID: "v1"}, {ParentID: "p-late", ChannelID: "v2"}}
	st.claims["p-unreadable"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryAbandoned}
	st.claims["p-late"] = domain.PhoneRetryClaim{Status: domain.PhoneRetryAbandoned}
	p := telephony.NewFakeProvider()
	m := &phoneMetrics{}
	n, err := New(st, nil).WithPhone(st, enabledTelephony(p), m, logger).RetryDuePhoneCalls(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("RetryDuePhoneCalls = %d, %v; want no child written, no error", n, err)
	}
	if len(p.Calls()) != 0 || len(st.finished) != 0 {
		t.Fatalf("calls %+v finished %+v; want none", p.Calls(), st.finished)
	}
	if len(m.deliveries) != 0 || len(m.quota) != 0 {
		t.Fatalf("deliveries %v quota %v; an abandoned retry is no delivery row", m.deliveries, m.quota)
	}
	if m.retries["abandoned"] != 2 || len(m.retries) != 1 {
		t.Fatalf("voice retries %v; want abandoned counted once per abandoned retry", m.retries)
	}

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("log lines:\n%s\nwant exactly one per abandoned retry", logs.String())
	}
	for i, parent := range []string{"p-unreadable", "p-late"} {
		var found bool
		for _, l := range lines {
			if strings.Contains(l, `"delivery_id":"`+parent+`"`) {
				found = true
				if !strings.Contains(l, `"level":"WARN"`) {
					t.Fatalf("line %d is not a Warn: %s", i, l)
				}
			}
		}
		if !found {
			t.Fatalf("no log line names %s:\n%s", parent, logs.String())
		}
	}
	out := logs.String()
	for _, secret := range []string{numB[len(numB)-7:], domain.MaskPhone(numB), "authentication failed", "u1", "u2", "v1", "v2"} {
		if strings.Contains(out, secret) {
			t.Fatalf("the abandon line carries %q, more than the delivery id:\n%s", secret, out)
		}
	}
}

// FR-041c code review P3-4: a parent is claimed only while the pass has the time its call needs — the
// claim, then a call of phoneCallTimeout. A Proceed claim committed with less would have its call cut
// short, provider_unreachable, final for a retry: no second call and no fallback. Without that time
// the pass claims nothing and the parents stay due (DuePhoneRetries is a read; nothing marks them) for
// the next pass; with it, they are claimed and called.
func TestRetryDuePhoneCallsClaimsOnlyWithTheTimeOfACall(t *testing.T) {
	need := phoneCallTimeout + phoneRecordTimeout
	for _, c := range []struct {
		name  string
		left  time.Duration
		claim bool
	}{
		{"too little left", need - time.Second, false},
		{"enough left", need + 2*time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newPhoneStore(voiceTarget("v1", "u1", numA), voiceTarget("v2", "u2", numB))
			st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}, {ParentID: "p2", ChannelID: "v2"}}
			st.claims["p1"] = proceedClaim("child-1")
			st.claims["p2"] = proceedClaim("child-2")
			p := telephony.NewFakeProvider()
			d := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger())
			ctx, cancel := context.WithTimeout(context.Background(), c.left)
			defer cancel()
			n, err := d.RetryDuePhoneCalls(ctx)
			if err != nil {
				t.Fatalf("retry pass: %v", err)
			}
			if !c.claim {
				if n != 0 || len(st.claimed) != 0 || len(p.Calls()) != 0 {
					t.Fatalf("%s: %d children, claims %+v, %d calls; want nothing claimed", c.name, n, st.claimed, len(p.Calls()))
				}
				return
			}
			if n != 2 || len(st.claimed) != 2 || len(p.Calls()) != 2 {
				t.Fatalf("%s: %d children, claims %+v, %d calls; want both claimed and called", c.name, n, st.claimed, len(p.Calls()))
			}
		})
	}
}
