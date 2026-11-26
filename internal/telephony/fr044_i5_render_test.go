package telephony

// FR-044 I5: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_test.go). Phone builders, for the names of the fixed set within 60 characters.

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var fr044I5AllNames = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

// fr044I5PhoneNames are the names of the set within 60 characters (for an SMS reply, 60 after
// transliteration: every one of them is).
func fr044I5PhoneNames() []struct{ key, name string } {
	var out []struct{ key, name string }
	for _, n := range fr044I5AllNames {
		if utf8.RuneCountInString(n.name) <= 60 {
			out = append(out, n)
		}
	}
	return out
}

func fr044I5Render(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	const lang = "en-US"
	const gather = "https://cerbix.example.com/api/v1/telephony/gather/d1?sig=a&b=c"
	alerts := map[string]PhoneAlert{
		"monitor_down":        {Kind: KindMonitorDown},
		"monitor_recovered":   {Kind: KindMonitorRecovered},
		"service_down":        {Kind: KindServiceHealth, State: "down"},
		"service_degraded":    {Kind: KindServiceHealth, State: "degraded"},
		"service_unknown":     {Kind: KindServiceHealth, State: "unknown"},
		"service_recovered":   {Kind: KindServiceRecovered},
		"step_monitor":        {Kind: KindEscalationStep, Step: 1},
		"step_monitor_repeat": {Kind: KindEscalationStep, Step: 3, Repeat: true},
		"step_service":        {Kind: KindEscalationStep, Step: 2, IsService: true},
		"monitor_burn":        {Kind: KindMonitorBurn, BurnRate: 14.4, Window: "1h"},
		"service_burn":        {Kind: KindServiceBurn, BurnRate: 6, Window: "30d"},
	}
	kinds := []string{"monitor_down", "monitor_recovered", "service_down", "service_degraded", "service_unknown",
		"service_recovered", "step_monitor", "step_monitor_repeat", "step_service", "monitor_burn", "service_burn"}
	for _, nc := range fr044I5PhoneNames() {
		k, n := nc.key, nc.name
		for _, kk := range kinds {
			a := alerts[kk]
			a.SubjectName, a.ProjectName, a.IncidentRef, a.PublicBaseURL = n, n, "X7K2P9QM", "https://cerbix.example.com"
			for _, enc := range []Encoding{EncodingTransliterate, EncodingUnicode} {
				for _, segs := range []int{1, 3} {
					for _, code := range []string{"", "ack", "snooze"} {
						b := a
						if code != "" {
							b.AckCode, b.AckSnooze = "482913", code == "snooze"
						}
						s, err := RenderSMS(b, enc, segs)
						if err != nil {
							t.Fatalf("%s %s: %v", k, kk, err)
						}
						out[fmt.Sprintf("%s/sms/%s/%s/%d/%s", k, kk, enc, segs, code)] =
							fmt.Sprintf("%s\nunits=%d segments=%d unicode=%v subject=%q notes=%v", s.Text, s.Units, s.Segments, s.Unicode, s.Subject, s.Notes)
					}
				}
			}
			out[k+"/voice/"+kk+"/plain"] = RenderVoice(a, lang)
			b := a
			b.Keys = &VoiceKeys{GatherURL: gather}
			out[k+"/voice/"+kk+"/keys"] = RenderVoice(b, lang)
			b.Keys = &VoiceKeys{GatherURL: gather, Snooze: true}
			out[k+"/voice/"+kk+"/keys_snooze"] = RenderVoice(b, lang)
		}
		out[k+"/spoken/already_acknowledged"] = GatherAnswer(VoiceAlreadyAcknowledged(n), lang)
		out[k+"/spoken/snooze_already_acknowledged"] = GatherAnswer(VoiceSnoozeAlreadyAcknowledged(n), lang)
		for _, svc := range []bool{false, true} {
			subj := SubjectLabel(RenderSubjectName(n, EncodingTransliterate), svc)
			out[fmt.Sprintf("%s/reply/already_acknowledged/%v", k, svc)] = SMSReplyTwiML(ReplyAlreadyAcknowledged(n, "X7K2P9QM", subj))
		}
		out[k+"/reply/snooze_already_acknowledged"] = SMSReplyTwiML(ReplySnoozeAlreadyAcknowledged("X7K2P9QM", n))
		out[k+"/fallback_lines"] = strings.Join(FallbackLines([]FallbackEntry{
			{ChannelName: n, ChannelID: "c1", Reason: domain.PhoneReasonQuotaExceeded},
			{ChannelName: "On-call " + n, ChannelID: "c2", Reason: domain.PhoneReasonStormLimited},
			{ChannelName: n, ChannelID: "c3", Reason: domain.PhoneReasonQuietHoursDeferred},
		}), "\n")
	}
	return out
}
