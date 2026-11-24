package metrics

import (
	"bytes"
	"sort"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
)

// FR-041a §9: the phone delivery families. Closed label sets — no project, channel or number label,
// ever (P3) — exact series, and nothing exported until observed.

func phoneLines(t *testing.T, reg *Registry) string {
	t.Helper()
	var out bytes.Buffer
	reg.WritePrometheus(&out)
	var kept []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "cerbix_phone_") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func TestPhoneFamiliesAbsentUntilObserved(t *testing.T) {
	if got := phoneLines(t, New(buildinfo.Info{}, "api")); got != "" {
		t.Fatalf("a fresh registry exports phone series:\n%s", got)
	}
}

func TestPhoneDeliveriesAndStormCounters(t *testing.T) {
	reg := New(buildinfo.Info{}, "all")
	reg.RecordPhoneDelivery("sms", "twilio", "sent")
	reg.RecordPhoneDelivery("sms", "twilio", "sent")
	reg.RecordPhoneDelivery("voice", "generic_http", "voice_unsupported_by_provider")
	reg.RecordPhoneDelivery("sms", "none", "telephony_disabled")
	reg.RecordPhoneDelivery("sms", "twilio", "storm_limited")
	reg.RecordPhoneQuotaEvent("storm", "sms", "exceeded")
	// Outside the closed sets: dropped, never a label.
	reg.RecordPhoneDelivery("sms", "twilio", "sending") // not a finished row
	reg.RecordPhoneDelivery("fax", "twilio", "sent")
	reg.RecordPhoneDelivery("sms", "+905551236869", "sent")
	reg.RecordPhoneQuotaEvent("project-123", "sms", "exceeded")
	reg.RecordPhoneQuotaEvent("storm", "sms", "warn_81")

	want := strings.Join([]string{
		"# HELP cerbix_phone_deliveries_total Finished phone deliveries by channel kind, provider and reason.",
		"# TYPE cerbix_phone_deliveries_total counter",
		`cerbix_phone_deliveries_total{kind="sms",provider="none",reason="telephony_disabled"} 1`,
		`cerbix_phone_deliveries_total{kind="sms",provider="twilio",reason="sent"} 2`,
		`cerbix_phone_deliveries_total{kind="sms",provider="twilio",reason="storm_limited"} 1`,
		`cerbix_phone_deliveries_total{kind="voice",provider="generic_http",reason="voice_unsupported_by_provider"} 1`,
		"# HELP cerbix_phone_quota_events_total Phone quota and storm-guard events by scope, channel kind and event.",
		"# TYPE cerbix_phone_quota_events_total counter",
		`cerbix_phone_quota_events_total{scope="storm",kind="sms",event="exceeded"} 1`,
	}, "\n")
	if got := phoneLines(t, reg); got != want {
		t.Fatalf("phone series:\n%s\nwant:\n%s", got, want)
	}
}

// FR-041b §5.4: a voice retry closed because its incident settled is a finished row like any other.
func TestRecordPhoneDeliveryIncidentSettled(t *testing.T) {
	reg := New(buildinfo.Info{}, "scheduler")
	reg.RecordPhoneDelivery("voice", "twilio", "incident_settled")
	want := strings.Join([]string{
		"# HELP cerbix_phone_deliveries_total Finished phone deliveries by channel kind, provider and reason.",
		"# TYPE cerbix_phone_deliveries_total counter",
		`cerbix_phone_deliveries_total{kind="voice",provider="twilio",reason="incident_settled"} 1`,
	}, "\n")
	if got := phoneLines(t, reg); got != want {
		t.Fatalf("phone series:\n%s\nwant:\n%s", got, want)
	}
}

// FR-041b §9 and R30: cerbix_phone_inbound_total{kind,result} — both labels closed, a value outside
// either set dropped; never a number, a code or a route key.
func TestRecordPhoneInboundClosedSet(t *testing.T) {
	reg := New(buildinfo.Info{}, "api")
	results := []string{
		"acknowledged", "already_acknowledged", "already_resolved", "no_incident", "several_open",
		"wrong_code", "no_open_code", "permission_gone", "snoozed", "snooze_shortened", "snooze_limit",
		"snooze_no_ladder", "minutes_invalid", "help", "help_suppressed", "stranger", "guessing_locked",
		"guess_limit_reached", "number_not_current", "goodbye", "recorded", "forbidden", "rate_limited",
	}
	for _, r := range results {
		reg.RecordPhoneInbound("sms", r)
	}
	reg.RecordPhoneInbound("gather", "acknowledged")
	reg.RecordPhoneInbound("status", "recorded")
	reg.RecordPhoneInbound("status", "recorded")
	// Outside the closed sets: dropped.
	reg.RecordPhoneInbound("voice", "acknowledged")
	reg.RecordPhoneInbound("sms", "+905551236869")
	reg.RecordPhoneInbound("sms", "482193")
	reg.RecordPhoneInbound("sms", "q7Xf2Kc9"+"LmW4tRb8"+"NzJ3aV")
	reg.RecordPhoneInbound("", "help")
	reg.RecordPhoneInbound("SMS", "help")

	lines := []string{
		"# HELP cerbix_phone_inbound_total Inbound telephony requests by route and result.",
		"# TYPE cerbix_phone_inbound_total counter",
		`cerbix_phone_inbound_total{kind="gather",result="acknowledged"} 1`,
	}
	sorted := append([]string(nil), results...)
	sort.Strings(sorted)
	for _, r := range sorted {
		lines = append(lines, `cerbix_phone_inbound_total{kind="sms",result="`+r+`"} 1`)
	}
	lines = append(lines, `cerbix_phone_inbound_total{kind="status",result="recorded"} 2`)
	if got, want := phoneLines(t, reg), strings.Join(lines, "\n"); got != want {
		t.Fatalf("phone series:\n%s\nwant:\n%s", got, want)
	}
}

// FR-041b §5.4 "Not later than 10 minutes": cerbix_phone_voice_retries_total{result} — a closed set,
// today only `abandoned` (a retry not placed 10 minutes after its retry_at); nothing exported until
// observed, a value outside the set dropped.
func TestRecordPhoneVoiceRetry(t *testing.T) {
	reg := New(buildinfo.Info{}, "scheduler")
	reg.RecordPhoneVoiceRetry("placed") // outside the closed set: dropped
	reg.RecordPhoneVoiceRetry("+905551236869")
	if got := phoneLines(t, reg); got != "" {
		t.Fatalf("values outside the closed set exported:\n%s", got)
	}
	reg.RecordPhoneVoiceRetry("abandoned")
	reg.RecordPhoneVoiceRetry("abandoned")
	want := strings.Join([]string{
		"# HELP cerbix_phone_voice_retries_total Voice retries by what came of them; abandoned: not placed 10 minutes after their retry time.",
		"# TYPE cerbix_phone_voice_retries_total counter",
		`cerbix_phone_voice_retries_total{result="abandoned"} 2`,
	}, "\n")
	if got := phoneLines(t, reg); got != want {
		t.Fatalf("phone series:\n%s\nwant:\n%s", got, want)
	}
}

// FR-041c §4.5: part (c)'s two reasons are finished rows like any other.
func TestRecordPhoneDeliveryPartCReasons(t *testing.T) {
	reg := New(buildinfo.Info{}, "all")
	reg.RecordPhoneDelivery("sms", "twilio", "quota_exceeded")
	reg.RecordPhoneDelivery("voice", "generic_http", "quiet_hours_deferred")
	want := strings.Join([]string{
		"# HELP cerbix_phone_deliveries_total Finished phone deliveries by channel kind, provider and reason.",
		"# TYPE cerbix_phone_deliveries_total counter",
		`cerbix_phone_deliveries_total{kind="sms",provider="twilio",reason="quota_exceeded"} 1`,
		`cerbix_phone_deliveries_total{kind="voice",provider="generic_http",reason="quiet_hours_deferred"} 1`,
	}, "\n")
	if got := phoneLines(t, reg); got != want {
		t.Fatalf("phone series:\n%s\nwant:\n%s", got, want)
	}
}

// FR-041c §9, L11: the leader's gauge of the instance's quota counters, by kind, absent until the
// leader publishes it and again after it steps down; the quota events with their scopes, warn_80 among
// them.
func TestPhoneInstanceQuotaGaugeAndEvents(t *testing.T) {
	reg := New(buildinfo.Info{}, "scheduler")
	reg.SetPhoneInstanceQuotaUsed(412, 37)
	reg.RecordPhoneQuotaEvent("instance", "sms", "warn_80")
	reg.RecordPhoneQuotaEvent("project", "voice", "exceeded")
	want := strings.Join([]string{
		"# HELP cerbix_phone_quota_events_total Phone quota and storm-guard events by scope, channel kind and event.",
		"# TYPE cerbix_phone_quota_events_total counter",
		`cerbix_phone_quota_events_total{scope="instance",kind="sms",event="warn_80"} 1`,
		`cerbix_phone_quota_events_total{scope="project",kind="voice",event="exceeded"} 1`,
		"# HELP cerbix_phone_instance_quota_used The instance's phone quota counters this UTC month, by kind; exported by the scheduler leader.",
		"# TYPE cerbix_phone_instance_quota_used gauge",
		`cerbix_phone_instance_quota_used{kind="call_minutes"} 37`,
		`cerbix_phone_instance_quota_used{kind="sms_segments"} 412`,
	}, "\n")
	if got := phoneLines(t, reg); got != want {
		t.Fatalf("phone lines =\n%s\nwant\n%s", got, want)
	}
	reg.ClearPhoneInstanceQuotaUsed()
	if got := phoneLines(t, reg); strings.Contains(got, "cerbix_phone_instance_quota_used") {
		t.Fatalf("the gauge outlived the step-down:\n%s", got)
	}
}
