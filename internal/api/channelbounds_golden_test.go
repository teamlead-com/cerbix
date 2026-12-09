package api_test

// FR-047 I8 (docs/specs/func-channel-config-bounds.md §5, §6): requests that satisfy D1 and D4 answer
// exactly as before. The answers below — status and raw body, ids, instants and secrets replaced by
// placeholders and nothing else — were captured on the base (2463891b) BEFORE the first production
// change of FR-047, by this same test run with CERBIX_FR047_WRITE_GOLDEN=1, and are never edited by
// hand. The two intended differences are not here: no `config` below names a key its type does not
// have, and no `smtp_port` is other than empty or a number from 1 to 65535 without a leading zero.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

const channelGoldenFile = "testdata/fr047_i8/answers.json"

// channelConfigReader renders a channel's config as the store returns it — decrypted, keys sorted —
// with every non-empty secret value replaced by a placeholder numbered by first appearance, so a
// secret kept by a patch reads as the same placeholder and one replaced reads as a new one.
type channelConfigReader struct {
	e       *fieldEnv
	secrets map[string]string
}

func (r *channelConfigReader) read(id string) string {
	r.e.t.Helper()
	ch, err := r.e.st.GetNotificationChannel(r.e.ctx, id)
	if err != nil {
		r.e.t.Fatalf("read channel %s: %v", id, err)
	}
	keys := make([]string, 0, len(ch.Config))
	for k := range ch.Config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(string(ch.Type) + " {")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		kj, _ := json.Marshal(k)
		b.Write(kj)
		b.WriteString(":")
		v := ch.Config[k]
		if domain.SecretChannelConfigKeys[k] && v != "" {
			p, ok := r.secrets[v]
			if !ok {
				p = fmt.Sprintf("<secret-%d>", len(r.secrets)+1)
				r.secrets[v] = p
			}
			b.WriteString(p) // unquoted: a placeholder, never a value
			continue
		}
		vj, _ := json.Marshal(v)
		b.Write(vj)
	}
	b.WriteString("}")
	return b.String()
}

// TestFR047I8AnswersUnchanged replays the two channel doors of §4.1 — and the phone door the create
// and the patch hand sms and voice to — with configs within D1 and D4, and today's refusals that
// FR-047 keeps, and compares every answer and stored config with the goldens captured on the base.
func TestFR047I8AnswersUnchanged(t *testing.T) {
	e := newFieldEnv(t)
	g := &goldenRun{t: t, ids: map[string]string{}}
	g.ids[e.orgID] = "<org>"
	g.ids[e.projID] = "<project>"
	g.ids[e.admin.UserID] = "<admin>"
	cfg := &channelConfigReader{e: e, secrets: map[string]string{}}

	// A provider that places calls, so a voice channel can be created beside an sms one. The account
	// id is assembled from parts (make docs-check refuses a whole one in a tracked file).
	ts := domain.TelephonySettings{Configured: true, Enabled: true, Provider: domain.TelephonyProviderTwilio,
		Twilio: domain.TelephonyTwilio{AccountSID: "A" + "C" + strings.Repeat("5d", 16),
			AuthToken: "twilio-" + "token-fr047", From: "+4930" + "1234567"},
		VoiceLanguage: "en-US"}
	ts.Normalize()
	if err := e.st.SaveTelephonySettings(e.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		t.Fatalf("save telephony settings: %v", err)
	}

	create := "/api/v1/projects/" + e.projID + "/notification-channels"
	patch := func(id string) string { return "/api/v1/notification-channels/" + id }

	// --- creates of the four text types, within D1, keys of their type only ---
	hookRec := g.answer("POST webhook", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"Ops hook","config":{"url":"https://hooks.example.com/cerbix/incoming?team=Ж&k=1"}}`))
	hookID := idOf(t, "webhook", hookRec, "id")
	g.answer("POST webhook disabled, url with spaces around it", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"Paused hook","enabled":false,"config":{"url":"  http://10.0.0.7:8080/alert  "}}`))
	slackRec := g.answer("POST slack", e.do(http.MethodPost, create,
		`{"type":"slack","name":"Slack #ops 𝄞","config":{"url":"https://chat.example.com/services/`+"T0"+"/B0"+`/abc𝄞def"}}`))
	slackID := idOf(t, "slack", slackRec, "id")
	tgRec := g.answer("POST telegram", e.do(http.MethodPost, create,
		`{"type":"telegram","name":"Telegram duty","config":{"bot_token":"`+"10"+"20"+`:fake-bot-token-𝄞","chat_id":"-10042Ж"}}`))
	tgID := idOf(t, "telegram", tgRec, "id")
	g.answer("POST telegram, chat_id with spaces around it", e.do(http.MethodPost, create,
		`{"type":"telegram","name":"Telegram padded","config":{"bot_token":"`+"30"+"40"+`:another-fake","chat_id":"  @ops_channel  "}}`))
	mailRec := g.answer("POST email port 587 with login", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail ops","config":{"to":"ops@example.com, ,dev@example.com,,  oncall@example.org ","from":" alerts@example.com ","smtp_host":"smtp.example.com","smtp_port":"587","smtp_username":"mailer-Ж","smtp_password":"pass-𝄞-word"}}`))
	mailID := idOf(t, "email 587", mailRec, "id")
	mail465Rec := g.answer("POST email port 465 without login", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail tls","config":{"to":"ops@example.com","from":"alerts@example.com","smtp_host":"mail.example.net","smtp_port":"465"}}`))
	mail465ID := idOf(t, "email 465", mail465Rec, "id")
	g.answer("POST email empty port and empty login", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail default port","config":{"to":"a@example.com,b@example.com","from":"alerts@example.com","smtp_host":"smtp.example.com","smtp_port":"","smtp_username":"","smtp_password":""}}`))
	g.answer("POST webhook with an empty config object", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"No url","config":{}}`))

	// --- phone channels: the phone door, config absent or empty ---
	smsRec := g.answer("POST sms number channel", e.do(http.MethodPost, create,
		`{"type":"sms","name":"Duty phone","recipient":"number","number":"+90 532 111 68 69"}`))
	smsID := idOf(t, "sms", smsRec, "id")
	g.answer("POST sms with empty config and a fallback", e.do(http.MethodPost, create,
		`{"type":"sms","name":"Duty phone 2","recipient":"number","number":"+90 532 111 68 71","config":{},"fallback_channel_id":"`+hookID+`"}`))
	voiceRec := g.answer("POST voice number channel", e.do(http.MethodPost, create,
		`{"type":"voice","name":"Duty call","recipient":"number","number":"+90 532 111 68 70"}`))
	voiceID := idOf(t, "voice", voiceRec, "id")

	// --- today's refusals that FR-047 keeps ---
	g.answer("POST unknown type with a config", e.do(http.MethodPost, create,
		`{"type":"pager","name":"Pager","config":{"url":"https://pager.example.com/x"}}`))
	g.answer("POST webhook url not http(s)", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"FTP hook","config":{"url":"ftp://hooks.example.com/x"}}`))
	g.answer("POST webhook without config", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"Bare hook"}`))
	g.answer("POST webhook url of spaces", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"Blank hook","config":{"url":"   "}}`))
	g.answer("POST slack url not http(s)", e.do(http.MethodPost, create,
		`{"type":"slack","name":"Slack bad","config":{"url":"hooks.example.com/services/x"}}`))
	g.answer("POST telegram without chat_id", e.do(http.MethodPost, create,
		`{"type":"telegram","name":"Telegram half","config":{"bot_token":"`+"50"+"60"+`:fake"}}`))
	g.answer("POST telegram with empty chat_id", e.do(http.MethodPost, create,
		`{"type":"telegram","name":"Telegram empty","config":{"bot_token":"`+"50"+"60"+`:fake","chat_id":""}}`))
	g.answer("POST email without from", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail no from","config":{"to":"ops@example.com","smtp_host":"smtp.example.com","smtp_port":"587"}}`))
	g.answer("POST email invalid from", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail bad from","config":{"to":"ops@example.com","from":"Alerts <alerts@example.com>","smtp_host":"smtp.example.com"}}`))
	g.answer("POST email invalid second to address", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail bad to","config":{"to":"ops@example.com, ,not an address","from":"alerts@example.com","smtp_host":"smtp.example.com"}}`))
	g.answer("POST email to of commas only", e.do(http.MethodPost, create,
		`{"type":"email","name":"Mail no to","config":{"to":" , ,","from":"alerts@example.com","smtp_host":"smtp.example.com"}}`))
	g.answer("POST sms with a config key", e.do(http.MethodPost, create,
		`{"type":"sms","name":"Phone cfg","recipient":"number","number":"+90 532 111 68 72","config":{"to":"x"}}`))
	g.answer("POST voice with a config key", e.do(http.MethodPost, create,
		`{"type":"voice","name":"Call cfg","recipient":"number","number":"+90 532 111 68 73","config":{"url":""}}`))
	g.answer("POST webhook with a phone field", e.do(http.MethodPost, create,
		`{"type":"webhook","name":"Hook phone","config":{"url":"https://hooks.example.com/x"},"number":"+905321116874"}`))

	// --- the list, and the stored configs ---
	g.answer("GET channels after creation", e.do(http.MethodGet, create, ""))
	g.stored("stored webhook", cfg.read(hookID))
	g.stored("stored slack", cfg.read(slackID))
	g.stored("stored telegram", cfg.read(tgID))
	g.stored("stored email 587", cfg.read(mailID))
	g.stored("stored email 465", cfg.read(mail465ID))
	g.stored("stored sms", cfg.read(smsID))

	// --- patches ---
	g.answer("PATCH webhook enabled alone", e.do(http.MethodPatch, patch(hookID), `{"enabled":false}`))
	g.answer("PATCH webhook enabled back", e.do(http.MethodPatch, patch(hookID), `{"enabled":true}`))
	g.answer("PATCH telegram chat_id", e.do(http.MethodPatch, patch(tgID), `{"config":{"chat_id":"-100777"}}`))
	g.answer("PATCH telegram bot_token of three spaces", e.do(http.MethodPatch, patch(tgID), `{"config":{"bot_token":"   ","chat_id":"-100778"}}`))
	g.stored("stored telegram after patches", cfg.read(tgID))
	g.answer("PATCH telegram new bot_token", e.do(http.MethodPatch, patch(tgID), `{"config":{"bot_token":"`+"70"+"80"+`:replaced-fake"}}`))
	g.stored("stored telegram after a new bot_token", cfg.read(tgID))
	g.answer("PATCH webhook url of three spaces", e.do(http.MethodPatch, patch(hookID), `{"config":{"url":"   "}}`))
	g.answer("PATCH webhook url empty", e.do(http.MethodPatch, patch(hookID), `{"config":{"url":""}}`))
	g.stored("stored webhook after blank urls", cfg.read(hookID))
	g.answer("PATCH webhook url changed", e.do(http.MethodPatch, patch(hookID), `{"config":{"url":"https://hooks.example.com/v2"}}`))
	g.answer("PATCH webhook url ftp", e.do(http.MethodPatch, patch(hookID), `{"config":{"url":"ftp://x"}}`))
	g.stored("stored webhook after the refused patch", cfg.read(hookID))
	g.answer("PATCH slack name and url of three spaces", e.do(http.MethodPatch, patch(slackID), `{"name":"Slack #sre","config":{"url":"   "}}`))
	g.answer("PATCH email smtp_host", e.do(http.MethodPatch, patch(mailID), `{"config":{"smtp_host":"smtp2.example.com"}}`))
	g.answer("PATCH email smtp_password of three spaces", e.do(http.MethodPatch, patch(mailID), `{"config":{"smtp_password":"   ","smtp_port":"2525"}}`))
	g.stored("stored email after host, port and blank password", cfg.read(mailID))
	g.answer("PATCH email clears smtp_username", e.do(http.MethodPatch, patch(mailID), `{"config":{"smtp_username":""}}`))
	g.answer("PATCH email clears smtp_port", e.do(http.MethodPatch, patch(mailID), `{"config":{"smtp_port":""}}`))
	g.stored("stored email after clearing username and port", cfg.read(mailID))
	g.answer("PATCH email to and from with several addresses and disabled", e.do(http.MethodPatch, patch(mail465ID),
		`{"enabled":false,"config":{"to":",ops@example.com,,sre@example.com, ","from":"noreply@example.net"}}`))
	g.answer("PATCH email to of commas only", e.do(http.MethodPatch, patch(mail465ID), `{"config":{"to":", ,"}}`))
	g.answer("PATCH email invalid from", e.do(http.MethodPatch, patch(mail465ID), `{"config":{"from":"not-an-address"}}`))
	g.answer("PATCH telegram clears chat_id", e.do(http.MethodPatch, patch(tgID), `{"config":{"chat_id":""}}`))
	g.answer("PATCH webhook empty config object", e.do(http.MethodPatch, patch(hookID), `{"config":{}}`))
	g.answer("PATCH webhook nothing", e.do(http.MethodPatch, patch(hookID), `{}`))
	g.answer("PATCH webhook with a phone field", e.do(http.MethodPatch, patch(hookID), `{"number":"+905321116875"}`))
	g.answer("PATCH sms enabled alone", e.do(http.MethodPatch, patch(smsID), `{"enabled":false}`))
	g.answer("PATCH sms enable with an unverified number", e.do(http.MethodPatch, patch(smsID), `{"enabled":true}`))
	g.answer("PATCH sms with a config key", e.do(http.MethodPatch, patch(smsID), `{"config":{"to":"x"}}`))
	g.answer("PATCH voice name", e.do(http.MethodPatch, patch(voiceID), `{"name":"Duty call 2"}`))
	g.answer("PATCH unknown channel", e.do(http.MethodPatch, patch("00000000-0000-4000-8000-000000000000"), `{"enabled":true}`))

	g.answer("GET channels after patches", e.do(http.MethodGet, create, ""))
	g.stored("stored webhook at the end", cfg.read(hookID))
	g.stored("stored slack at the end", cfg.read(slackID))
	g.stored("stored email 465 at the end", cfg.read(mail465ID))

	compareGoldenFile(t, g.entries, channelGoldenFile, "CERBIX_FR047_WRITE_GOLDEN")
}
