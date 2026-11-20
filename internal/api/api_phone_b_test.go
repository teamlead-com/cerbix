package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §4.5, §5.1, §5.5, §9 — the delivery reads' part (b) fields, the incident's phone actions and
// snooze, the settings' inbound object and Regenerate URLs. The fake models the store's contract; the
// store's own tests prove it against PostgreSQL.

func TestIncidentPhoneActivityHasActionsAndSnooze(t *testing.T) {
	fs := phoneReadStore()
	name, del := "Alice", "d1"
	three := 45
	fs.phoneActions = map[string][]domain.PhoneActionView{"inc1": {
		{ID: "a1", Action: domain.PhoneActionAck, Via: domain.PhoneViaSMS, CreatedAt: time.Unix(100, 0).UTC(), UserDisplayName: &name, DeliveryID: &del},
		{ID: "a2", Action: domain.PhoneActionSnooze, Via: domain.PhoneViaVoice, Minutes: &three, CreatedAt: time.Unix(200, 0).UTC()},
	}}
	h := newHandler(fs)

	// Never snoozed: `snooze` is present and null; the actions are listed, oldest first.
	rec := do(h, p1Viewer, http.MethodGet, "/api/v1/incidents/inc1/phone-activity", "")
	if rec.Code != 200 {
		t.Fatalf("phone-activity = %d %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	keys := []string{}
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"actions", "deliveries", "snooze"}) || string(raw["snooze"]) != "null" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	var acts []map[string]any
	_ = json.Unmarshal(raw["actions"], &acts)
	if len(acts) != 2 || acts[0]["id"] != "a1" || acts[1]["id"] != "a2" {
		t.Fatalf("actions = %s", raw["actions"])
	}
	for _, k := range []string{"id", "action", "via", "minutes", "created_at", "user_display_name", "delivery_id"} {
		if _, ok := acts[0][k]; !ok {
			t.Errorf("action lacks %q: %s", k, raw["actions"])
		}
	}
	if acts[0]["minutes"] != nil || acts[1]["minutes"] != float64(45) || acts[1]["user_display_name"] != nil || acts[1]["delivery_id"] != nil {
		t.Errorf("actions = %s", raw["actions"])
	}

	// Snoozed: the six fields.
	fs.snoozes = map[string]*domain.IncidentSnoozeView{"inc1": {
		SnoozedAt: time.Unix(1000, 0).UTC(), SnoozedUntil: time.Unix(2800, 0).UTC(), Active: true, PausedSeconds: 600, GrantedSeconds: 1800, CapSeconds: 14400}}
	rec = do(h, p1Viewer, http.MethodGet, "/api/v1/incidents/inc1/phone-activity", "")
	var body struct {
		Snooze map[string]any `json:"snooze"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	want := map[string]any{"snoozed_at": "1970-01-01T00:16:40Z", "snoozed_until": "1970-01-01T00:46:40Z",
		"active": true, "paused_seconds": float64(600), "granted_seconds": float64(1800), "cap_seconds": float64(14400)}
	if !reflect.DeepEqual(body.Snooze, want) {
		t.Fatalf("snooze = %v, want %v", body.Snooze, want)
	}

	// No actions: an empty array, never null.
	fs.phoneActions = nil
	rec = do(h, p1Viewer, http.MethodGet, "/api/v1/incidents/inc1/phone-activity", "")
	if !strings.Contains(rec.Body.String(), `"actions":[]`) {
		t.Fatalf("empty actions = %s", rec.Body.String())
	}

	// The channel read has neither key (R27).
	rec = do(h, p1Viewer, http.MethodGet, "/api/v1/notification-channels/nc-sms/phone-deliveries", "")
	var ch map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	if rec.Code != 200 || len(ch) != 1 || ch["deliveries"] == nil {
		t.Fatalf("channel read = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPhoneDeliveriesCarryPartBFields(t *testing.T) {
	fs := phoneReadStore()
	st, dur, retryAt, retryOf := "no-answer", 0, time.Unix(500, 0).UTC(), "d0"
	fs.phoneReads().deliveries[0].CallbackStatus, fs.phoneReads().deliveries[0].DurationS = &st, &dur
	fs.phoneReads().deliveries[0].RetryAt, fs.phoneReads().deliveries[0].RetryOf = &retryAt, &retryOf
	fs.phoneReads().deliveries[0].Ack = domain.PhoneAckOpen
	h := newHandler(fs)
	for _, path := range []string{"/api/v1/incidents/inc1/phone-activity", "/api/v1/notification-channels/nc-sms/phone-deliveries"} {
		var body struct {
			Deliveries []map[string]any `json:"deliveries"`
		}
		rec := do(h, p1Viewer, http.MethodGet, path, "")
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		d := body.Deliveries[0]
		for _, k := range []string{"callback_status", "duration_s", "retry_at", "retry_of", "ack"} {
			if _, ok := d[k]; !ok {
				t.Errorf("%s: delivery lacks %q", path, k)
			}
		}
		if d["callback_status"] != "no-answer" || d["duration_s"] != float64(0) || d["retry_of"] != "d0" || d["ack"] != "open" {
			t.Errorf("%s: delivery = %v", path, d)
		}
	}
}

// Owner ruling 2026-11-20 (§4.5): every delivery of both reads names its recipient kind — `user` or
// `number`, never absent and never null — so the SPA can say why a fixed number's SMS carries no code.
func TestPhoneDeliveriesCarryTheirRecipientKind(t *testing.T) {
	fs := phoneReadStore()
	// A person's own SMS beside the duty phone's, on the same incident.
	r := fs.phoneReads()
	r.deliveries = append(r.deliveries, domain.PhoneDeliveryView{ID: "d4", ChannelID: "nc-ada", ChannelName: "SMS — Ada",
		Kind: "sms", AlertKind: "down", Reason: "sent", Notes: []string{}, Attempts: 1, Ack: domain.PhoneAckOpen,
		RecipientKind: domain.PhoneRecipientUser})
	r.incidentOf["d4"] = "inc1"
	h := newHandler(fs)
	want := map[string]string{"d1": "number", "d2": "number", "d4": "user"}
	for _, c := range []struct {
		path string
		ids  []string
	}{
		{"/api/v1/incidents/inc1/phone-activity", []string{"d1", "d4"}},
		{"/api/v1/notification-channels/nc-sms/phone-deliveries", []string{"d1", "d2"}},
	} {
		rec := do(h, p1Viewer, http.MethodGet, c.path, "")
		var body struct {
			Deliveries []map[string]json.RawMessage `json:"deliveries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", c.path, rec.Code, rec.Body.String())
		}
		var got []string
		for _, d := range body.Deliveries {
			var id string
			_ = json.Unmarshal(d["id"], &id)
			got = append(got, id)
			raw, ok := d["recipient_kind"]
			if !ok || string(raw) != `"`+want[id]+`"` {
				t.Errorf("%s: delivery %s recipient_kind = %s (present %v); want %q", c.path, id, raw, ok, want[id])
			}
		}
		if !reflect.DeepEqual(got, c.ids) {
			t.Fatalf("%s: deliveries %v; want %v", c.path, got, c.ids)
		}
	}
}

var sixDigits = regexp.MustCompile(`\b[0-9]{6}\b`)

// TestNoResponseContainsAnAckCode: the code is never in an answer (§4.5). The views have no field for
// it, and none of the surfaces of part (b) says a six-digit code or a key shaped like one.
func TestNoResponseContainsAnAckCode(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(domain.PhoneDeliveryView{}), reflect.TypeOf(domain.PhoneActionView{}),
		reflect.TypeOf(domain.IncidentSnoozeView{})} {
		for i := 0; i < typ.NumField(); i++ {
			tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
			if tag == "code" || strings.Contains(tag, "ack_code") || tag == "ack_open" {
				t.Errorf("%s carries a field %q", typ.Name(), tag)
			}
		}
	}
	fs := phoneReadStore()
	fs.phoneReads().deliveries[0].Ack = domain.PhoneAckOpen
	h := newHandler(fs)
	for _, path := range []string{"/api/v1/incidents/inc1/phone-activity", "/api/v1/notification-channels/nc-sms/phone-deliveries"} {
		rec := do(h, p1Viewer, http.MethodGet, path, "")
		if strings.Contains(rec.Body.String(), "ack_code") || sixDigits.MatchString(rec.Body.String()) {
			t.Errorf("%s: %s", path, rec.Body.String())
		}
	}
}

// TestIncidentJSONUnchanged (P14): the snooze and the code state live elsewhere; an incident's JSON
// gains no key.
func TestIncidentJSONUnchanged(t *testing.T) {
	typ := reflect.TypeOf(domain.Incident{})
	var tags []string
	for i := 0; i < typ.NumField(); i++ {
		tags = append(tags, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
	}
	sort.Strings(tags)
	want := []string{"acknowledged_at", "acknowledged_by", "acknowledged_by_name", "created_at", "escalation_step", "external_key",
		"id", "impact", "last_escalated_at", "monitor_id", "project_id", "resolved_at", "service_id", "source", "started_at",
		"status", "title", "updated_at"}
	// Any other tag is allowed only when it is "-" (not serialised).
	var got []string
	for _, tag := range tags {
		if tag != "-" && tag != "" {
			got = append(got, tag)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("domain.Incident JSON keys = %v\nwant %v", got, want)
	}
}

func TestTelephonySettingsInbound(t *testing.T) {
	twilio := `"provider":"twilio","twilio":{"account_sid":"` + inAccount() + `","auth_token":"tok-secret","from":"+15005550006"}`
	save := func(h http.Handler, enabled, provider, url string) *httpResultBody {
		body := `{"enabled":` + enabled + `,` + provider + `,"public_base_url":"` + url + `"}`
		rec := do(h, globalAdmin, http.MethodPut, telephonyPath, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("save %s = %d %s", body, rec.Code, rec.Body.String())
		}
		return &httpResultBody{rec.Body.String()}
	}
	type inbound struct {
		State     string  `json:"state"`
		SMSURL    *string `json:"sms_url"`
		GatherURL *string `json:"gather_url"`
		StatusURL *string `json:"status_url"`
	}
	read := func(body string) inbound {
		t.Helper()
		var v struct {
			Inbound *inbound `json:"inbound"`
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil || v.Inbound == nil {
			t.Fatalf("no inbound object in %s", body)
		}
		return *v.Inbound
	}

	// Never saved: no_public_url, URLs null.
	fs := seededStore()
	h := newSettingsHandler(fs)
	in := read(do(h, globalAdmin, http.MethodGet, telephonyPath, "").Body.String())
	if in.State != "no_public_url" || in.SMSURL != nil || in.GatherURL != nil || in.StatusURL != nil {
		t.Fatalf("never saved = %+v", in)
	}

	// The four states; the URLs are null in exactly two. The PUT answer carries it like the GET.
	for _, c := range []struct {
		name, enabled, provider, url, state string
		urls                                bool
	}{
		{"active", "true", twilio, "https://cerbix.example/", "active", true},
		{"disabled", "false", twilio, "https://cerbix.example", "telephony_disabled", true},
		{"no public URL", "true", twilio, "", "no_public_url", false},
		{"unsupported", "true", `"provider":"generic_http","generic_http":{"method":"POST","url":"https://sms.example/send","content_type":"application/json","body_template":"{\"to\":\"{{to}}\",\"text\":\"{{text}}\"}"}`,
			"https://cerbix.example", "unsupported_by_provider", false},
	} {
		put := read(save(h, c.enabled, c.provider, c.url).body)
		got := read(do(h, globalAdmin, http.MethodGet, telephonyPath, "").Body.String())
		if !reflect.DeepEqual(put, got) {
			t.Errorf("%s: PUT %+v differs from GET %+v", c.name, put, got)
		}
		if got.State != c.state {
			t.Errorf("%s: state = %q, want %q", c.name, got.State, c.state)
		}
		if (got.SMSURL != nil) != c.urls || (got.GatherURL != nil) != c.urls || (got.StatusURL != nil) != c.urls {
			t.Errorf("%s: urls = %+v", c.name, got)
		}
		if c.urls {
			prefix := "https://cerbix.example/api/v1/telephony/" + fs.telephonyRouteKey
			if *got.SMSURL != prefix+"/sms" || *got.GatherURL != prefix+"/voice/gather" || *got.StatusURL != prefix+"/status" {
				t.Errorf("%s: urls = %s %s %s", c.name, *got.SMSURL, *got.GatherURL, *got.StatusURL)
			}
		}
	}
}

type httpResultBody struct{ body string }

func TestRegenerateTelephonyRoutesEndpoint(t *testing.T) {
	const path = telephonyPath + "/regenerate-routes"
	fs := seededStore()
	h := newSettingsHandler(fs)

	// Global admin only.
	for _, p := range []struct {
		name string
		code int
		who  func() int
	}{
		{"org admin", 403, func() int { return do(h, o1Admin, http.MethodPost, path, "").Code }},
		{"viewer", 403, func() int { return do(h, o1Viewer, http.MethodPost, path, "").Code }},
	} {
		if got := p.who(); got != p.code {
			t.Errorf("%s = %d, want %d", p.name, got, p.code)
		}
	}

	// Never saved: no key to replace — 409 telephony_not_configured, nothing audited.
	rec := do(h, globalAdmin, http.MethodPost, path, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"reason":"telephony_not_configured"`) {
		t.Fatalf("never saved = %d %s", rec.Code, rec.Body.String())
	}
	if len(fs.audit) != 0 {
		t.Fatalf("a refused regenerate was audited: %+v", fs.audit)
	}

	// Saved: 200 with the new URLs, the old key selects nothing, one audit row without a key.
	if rec := do(h, globalAdmin, http.MethodPut, telephonyPath, telephonySaveBody); rec.Code != 200 {
		t.Fatalf("save = %d %s", rec.Code, rec.Body.String())
	}
	oldKey := fs.telephonyRouteKey
	rec = do(h, globalAdmin, http.MethodPost, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("regenerate = %d %s", rec.Code, rec.Body.String())
	}
	var in struct {
		State     string  `json:"state"`
		SMSURL    *string `json:"sms_url"`
		GatherURL *string `json:"gather_url"`
		StatusURL *string `json:"status_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &in); err != nil {
		t.Fatal(err)
	}
	if in.State != "active" || in.SMSURL == nil || fs.telephonyRouteKey == oldKey ||
		!strings.Contains(*in.SMSURL, fs.telephonyRouteKey) || strings.Contains(rec.Body.String(), oldKey) {
		t.Fatalf("regenerate body = %s (old %s, new %s)", rec.Body.String(), oldKey, fs.telephonyRouteKey)
	}
	last := fs.audit[0] // newest first
	if last.Action != "telephony.routes.regenerate" || last.Target != "telephony routes · instance" || last.OrgID != "" ||
		last.ActorUserID != "ga" {
		t.Fatalf("audit = %+v", last)
	}
	for _, e := range fs.audit {
		if strings.Contains(e.Target, oldKey) || strings.Contains(e.Target, fs.telephonyRouteKey) {
			t.Fatalf("an audit target carries a route key: %+v", e)
		}
	}
	// Allowed in every inbound state: a disabled group still regenerates.
	if rec := do(h, globalAdmin, http.MethodPut, telephonyPath,
		`{"enabled":false,"provider":"twilio","twilio":{"account_sid":"`+inAccount()+`","from":"+15005550006"},"public_base_url":"https://cerbix.example"}`); rec.Code != 200 {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(h, globalAdmin, http.MethodPost, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("regenerate while disabled = %d %s", rec.Code, rec.Body.String())
	}
}
