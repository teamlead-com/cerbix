package scheduler

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.1, §9, O4, L11 — the leader's quota pass: every minute it publishes the instance's
// counters as cerbix_phone_instance_quota_used{kind}, claims the warnings due and mails each to its
// recipients after the claim (outside any transaction), counting warn_80 per 80 % warning; it claims
// nothing while mail cannot be sent; hourly it purges the counters of deleted projects; a deposed leader
// clears the gauge.

type quotaMail struct{ to, subject, body string }

type fakeQuotaMailer struct {
	mu      sync.Mutex
	enabled bool
	base    string
	sent    []quotaMail
	fail    error
}

func (m *fakeQuotaMailer) Enabled() bool   { return m.enabled }
func (m *fakeQuotaMailer) BaseURL() string { return m.base }
func (m *fakeQuotaMailer) SendContext(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, quotaMail{to, subject, body})
	return m.fail
}

type fakeQuotaSink struct {
	mu                   sync.Mutex
	sms, minutes         int64
	set, cleared, events []string
}

func (s *fakeQuotaSink) SetPhoneInstanceQuotaUsed(sms, minutes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sms, s.minutes = sms, minutes
	s.set = append(s.set, "set")
}
func (s *fakeQuotaSink) ClearPhoneInstanceQuotaUsed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleared = append(s.cleared, "cleared")
}
func (s *fakeQuotaSink) RecordPhoneQuotaEvent(scope, kind, event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, scope+"|"+kind+"|"+event)
}

var nov2026 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func TestPhoneQuotaPassMailsTheClaimedWarnings(t *testing.T) {
	fs := &fakeStore{quotaSMS: 830, quotaMinutes: 54, quotaWarnings: [][]domain.PhoneQuotaWarning{{
		{Scope: domain.PhoneQuotaScopeInstance, Kind: domain.PhoneQuotaSMSSegments, Level: 80, Used: 830, Limit: 1000,
			Month: nov2026, Recipients: []string{"admin@cerbix.example.com"}},
		{Scope: domain.PhoneQuotaScopeProject, ProjectID: "p1", ProjectName: "prod", Kind: domain.PhoneQuotaSMSSegments,
			Level: 80, Used: 160, Limit: 200, Month: nov2026, Recipients: []string{"dara@cerbix.example.com", "lee@cerbix.example.com"}},
		{Scope: domain.PhoneQuotaScopeInstance, Kind: domain.PhoneQuotaCallMinutes, Level: 100, Used: 120, Limit: 120,
			Month: nov2026, Recipients: []string{"admin@cerbix.example.com"}},
		{Scope: domain.PhoneQuotaScopeProject, ProjectID: "p2", ProjectName: "payments", OwnBlock: true,
			Kind: domain.PhoneQuotaCallMinutes, Level: 100, Used: 63, Limit: 60, Month: nov2026,
			Recipients: []string{"pat@cerbix.example.com"}},
	}}}
	mail := &fakeQuotaMailer{enabled: true, base: "https://cerbix.example.com"}
	sink := &fakeQuotaSink{}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, sink)
	var last phonePasses
	t0 := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	// The quota pass runs in its own loop (phoneQuotaLoop), first at once and then on every tick of its
	// own; the orphan purge stays on the leader's tick (runPhonePasses).
	ticks := make(chan time.Time)
	s.phoneQuotaTicks = ticks
	loopCtx, stopLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); s.phoneQuotaLoop(loopCtx) }()
	defer func() { stopLoop(); <-loopDone }()
	claims := func() int {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.quotaClaims
	}
	waitClaims := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); claims() < n && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		if got := claims(); got != n {
			t.Fatalf("claims %d, want %d", got, n)
		}
	}
	waitClaims(5)
	s.runPhonePasses(context.Background(), t0, &last)

	want := []quotaMail{
		{"admin@cerbix.example.com", "[cerbix] Phone alerts: 80 % of this month's SMS limit used",
			"This cerbix instance has used 830 of its 1,000 SMS segments for November 2026 (UTC).\n\n" +
				"When the limit is reached, alerts are not texted until 1 December, 00:00 UTC. Each one is recorded on its incident and goes to its channel's fallback channel, if it has one.\n\n" +
				"Change the limit: https://cerbix.example.com/settings?tab=telephony\n"},
		{"dara@cerbix.example.com", "[cerbix] Phone alerts: 80 % of this month's SMS limit used — project prod",
			"Project prod has used 160 of its 200 SMS segments for November 2026 (UTC).\n\n" +
				"When the limit is reached, this project's alerts are not texted until 1 December, 00:00 UTC. Each one is recorded on its incident and goes to its channel's fallback channel, if it has one.\n\n" +
				"See the limit and usage: https://cerbix.example.com/settings?tab=projecttelephony — the limit is set by a global admin, because this project uses the instance's provider.\n"},
		{"lee@cerbix.example.com", "[cerbix] Phone alerts: 80 % of this month's SMS limit used — project prod", ""},
		{"admin@cerbix.example.com", "[cerbix] Phone alerts: this month's call-minute limit is reached",
			"This cerbix instance has used 120 of its 120 call minutes for November 2026 (UTC).\n\n" +
				"Alerts are not called until 1 December, 00:00 UTC or a higher limit. Each one is recorded on its incident and goes to its channel's fallback channel, if it has one.\n\n" +
				"Change the limit: https://cerbix.example.com/settings?tab=telephony\n"},
		{"pat@cerbix.example.com", "[cerbix] Phone alerts: this month's call-minute limit is reached — project payments",
			"Project payments has used 63 of its 60 call minutes for November 2026 (UTC).\n\n" +
				"This project's alerts are not called until 1 December, 00:00 UTC or a higher limit. Each one is recorded on its incident and goes to its channel's fallback channel, if it has one.\n\n" +
				"Change the limit: https://cerbix.example.com/settings?tab=projecttelephony\n"},
	}
	if len(mail.sent) != len(want) {
		t.Fatalf("sent %d mails, want %d: %+v", len(mail.sent), len(want), mail.sent)
	}
	for i, w := range want {
		got := mail.sent[i]
		if got.to != w.to || got.subject != w.subject || (w.body != "" && got.body != w.body) {
			t.Fatalf("mail %d =\n%+v\nwant\n%+v", i, got, w)
		}
	}
	if mail.sent[2].body != mail.sent[1].body {
		t.Fatal("one warning's recipients got different mails")
	}
	if got := strings.Join(sink.events, ","); got != "instance|sms|warn_80,project|sms|warn_80" {
		t.Fatalf("quota events = %q; want warn_80 once per 80 %% warning, nothing for 100 %%", got)
	}
	if sink.sms != 830 || sink.minutes != 54 || len(sink.set) != 1 {
		t.Fatalf("gauge = %d/%d (%d sets)", sink.sms, sink.minutes, len(sink.set))
	}
	if atomic.LoadInt32(&fs.quotaPurges) != 1 {
		t.Fatal("the orphan purge did not run on the first pass")
	}

	// Until the loop's next tick nothing runs again, the leader's ticks included; on it the next claim
	// does; the purge is hourly.
	if got := claims(); got != 5 {
		t.Fatalf("claims of the first pass: %d, want one per warning and the one that found none", got)
	}
	s.runPhonePasses(context.Background(), t0.Add(30*time.Second), &last)
	s.runPhonePasses(context.Background(), t0.Add(time.Minute), &last)
	if got := claims(); got != 5 {
		t.Fatalf("claims after the leader's ticks, before the loop's: %d", got)
	}
	ticks <- t0.Add(time.Minute)
	waitClaims(6)
	if atomic.LoadInt32(&fs.quotaPurges) != 1 {
		t.Fatalf("after a minute: purges %d", fs.quotaPurges)
	}
	s.runPhonePasses(context.Background(), t0.Add(time.Hour), &last)
	if atomic.LoadInt32(&fs.quotaPurges) != 2 {
		t.Fatalf("after an hour: purges %d", fs.quotaPurges)
	}
}

// Mail that cannot be sent claims nothing: the warning stays due for when it can (a claim before a
// send that cannot happen would lose it for the month). A failed send is logged and not retried — the
// claim stands, once per month.
func TestPhoneQuotaPassClaimsNothingWithoutMail(t *testing.T) {
	fs := &fakeStore{}
	mail := &fakeQuotaMailer{enabled: false}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, &fakeQuotaSink{})
	s.runPhoneQuotaPass(context.Background())
	if fs.quotaClaims != 0 {
		t.Fatalf("claimed %d times with mail disabled", fs.quotaClaims)
	}

	fs = &fakeStore{quotaWarnings: [][]domain.PhoneQuotaWarning{{{Scope: domain.PhoneQuotaScopeInstance,
		Kind: domain.PhoneQuotaSMSSegments, Level: 100, Used: 5, Limit: 5, Month: nov2026, Recipients: []string{"a@x.example"}}}}}
	mail = &fakeQuotaMailer{enabled: true, fail: errors.New("smtp down")}
	s = New(fs, nil, testLogger()).WithPhoneQuota(mail, nil)
	s.runPhoneQuotaPass(context.Background())
	if fs.quotaHanded != 1 || len(mail.sent) != 1 {
		t.Fatalf("claimed %d, sends %d", fs.quotaHanded, len(mail.sent))
	}
	// Without a public base URL the line names the place instead of a link.
	if !strings.Contains(mail.sent[0].body, "Change the limit: Settings → Administration → Telephony") {
		t.Fatalf("body without a base URL:\n%s", mail.sent[0].body)
	}
}

// §9: the gauge is the leader's; a deposed leader clears it.
func TestPhoneQuotaGaugeClearedOnStepDown(t *testing.T) {
	sink := &fakeQuotaSink{}
	s := New(&fakeStore{}, nil, testLogger()).WithPhoneQuota(nil, sink)
	s.setLeaderState(false)
	if len(sink.cleared) != 1 {
		t.Fatalf("cleared %d times on step-down", len(sink.cleared))
	}
}

// slowQuotaMailer is SMTP that hangs: each send waits for its context to end.
type slowQuotaMailer struct {
	mu    sync.Mutex
	tries int
}

func (m *slowQuotaMailer) Enabled() bool   { return true }
func (m *slowQuotaMailer) BaseURL() string { return "" }
func (m *slowQuotaMailer) SendContext(ctx context.Context, _, _, _ string) error {
	m.mu.Lock()
	m.tries++
	m.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

// T6 review, minor 3: warnings are claimed one at a time, each sent before the next is claimed — a
// hung SMTP that eats the pass's budget loses at most the warning in hand, and the others stay due.
func TestPhoneQuotaPassClaimsOneWarningAtATime(t *testing.T) {
	w := func(kind string) domain.PhoneQuotaWarning {
		return domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeInstance, Kind: kind, Level: 100, Used: 5, Limit: 5,
			Month: nov2026, Recipients: []string{"a@x.example"}}
	}
	fs := &fakeStore{quotaWarnings: [][]domain.PhoneQuotaWarning{
		{w(domain.PhoneQuotaSMSSegments), w(domain.PhoneQuotaCallMinutes)}, {w(domain.PhoneQuotaCallMinutes)}}}
	mail := &slowQuotaMailer{}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	s.runPhoneQuotaPass(ctx)
	if fs.quotaHanded != 1 || mail.tries != 1 {
		t.Fatalf("a hung mail server: %d warnings claimed, %d sends tried; want 1 and 1", fs.quotaHanded, mail.tries)
	}
}

// pacedQuotaMailer is SMTP that accepts a send at once, or — for a recipient in slow — only once
// the moment `until` has passed, unless the send's context ends first. It records whom it accepted.
type pacedQuotaMailer struct {
	mu       sync.Mutex
	slow     map[string]bool
	until    time.Time
	accepted []string
}

func (m *pacedQuotaMailer) Enabled() bool   { return true }
func (m *pacedQuotaMailer) BaseURL() string { return "" }
func (m *pacedQuotaMailer) SendContext(ctx context.Context, to, _, _ string) error {
	if err := ctx.Err(); err != nil {
		return err // as internal/mailer: an ended context dials nothing
	}
	if m.slow[to] {
		select {
		case <-time.After(time.Until(m.until)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accepted = append(m.accepted, to)
	return nil
}

func (m *pacedQuotaMailer) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.accepted...)
}

// quotaTestBudget is the pass's budget in the budget tests; a slow send is accepted 100 ms after it.
const quotaTestBudget = 300 * time.Millisecond

// iter-0232 round 3 (P2-3): the pass's budget fits its recipients. A warning's recipients each have a
// send of their own bound, whatever is left of the pass's budget: a live leader whose recipient is
// accepted only after the budget ended loses neither it nor the recipients after it.
func TestAQuotaPassOutOfBudgetLosesNoRecipient(t *testing.T) {
	warning := domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeInstance, Kind: domain.PhoneQuotaSMSSegments,
		Level: 80, Used: 8, Limit: 10, Month: nov2026, Recipients: []string{"a@x.example", "b@x.example", "c@x.example"}}
	fs := &fakeStore{quotaWarnings: [][]domain.PhoneQuotaWarning{{warning}}}
	mail := &pacedQuotaMailer{slow: map[string]bool{"b@x.example": true}}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, nil)
	s.phoneQuotaClaimBudget = quotaTestBudget
	mail.until = time.Now().Add(quotaTestBudget + 100*time.Millisecond)
	s.runPhoneQuotaPass(context.Background())
	if got := mail.got(); len(got) != 3 {
		t.Fatalf("a warning whose second recipient is accepted after the pass's budget: sent to %v; want all three", got)
	}
	if len(fs.quotaReleased) != 0 {
		t.Fatalf("a live leader gave back %d claims; want none", len(fs.quotaReleased))
	}
}

// A claim is taken only while the pass's budget lives, and a claim taken is sent in full: the second
// warning, claimed in the budget and accepted only after it ended, reaches its recipient, and the
// third is not claimed.
func TestAQuotaPassOutOfBudgetLosesNoClaim(t *testing.T) {
	w := func(kind string, to string) domain.PhoneQuotaWarning {
		return domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeInstance, Kind: kind, Level: 100, Used: 5, Limit: 5,
			Month: nov2026, Recipients: []string{to}}
	}
	fs := &fakeStore{quotaWarnings: [][]domain.PhoneQuotaWarning{{
		w(domain.PhoneQuotaSMSSegments, "first@x.example"),
		w(domain.PhoneQuotaCallMinutes, "second@x.example"),
		w(domain.PhoneQuotaSMSSegments, "third@x.example"),
	}}}
	mail := &pacedQuotaMailer{slow: map[string]bool{"second@x.example": true}}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, nil)
	s.phoneQuotaClaimBudget = quotaTestBudget
	mail.until = time.Now().Add(quotaTestBudget + 100*time.Millisecond)
	s.runPhoneQuotaPass(context.Background())
	if got := mail.got(); len(got) != 2 || got[0] != "first@x.example" || got[1] != "second@x.example" {
		t.Fatalf("the second warning accepted only after the pass's budget ended: sent to %v; want first@ and second@", got)
	}
	if fs.quotaHanded != 2 {
		t.Fatalf("%d warnings claimed; want 2 — none after the budget ended", fs.quotaHanded)
	}
}

// windowQuotaMailer is SMTP for a stop in the middle of a warning: first's mail is accepted at once and
// stops the leader as it is; every other recipient's mail is answered only once all `rest` of them are
// in flight at once — a server slow to answer, though well within one mail's bound — or not at all
// when its context ends first. It records each of those sends' deadlines and whom it accepted.
type windowQuotaMailer struct {
	mu        sync.Mutex
	first     string
	stop      func()
	rest      int
	inFlight  int
	all       chan struct{}
	deadlines []time.Time
	accepted  []string
}

func (m *windowQuotaMailer) Enabled() bool   { return true }
func (m *windowQuotaMailer) BaseURL() string { return "" }
func (m *windowQuotaMailer) SendContext(ctx context.Context, to, _, _ string) error {
	if to == m.first {
		m.stop()
		m.mu.Lock()
		m.accepted = append(m.accepted, to)
		m.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d, _ := ctx.Deadline()
	m.mu.Lock()
	m.deadlines = append(m.deadlines, d)
	m.inFlight++
	if m.inFlight == m.rest {
		close(m.all)
	}
	m.mu.Unlock()
	select {
	case <-m.all:
	case <-ctx.Done():
		m.mu.Lock()
		m.inFlight--
		m.mu.Unlock()
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accepted = append(m.accepted, to)
	return nil
}

// iter-0232 round 4 (item 4): a stop after the first recipient accepted the warning sends it to the
// remaining recipients at once, all within ONE window of phoneQuotaMailTimeout — not one window per
// recipient, one after another, which held the loop's stop up to the recipients × 15 s. The server
// here answers each remaining mail only once all of them are in flight together: sent one at a time,
// none would be answered within its bound.
func TestAStopSendsTheRemainingRecipientsWithinOneWindow(t *testing.T) {
	rest := []string{"b@x.example", "c@x.example", "d@x.example"}
	warning := domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeInstance, Kind: domain.PhoneQuotaSMSSegments,
		Level: 80, Used: 8, Limit: 10, Month: nov2026, Recipients: append([]string{"a@x.example"}, rest...)}
	fs := &fakeStore{quotaWarnings: [][]domain.PhoneQuotaWarning{{warning}}}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	mail := &windowQuotaMailer{first: "a@x.example", stop: stop, rest: len(rest), all: make(chan struct{})}
	s := New(fs, nil, testLogger()).WithPhoneQuota(mail, nil)

	s.runPhoneQuotaPass(ctx)

	mail.mu.Lock()
	accepted, deadlines := append([]string(nil), mail.accepted...), append([]time.Time(nil), mail.deadlines...)
	mail.mu.Unlock()
	sort.Strings(accepted)
	if want := append([]string{"a@x.example"}, rest...); !reflect.DeepEqual(accepted, want) {
		t.Fatalf("a stop after a@ accepted the warning: accepted %v; want %v — the remaining recipients' mails "+
			"were not in flight at once", accepted, want)
	}
	if len(deadlines) != len(rest) {
		t.Fatalf("%d sends to the remaining recipients; want %d", len(deadlines), len(rest))
	}
	for _, d := range deadlines {
		if d.IsZero() || !d.Equal(deadlines[0]) {
			t.Fatalf("the remaining recipients' sends end at %v; want one window, one deadline for all", deadlines)
		}
	}
	if len(fs.quotaReleased) != 0 {
		t.Fatalf("a warning a@ received was given back %d times; want never", len(fs.quotaReleased))
	}
}
