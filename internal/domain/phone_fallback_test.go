package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// FR-041c §6.3, §4.3: a phone channel reads its fallback as written (null when none) and whether it is
// live; the four other types carry neither field — their JSON is byte for byte what it was (P14).
func TestPhoneChannelFallbackJSON(t *testing.T) {
	live := true
	ch := NotificationChannel{ID: "c1", ProjectID: "p1", Type: ChannelSMS, Name: "duty", Config: map[string]string{},
		Recipient: PhoneRecipientNumber, FallbackChannelID: NullableID{Present: true, ID: "f1"}, FallbackLive: &live,
		Deliverable: &ChannelDeliverable{Route: true, Reason: DeliverableTelephonyDisabled, Via: DeliverableViaFallback}}
	got, err := json.Marshal(ch)
	if err != nil {
		t.Fatal(err)
	}
	for _, frag := range []string{`"fallback_channel_id":"f1"`, `"fallback_live":true`,
		`"deliverable":{"route":true,"reason":"telephony_disabled","via":"fallback"}`} {
		if !strings.Contains(string(got), frag) {
			t.Errorf("phone channel JSON lacks %s: %s", frag, got)
		}
	}
	notLive := false
	ch.FallbackChannelID, ch.FallbackLive = NullableID{Present: true}, &notLive
	got, _ = json.Marshal(ch)
	if !strings.Contains(string(got), `"fallback_channel_id":null`) || !strings.Contains(string(got), `"fallback_live":false`) {
		t.Fatalf("no fallback reads null and false: %s", got)
	}
	slack, _ := json.Marshal(NotificationChannel{ID: "s1", Type: ChannelSlack})
	if strings.Contains(string(slack), "fallback") {
		t.Fatalf("a Slack channel carries a fallback field: %s", slack)
	}
}

func TestNullableIDTellsAbsentFromNull(t *testing.T) {
	var body struct {
		ID NullableID `json:"id"`
	}
	for _, tc := range []struct {
		in   string
		want NullableID
	}{
		{`{}`, NullableID{}},
		{`{"id":null}`, NullableID{Present: true}},
		{`{"id":"f1"}`, NullableID{Present: true, ID: "f1"}},
	} {
		body.ID = NullableID{}
		if err := json.Unmarshal([]byte(tc.in), &body); err != nil || body.ID != tc.want {
			t.Fatalf("%s: %+v, %v; want %+v", tc.in, body.ID, err, tc.want)
		}
	}
	if err := json.Unmarshal([]byte(`{"id":7}`), &body); err == nil {
		t.Fatal("a number was read as an id")
	}
}

// §6.5 "Words": a project's refusal is the instance's for errors.Is, worded without saying whose.
func TestProjectWordedBarrierRefusals(t *testing.T) {
	if !errors.Is(ErrPhoneProjectTelephonyDisabled, ErrPhoneTelephonyDisabled) ||
		!errors.Is(ErrPhoneProjectVoiceUnsupported, ErrPhoneVoiceUnsupported) {
		t.Fatal("a project's refusal is not the instance's for errors.Is")
	}
	if errors.Is(ErrPhoneProjectTelephonyDisabled, ErrPhoneVoiceUnsupported) {
		t.Fatal("a project's telephony refusal matches the voice refusal")
	}
	for _, e := range []error{ErrPhoneProjectTelephonyDisabled, ErrPhoneProjectVoiceUnsupported} {
		if strings.Contains(e.Error(), "instance") {
			t.Fatalf("%q says whose switch it is", e)
		}
	}
	if ErrPhoneProjectTelephonyDisabled.Error() != "phone alerts are off for this project" ||
		!strings.HasPrefix(ErrPhoneProjectVoiceUnsupported.Error(), "the provider in use cannot place calls") {
		t.Fatalf("words: %q / %q", ErrPhoneProjectTelephonyDisabled, ErrPhoneProjectVoiceUnsupported)
	}
}
