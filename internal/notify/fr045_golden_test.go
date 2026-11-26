package notify

// FR-045 I3 (spec §6, "a golden of the sends of a clean first attempt for every topic"): every text
// fan-out of internal/notify, at an attempt where every target accepts, makes the sends recorded in
// testdata/fr045_golden_notify.json — the same sends, in the same order, with the same bytes. The
// golden was captured with -update-fr045 from the tree BEFORE FR-045's first change (the spec's
// cac7f5a plus documents) and is never edited by hand.
//
// Order: Deliver, DeliverText and DeliverProjectText iterate a list the store returns ORDER BY
// created_at DESC, so their sends are compared in order. DeliverChannels and DeliverChannelsReporting
// iterate EnabledChannelsByIDs (`id = ANY($1)`, no ORDER BY), so their sends are compared as a set
// against the golden — and each run, forward and reversed, must send in the order the store gave.
//
// fr045GoldenRun is the seam for the record half of I3: it takes the context the fan-outs run on and
// returns every case's sends, so a test can put a recorder in that context and compare its records
// with the targets sent to.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/smtp"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var updateFR045 = flag.Bool("update-fr045", false,
	"rewrite testdata/fr045_golden_notify.json (the capture on the tree before FR-045 only)")

// fr045Send is one send as it left the process: an HTTP request, or one SMTP transaction.
type fr045Send struct {
	Target string            `json:"target"` // the channel id the send was made for
	Method string            `json:"method,omitempty"`
	URL    string            `json:"url,omitempty"`
	Header map[string]string `json:"header,omitempty"` // every header the code set on the request
	Body   string            `json:"body,omitempty"`
	Addr   string            `json:"addr,omitempty"` // mail: host:port
	From   string            `json:"from,omitempty"`
	To     []string          `json:"to,omitempty"`
	Msg    string            `json:"msg,omitempty"` // mail: the whole message as built
}

// fr045Result is one case of the golden.
type fr045Result struct {
	// Ordered: the store lists the targets in a stated order, and the sends are compared in order.
	Ordered  bool                    `json:"ordered"`
	Sends    []fr045Send             `json:"sends"`
	Delivery *domain.ChannelDelivery `json:"delivery,omitempty"` // DeliverChannelsReporting's answer
	// Given is the order of the channel ids the store returned at the run (phone channels included).
	Given []string `json:"-"`
}

// fr045Store lists the fixed channel set in its own order, or reversed.
type fr045Store struct {
	channels []domain.NotificationChannel
	reversed bool
	given    []string
}

func (f *fr045Store) list(keep func(domain.NotificationChannel) bool) []domain.NotificationChannel {
	var out []domain.NotificationChannel
	for _, ch := range f.channels {
		if keep(ch) {
			out = append(out, ch)
		}
	}
	if f.reversed {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	f.given = nil
	for _, ch := range out {
		f.given = append(f.given, ch.ID)
	}
	return out
}

func (f *fr045Store) ListEnabledChannelsForMonitor(_ context.Context, _ string) ([]domain.NotificationChannel, error) {
	return f.list(func(domain.NotificationChannel) bool { return true }), nil
}

func (f *fr045Store) ListEnabledChannelsByProject(_ context.Context, _ string) ([]domain.NotificationChannel, error) {
	return f.list(func(domain.NotificationChannel) bool { return true }), nil
}

func (f *fr045Store) EnabledChannelsByIDs(_ context.Context, ids []string) ([]domain.NotificationChannel, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	return f.list(func(ch domain.NotificationChannel) bool { return want[ch.ID] }), nil
}

// fr045Channels is the channel set of every case: a webhook, Slack, an SMS channel (the phone half's,
// which no text path sends to), Telegram, and a mail channel with two `to` addresses.
func fr045Channels() []domain.NotificationChannel {
	return []domain.NotificationChannel{
		{ID: "ch-webhook", Type: domain.ChannelWebhook, Enabled: true, ProjectID: "p1", Name: "hook",
			Config: map[string]string{"url": "https://hooks.example.test/cerbix"}},
		{ID: "ch-slack", Type: domain.ChannelSlack, Enabled: true, ProjectID: "p1", Name: "slack",
			Config: map[string]string{"url": "https://chat.example.test/services/T0/B0/x"}},
		{ID: "ch-sms", Type: domain.ChannelSMS, Enabled: true, ProjectID: "p1", Name: "pager",
			Recipient: domain.PhoneRecipientNumber},
		{ID: "ch-telegram", Type: domain.ChannelTelegram, Enabled: true, ProjectID: "p1", Name: "tg",
			Config: map[string]string{"bot_token": "123456:golden-token", "chat_id": "-100777"}},
		{ID: "ch-mail", Type: domain.ChannelEmail, Enabled: true, ProjectID: "p1", Name: "mail",
			Config: map[string]string{"smtp_host": "smtp.example.test", "smtp_port": "2525",
				"from": "cerbix@example.test", "to": "ops@example.test, oncall@example.test"}},
	}
}

type fr045RoundTrip func(*http.Request) (*http.Response, error)

func (f fr045RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fr045Case is one fan-out call of one topic.
type fr045Case struct {
	key     string
	ordered bool
	run     func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error)
}

func fr045Cases() []fr045Case {
	const name = `Payments "EU" API & <db>`
	mon := domain.Monitor{ID: "m1", ProjectID: "p1", Name: name}
	firstOK := time.Date(2026, 11, 25, 10, 4, 5, 0, time.UTC)
	at := time.Date(2026, 11, 25, 10, 9, 0, 0, time.UTC)
	transition := func(mt domain.MonitorTransition) func(context.Context, *Dispatcher) (*domain.ChannelDelivery, error) {
		return func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error) {
			msg := domain.TransitionEventMessage(mt, mon)
			return nil, d.Deliver(ctx, msg.Monitor, msg.Up, msg.Recovery)
		}
	}
	burn := func(a domain.SLOBurnAlert) func(context.Context, *Dispatcher) (*domain.ChannelDelivery, error) {
		return func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error) {
			msg := domain.BurnEventMessage(a, mon)
			return nil, d.DeliverText(ctx, msg.Monitor, msg.Text)
		}
	}
	// The snapshot asks for a deleted channel ("ch-gone") and the phone channel besides the four text
	// ones, so Requested, Resolved and Delivered all differ.
	recipients := []string{"ch-mail", "ch-gone", "ch-telegram", "ch-webhook", "ch-sms", "ch-slack"}
	service := func(a domain.ServiceAlert) func(context.Context, *Dispatcher) (*domain.ChannelDelivery, error) {
		return func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error) {
			a.Recipients = recipients
			msg := domain.ServiceAlertEventMessage(a)
			res, err := d.DeliverChannelsReporting(ctx, a.Recipients, msg.Text)
			return &res, err
		}
	}
	step := func(a domain.EscalationStepAlert) func(context.Context, *Dispatcher) (*domain.ChannelDelivery, error) {
		return func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error) {
			a.ChannelIDs = recipients
			msg := domain.EscalationStepEventMessage(a)
			return nil, d.DeliverChannels(ctx, a.ChannelIDs, msg.Text)
		}
	}
	project := func(text string) func(context.Context, *Dispatcher) (*domain.ChannelDelivery, error) {
		return func(ctx context.Context, d *Dispatcher) (*domain.ChannelDelivery, error) {
			return nil, d.DeliverProjectText(ctx, "p1", text)
		}
	}
	rep := domain.SLAReport{ProjectID: "p1", ProjectName: name, GeneratedAt: firstOK, Windows: []domain.SLAReportWindow{
		{Window: "24h", UptimePercent: 99.95, Up: 1999, Total: 2000},
		{Window: "7d", UptimePercent: 0, Up: 0, Total: 0},
		{Window: "30d", UptimePercent: 100, Up: 43200, Total: 43200},
	}}
	return []fr045Case{
		{"monitor_transition/down", true, transition(domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusUp, Cur: domain.StatusDown, At: at, Seq: 7})},
		{"monitor_transition/up", true, transition(domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusDown, Cur: domain.StatusUp, At: at, Seq: 8})},
		{"monitor_transition/up_recovery", true, transition(domain.MonitorTransition{MonitorID: "m1", Prev: domain.StatusDown, Cur: domain.StatusUp, At: at, Seq: 9,
			RecoveryRun: 3, RecoveryThreshold: 3, RecoveryFirstOK: &firstOK})},
		{"slo_burn_alert/page", true, burn(domain.SLOBurnAlert{MonitorID: "m1", Window: "30d", WindowSeconds: 3600, ShortWindowSeconds: 300,
			Objective: 99.9, BurnRate: 14.4, Threshold: 14.4, Firing: true, Severity: domain.BurnSeverityPage})},
		{"slo_burn_alert/clear", true, burn(domain.SLOBurnAlert{MonitorID: "m1", Window: "30d", WindowSeconds: 3600, ShortWindowSeconds: 300,
			Objective: 99.9, BurnRate: 0.4, Threshold: 14.4, Firing: false, Severity: domain.BurnSeverityPage})},
		{"service_alert/health_down", false, service(domain.ServiceAlert{ServiceID: "s1", ProjectID: "p1", ServiceName: name,
			Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, ConfirmedOver: 3, FailingInputs: 2, TotalInputs: 5})},
		{"service_alert/health_close", false, service(domain.ServiceAlert{ServiceID: "s1", ProjectID: "p1", ServiceName: name,
			Signal: domain.ServiceSignalHealth, Firing: false, CloseReason: domain.CloseRecovered})},
		{"escalation_step/monitor", false, step(domain.EscalationStepAlert{IncidentID: "i1", MonitorID: "m1", MonitorName: name, SubjectName: name, Step: 0})},
		{"escalation_step/service_repeat", false, step(domain.EscalationStepAlert{IncidentID: "i1", ServiceID: "s1", MonitorName: name, SubjectName: name, Step: 2, Repeat: true})},
		{"sla_report", true, project(rep.Message())},
		{"region_worker_alert/missing", true, project(domain.RegionWorkerAlert{Region: "eu-west", ProjectID: "p1", MonitorCount: 3, Missing: true}.Message())},
		{"region_worker_alert/back", true, project(domain.RegionWorkerAlert{Region: "eu-west", ProjectID: "p1", MonitorCount: 3}.Message())},
	}
}

// fr045GoldenRun runs every case once on ctx, every target accepting, the store listing its channels
// forward or reversed, and returns each case's sends.
func fr045GoldenRun(t *testing.T, ctx context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	return fr045GoldenRunEach(t, func(string) context.Context { return ctx }, reversed)
}

// fr045GoldenRunEach is fr045GoldenRun with a context of its own for each case, keyed as the golden is.
func fr045GoldenRunEach(t *testing.T, ctxFor func(key string) context.Context, reversed bool) map[string]fr045Result {
	t.Helper()
	chans := fr045Channels()
	byURL := map[string]string{}
	byAddr := map[string]string{}
	for _, ch := range chans {
		switch ch.Type {
		case domain.ChannelWebhook, domain.ChannelSlack:
			byURL[ch.Config["url"]] = ch.ID
		case domain.ChannelTelegram:
			byURL[telegramAPI+"/bot"+ch.Config["bot_token"]+"/sendMessage"] = ch.ID
		case domain.ChannelEmail:
			byAddr[ch.Config["smtp_host"]+":"+ch.Config["smtp_port"]] = ch.ID
		}
	}
	var sends []fr045Send
	client := &http.Client{Transport: fr045RoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		h := map[string]string{}
		for k, v := range r.Header {
			h[k] = strings.Join(v, ", ")
		}
		u := r.URL.String()
		target, ok := byURL[u]
		if !ok {
			t.Errorf("a send to an unknown URL %q", u)
		}
		sends = append(sends, fr045Send{Target: target, Method: r.Method, URL: u, Header: h, Body: string(b)})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	orig := sendMailFunc
	sendMailFunc = func(_ context.Context, addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
		target, ok := byAddr[addr]
		if !ok {
			t.Errorf("a mail to an unknown server %q", addr)
		}
		sends = append(sends, fr045Send{Target: target, Addr: addr, From: from, To: append([]string(nil), to...), Msg: string(msg)})
		return nil
	}
	defer func() { sendMailFunc = orig }()

	st := &fr045Store{channels: chans, reversed: reversed}
	d := New(st, client)
	out := map[string]fr045Result{}
	for _, c := range fr045Cases() {
		sends = nil
		res, err := c.run(ctxFor(c.key), d)
		if err != nil {
			t.Fatalf("%s: a clean attempt failed: %v", c.key, err)
		}
		for _, s := range sends {
			if !utf8.ValidString(s.Body) || !utf8.ValidString(s.Msg) {
				t.Fatalf("%s: a send is not UTF-8; the golden's JSON strings could not hold it byte for byte", c.key)
			}
		}
		out[c.key] = fr045Result{Ordered: c.ordered, Sends: sends, Delivery: res, Given: append([]string(nil), st.given...)}
	}
	return out
}

func fr045GoldenPath() string { return filepath.Join("testdata", "fr045_golden_notify.json") }

func fr045LoadGolden(t *testing.T) map[string]fr045Result {
	t.Helper()
	raw, err := os.ReadFile(fr045GoldenPath())
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]fr045Result
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	return want
}

// fr045SortedSends is the sends as a set, for a comparison that ignores the order.
func fr045SortedSends(in []fr045Send) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		b, _ := json.Marshal(s)
		out = append(out, string(b))
	}
	sort.Strings(out)
	return out
}

// TestFR045I3NotifyCleanAttemptGolden — FR-045 I3 for monitor_transition, slo_burn_alert,
// service_alert, escalation_step, sla_report and region_worker_alert.
func TestFR045I3NotifyCleanAttemptGolden(t *testing.T) {
	got := fr045GoldenRun(t, context.Background(), false)
	if *updateFR045 {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(got); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fr045GoldenPath(), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d cases)", fr045GoldenPath(), len(got))
		return
	}
	want := fr045LoadGolden(t)
	if len(got) != len(want) {
		t.Errorf("ran %d cases, the golden holds %d", len(got), len(want))
	}
	reversed := fr045GoldenRun(t, context.Background(), true)
	for _, c := range fr045Cases() {
		w, ok := want[c.key]
		if !ok {
			t.Errorf("%s: not in the golden", c.key)
			continue
		}
		g := got[c.key]
		if !reflect.DeepEqual(g.Delivery, w.Delivery) {
			t.Errorf("%s: delivery %+v, golden %+v", c.key, g.Delivery, w.Delivery)
		}
		if w.Ordered {
			if !reflect.DeepEqual(g.Sends, w.Sends) {
				t.Errorf("%s: the sends changed (in order):\n got: %+v\nwant: %+v", c.key, g.Sends, w.Sends)
			}
			fr045AssertGivenOrder(t, c.key, g)
			continue
		}
		// No stated order: the same sends as a set, forward and reversed, each in the order given.
		for _, run := range []struct {
			name string
			r    fr045Result
		}{{"forward", g}, {"reversed", reversed[c.key]}} {
			if !reflect.DeepEqual(fr045SortedSends(run.r.Sends), fr045SortedSends(w.Sends)) {
				t.Errorf("%s (%s): the sends changed (as a set):\n got: %+v\nwant: %+v", c.key, run.name, run.r.Sends, w.Sends)
			}
			if !reflect.DeepEqual(run.r.Delivery, w.Delivery) {
				t.Errorf("%s (%s): delivery %+v, golden %+v", c.key, run.name, run.r.Delivery, w.Delivery)
			}
			fr045AssertGivenOrder(t, c.key+" ("+run.name+")", run.r)
		}
	}
}

// fr045AssertGivenOrder: the sends go to the text channels in the order the store listed them, one
// send per text channel, none to the phone channel.
func fr045AssertGivenOrder(t *testing.T, key string, r fr045Result) {
	t.Helper()
	var want, got []string
	for _, id := range r.Given {
		if id != "ch-sms" {
			want = append(want, id)
		}
	}
	for _, s := range r.Sends {
		got = append(got, s.Target)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: sent to %v, want the order the store gave %v", key, got, want)
	}
}
