package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/smtp"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §6.3 — DeliverPhone hands the rows that were not phoned to their channel's fallback: which
// rows are handed over (the seven reasons; never provider_unreachable, not_deliverable, a phoned row or
// a row another sender closed), one message per fallback channel with the lines of §6.3 and then the
// event's ordinary text byte for byte, its shape kept per channel type, D20's credit, and a failed or
// busy fallback failing the event. The claim itself is the store's (phone_fallback_internal_test.go).

// numberProvider answers each request by its destination number (the channels of one event are
// delivered four at a time, so a script in call order would not say which channel got what).
type numberProvider struct {
	mu      sync.Mutex
	answers map[string]telephony.Result
	calls   []string
}

func (p *numberProvider) answer(to string) telephony.Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, to)
	if r, ok := p.answers[to]; ok {
		return r
	}
	return telephony.Result{Outcome: telephony.Sent, HTTPStatus: 201}
}
func (p *numberProvider) SendSMS(_ context.Context, to, _ string, _ telephony.SendOptions) telephony.Result {
	return p.answer(to)
}
func (p *numberProvider) PlaceCall(_ context.Context, to, _ string, _ telephony.SendOptions) telephony.Result {
	return p.answer(to)
}
func (p *numberProvider) SupportsVoice() bool                                { return true }
func (p *numberProvider) Name() string                                       { return "fake" }
func (p *numberProvider) SupportsInbound() bool                              { return false }
func (p *numberProvider) VerifyInbound(string, url.Values, http.Header) bool { return false }

// posted collects the bodies a text channel's endpoint received.
type posted struct {
	mu     sync.Mutex
	bodies [][]byte
	status int
}

func (p *posted) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.bodies = append(p.bodies, b)
		status := p.status
		p.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (p *posted) all() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.bodies...)
}

func fallbackTarget(id, number, fallback string) domain.PhoneTarget {
	t := smsTarget(id, number)
	t.FallbackChannelID, t.FallbackLive = fallback, fallback != ""
	return t
}

const fbText = "🔺 Escalation step 2 — payments-api is DOWN"

var fbEvent = domain.PhoneEventRef{OutboxEventID: "ev1", IncidentID: "inc1", Message: domain.AlertMessage(fbText)}

// Which rows are handed over, and to which message: every handed reason of the event's rows — a storm,
// quiet hours, a quota, a stale row this attempt closed, a provider's refusal, telephony off and voice
// unsupported for a channel its fallback keeps a route — goes to ONE message on the shared fallback,
// and nothing else does. Delivered counts the phoned channel and every channel the fallback took (D20);
// the error is the unreachable channel's alone.
func TestDeliverPhoneHandsOverToTheFallback(t *testing.T) {
	var slack posted
	srv := slack.server(t)
	viaOff := fallbackTarget("c-off", "+15550100010", "fb")
	viaOff.NotRouteReason, viaOff.ViaFallback = domain.DeliverableTelephonyDisabled, true
	viaVoice := voiceTarget("c-voice", "u1", "+15550100011")
	viaVoice.FallbackChannelID, viaVoice.FallbackLive = "fb", true
	viaVoice.NotRouteReason, viaVoice.ViaFallback = domain.DeliverableVoiceUnsupportedByProvider, true
	notDeliverable := fallbackTarget("c-nd", "", "fb")
	notDeliverable.NotRouteReason = domain.DeliverableNoVerifiedNumber
	targets := []domain.PhoneTarget{
		fallbackTarget("c-storm", "+15550100001", "fb"), fallbackTarget("c-quiet", "+15550100002", "fb"),
		fallbackTarget("c-quota", "+15550100003", "fb"), fallbackTarget("c-stale", "+15550100004", "fb"),
		fallbackTarget("c-rej", "+15550100005", "fb"), fallbackTarget("c-unreach", "+15550100006", "fb"),
		fallbackTarget("c-sent", "+15550100007", "fb"), fallbackTarget("c-closed", "+15550100008", "fb"),
		viaOff, viaVoice, notDeliverable,
	}
	st := newPhoneStore(targets...)
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelSlack,
		Name: "team", Enabled: true, Config: map[string]string{"url": srv.URL}}}
	st.reserveStatus["c-storm"] = domain.PhoneReservationStormLimited
	st.reserveStatus["c-quiet"] = domain.PhoneReservationQuietHoursDeferred
	st.reserveStatus["c-quota"] = domain.PhoneReservationQuotaExceeded
	st.reserveStatus["c-stale"] = domain.PhoneReservationClosedStale
	st.finishErr["c-closed"] = domain.ErrPhoneDeliveryClosed
	prov := &numberProvider{answers: map[string]telephony.Result{
		"+15550100005": {Outcome: telephony.Rejected, HTTPStatus: 400, Code: "21211"},
		"+15550100006": {Outcome: telephony.Unreachable, HTTPStatus: 503},
	}}
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(prov), nil, discardLogger())

	ctx, seen := domain.WithPhoneChannelsSeen(context.Background())
	var ids []string
	for _, tg := range targets {
		ids = append(ids, tg.ChannelID)
	}
	res, err := d.DeliverPhone(ctx, ids, stepAlert, fbEvent)
	if err == nil || !strings.Contains(err.Error(), "c-unreach") || strings.Count(err.Error(), "channel ") != 1 {
		t.Fatalf("err %v; want the unreachable channel's error alone", err)
	}
	if res.Delivered != 8 || res.Resolved != 10 {
		t.Fatalf("delivered %d resolved %d; want 8 (one phoned, seven by the fallback) of 10 routes", res.Delivered, res.Resolved)
	}
	if len(st.fbClaims) != 1 {
		t.Fatalf("claims %+v; want one, for the one fallback", st.fbClaims)
	}
	c := st.fbClaims[0]
	handed := append([]string(nil), c.ChannelIDs...)
	sort.Strings(handed)
	want := []string{"c-off", "c-quiet", "c-quota", "c-rej", "c-stale", "c-storm", "c-voice"}
	if !reflect.DeepEqual(handed, want) || c.FallbackChannelID != "fb" || !c.FallbackLive || c.OutboxEventID != "ev1" ||
		c.ProjectID != "p1" {
		t.Fatalf("claim %+v; want the seven handed channels of ev1 on fb", c)
	}
	bodies := slack.all()
	if len(bodies) != 1 {
		t.Fatalf("%d posts to the fallback; want ONE message", len(bodies))
	}
	var msg map[string]string
	if err := json.Unmarshal(bodies[0], &msg); err != nil {
		t.Fatal(err)
	}
	wantText := strings.Join([]string{
		`📵 Not phoned: quiet hours. Sent here as a fallback.`,
		`📵 Not phoned via "name c-off": phone alerts are off for this project. Sent here as its fallback.`,
		`📵 Not phoned via "name c-quota": the monthly phone quota is spent. Sent here as its fallback.`,
		`📵 Not phoned via "name c-rej": the provider refused the message. Sent here as its fallback.`,
		`📵 Possibly not phoned via "name c-stale": the provider did not confirm the message. Sent here as its fallback.`,
		`📵 Not phoned via "name c-storm": too many phone alerts in the last hour. Sent here as its fallback.`,
		`📵 Not phoned via "name c-voice": the provider in use cannot place calls. Sent here as its fallback.`,
		fbText,
	}, "\n")
	if len(msg) != 1 || msg["text"] != wantText {
		t.Fatalf("message %q\nwant text\n%s", bodies[0], wantText)
	}
	if len(st.fbFinished) != 1 || !st.fbFinished[0].delivered || len(st.fbFinished[0].channels) != 7 {
		t.Fatalf("outcomes %+v; want the seven rows delivered by the one message", st.fbFinished)
	}
	// The fallback's channel read is its own: it records nothing in the text half's collector.
	if seen.ReadCompleted() || len(seen.IDs()) != 0 {
		t.Fatalf("the fallback read went through the collector: completed %v ids %v", seen.ReadCompleted(), seen.IDs())
	}
}

// One message per fallback channel: two channels sharing one fallback are one message; a fallback the
// target read as not live, a phone channel read as the fallback and no fallback at all are claimed as
// unavailable and none — nothing posted for them.
func TestDeliverPhoneGroupsByFallback(t *testing.T) {
	var slack, other posted
	srvA, srvB := slack.server(t), other.server(t)
	notLive := fallbackTarget("c3", "+15550100003", "fb-off")
	notLive.FallbackLive = false
	targets := []domain.PhoneTarget{fallbackTarget("c1", "+15550100001", "fb"), fallbackTarget("c2", "+15550100002", "fb"),
		notLive, fallbackTarget("c4", "+15550100004", ""), fallbackTarget("c5", "+15550100005", "fb-phone"),
		fallbackTarget("c6", "+15550100006", "fb-2")}
	st := newPhoneStore(targets...)
	for _, tg := range targets {
		st.reserveStatus[tg.ChannelID] = domain.PhoneReservationStormLimited
	}
	st.fakeStore.byID = map[string]domain.NotificationChannel{
		"fb":       {ID: "fb", ProjectID: "p1", Type: domain.ChannelSlack, Enabled: true, Config: map[string]string{"url": srvA.URL}},
		"fb-2":     {ID: "fb-2", ProjectID: "p1", Type: domain.ChannelSlack, Enabled: true, Config: map[string]string{"url": srvB.URL}},
		"fb-phone": {ID: "fb-phone", ProjectID: "p1", Type: domain.ChannelSMS, Enabled: true},
	}
	d := New(st, nil).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	res, err := d.DeliverPhone(context.Background(), []string{"c1", "c2", "c3", "c4", "c5", "c6"}, stepAlert, fbEvent)
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 3 {
		t.Fatalf("delivered %d; want the three the two live fallbacks took", res.Delivered)
	}
	got := map[string]string{}
	for _, c := range st.fbClaims {
		chs := append([]string(nil), c.ChannelIDs...)
		sort.Strings(chs)
		got[c.FallbackChannelID] = strings.Join(chs, ",") + map[bool]string{true: " live", false: ""}[c.FallbackLive]
	}
	want := map[string]string{"fb": "c1,c2 live", "fb-off": "c3", "": "c4", "fb-phone": "c5", "fb-2": "c6 live"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("claims %v; want %v", got, want)
	}
	if n, m := len(slack.all()), len(other.all()); n != 1 || m != 1 {
		t.Fatalf("posts %d and %d; want one message on each live fallback", n, m)
	}
	for ch, status := range map[string]string{"c3": domain.PhoneFallbackUnavailable, "c4": domain.PhoneFallbackNone,
		"c5": domain.PhoneFallbackUnavailable, "c1": domain.PhoneFallbackDelivered, "c6": domain.PhoneFallbackDelivered} {
		if st.fbStatus[ch] != status {
			t.Errorf("%s: %q; want %q", ch, st.fbStatus[ch], status)
		}
	}
}

// §6.3 (revision 15) "At most ten lines": thirty-five phone channels of one event — thirty-two refused
// by the storm guard, three asleep — sharing ONE Telegram fallback produce one message whose reason
// block is the quiet-hours line first, then the first nine named lines in name order and `📵 … and 23
// more phone channels were not phoned.` (the 23 named channels cut; the quiet line is never among them),
// then the event's text; it fits Telegram's 4096 characters (counted as Telegram counts them, in UTF-16
// code units), where thirty-five lines of these names would not, and is sent once, every row credited.
func TestDeliverPhoneFallbackAtMostTenLines(t *testing.T) {
	var tgm posted
	srv := tgm.server(t)
	prevTelegram := telegramAPI
	telegramAPI = srv.URL
	t.Cleanup(func() { telegramAPI = prevTelegram })

	var targets []domain.PhoneTarget
	var ids []string
	st := newPhoneStore()
	for i := 1; i <= 35; i++ {
		// The fake names a channel "name <id>": a long id is a long name, as a person's channel may have.
		id := fmt.Sprintf("c%02d-the-on-call-phone-of-a-payments-platform-engineer", i)
		targets = append(targets, fallbackTarget(id, fmt.Sprintf("+155501001%02d", i), "fb"))
		ids = append(ids, id)
		st.reserveStatus[id] = domain.PhoneReservationStormLimited
		if i > 32 {
			st.reserveStatus[id] = domain.PhoneReservationQuietHoursDeferred
		}
	}
	st.targets = targets
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelTelegram,
		Name: "team", Enabled: true, Config: map[string]string{"bot_token": "x", "chat_id": "42"}}}
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())

	res, err := d.DeliverPhone(context.Background(), ids, stepAlert, fbEvent)
	if err != nil || res.Delivered != 35 || res.Resolved != 35 {
		t.Fatalf("res %+v err %v; want all 35 delivered by the one fallback message", res, err)
	}
	bodies := tgm.all()
	if len(bodies) != 1 || len(st.fbClaims) != 1 {
		t.Fatalf("%d posts, %d claims; want ONE message on the shared fallback", len(bodies), len(st.fbClaims))
	}
	var msg map[string]string
	if err := json.Unmarshal(bodies[0], &msg); err != nil {
		t.Fatal(err)
	}
	want := []string{telephony.FallbackQuietHoursLine}
	for i := 1; i <= 9; i++ {
		want = append(want, fmt.Sprintf(`📵 Not phoned via "name c%02d-the-on-call-phone-of-a-payments-platform-engineer": `+
			`too many phone alerts in the last hour. Sent here as its fallback.`, i))
	}
	want = append(want, "📵 … and 23 more phone channels were not phoned.", fbText)
	if got := strings.Split(msg["text"], "\n"); !reflect.DeepEqual(got, want) {
		t.Fatalf("text (%d lines):\n%s\nwant (%d lines):\n%s", len(got), msg["text"], len(want), strings.Join(want, "\n"))
	}
	if n := len(utf16.Encode([]rune(msg["text"]))); n > 4096 {
		t.Fatalf("text is %d UTF-16 code units; Telegram takes at most 4096", n)
	}
	if len(st.fbFinished) != 1 || !st.fbFinished[0].delivered || len(st.fbFinished[0].channels) != 35 {
		t.Fatalf("outcomes %+v; want the 35 rows delivered by the one message", st.fbFinished)
	}
}

// §6.3 (revision 15) "a `<name>` longer than 60 characters is cut to 60 and ends in `…`": ten phone
// channels whose names are 500 characters each, almost all of them an emoji — four bytes and two UTF-16
// code units a character, so the 59 runes each line keeps are near the worst case Telegram counts —
// sharing ONE Telegram fallback produce one message under Telegram's 4096 characters, counted in
// UTF-16 code units as Telegram counts them and in runes, where ten uncut names would not fit; it is
// sent once, every row credited, each name its first 59 runes and `…`.
func TestDeliverPhoneFallbackLongNamesFit(t *testing.T) {
	var tgm posted
	srv := tgm.server(t)
	prevTelegram := telegramAPI
	telegramAPI = srv.URL
	t.Cleanup(func() { telegramAPI = prevTelegram })

	var targets []domain.PhoneTarget
	var ids, names []string
	st := newPhoneStore()
	for i := 1; i <= 10; i++ {
		// The fake names a channel "name <id>": an id of 495 runes is a name of 500. The id's "cNN" is
		// within the kept 59 runes, so the cut names stay distinct and in order; the 51 runes after it
		// that the cut keeps are all emoji.
		id := fmt.Sprintf("c%02d", i) + strings.Repeat("🚨", 492)
		name := "name " + id
		if n := utf8.RuneCountInString(name); n != 500 {
			t.Fatalf("the test's name has %d runes; want 500", n)
		}
		targets = append(targets, fallbackTarget(id, fmt.Sprintf("+155501002%02d", i), "fb"))
		ids, names = append(ids, id), append(names, name)
		st.reserveStatus[id] = domain.PhoneReservationStormLimited
	}
	st.targets = targets
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelTelegram,
		Name: "team", Enabled: true, Config: map[string]string{"bot_token": "x", "chat_id": "42"}}}
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())

	res, err := d.DeliverPhone(context.Background(), ids, stepAlert, fbEvent)
	if err != nil || res.Delivered != 10 || res.Resolved != 10 {
		t.Fatalf("res %+v err %v; want all 10 delivered by the one fallback message", res, err)
	}
	bodies := tgm.all()
	if len(bodies) != 1 || len(st.fbClaims) != 1 {
		t.Fatalf("%d posts, %d claims; want ONE message on the shared fallback", len(bodies), len(st.fbClaims))
	}
	var msg map[string]string
	if err := json.Unmarshal(bodies[0], &msg); err != nil {
		t.Fatal(err)
	}
	text := msg["text"]
	if !utf8.ValidString(text) {
		t.Fatal("the message is not valid UTF-8")
	}
	n16 := len(utf16.Encode([]rune(text)))
	if n16 >= 4096 {
		t.Fatalf("text is %d UTF-16 code units; Telegram takes at most 4096", n16)
	}
	t.Logf("the message is %d UTF-16 code units, %d runes", n16, utf8.RuneCountInString(text))
	if n := utf8.RuneCountInString(text); n >= 4096 {
		t.Fatalf("text is %d runes; Telegram takes at most 4096", n)
	}
	var want []string
	for _, name := range names {
		kept := string([]rune(name)[:59])
		if strings.Count(kept, "🚨") != 51 {
			t.Fatalf("the kept name %q holds %d emoji; want 51", kept, strings.Count(kept, "🚨"))
		}
		want = append(want, `📵 Not phoned via "`+kept+`…": `+
			`too many phone alerts in the last hour. Sent here as its fallback.`)
	}
	want = append(want, fbText)
	if got := strings.Split(text, "\n"); !reflect.DeepEqual(got, want) {
		t.Fatalf("text (%d lines):\n%s\nwant (%d lines):\n%s", len(got), text, len(want), strings.Join(want, "\n"))
	}
	if len(st.fbFinished) != 1 || !st.fbFinished[0].delivered || len(st.fbFinished[0].channels) != 10 {
		t.Fatalf("outcomes %+v; want the 10 rows delivered by the one message", st.fbFinished)
	}
}

// A failed fallback fails the event; its retry — the rows final, nothing phoned again — redoes only the
// fallback, once; the attempt after a delivered one sends nothing and still counts it (D20). A busy
// claim (another sender's lease) fails the event with nothing sent. A spent budget reaches no fallback:
// `failed`, retried.
func TestDeliverPhoneFallbackFailureAndRetry(t *testing.T) {
	var slack posted
	srv := slack.server(t)
	tg := fallbackTarget("c1", "+15550100001", "fb")
	st := newPhoneStore(tg)
	st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": {ID: "fb", ProjectID: "p1", Type: domain.ChannelSlack,
		Enabled: true, Config: map[string]string{"url": srv.URL}}}
	st.reserveStatus["c1"] = domain.PhoneReservationQuotaExceeded
	prov := telephony.NewFakeProvider()
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(prov), nil, discardLogger())

	slack.status = http.StatusInternalServerError
	res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, fbEvent)
	if err == nil || res.Delivered != 0 || st.fbStatus["c1"] != domain.PhoneFallbackFailed {
		t.Fatalf("failed fallback: res %+v err %v status %q; want an error, nothing delivered, failed", res, err, st.fbStatus["c1"])
	}

	// The retry: the row is final (Existing), so nothing is reserved or phoned again; only the fallback.
	slack.status = http.StatusOK
	st.reserveStatus["c1"] = domain.PhoneReservationExisting
	st.existing["c1"] = domain.PhoneReasonQuotaExceeded
	res, err = d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, fbEvent)
	if err != nil || res.Delivered != 1 || st.fbStatus["c1"] != domain.PhoneFallbackDelivered {
		t.Fatalf("retry: res %+v err %v status %q", res, err, st.fbStatus["c1"])
	}
	if n := len(slack.all()); n != 2 {
		t.Fatalf("posts %d; want the failed one and its one redo", n)
	}
	if n := len(prov.Calls()); n != 0 {
		t.Fatalf("provider calls %d; want none: the phone part is not redone", n)
	}
	res, err = d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, fbEvent)
	if err != nil || res.Delivered != 1 || len(slack.all()) != 2 {
		t.Fatalf("after delivered: res %+v err %v posts %d; want it counted, nothing sent", res, err, len(slack.all()))
	}

	st.fbBusy = true
	st.fbStatus["c1"] = ""
	res, err = d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, fbEvent)
	if !errors.Is(err, domain.ErrPhoneFallbackInFlight) || res.Delivered != 0 || len(slack.all()) != 2 {
		t.Fatalf("busy: res %+v err %v posts %d; want ErrPhoneFallbackInFlight and nothing sent", res, err, len(slack.all()))
	}
	st.fbBusy = false

	spent, cancel := context.WithCancel(context.Background())
	cancel()
	res, err = d.DeliverPhone(spent, []string{"c1"}, stepAlert, fbEvent)
	if err == nil || res.Delivered != 0 || st.fbStatus["c1"] != domain.PhoneFallbackFailed || len(slack.all()) != 2 {
		t.Fatalf("spent budget: res %+v err %v status %q posts %d; want failed, retried, nothing sent",
			res, err, st.fbStatus["c1"], len(slack.all()))
	}
}

// The message keeps the shape of the event's ordinary message on every channel type: the same webhook
// keys and `event`, the lines only inside `text`; Slack and Telegram their text; an email the event's
// own subject, the lines opening its body — for each of the three message forms the outbox hands over.
func TestPhoneFallbackMessageShape(t *testing.T) {
	monitor := domain.Monitor{ID: "m1", ProjectID: "p1", Name: "payments-api"}
	recovery := &domain.RecoverySnapshot{Run: 3, Threshold: 3, FirstOK: time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)}
	forms := []struct {
		name string
		msg  *domain.EventMessage
		// ordinary delivers the same event to ch through the text path.
		ordinary func(d *Dispatcher, ch domain.NotificationChannel) error
	}{
		{"transition", domain.TransitionMessage(monitor, true, recovery), func(d *Dispatcher, _ domain.NotificationChannel) error {
			return d.Deliver(context.Background(), monitor, true, recovery)
		}},
		{"monitor alert", domain.MonitorAlertMessage(monitor, "🔥 burn"), func(d *Dispatcher, _ domain.NotificationChannel) error {
			return d.DeliverText(context.Background(), monitor, "🔥 burn")
		}},
		{"alert", domain.AlertMessage(fbText), func(d *Dispatcher, ch domain.NotificationChannel) error {
			return d.DeliverChannels(context.Background(), []string{ch.ID}, fbText)
		}},
	}
	line := `📵 Not phoned via "name c1": too many phone alerts in the last hour. Sent here as its fallback.`
	for _, f := range forms {
		for _, typ := range []domain.ChannelType{domain.ChannelWebhook, domain.ChannelSlack, domain.ChannelTelegram, domain.ChannelEmail} {
			t.Run(f.name+"/"+string(typ), func(t *testing.T) {
				var p posted
				srv := p.server(t)
				prevTelegram := telegramAPI
				telegramAPI = srv.URL
				t.Cleanup(func() { telegramAPI = prevTelegram })
				mails := captureMails(t)
				ch := domain.NotificationChannel{ID: "fb", ProjectID: "p1", Type: typ, Enabled: true,
					Config: map[string]string{"url": srv.URL, "bot_token": "x", "chat_id": "42",
						"smtp_host": "mail", "from": "cerbix@example.com", "to": "ops@example.com"}}

				// The ordinary message, as the event's own text channel of this type receives it.
				plain := New(&fakeStore{channels: []domain.NotificationChannel{ch}}, srv.Client())
				if err := f.ordinary(plain, ch); err != nil {
					t.Fatal(err)
				}
				tg := fallbackTarget("c1", "+15550100001", "fb")
				st := newPhoneStore(tg)
				st.fakeStore.byID = map[string]domain.NotificationChannel{"fb": ch}
				st.reserveStatus["c1"] = domain.PhoneReservationStormLimited
				d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
				ev := fbEvent
				ev.Message = f.msg
				if res, err := d.DeliverPhone(context.Background(), []string{"c1"}, stepAlert, ev); err != nil || res.Delivered != 1 {
					t.Fatalf("res %+v err %v", res, err)
				}

				if typ == domain.ChannelEmail {
					got := mails.all()
					if len(got) != 2 {
						t.Fatalf("%d mails; want the ordinary and the fallback", len(got))
					}
					if got[1].subject != got[0].subject {
						t.Fatalf("fallback subject %q; want the event's own %q", got[1].subject, got[0].subject)
					}
					if got[1].body != line+"\n"+got[0].body {
						t.Fatalf("fallback body %q; want the line, a line break, then %q", got[1].body, got[0].body)
					}
					return
				}
				bodies := p.all()
				if len(bodies) != 2 {
					t.Fatalf("%d posts; want the ordinary and the fallback", len(bodies))
				}
				var plainBody, fbBody map[string]any
				if err := json.Unmarshal(bodies[0], &plainBody); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(bodies[1], &fbBody); err != nil {
					t.Fatal(err)
				}
				if fbBody["text"] != line+"\n"+plainBody["text"].(string) {
					t.Fatalf("text %q; want the line, a line break, then %q", fbBody["text"], plainBody["text"])
				}
				delete(plainBody, "text")
				delete(fbBody, "text")
				if !reflect.DeepEqual(plainBody, fbBody) {
					t.Fatalf("fallback body %v; want every other key as the ordinary message has it: %v", fbBody, plainBody)
				}
			})
		}
	}
}

type capturedMail struct{ subject, body string }

type mailCapture struct {
	mu   sync.Mutex
	got  []capturedMail
	errs []error
}

func (m *mailCapture) all() []capturedMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]capturedMail(nil), m.got...)
}

// captureMails replaces the SMTP sender with one that parses each message into its decoded subject and
// body.
func captureMails(t *testing.T) *mailCapture {
	t.Helper()
	c := &mailCapture{}
	orig := sendMailFunc
	sendMailFunc = func(_ context.Context, _ string, _ smtp.Auth, _ string, _ []string, msg []byte) error {
		m, err := mail.ReadMessage(bytes.NewReader(msg))
		if err != nil {
			return err
		}
		subject, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
		if err != nil {
			return err
		}
		body, err := io.ReadAll(m.Body)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.got = append(c.got, capturedMail{subject: subject, body: strings.ReplaceAll(string(body), "\r\n", "\n")})
		c.mu.Unlock()
		return nil
	}
	t.Cleanup(func() { sendMailFunc = orig })
	return c
}
