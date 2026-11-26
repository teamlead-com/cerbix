package domain

// FR-044 D4 (docs/specs/func-alert-text-bounds.md §4.2): the Message methods of the outbox payloads
// write every name through alerttext.Name — cleaned to one line and cut to 120 characters.

import (
	"strings"
	"testing"
	"time"
)

func fr044Messages(name string) map[string]string {
	sealed := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	return map[string]string{
		"burn_firing":        SLOBurnAlert{WindowSeconds: 3600, ShortWindowSeconds: 300, BurnRate: 14.4, Objective: 99.9, Firing: true, Severity: BurnSeverityPage}.Message(name),
		"burn_ticket":        SLOBurnAlert{WindowSeconds: 21600, BurnRate: 6, Firing: true, Severity: BurnSeverityTicket}.Message(name),
		"burn_clear":         SLOBurnAlert{WindowSeconds: 3600, BurnRate: 0.4}.Message(name),
		"step":               EscalationStepAlert{SubjectName: name, Step: 1}.Message(),
		"step_legacy_repeat": EscalationStepAlert{MonitorName: name, Step: 2, Repeat: true}.Message(),
		"sla_report":         SLAReport{ProjectName: name, Windows: []SLAReportWindow{{Window: "7d", UptimePercent: 99, Up: 99, Total: 100}}}.Message(),
		"service_health":     ServiceAlert{ServiceName: name, Signal: ServiceSignalHealth, Firing: true, State: ServiceAlertDown, ConfirmedOver: 3, FailingInputs: 1, TotalInputs: 2}.Message(),
		"service_close":      ServiceAlert{ServiceName: name, Signal: ServiceSignalHealth, CloseReason: CloseVisibilityLost}.Message(),
		"service_burn":       ServiceAlert{ServiceName: name, Signal: ServiceSignalBurn, Firing: true, Window: "30d", BurnRate: 14.4, Objective: 99.9, SealedThrough: &sealed}.Message(),
		"service_burn_clear": ServiceAlert{ServiceName: name, Signal: ServiceSignalBurn, Window: "30d", Threshold: 14.4, CloseReason: CloseRecovered}.Message(),
	}
}

// TestFR044MessagesBoundNames (I3): a name of 100,000 characters is its first 119 and "…" in every
// Message.
func TestFR044MessagesBoundNames(t *testing.T) {
	name := strings.Repeat("ж", 100000)
	want := strings.Repeat("ж", 119) + "…"
	for k, m := range fr044Messages(name) {
		if !strings.Contains(m, want) || strings.Contains(m, want[:len(want)-len("…")]+"ж") {
			t.Errorf("%s: %d bytes, the name not cut to 120", k, len(m))
		}
	}
}

// TestFR044MessagesOneLine (I7): a name with a line feed, a carriage return, a tab, U+2028 and a
// zero-width space is one line in every Message; an emoji joined by U+200D stays whole.
func TestFR044MessagesOneLine(t *testing.T) {
	const family = "👨\u200D👩\u200D👧"
	name := "edge\nrouter\rwest\tside\u2028x\u200By " + family
	const cleaned = "edge router west side xy " + family
	for k, m := range fr044Messages(name) {
		first := strings.SplitN(m, "\n", 2)[0] // an SLA report's windows follow on lines of their own
		if !strings.Contains(first, cleaned) || strings.ContainsAny(m, "\r\t\u2028\u200B") {
			t.Errorf("%s: %q", k, m)
		}
	}
	// Nothing visible: "?".
	if m := (EscalationStepAlert{SubjectName: " \u200B\n"}).Message(); !strings.Contains(m, "🚨 ? is DOWN") {
		t.Errorf("an empty name: %q", m)
	}
}
