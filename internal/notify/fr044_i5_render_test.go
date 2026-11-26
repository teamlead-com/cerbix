package notify

// FR-044 I5: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_test.go). It must compile against both, so it calls only what both have.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// fr044I5Names is the fixed name set of spec I5.
var fr044I5Names = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

type fr044RoundTrip func(*http.Request) (*http.Response, error)

func (f fr044RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fr044I5Render renders every chat, mail and webhook text of internal/notify (and the Message methods
// of internal/domain it sends) for the fixed name set, as the request bodies and mail messages leave.
func fr044I5Render(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	var rec []string
	client := &http.Client{Transport: fr044RoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		rec = append(rec, "POST "+r.URL.String()+" "+r.Header.Get("Content-Type")+"\n"+string(b))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	orig := sendMailFunc
	sendMailFunc = func(_ context.Context, addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
		rec = append(rec, "MAIL "+addr+" "+from+" "+strings.Join(to, ",")+"\n"+string(msg))
		return nil
	}
	defer func() { sendMailFunc = orig }()

	chans := []domain.NotificationChannel{
		{ID: "wh", Type: domain.ChannelWebhook, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": "https://hooks.example.test/w"}},
		{ID: "sl", Type: domain.ChannelSlack, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": "https://hooks.example.test/s"}},
		{ID: "tg", Type: domain.ChannelTelegram, Enabled: true, ProjectID: "p1", Config: map[string]string{"bot_token": "BOT", "chat_id": "42"}},
		{ID: "em", Type: domain.ChannelEmail, Enabled: true, ProjectID: "p1", Config: map[string]string{
			"smtp_host": "mail", "smtp_port": "1025", "from": "cerbix@example.com", "to": "ops@example.com"}},
	}
	ids := []string{"wh", "sl", "tg", "em"}
	d := New(&fakeStore{channels: chans}, client)
	ctx := context.Background()
	flush := func(key string, err error) {
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		out[key] = strings.Join(rec, "\n----\n")
		rec = nil
	}
	firstOK := time.Date(2026, 11, 25, 10, 4, 5, 0, time.UTC)
	sealed := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	recovery := &domain.RecoverySnapshot{Run: 3, Threshold: 3, FirstOK: firstOK}

	for _, nc := range fr044I5Names {
		k, n := nc.key, nc.name
		m := domain.Monitor{ID: "m1", ProjectID: "p1", Name: n}

		out[k+"/text/message_down"] = Message(m, false)
		out[k+"/text/message_up"] = Message(m, true)
		out[k+"/text/transition_up_recovery"] = transitionText(m, true, recovery)
		flush(k+"/transition/down", d.Deliver(ctx, m, false, nil))
		flush(k+"/transition/up", d.Deliver(ctx, m, true, nil))
		flush(k+"/transition/up_recovery", d.Deliver(ctx, m, true, recovery))

		burns := map[string]domain.SLOBurnAlert{
			"page":   {MonitorID: "m1", Window: "30d", WindowSeconds: 3600, ShortWindowSeconds: 300, Objective: 99.9, BurnRate: 14.4, Threshold: 14.4, Firing: true, Severity: domain.BurnSeverityPage},
			"ticket": {MonitorID: "m1", Window: "30d", WindowSeconds: 21600, ShortWindowSeconds: 1800, Objective: 99.5, BurnRate: 6.2, Threshold: 6, Firing: true, Severity: domain.BurnSeverityTicket},
			"clear":  {MonitorID: "m1", Window: "30d", WindowSeconds: 3600, ShortWindowSeconds: 300, Objective: 99.9, BurnRate: 0.4, Threshold: 14.4, Firing: false, Severity: domain.BurnSeverityPage},
			"legacy": {MonitorID: "m1", Window: "30d", WindowSeconds: 3600, Objective: 99.9, BurnRate: 20, Threshold: 14.4, Firing: true},
		}
		for _, bk := range []string{"page", "ticket", "clear", "legacy"} {
			text := burns[bk].Message(n)
			out[k+"/text/burn_"+bk] = text
			flush(k+"/burn/"+bk, d.DeliverText(ctx, m, text))
		}

		services := map[string]domain.ServiceAlert{
			"health_down":     {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDown, ConfirmedOver: 3, FailingInputs: 2, TotalInputs: 5},
			"health_degraded": {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalHealth, Firing: true, State: domain.ServiceAlertDegraded, ConfirmedOver: 2},
			"health_close":    {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalHealth, Firing: false, CloseReason: domain.CloseRecovered},
			"health_lost":     {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalHealth, Firing: false, CloseReason: domain.CloseVisibilityLost},
			"burn_sealed":     {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalBurn, Firing: true, Window: "30d", Objective: 99.9, BurnRate: 14.4, Threshold: 14.4, SealedThrough: &sealed},
			"burn_unsealed":   {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalBurn, Firing: true, Window: "7d", Objective: 99.5, BurnRate: 6, Threshold: 6},
			"burn_clear":      {ServiceID: "s1", ProjectID: "p1", ServiceName: n, Signal: domain.ServiceSignalBurn, Firing: false, Window: "30d", Threshold: 14.4, CloseReason: domain.CloseRuleRemoved},
		}
		for _, sk := range []string{"health_down", "health_degraded", "health_close", "health_lost", "burn_sealed", "burn_unsealed", "burn_clear"} {
			text := services[sk].Message()
			out[k+"/text/service_"+sk] = text
			_, err := d.DeliverChannelsReporting(ctx, ids, text)
			flush(k+"/service/"+sk, err)
		}

		steps := map[string]domain.EscalationStepAlert{
			"monitor":        {IncidentID: "i1", MonitorID: "m1", MonitorName: n, SubjectName: n, Step: 0, ChannelIDs: ids},
			"monitor_repeat": {IncidentID: "i1", MonitorID: "m1", MonitorName: n, SubjectName: n, Step: 2, Repeat: true, ChannelIDs: ids},
			"legacy":         {IncidentID: "i1", MonitorID: "m1", MonitorName: n, Step: 1, ChannelIDs: ids},
			"service":        {IncidentID: "i1", ServiceID: "s1", MonitorName: n, SubjectName: n, Step: 0, ChannelIDs: ids},
		}
		for _, sk := range []string{"monitor", "monitor_repeat", "legacy", "service"} {
			text := steps[sk].Message()
			out[k+"/text/escalation_"+sk] = text
			flush(k+"/escalation/"+sk, d.DeliverChannels(ctx, ids, text))
		}

		rep := domain.SLAReport{ProjectID: "p1", ProjectName: n, GeneratedAt: firstOK, Windows: []domain.SLAReportWindow{
			{Window: "24h", UptimePercent: 99.95, Up: 1999, Total: 2000},
			{Window: "7d", UptimePercent: 0, Up: 0, Total: 0},
			{Window: "30d", UptimePercent: 100, Up: 43200, Total: 43200},
		}}
		out[k+"/text/sla_report"] = rep.Message()
		flush(k+"/sla_report", d.DeliverProjectText(ctx, "p1", rep.Message()))

		entries := []telephony.FallbackEntry{
			{ChannelName: n, ChannelID: "c1", Reason: domain.PhoneReasonQuotaExceeded},
			{ChannelName: "On-call " + n, ChannelID: "c2", Reason: domain.PhoneReasonOutcomeUnknown},
			{ChannelName: n, ChannelID: "c3", Reason: domain.PhoneReasonQuietHoursDeferred},
		}
		lines := telephony.FallbackLines(entries)
		forms := map[string]*domain.EventMessage{
			"transition_down": domain.TransitionMessage(m, false, nil),
			"transition_up":   domain.TransitionMessage(m, true, recovery),
			"monitor_alert":   domain.MonitorAlertMessage(m, burns["page"].Message(n)),
			"alert_service":   domain.AlertMessage(services["health_down"].Message()),
			"alert_step":      domain.AlertMessage(steps["monitor"].Message()),
			"gone":            domain.GoneEventMessage("https://cerbix.example.com/i/X7K2P9QM"),
			"lines_only":      nil,
		}
		for _, fk := range []string{"transition_down", "transition_up", "monitor_alert", "alert_service", "alert_step", "gone", "lines_only"} {
			for _, ch := range chans {
				flush(k+"/fallback/"+fk+"/"+string(ch.Type), d.postPhoneFallback(ctx, ch, lines, forms[fk]))
			}
		}
	}
	return out
}
