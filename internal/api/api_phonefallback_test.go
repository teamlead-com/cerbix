package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.3 "On the channel" through the API: a phone channel's fallback_channel_id on create and
// PATCH (an explicit null clears, an absent field keeps), set by whoever may edit the phone channel
// (D28); the 400s with their reasons; the read's fallback_channel_id, fallback_live and
// deliverable.via; and the 409 fallback_in_use of a fallback's DELETE. The fake store models the
// store's contract; the store's own tests prove it against PostgreSQL.

func seedFallbackFixture(fs *fakeStore) {
	seedPhoneChannel(fs, "ch-ed", domain.ChannelSMS, domain.PhoneRecipientUser, "u-ed", "", false)
	seedPhoneChannel(fs, "ch-bob", domain.ChannelVoice, domain.PhoneRecipientUser, "u-bob", "", false)
	seedPhoneChannel(fs, "ch-num", domain.ChannelSMS, domain.PhoneRecipientNumber, "", myNumber, true)
	fs.channels["sl-off"] = domain.NotificationChannel{ID: "sl-off", ProjectID: "p1", Type: domain.ChannelSlack, Name: "off",
		Config: map[string]string{"url": "https://hooks.example/off"}, Enabled: false}
}

// D28 is who may set it: the matrix of TestPhoneChannelUpdateAndDeleteMatrix, with the fallback as the
// edit.
func TestPhoneFallbackPatchMatrix(t *testing.T) {
	cases := []struct {
		name string
		p    authz.Principal
		id   string
		want int
	}{
		{"editor, their own", pcEditor, "ch-ed", http.StatusOK},
		{"editor, someone else's", pcEditor, "ch-bob", http.StatusForbidden},
		{"editor, a number channel", pcEditor, "ch-num", http.StatusForbidden},
		{"project admin, someone else's", pcProjAdmin, "ch-bob", http.StatusOK},
		{"project admin, a number channel", pcProjAdmin, "ch-num", http.StatusOK},
		{"org admin", o1Admin, "ch-bob", http.StatusOK},
		{"global admin", globalAdmin, "ch-ed", http.StatusOK},
		{"token with project:manage, a number channel", pcTokenAdmin, "ch-num", http.StatusOK},
		{"token with project:manage, a user channel", pcTokenAdmin, "ch-ed", http.StatusForbidden},
		{"editor token", tokenEditor, "ch-num", http.StatusForbidden},
		{"viewer", pcViewer, "ch-ed", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, _, h := phoneChannelFixture()
			seedFallbackFixture(fs)
			rec := do(h, tc.p, http.MethodPatch, "/api/v1/notification-channels/"+tc.id, `{"fallback_channel_id":"nc1"}`)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			got := fs.channels[tc.id].FallbackChannelID.ID
			if (tc.want == http.StatusOK) != (got == "nc1") {
				t.Fatalf("stored fallback = %q after %d", got, rec.Code)
			}
			if tc.want == http.StatusOK {
				ch := decodeChannel(t, rec.Body.String())
				if ch.FallbackChannelID.ID != "nc1" || ch.FallbackLive == nil || !*ch.FallbackLive {
					t.Fatalf("answer = %s, want fallback_channel_id nc1 and fallback_live true", rec.Body.String())
				}
			}
		})
	}
}

func TestPhoneFallbackCreateMatrix(t *testing.T) {
	body := func(typ, recipient string) string {
		return `{"type":"` + typ + `","name":"pager","recipient":"user","recipient_user_id":"` + recipient + `","fallback_channel_id":"nc1"}`
	}
	cases := []struct {
		name string
		p    authz.Principal
		body string
		want int
	}{
		{"editor, themselves", pcEditor, body("sms", "u-ed"), http.StatusCreated},
		{"editor, someone else", pcEditor, body("sms", "u-bob"), http.StatusForbidden},
		{"project admin, someone else", pcProjAdmin, body("voice", "u-bob"), http.StatusCreated},
		{"token, a number channel", pcTokenAdmin,
			`{"type":"sms","name":"duty","recipient":"number","number":"+90 532 111 68 69","fallback_channel_id":"nc1"}`, http.StatusCreated},
		{"viewer", pcViewer, body("sms", "u-v"), http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, h := phoneChannelFixture()
			rec := do(h, tc.p, http.MethodPost, projectChannelsPath, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusCreated {
				if ch := decodeChannel(t, rec.Body.String()); ch.FallbackChannelID.ID != "nc1" {
					t.Fatalf("created = %s, want fallback_channel_id nc1", rec.Body.String())
				}
			}
		})
	}
}

// Absent keeps, null clears; the reasons of a refused target; a fallback is a phone channel's field.
func TestPhoneFallbackWriteRules(t *testing.T) {
	fs, _, h := phoneChannelFixture()
	seedFallbackFixture(fs)
	path := "/api/v1/notification-channels/ch-ed"
	if rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":"nc1"}`); rec.Code != http.StatusOK {
		t.Fatalf("set: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"name":"renamed"}`); rec.Code != http.StatusOK ||
		fs.channels["ch-ed"].FallbackChannelID.ID != "nc1" {
		t.Fatalf("an absent fallback_channel_id did not keep it: %d %s", rec.Code, rec.Body.String())
	}
	rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":null}`)
	if rec.Code != http.StatusOK || fs.channels["ch-ed"].FallbackChannelID.ID != "" {
		t.Fatalf("null did not clear: %d %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["fallback_channel_id"]) != "null" || string(raw["fallback_live"]) != "false" {
		t.Fatalf("a cleared fallback reads fallback_channel_id %s fallback_live %s; want null and false",
			raw["fallback_channel_id"], raw["fallback_live"])
	}

	for _, tc := range []struct{ name, method, path, body, reason string }{
		{"a disabled target", http.MethodPatch, path, `{"fallback_channel_id":"sl-off"}`, "fallback_disabled"},
		{"a phone target", http.MethodPatch, path, `{"fallback_channel_id":"ch-num"}`, "fallback_is_phone"},
		{"itself", http.MethodPatch, path, `{"fallback_channel_id":"ch-ed"}`, "fallback_is_phone"},
		{"no such channel", http.MethodPatch, path, `{"fallback_channel_id":"7d3c9e4e-6f2a-4b8e-9c1d-2a3b4c5d6e7f"}`, "fallback_not_found"},
		{"create with a disabled target", http.MethodPost, projectChannelsPath,
			`{"type":"sms","name":"x","recipient":"user","recipient_user_id":"u-ed","fallback_channel_id":"sl-off"}`, "fallback_disabled"},
	} {
		assertReason(t, tc.name, do(h, pcProjAdmin, tc.method, tc.path, tc.body), http.StatusBadRequest, tc.reason)
	}
	// On one of the four other types it is a phone field: 400.
	for _, tc := range []struct{ name, method, path, body string }{
		{"on a webhook edit", http.MethodPatch, "/api/v1/notification-channels/nc1", `{"fallback_channel_id":"sl-off"}`},
		{"on a slack create", http.MethodPost, projectChannelsPath,
			`{"type":"slack","name":"x","config":{"url":"https://h.example/x"},"fallback_channel_id":"nc1"}`},
	} {
		if rec := do(h, pcProjAdmin, tc.method, tc.path, tc.body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}
	// A body naming only the fallback is an edit, not an empty one.
	if rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":null}`); rec.Code != http.StatusOK {
		t.Fatalf("a fallback-only PATCH: %d %s", rec.Code, rec.Body.String())
	}
}

// §6.3: a channel some phone channel names is not deleted — 409 fallback_in_use with those channels —
// and one nobody names is, as before.
func TestDeleteFallbackChannelAnswers409(t *testing.T) {
	fs, _, h := phoneChannelFixture()
	seedFallbackFixture(fs)
	for _, id := range []string{"ch-ed", "ch-num"} {
		if rec := do(h, pcProjAdmin, http.MethodPatch, "/api/v1/notification-channels/"+id, `{"fallback_channel_id":"nc1"}`); rec.Code != http.StatusOK {
			t.Fatalf("set %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	rec := do(h, pcEditor, http.MethodDelete, "/api/v1/notification-channels/nc1", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete a fallback: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error         string              `json:"error"`
		Reason        string              `json:"reason"`
		PhoneChannels []domain.ChannelRef `json:"phone_channels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := []domain.ChannelRef{{ID: "ch-ed", Name: "ch-ed"}, {ID: "ch-num", Name: "ch-num"}}
	if body.Reason != "fallback_in_use" || body.Error == "" || !reflect.DeepEqual(body.PhoneChannels, want) {
		t.Fatalf("409 body = %s, want reason fallback_in_use and phone_channels %v", rec.Body.String(), want)
	}
	assertNoNumber(t, rec.Body.String())
	if _, ok := fs.channels["nc1"]; !ok {
		t.Fatal("the refused delete removed the channel")
	}
	if rec := do(h, pcEditor, http.MethodDelete, "/api/v1/notification-channels/sl-off", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete a channel nobody names: %d %s", rec.Code, rec.Body.String())
	}
}

// The read: a phone channel that is a route only through its fallback says so.
func TestPhoneFallbackRouteVia(t *testing.T) {
	fs, _, h := phoneChannelFixture()
	seedFallbackFixture(fs)
	if rec := do(h, pcProjAdmin, http.MethodPatch, "/api/v1/notification-channels/ch-num", `{"fallback_channel_id":"nc1"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	fs.telephonyOn = false
	c := fs.channels["ch-num"]
	fs.fakeDeliverable(&c)
	fs.channels["ch-num"] = c
	rec := do(h, pcViewer, http.MethodGet, projectChannelsPath, "")
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ch := range list {
		var id string
		_ = json.Unmarshal(ch["id"], &id)
		switch id {
		case "ch-num":
			found = true
			if got := string(ch["deliverable"]); got != `{"route":true,"reason":"telephony_disabled","via":"fallback"}` {
				t.Fatalf("deliverable = %s", got)
			}
		case "nc1":
			if _, ok := ch["fallback_channel_id"]; ok {
				t.Fatalf("a webhook carries fallback_channel_id: %v", ch)
			}
			if _, ok := ch["fallback_live"]; ok {
				t.Fatalf("a webhook carries fallback_live: %v", ch)
			}
		}
	}
	if !found {
		t.Fatalf("ch-num missing from %s", rec.Body.String())
	}
}

// iter-0232 round 5 (P2-2): an empty fallback_channel_id is the field left out, on create and PATCH,
// as every optional id's "" is — it replaced T3 review's 400 fallback_not_found. A PATCH naming it
// alone names nothing to edit (the empty body's 400), and with another field keeps the stored
// fallback; a create names none. White space, alone or at an end of an id, is a malformed id
// (iter-0232 round 6; round 5 answered it fallback_not_found), and only null clears.
func TestPhoneFallbackEmptyIDIsTheFieldLeftOut(t *testing.T) {
	fs, _, h := phoneChannelFixture()
	seedFallbackFixture(fs)
	path := "/api/v1/notification-channels/ch-ed"
	if rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":"nc1"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	wantError(t, "patch with only an empty fallback", do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":""}`),
		http.StatusBadRequest, "name, enabled, recipient_user_id, number or fallback_channel_id is required")
	if rec := do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":"","name":"renamed"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch with an empty fallback and a name = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := fs.channels["ch-ed"].FallbackChannelID.ID; got != "nc1" {
		t.Fatalf("an empty fallback changed the stored one to %q, want it kept (nc1)", got)
	}
	for _, v := range []string{" ", " nc1 "} {
		wantError(t, "patch with "+strconv.Quote(v), do(h, pcProjAdmin, http.MethodPatch, path, `{"fallback_channel_id":`+strconv.Quote(v)+`}`),
			http.StatusBadRequest, "an id in the request is not a UUID")
	}
	if got := fs.channels["ch-ed"].FallbackChannelID.ID; got != "nc1" {
		t.Fatalf("a refused fallback changed the stored one to %q, want it kept (nc1)", got)
	}
	rec := do(h, pcProjAdmin, http.MethodPost, projectChannelsPath,
		`{"type":"sms","name":"x","recipient":"user","recipient_user_id":"u-ed","fallback_channel_id":""}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with an empty fallback = %d %s, want 201 with none", rec.Code, rec.Body.String())
	}
	var created struct {
		FallbackChannelID *string `json:"fallback_channel_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.FallbackChannelID != nil {
		t.Fatalf("created = %s, want fallback_channel_id null", rec.Body.String())
	}
	for _, v := range []string{" ", " nc1 "} {
		wantError(t, "create with "+strconv.Quote(v), do(h, pcProjAdmin, http.MethodPost, projectChannelsPath,
			`{"type":"sms","name":"y","recipient":"user","recipient_user_id":"u-ed","fallback_channel_id":`+strconv.Quote(v)+`}`),
			http.StatusBadRequest, "an id in the request is not a UUID")
	}
	// An empty recipient_user_id on a number channel is no field of the other mode.
	if rec := do(h, pcProjAdmin, http.MethodPost, projectChannelsPath,
		`{"type":"sms","name":"z","recipient":"number","number":"+905321116870","recipient_user_id":""}`); rec.Code != http.StatusCreated {
		t.Fatalf("create a number channel with an empty recipient_user_id = %d %s, want 201", rec.Code, rec.Body.String())
	}
	// On one of the four other types an empty phone id is no phone field either.
	if rec := do(h, pcProjAdmin, http.MethodPatch, "/api/v1/notification-channels/nc1",
		`{"fallback_channel_id":"","recipient_user_id":"","name":"hook"}`); rec.Code != http.StatusOK {
		t.Fatalf("a webhook edit with empty phone ids = %d %s, want 200", rec.Code, rec.Body.String())
	}
}
