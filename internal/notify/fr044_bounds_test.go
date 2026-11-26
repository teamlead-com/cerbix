package notify

// FR-044 / NFR-037 (docs/specs/func-alert-text-bounds.md): a name in an outbound text is cleaned and
// cut where the text is built (D4), and a finished text is bounded once more per channel (D5).

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/smtp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// fr044Sent is one request or mail a delivery made.
type fr044Sent struct {
	kind domain.ChannelType
	url  string
	body []byte // a post's body; a mail's whole message
}

// fr044Capture is a dispatcher whose posts and mails are recorded, never sent.
type fr044Capture struct {
	mu   sync.Mutex
	sent []fr044Sent
}

func (c *fr044Capture) take() []fr044Sent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.sent
	c.sent = nil
	return out
}

func fr044Channels() []domain.NotificationChannel {
	return []domain.NotificationChannel{
		{ID: "wh", Type: domain.ChannelWebhook, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": "https://hooks.example.test/w"}},
		{ID: "sl", Type: domain.ChannelSlack, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": "https://hooks.example.test/s"}},
		{ID: "tg", Type: domain.ChannelTelegram, Enabled: true, ProjectID: "p1", Config: map[string]string{"bot_token": "BOT", "chat_id": "42"}},
		{ID: "em", Type: domain.ChannelEmail, Enabled: true, ProjectID: "p1", Config: map[string]string{
			"smtp_host": "mail", "smtp_port": "1025", "from": "cerbix@example.com", "to": "ops@example.com"}},
	}
}

func newFR044Capture(t *testing.T) (*Dispatcher, *fr044Capture) {
	t.Helper()
	c := &fr044Capture{}
	client := &http.Client{Transport: fr044RoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		kind := domain.ChannelSlack
		switch {
		case strings.Contains(r.URL.Path, "/sendMessage"):
			kind = domain.ChannelTelegram
		case strings.HasSuffix(r.URL.Path, "/w"):
			kind = domain.ChannelWebhook
		}
		c.mu.Lock()
		c.sent = append(c.sent, fr044Sent{kind: kind, url: r.URL.String(), body: b})
		c.mu.Unlock()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	orig := sendMailFunc
	sendMailFunc = func(_ context.Context, _ string, _ smtp.Auth, _ string, _ []string, msg []byte) error {
		c.mu.Lock()
		c.sent = append(c.sent, fr044Sent{kind: domain.ChannelEmail, body: msg})
		c.mu.Unlock()
		return nil
	}
	t.Cleanup(func() { sendMailFunc = orig })
	return New(&fakeStore{channels: fr044Channels()}, client), c
}

// fr044Texts is what a reader sees of one send: the chat or webhook text, or a mail's decoded subject
// and body; and a webhook's `monitor` key when it has one.
type fr044Texts struct {
	kind          domain.ChannelType
	text, subject string
	monitor       *string
}

func fr044Read(t *testing.T, s fr044Sent) fr044Texts {
	t.Helper()
	out := fr044Texts{kind: s.kind}
	if s.kind == domain.ChannelEmail {
		m, err := mail.ReadMessage(bytes.NewReader(s.body))
		if err != nil {
			t.Fatalf("mail: %v", err)
		}
		subj, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
		if err != nil {
			t.Fatalf("subject: %v", err)
		}
		body, _ := io.ReadAll(m.Body)
		out.subject, out.text = subj, strings.TrimSuffix(string(body), "\r\n")
		return out
	}
	var m map[string]any
	if err := json.Unmarshal(s.body, &m); err != nil {
		t.Fatalf("%s body: %v", s.kind, err)
	}
	out.text, _ = m["text"].(string)
	if mon, ok := m["monitor"].(string); ok {
		out.monitor = &mon
	}
	return out
}

// fr044MaxRun is the longest run of r in s.
func fr044MaxRun(s string, r rune) int {
	best, cur := 0, 0
	for _, c := range s {
		if c == r {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}

// fr044Deliver sends an event's ordinary message as the outbox does (internal/outbox, FR-041c O1).
func fr044Deliver(t *testing.T, d *Dispatcher, msg *domain.EventMessage) {
	t.Helper()
	ctx := context.Background()
	var err error
	switch msg.Form {
	case domain.EventMessageTransition:
		err = d.Deliver(ctx, msg.Monitor, msg.Up, msg.Recovery)
	case domain.EventMessageMonitorAlert:
		err = d.DeliverText(ctx, msg.Monitor, msg.Text)
	default:
		_, err = d.DeliverChannelsReporting(ctx, []string{"wh", "sl", "tg", "em"}, msg.Text)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func fr044Payload(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fr044Events are the delivering outbox topics that render a text for chat, mail and webhook channels,
// each with every stored name set to name: monitor_transition (down, up, a recovery), slo_burn_alert,
// service_alert (both signals), escalation_step (a monitor's, a legacy one, a service's), sla_report and
// region_worker_alert. incident_event (project webhooks, subscriber mails) and subscriber_confirm are
// in internal/webhook, internal/subscribe and internal/api.
func fr044Events(t *testing.T, name string) map[string]func(*Dispatcher) {
	t.Helper()
	m := domain.Monitor{ID: "m1", ProjectID: "p1", Name: name}
	first := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	byTopic := func(topic string, payload any) func(*Dispatcher) {
		return func(d *Dispatcher) {
			msg, err := domain.OutboxEventMessage(topic, fr044Payload(t, payload), &m)
			if err != nil {
				t.Fatalf("%s: %v", topic, err)
			}
			fr044Deliver(t, d, msg)
		}
	}
	ids := []string{"wh", "sl", "tg", "em"}
	return map[string]func(*Dispatcher){
		"monitor_transition/down": byTopic(domain.TopicMonitorTransition, domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusUp, Cur: domain.StatusDown}),
		"monitor_transition/up_recovery": byTopic(domain.TopicMonitorTransition, domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusDown,
			Cur: domain.StatusUp, RecoveryRun: 3, RecoveryThreshold: 3, RecoveryFirstOK: &first}),
		"slo_burn_alert/firing": byTopic(domain.TopicSLOBurnAlert, domain.SLOBurnAlert{MonitorID: "m1", WindowSeconds: 3600,
			ShortWindowSeconds: 300, Objective: 99.9, BurnRate: 14.4, Threshold: 14.4, Firing: true, Severity: domain.BurnSeverityPage}),
		"slo_burn_alert/clear": byTopic(domain.TopicSLOBurnAlert, domain.SLOBurnAlert{MonitorID: "m1", WindowSeconds: 3600, BurnRate: 0.2}),
		"service_alert/health": byTopic(domain.TopicServiceAlert, domain.ServiceAlert{ServiceID: "s1", ServiceName: name,
			Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, ConfirmedOver: 3, Recipients: ids}),
		"service_alert/health_close": byTopic(domain.TopicServiceAlert, domain.ServiceAlert{ServiceID: "s1", ServiceName: name,
			Signal: domain.ServiceSignalHealth, CloseReason: domain.CloseRecovered, Recipients: ids}),
		"service_alert/burn": byTopic(domain.TopicServiceAlert, domain.ServiceAlert{ServiceID: "s1", ServiceName: name,
			Signal: domain.ServiceSignalBurn, Firing: true, Window: "30d", BurnRate: 14.4, Objective: 99.9, Recipients: ids}),
		"service_alert/burn_clear": byTopic(domain.TopicServiceAlert, domain.ServiceAlert{ServiceID: "s1", ServiceName: name,
			Signal: domain.ServiceSignalBurn, Window: "30d", Threshold: 14.4, CloseReason: domain.CloseRecovered, Recipients: ids}),
		"escalation_step/monitor": byTopic(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: "i1", MonitorID: "m1",
			MonitorName: name, SubjectName: name, Step: 1, ChannelIDs: ids}),
		"escalation_step/legacy_repeat": byTopic(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: "i1", MonitorID: "m1",
			MonitorName: name, Step: 2, Repeat: true, ChannelIDs: ids}),
		"escalation_step/service": byTopic(domain.TopicEscalationStep, domain.EscalationStepAlert{IncidentID: "i1", ServiceID: "s1",
			MonitorName: name, SubjectName: name, ChannelIDs: ids}),
		"sla_report": func(d *Dispatcher) {
			rep := domain.SLAReport{ProjectID: "p1", ProjectName: name, Windows: []domain.SLAReportWindow{{Window: "7d", UptimePercent: 99.9, Up: 999, Total: 1000}}}
			if err := d.DeliverProjectText(context.Background(), "p1", rep.Message()); err != nil {
				t.Fatal(err)
			}
		},
		"region_worker_alert": func(d *Dispatcher) {
			a := domain.RegionWorkerAlert{Region: "eu-west", ProjectID: "p1", MonitorCount: 3, Missing: true}
			if err := d.DeliverProjectText(context.Background(), "p1", a.Message()); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// fr044CheckBounds asserts D5 on one send: Telegram within 4,096 UTF-16 units, Slack and the webhook
// `text` within 4,000 characters, a mail's subject within 200.
func fr044CheckBounds(t *testing.T, key string, r fr044Texts) {
	t.Helper()
	switch r.kind {
	case domain.ChannelTelegram:
		if n := alerttext.UTF16Len(r.text); n > alerttext.TelegramMaxUTF16 {
			t.Errorf("%s: Telegram text is %d UTF-16 units", key, n)
		}
	case domain.ChannelSlack, domain.ChannelWebhook:
		if n := utf8.RuneCountInString(r.text); n > 4000 {
			t.Errorf("%s: %s text is %d characters", key, r.kind, n)
		}
	case domain.ChannelEmail:
		if n := utf8.RuneCountInString(r.subject); n > alerttext.MailSubjectMaxChars {
			t.Errorf("%s: mail subject is %d characters", key, n)
		}
	}
}

// TestFR044I3EveryTopicEveryChannel (I3, I6): every delivering outbox topic × every channel type, with
// a stored name of 100,000 characters: no text holds more than 120 characters of it (the name's first
// 119 and "…"), every text is within its channel's bound, and a webhook channel's `monitor` key
// carries the stored name whole.
func TestFR044I3EveryTopicEveryChannel(t *testing.T) {
	name := strings.Repeat("ж", 100000)
	for key, send := range fr044Events(t, name) {
		d, c := newFR044Capture(t)
		send(d)
		sent := c.take()
		if len(sent) != 4 {
			t.Fatalf("%s: %d sends, want one per channel type", key, len(sent))
		}
		for _, s := range sent {
			r := fr044Read(t, s)
			k := key + "/" + string(s.kind)
			fr044CheckBounds(t, k, r)
			if n := fr044MaxRun(r.text, 'ж'); n > alerttext.NameMax {
				t.Errorf("%s: the text holds %d characters of the name", k, n)
			}
			if n := fr044MaxRun(r.subject, 'ж'); n > alerttext.NameMax {
				t.Errorf("%s: the subject holds %d characters of the name", k, n)
			}
			if strings.Contains(r.text, "ж") && !strings.Contains(r.text, strings.Repeat("ж", 119)+"…") {
				t.Errorf("%s: the name is not its first 119 characters and …", k)
			}
			if r.monitor != nil && *r.monitor != name {
				t.Errorf("%s: the webhook's monitor key is not the stored name (%d characters)", k, utf8.RuneCountInString(*r.monitor))
			}
		}
	}
}

// TestFR044I3PhoneFallbackMessage (I3, D5): a phone channel's fallback message, every form, every
// fallback channel type, with the monitor's and the phone channels' names of 100,000 characters: the
// names are bounded, the reason lines are whole and first.
func TestFR044I3PhoneFallbackMessage(t *testing.T) {
	name := strings.Repeat("ж", 100000)
	m := domain.Monitor{ID: "m1", ProjectID: "p1", Name: name}
	var entries []telephony.FallbackEntry
	for i := 0; i < 12; i++ {
		entries = append(entries, telephony.FallbackEntry{ChannelName: name, ChannelID: string(rune('a' + i)), Reason: domain.PhoneReasonQuotaExceeded})
	}
	lines := telephony.FallbackLines(entries)
	head := strings.Join(lines, "\n")
	burn := domain.SLOBurnAlert{WindowSeconds: 3600, BurnRate: 20, Firing: true}
	step := domain.EscalationStepAlert{SubjectName: name, Step: 1}
	forms := map[string]*domain.EventMessage{
		"transition":    domain.TransitionMessage(m, false, nil),
		"monitor_alert": domain.BurnEventMessage(burn, m),
		"alert":         domain.EscalationStepEventMessage(step),
		"gone":          domain.GoneEventMessage("https://cerbix.example.com/i/X7K2P9QM"),
	}
	for key, msg := range forms {
		for _, ch := range fr044Channels() {
			d, c := newFR044Capture(t)
			if err := d.postPhoneFallback(context.Background(), ch, lines, msg); err != nil {
				t.Fatal(err)
			}
			sent := c.take()
			if len(sent) != 1 {
				t.Fatalf("%s/%s: %d sends", key, ch.Type, len(sent))
			}
			r := fr044Read(t, sent[0])
			k := key + "/" + string(ch.Type)
			fr044CheckBounds(t, k, r)
			if n := fr044MaxRun(r.text, 'ж'); n > alerttext.NameMax {
				t.Errorf("%s: the text holds %d characters of a name", k, n)
			}
			if !strings.HasPrefix(r.text, head) {
				t.Errorf("%s: the reason lines are not whole at the top", k)
			}
		}
	}
}

// TestFR044PhoneFallbackBoundedAsOneText (D5): a fallback message over its channel's bound loses the
// end of the event's text, never a reason line, and ends in "…".
func TestFR044PhoneFallbackBoundedAsOneText(t *testing.T) {
	lines := telephony.FallbackLines([]telephony.FallbackEntry{
		{ChannelName: "Alice", ChannelID: "a", Reason: domain.PhoneReasonQuotaExceeded},
		{ChannelName: "Bob", ChannelID: "b", Reason: domain.PhoneReasonStormLimited},
	})
	head := strings.Join(lines, "\n")
	long := domain.AlertMessage(strings.Repeat("x", 9000)) // a text that is long by itself, as a later one may be
	for _, ch := range fr044Channels()[:3] {
		d, c := newFR044Capture(t)
		if err := d.postPhoneFallback(context.Background(), ch, lines, long); err != nil {
			t.Fatal(err)
		}
		r := fr044Read(t, c.take()[0])
		fr044CheckBounds(t, string(ch.Type), r)
		if !strings.HasPrefix(r.text, head+"\nxxx") || !strings.HasSuffix(r.text, "x…") {
			t.Errorf("%s: not the lines whole, then the event text cut at its end: %q…%q", ch.Type, r.text[:80], r.text[len(r.text)-20:])
		}
	}
}

// fr044Renders are the four render functions of D5, each given the finished text.
func fr044Renders() map[string]func(domain.NotificationChannel, string) ([]byte, error) {
	m := domain.Monitor{ID: "m1", ProjectID: "p1", Name: "API"}
	return map[string]func(domain.NotificationChannel, string) ([]byte, error){
		"renderTransition": func(ch domain.NotificationChannel, text string) ([]byte, error) {
			_, b, _, err := renderTransition(ch, m, false, text)
			return b, err
		},
		"renderText": func(ch domain.NotificationChannel, text string) ([]byte, error) {
			_, b, _, err := renderText(ch, m, text)
			return b, err
		},
		"renderProjectText": func(ch domain.NotificationChannel, text string) ([]byte, error) {
			_, b, _, err := renderProjectText(ch, "p1", text)
			return b, err
		},
		"renderAlertText": func(ch domain.NotificationChannel, text string) ([]byte, error) {
			_, b, _, err := renderAlertText(ch, text)
			return b, err
		},
	}
}

// TestFR044I4BeltAlone (I4, D5): the belt by itself, in each of the four render functions — a Telegram
// text of 4,096 UTF-16 units passes, 4,097 is cut to 4,096 ending in "…", a four-byte character across
// the boundary is not split; the same at 4,000 characters for Slack and a webhook's `text`.
func TestFR044I4BeltAlone(t *testing.T) {
	chans := map[domain.ChannelType]domain.NotificationChannel{}
	for _, ch := range fr044Channels() {
		chans[ch.Type] = ch
	}
	cases := []struct {
		kind      domain.ChannelType
		in, want  string
		boundName string
	}{
		{domain.ChannelTelegram, strings.Repeat("a", 4096), strings.Repeat("a", 4096), "at"},
		{domain.ChannelTelegram, strings.Repeat("a", 4097), strings.Repeat("a", 4095) + "…", "over"},
		{domain.ChannelTelegram, strings.Repeat("a", 4094) + "😀", strings.Repeat("a", 4094) + "😀", "pair at"},
		{domain.ChannelTelegram, strings.Repeat("a", 4095) + "😀", strings.Repeat("a", 4095) + "…", "pair across"},
		{domain.ChannelTelegram, strings.Repeat("😀", 2048) + "b", strings.Repeat("😀", 2047) + "…", "pairs"},
		{domain.ChannelSlack, strings.Repeat("a", 4000), strings.Repeat("a", 4000), "at"},
		{domain.ChannelSlack, strings.Repeat("a", 4001), strings.Repeat("a", 3999) + "…", "over"},
		{domain.ChannelSlack, strings.Repeat("😀", 4000), strings.Repeat("😀", 4000), "four-byte at"},
		{domain.ChannelSlack, strings.Repeat("a", 3999) + "😀b", strings.Repeat("a", 3999) + "…", "four-byte across"},
		{domain.ChannelWebhook, strings.Repeat("a", 4000), strings.Repeat("a", 4000), "at"},
		{domain.ChannelWebhook, strings.Repeat("a", 4001), strings.Repeat("a", 3999) + "…", "over"},
		{domain.ChannelWebhook, strings.Repeat("😀", 4000), strings.Repeat("😀", 4000), "four-byte at"},
		{domain.ChannelWebhook, strings.Repeat("a", 3999) + "😀b", strings.Repeat("a", 3999) + "…", "four-byte across"},
	}
	for fn, render := range fr044Renders() {
		for _, c := range cases {
			body, err := render(chans[c.kind], c.in)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				t.Fatal(err)
			}
			if got, _ := m["text"].(string); got != c.want {
				t.Errorf("%s %s %s: text of %d characters / %d units, want %d / %d", fn, c.kind, c.boundName,
					utf8.RuneCountInString(got), alerttext.UTF16Len(got), utf8.RuneCountInString(c.want), alerttext.UTF16Len(c.want))
			}
		}
	}
}

// fr044RefusingStub answers 400 to a text over limit (measured by count) and 200 otherwise, counting
// both.
type fr044RefusingStub struct {
	mu                sync.Mutex
	accepted, refused int
	limit             int
	count             func(string) int
}

func (s *fr044RefusingStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		s.mu.Lock()
		defer s.mu.Unlock()
		if n := s.count(m["text"]); n == 0 || n > s.limit {
			s.refused++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: message is too long"}`))
			return
		}
		s.accepted++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFR044I4OneDeliveryEach (I4, §1): a Telegram stub that refuses a text over 4,096 UTF-16 units and
// a Slack stub that refuses one over 4,000 characters, both channels of one monitor named with 5,000
// emoji, one event of each text path: each stub gets ONE request and accepts it, and the delivery
// reports no error — so the outbox marks the event delivered and sends it to no channel again.
func TestFR044I4OneDeliveryEach(t *testing.T) {
	name := strings.Repeat("😀", 5000)
	m := domain.Monitor{ID: "m1", ProjectID: "p1", Name: name}
	sends := map[string]func(*Dispatcher) error{
		"transition": func(d *Dispatcher) error { return d.Deliver(context.Background(), m, false, nil) },
		"burn": func(d *Dispatcher) error {
			return d.DeliverText(context.Background(), m, domain.SLOBurnAlert{WindowSeconds: 3600, BurnRate: 20, Firing: true}.Message(name))
		},
		"step": func(d *Dispatcher) error {
			return d.DeliverChannels(context.Background(), []string{"tg", "sl"}, domain.EscalationStepAlert{SubjectName: name}.Message())
		},
		"service": func(d *Dispatcher) error {
			return d.DeliverChannels(context.Background(), []string{"tg", "sl"},
				domain.ServiceAlert{ServiceName: name, Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown}.Message())
		},
		"report": func(d *Dispatcher) error {
			return d.DeliverProjectText(context.Background(), "p1", domain.SLAReport{ProjectName: name}.Message())
		},
	}
	for key, send := range sends {
		tg := &fr044RefusingStub{limit: alerttext.TelegramMaxUTF16, count: alerttext.UTF16Len}
		sl := &fr044RefusingStub{limit: alerttext.SlackMaxChars, count: utf8.RuneCountInString}
		tgSrv, slSrv := tg.server(t), sl.server(t)
		origAPI := telegramAPI
		telegramAPI = tgSrv.URL
		chans := []domain.NotificationChannel{
			{ID: "tg", Type: domain.ChannelTelegram, Enabled: true, ProjectID: "p1", Config: map[string]string{"bot_token": "BOT", "chat_id": "42"}},
			{ID: "sl", Type: domain.ChannelSlack, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": slSrv.URL}},
		}
		err := send(New(&fakeStore{channels: chans}, nil))
		telegramAPI = origAPI
		if err != nil {
			t.Errorf("%s: the event fails and would be retried on every channel: %v", key, err)
		}
		if tg.accepted != 1 || tg.refused != 0 || sl.accepted != 1 || sl.refused != 0 {
			t.Errorf("%s: Telegram %d accepted / %d refused, Slack %d / %d; want one accepted request each",
				key, tg.accepted, tg.refused, sl.accepted, sl.refused)
		}
	}
}

// TestFR044I7OneLine (I7, D4): a name with a line feed, a carriage return, a tab, U+2028 and a
// zero-width space reads as one line in every chat, mail and webhook text — the breaks spaces, the
// zero-width space gone — and an emoji joined by U+200D is still one emoji.
func TestFR044I7OneLine(t *testing.T) {
	const family = "👨\u200D👩\u200D👧"
	name := "edge\nrouter\rwest\tside\u2028x\u200By " + family
	const cleaned = "edge router west side xy " + family
	for key, send := range fr044Events(t, name) {
		if key == "region_worker_alert" {
			continue // names a region only
		}
		d, c := newFR044Capture(t)
		send(d)
		for _, s := range c.take() {
			r := fr044Read(t, s)
			k := key + "/" + string(s.kind)
			for _, part := range []string{r.text, r.subject} {
				if part == "" {
					continue
				}
				if !strings.Contains(part, cleaned) {
					t.Errorf("%s: %q does not hold the name as one line %q", k, part, cleaned)
				}
				if strings.ContainsAny(part, "\r\t\u2028\u200B") {
					t.Errorf("%s: %q holds a character the name had to lose", k, part)
				}
				if key != "sla_report" && strings.Contains(part, "\n") {
					t.Errorf("%s: %q is not one line", k, part)
				}
			}
		}
	}
}

// fr044XMLParses reports whether s is well-formed XML.
func fr044XMLParses(s string) bool {
	dec := xml.NewDecoder(strings.NewReader(s))
	for {
		if _, err := dec.Token(); err == io.EOF {
			return true
		} else if err != nil {
			return false
		}
	}
}

// TestFR044I3SecondCall (I3, I8): the second call of an unanswered alert, its subject's and project's
// names of 100,000 characters: the call is placed, its XML parses and is at most 4,000 characters, each
// name at most 60, and nothing spoken was cut with "…".
func TestFR044I3SecondCall(t *testing.T) {
	st := newPhoneStore(voiceTarget("v1", "u1", numA))
	st.due = []domain.PhoneRetryDue{{ParentID: "p1", ChannelID: "v1"}}
	cl := proceedClaim("child-1")
	cl.SubjectName, cl.ProjectName = strings.Repeat("ж", 100000), strings.Repeat("щ", 100000)
	st.claims["p1"] = cl
	p := telephony.NewFakeProvider()
	if _, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger()).RetryDuePhoneCalls(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := p.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	body := calls[0].Body
	if n := utf8.RuneCountInString(body); n > alerttext.VoiceXMLMaxChars || !fr044XMLParses(body) {
		t.Fatalf("the call's XML is %d characters, parses %v", n, fr044XMLParses(body))
	}
	if fr044MaxRun(body, 'ж') > 60 || fr044MaxRun(body, 'щ') > 60 || strings.Contains(body, "…") {
		t.Fatalf("a name over 60 or a spoken …: %q", body[:200])
	}
}

// TestFR044I3FallbackSweep (I3): the leader's sweep hands a voice retry's row to a Slack fallback; the
// stored step names a monitor of 100,000 characters, the phone channel's id makes its name as long:
// the message is within Slack's bound and holds no name over its bound.
func TestFR044I3FallbackSweep(t *testing.T) {
	var slack posted
	srv := slack.server(t)
	st := newPhoneStore()
	slackFallback(st, srv.URL)
	long := strings.Repeat("ж", 100000)
	st.deliveryCh["r1"] = long
	st.setRowReason(long, domain.PhoneReasonStormLimited)
	st.fbDue = []domain.PhoneFallbackDue{{ID: "r1", ProjectID: "p1", ChannelID: long, FallbackChannelID: "fb", FallbackLive: true}}
	step := domain.EscalationStepAlert{IncidentID: "inc1", MonitorID: "m1", MonitorName: long, Step: 1, ChannelIDs: []string{long}}
	st.fbSources = map[string]domain.PhoneFallbackSource{"r1": {EventFound: true, Topic: domain.TopicEscalationStep,
		Payload: fr044Payload(t, step), IncidentRef: "X7K2P9QM"}}
	d := New(st, srv.Client()).WithPhone(st, enabledTelephony(telephony.NewFakeProvider()), nil, discardLogger())
	if _, err := d.SweepPhoneFallbacks(context.Background()); err != nil {
		t.Fatal(err)
	}
	bodies := slack.all()
	if len(bodies) != 1 {
		t.Fatalf("posted %d", len(bodies))
	}
	text := textOf(t, bodies[0])
	if n := utf8.RuneCountInString(text); n > alerttext.SlackMaxChars || fr044MaxRun(text, 'ж') > alerttext.NameMax {
		t.Fatalf("sweep message of %d characters, a name run of %d", n, fr044MaxRun(text, 'ж'))
	}
}
