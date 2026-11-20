package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// FR-041b §5.1: the inbound state is the FIRST obstacle found — the provider (only one that exists,
// R39), then the group's own public_base_url, then the switch.
func TestTelephonyInboundStateOrder(t *testing.T) {
	const url = "https://cerbix.example.com"
	twilio := func(from, base string, on bool) TelephonySettings {
		return TelephonySettings{Configured: true, Enabled: on, Provider: TelephonyProviderTwilio,
			Twilio: TelephonyTwilio{From: from}, PublicBaseURL: base}
	}
	// A Messaging Service SID, built from parts: no secret-shaped literal in a fixture.
	service := "MG" + strings.Repeat("a1", 16)
	cases := []struct {
		name string
		ts   TelephonySettings
		want string
	}{
		{"generic_http, no URL, off", TelephonySettings{Configured: true, Provider: TelephonyProviderGenericHTTP}, TelephonyInboundUnsupportedByProvider},
		{"generic_http, URL, on", TelephonySettings{Configured: true, Enabled: true, Provider: TelephonyProviderGenericHTTP, PublicBaseURL: url}, TelephonyInboundUnsupportedByProvider},
		{"twilio, no URL, off", twilio("+15550100", "", false), TelephonyInboundNoPublicURL},
		{"twilio, no URL, on", twilio("+15550100", "", true), TelephonyInboundNoPublicURL},
		{"twilio, URL, off", twilio("+15550100", url, false), TelephonyInboundTelephonyDisabled},
		{"twilio, URL, on", twilio("+15550100", url, true), TelephonyInboundActive},
		{"twilio with a Messaging Service, URL, on", twilio(service, url, true), TelephonyInboundActive},
		{"never saved", DefaultTelephonySettings(), TelephonyInboundNoPublicURL},
		{"empty provider, no URL", TelephonySettings{Configured: true}, TelephonyInboundNoPublicURL},
		{"empty provider, URL, off", TelephonySettings{Configured: true, PublicBaseURL: url}, TelephonyInboundTelephonyDisabled},
		{"empty provider, URL, on", TelephonySettings{Configured: true, Enabled: true, PublicBaseURL: url}, TelephonyInboundActive},
		{"a blank URL is no URL", twilio("+15550100", "   ", true), TelephonyInboundNoPublicURL},
	}
	for _, c := range cases {
		if got := TelephonyInboundState(c.ts); got != c.want {
			t.Errorf("%s: state = %q, want %q", c.name, got, c.want)
		}
	}
	want := map[string]string{
		TelephonyInboundActive: "active", TelephonyInboundUnsupportedByProvider: "unsupported_by_provider",
		TelephonyInboundNoPublicURL: "no_public_url", TelephonyInboundTelephonyDisabled: "telephony_disabled",
	}
	for got, w := range want {
		if got != w {
			t.Errorf("state constant %q, want %q", got, w)
		}
	}
}

// §5.1: the three URLs are complete, route key included, and null exactly in no_public_url and
// unsupported_by_provider; in telephony_disabled they are returned. A missing key builds nothing.
func TestTelephonyInboundURLsNullExactlyInTwoStates(t *testing.T) {
	key := "q7Xf2Kc9" + "LmW4tRb8" + "NzJ3aV"
	base := "https://cerbix.example.com/"
	on := TelephonySettings{Configured: true, Enabled: true, Provider: TelephonyProviderTwilio, PublicBaseURL: base}
	off := on
	off.Enabled = false
	noURL := on
	noURL.PublicBaseURL = ""
	generic := on
	generic.Provider = TelephonyProviderGenericHTTP

	prefix := "https://cerbix.example.com/api/v1/telephony/" + key
	for _, c := range []struct {
		name  string
		ts    TelephonySettings
		state string
	}{{"active", on, TelephonyInboundActive}, {"disabled", off, TelephonyInboundTelephonyDisabled}} {
		in := NewTelephonyInbound(c.ts, key)
		if in.State != c.state {
			t.Fatalf("%s: state %q, want %q", c.name, in.State, c.state)
		}
		if in.SMSURL == nil || *in.SMSURL != prefix+"/sms" ||
			in.GatherURL == nil || *in.GatherURL != prefix+"/voice/gather" ||
			in.StatusURL == nil || *in.StatusURL != prefix+"/status" {
			t.Fatalf("%s: URLs = %v %v %v, want the three under %s", c.name, in.SMSURL, in.GatherURL, in.StatusURL, prefix)
		}
	}
	for _, c := range []struct {
		name  string
		ts    TelephonySettings
		key   string
		state string
	}{
		{"no public URL", noURL, key, TelephonyInboundNoPublicURL},
		{"generic_http", generic, key, TelephonyInboundUnsupportedByProvider},
		{"no key yet", on, "", TelephonyInboundActive},
	} {
		in := NewTelephonyInbound(c.ts, c.key)
		if in.State != c.state || in.SMSURL != nil || in.GatherURL != nil || in.StatusURL != nil {
			t.Fatalf("%s: %+v, want state %q and three null URLs", c.name, in, c.state)
		}
	}

	// The JSON is `{ state, sms_url, gather_url, status_url }`, the URLs null rather than absent.
	b, err := json.Marshal(NewTelephonyInbound(noURL, key))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"state":"no_public_url","sms_url":null,"gather_url":null,"status_url":null}` {
		t.Fatalf("inbound JSON = %s", b)
	}
	b, _ = json.Marshal(NewTelephonyInbound(on, key))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if len(m) != 4 || m["state"] != "active" || m["sms_url"] != prefix+"/sms" {
		t.Fatalf("inbound JSON = %s", b)
	}
}

// §5.1: every callback URL carries `d`, the delivery row's id; nothing is built while inbound is not
// active.
func TestPhoneInboundRouteURLs(t *testing.T) {
	key := "Tn5wRb2Y" + "x8KdQe3M" + "vL9cHs"
	const id = "6b2377de-e124-4c94-a1d2-074abf5d57d5"
	r := PhoneInboundRoute{Active: true, BaseURL: "https://cerbix.example.com/", RouteKey: key}
	if got, want := r.StatusURL(id), "https://cerbix.example.com/api/v1/telephony/"+key+"/status?d="+id; got != want {
		t.Fatalf("StatusURL = %q, want %q", got, want)
	}
	if got, want := r.GatherURL(id), "https://cerbix.example.com/api/v1/telephony/"+key+"/voice/gather?d="+id; got != want {
		t.Fatalf("GatherURL = %q, want %q", got, want)
	}
	// A base with a path keeps it; a query-significant byte in the id is escaped.
	r.BaseURL = "https://ops.example.com/cerbix"
	if got, want := r.StatusURL("a&b"), "https://ops.example.com/cerbix/api/v1/telephony/"+key+"/status?d=a%26b"; got != want {
		t.Fatalf("StatusURL = %q, want %q", got, want)
	}
	for _, off := range []PhoneInboundRoute{
		{Active: false, BaseURL: "https://cerbix.example.com", RouteKey: key},
		{Active: true, BaseURL: "", RouteKey: key},
		{Active: true, BaseURL: "https://cerbix.example.com", RouteKey: ""},
		{},
	} {
		if off.StatusURL(id) != "" || off.GatherURL(id) != "" {
			t.Fatalf("%+v built a URL", off)
		}
	}
}

// §5.2: a code is issued only on an alert a person can act on — a monitor DOWN, a service alert
// firing, an escalation step — never on a recovery or a burn alert.
func TestPhoneAckKind(t *testing.T) {
	for _, k := range []string{PhoneAlertMonitorDown, PhoneAlertServiceHealth, PhoneAlertEscalationStep} {
		if !PhoneAckKind(k) {
			t.Errorf("%s must carry a code", k)
		}
	}
	for _, k := range []string{PhoneAlertMonitorRecovered, PhoneAlertServiceRecovered, PhoneAlertMonitorBurn, PhoneAlertServiceBurn, "", "MONITOR_DOWN"} {
		if PhoneAckKind(k) {
			t.Errorf("%q must not carry a code", k)
		}
	}
	for _, c := range []struct {
		s  string
		ok bool
	}{{"482193", true}, {"000000", true}, {"48219", false}, {"4821930", false}, {"48219a", false}, {" 482193", false}, {"", false}, {"４８２１９３", false}} {
		if ValidPhoneAckCode(c.s) != c.ok {
			t.Errorf("ValidPhoneAckCode(%q) = %v", c.s, !c.ok)
		}
	}
	if PhoneAckNone != "none" || PhoneAckOpen != "open" || PhoneAckClosed != "closed" {
		t.Errorf("ack values %q %q %q", PhoneAckNone, PhoneAckOpen, PhoneAckClosed)
	}
	if PhoneActionAck != "ack" || PhoneActionSnooze != "snooze" || PhoneViaSMS != "sms" || PhoneViaVoice != "voice" {
		t.Errorf("action/via values %q %q %q %q", PhoneActionAck, PhoneActionSnooze, PhoneViaSMS, PhoneViaVoice)
	}
	if SnoozeCap != 4*time.Hour || SnoozeMinMinutes != 1 || SnoozeMaxMinutes != 120 || SnoozeDefaultMinutes != 30 ||
		PhoneAckCodeTTL != 24*time.Hour || PhoneVoiceRetryDelay != 120*time.Second || PhoneOpenCodesListed != 3 {
		t.Errorf("bounds: cap %v, minutes %d–%d default %d, code TTL %v, retry %v, listed %d",
			SnoozeCap, SnoozeMinMinutes, SnoozeMaxMinutes, SnoozeDefaultMinutes, PhoneAckCodeTTL, PhoneVoiceRetryDelay, PhoneOpenCodesListed)
	}
}

// §5.4 and R22: the retry follows exactly no-answer, busy and failed; a later completed or canceled
// cancels it (revision 13); the terminal set is the one §4.5 lists, and the statuses a provider
// reports on the way are not terminal.
func TestPhoneCallbackStatusSets(t *testing.T) {
	retryable := map[string]bool{"no-answer": true, "busy": true, "failed": true}
	answered := map[string]bool{"completed": true, "canceled": true}
	terminal := []string{"delivered", "undelivered", "failed", "busy", "no-answer", "completed", "canceled"}
	for _, s := range terminal {
		if !PhoneTerminalCallbackStatus(s) {
			t.Errorf("%s must be terminal", s)
		}
		if PhoneRetryableCallbackStatus(s) != retryable[s] {
			t.Errorf("retryable(%s) = %v", s, !retryable[s])
		}
		if PhoneAnsweredCallbackStatus(s) != answered[s] {
			t.Errorf("answered(%s) = %v", s, !answered[s])
		}
	}
	for _, s := range []string{"queued", "sending", "sent", "ringing", "in-progress", "initiated", "accepted", "scheduled", "read", "", "NO-ANSWER", "Busy", "Completed"} {
		if PhoneTerminalCallbackStatus(s) {
			t.Errorf("%q must not be terminal", s)
		}
		if PhoneRetryableCallbackStatus(s) {
			t.Errorf("%q must not be retryable", s)
		}
		if PhoneAnsweredCallbackStatus(s) {
			t.Errorf("%q must not cancel a retry", s)
		}
	}
}

// §4.5 (b) and §5.5: the delivery's new fields and the action and snooze views as the JSON names them.
func TestPhoneBViewsJSON(t *testing.T) {
	b, err := json.Marshal(PhoneDeliveryView{Ack: PhoneAckNone})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	for k, want := range map[string]string{"callback_status": "null", "duration_s": "null", "retry_at": "null", "retry_of": "null", "ack": `"none"`} {
		if string(m[k]) != want {
			t.Errorf("delivery %s = %s, want %s", k, m[k], want)
		}
	}
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	b, _ = json.Marshal(PhoneActionView{ID: "a1", Action: PhoneActionSnooze, Via: PhoneViaVoice, CreatedAt: at})
	if string(b) != `{"id":"a1","action":"snooze","via":"voice","minutes":null,"created_at":"2026-11-19T10:00:00Z","user_display_name":null,"delivery_id":null}` {
		t.Errorf("action JSON = %s", b)
	}
	b, _ = json.Marshal(IncidentSnoozeView{SnoozedAt: at, SnoozedUntil: at.Add(30 * time.Minute), Active: true, PausedSeconds: 60, GrantedSeconds: 1800, CapSeconds: 14400})
	if string(b) != `{"snoozed_at":"2026-11-19T10:00:00Z","snoozed_until":"2026-11-19T10:30:00Z","active":true,"paused_seconds":60,"granted_seconds":1800,"cap_seconds":14400}` {
		t.Errorf("snooze JSON = %s", b)
	}
}
