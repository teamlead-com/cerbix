package api_test

// FR-044 D4 (phone texts; first code review, P2-1) on PostgreSQL, end to end through the TelephonyRouter
// and the REAL store: an SMS reply that renders the subject's CURRENT name itself — the delivery recorded
// none — names it in at most 60 characters, cut after transliteration and ending in ASCII "..."; the list
// reply cuts each of its names the same way, a name the alert SMS recorded too; every reply is at most
// 1,600 characters and GSM-7, and the segments charged to the phone quota are those of the text sent.

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// setEncoding saves the instance's SMS encoding ("" keeps the default) and reads the route key again.
func (d *inDB) setEncoding(enc string) {
	d.t.Helper()
	ts := inSettings()
	ts.Storm = domain.TelephonyStorm{PerIncidentPerHour: 1000, PerNumberPerHour: 1000}
	ts.SMSEncoding = enc
	ts.Normalize()
	if err := d.st.SaveTelephonySettings(d.ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureAuditActor); err != nil {
		d.t.Fatalf("save telephony settings: %v", err)
	}
	d.key = d.routeKey()
}

// smsQuotaUsed is the instance's SMS segments used this month.
func (d *inDB) smsQuotaUsed() int64 {
	d.t.Helper()
	sms, _, err := d.st.PhoneInstanceQuotaUsed(d.ctx)
	if err != nil {
		d.t.Fatalf("quota used: %v", err)
	}
	return sms
}

// boundedReply sends text from the number and returns the reply, after checking what FR-044 D4 promises
// every reply: at most 1,600 characters, each of them GSM-7 (a reply is ASCII), and charged to the
// instance's quota in the segments of exactly the text sent.
func (d *inDB) boundedReply(from, text string) string {
	d.t.Helper()
	before := d.smsQuotaUsed()
	got := d.send(from, text)
	charged := d.smsQuotaUsed() - before
	if n := utf8.RuneCountInString(got); n == 0 || n > 1600 {
		d.t.Errorf("%q: a reply of %d characters, want 1 to 1,600", text, n)
	}
	if i := strings.IndexFunc(got, func(r rune) bool { return r < 0x20 || r > 0x7e || r == '`' }); i >= 0 {
		d.t.Errorf("%q: the reply is not GSM-7 at byte %d", text, i)
	}
	if want := int64(telephony.SMSSegments(got)); charged != want {
		d.t.Errorf("%q: %d segments charged, the reply sent is %d", text, charged, want)
	}
	return got
}

// fr044Cut is the first 57 characters of name and "...", as a reply cuts a name of more than 60.
func fr044Cut(name string) string {
	return string([]rune(name)[:57]) + "..."
}

func TestFR044RepliesBoundTheNameTheyRender(t *testing.T) {
	ascii := strings.Repeat("payments-api-eu-", 6250) // 100,000 characters
	cyrillic := string([]rune(strings.Repeat("Платёжный шлюз ", 6700))[:100000])
	for _, c := range []struct {
		label  string
		enc    string // the instance's sms_encoding; "" is the default
		stored string
		named  bool // whether the reply can name it (a name that is not ASCII on a unicode instance cannot)
	}{
		{"default, ASCII", "", ascii, true},
		{"transliterate, Cyrillic", domain.TelephonySMSTransliterate, cyrillic, true},
		{"unicode, ASCII", domain.TelephonySMSUnicode, ascii, true},
		{"unicode, Cyrillic", domain.TelephonySMSUnicode, cyrillic, false},
	} {
		t.Run(c.label, func(t *testing.T) {
			d := newInDB(t)
			d.setEncoding(c.enc)
			enc := telephony.EncodingTransliterate
			if c.enc == domain.TelephonySMSUnicode {
				enc = telephony.EncodingUnicode
			}
			wantName := fr044Cut(telephony.RenderSubjectName(c.stored, enc))
			for _, svc := range []bool{false, true} {
				for _, verb := range []string{"ACK", "SNOOZE"} {
					who := fmt.Sprintf("%s-%v", strings.ToLower(verb), svc)
					p := d.person(who+"@example.com", "Person "+who)
					mon := d.monitor("m-"+who, true)
					inc, ref := d.incident(mon, "")
					var code string
					if svc {
						s := d.service("s-" + who)
						_, code = d.alert(p, domain.ChannelSMS, domain.PhoneAlertEscalationStep, "", s, inc)
						// A service is named by its slug, by its name when it has none: one of each.
						if verb == "ACK" {
							d.exec(`UPDATE services SET slug = '', name = $2 WHERE id = $1`, s, c.stored)
						} else {
							d.exec(`UPDATE services SET slug = $2 WHERE id = $1`, s, c.stored)
						}
					} else {
						_, code = d.down(p, mon)
						d.exec(`UPDATE monitors SET name = $2 WHERE id = $1`, mon, c.stored)
					}
					if n := d.count(`SELECT count(*)::int FROM phone_deliveries WHERE ack_code = $1 AND sms_subject_name IS NULL`, code); n != 1 {
						t.Fatalf("%s: the delivery recorded a name of its own (%d rows without one)", who, n)
					}
					var got, head string
					if verb == "ACK" {
						got, head = d.boundedReply(p.number, "ACK "+code), "Acknowledged: incident "+ref
					} else {
						got, head = d.boundedReply(p.number, "SNOOZE "+code+" 30"), "Snoozed for 30 minutes: incident "+ref
					}
					if !c.named {
						if got != head+"." {
							t.Errorf("%s: %q, want %q", who, got, head+".")
						}
						continue
					}
					label, ok := strings.CutPrefix(got, head+" ")
					label, ok2 := strings.CutSuffix(label, ".")
					if svc {
						label, ok = strings.CutPrefix(label, "service ")
					}
					if !ok || !ok2 {
						t.Errorf("%s: %.200q does not name the subject where a reply names it", who, got)
						continue
					}
					if n := utf8.RuneCountInString(label); n > 60 || label != wantName {
						t.Errorf("%s: the name is %d characters (%.80q), want %q", who, n, label, wantName)
					}
				}
			}
		})
	}
}

// The list reply cuts each name to 60, a name the alert SMS recorded (asSent) too.
func TestFR044ListReplyBoundsEachName(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada.list@example.com", "Ada List")
	var codes, names []string
	for i, letter := range []string{"a", "b", "c"} {
		m := d.monitor(fmt.Sprintf("list-%d", i), false)
		d.incident(m, "")
		row, code := d.down(ada, m)
		name := strings.Repeat(letter+"-recorded-", 57)[:566]
		d.exec(`UPDATE phone_deliveries SET sms_subject_name = $2 WHERE id = $1`, row, name)
		codes, names = append(codes, code), append(names, name)
	}
	for _, verb := range []string{"ACK", "SNOOZE"} {
		got := d.boundedReply(ada.number, verb)
		want := "3 open: " + verb + " " + codes[2] + " " + fr044Cut(names[2]) + ", " + verb + " " + codes[1] + " " +
			fr044Cut(names[1]) + ", " + verb + " " + codes[0] + " " + fr044Cut(names[0])
		if got != want {
			t.Errorf("bare %s: %d characters\n got %.300q\nwant %q", verb, utf8.RuneCountInString(got), got, want)
		}
	}
}
