package telephony

import (
	"github.com/teamlead-com/cerbix/internal/domain"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

const ackCode = "482193"

func withCode(a PhoneAlert, snooze bool) PhoneAlert {
	a.AckCode = ackCode
	a.AckSnooze = snooze
	return a
}

// TestRenderSMSAckSuffix pins the rows of mock 6l, byte for byte with their counts.
// Row 6l-4: the mock prints 153 (163 with the mention); its printed text is 152 (162) septets.
func TestRenderSMSAckSuffix(t *testing.T) {
	svc := PhoneAlert{Kind: KindServiceHealth, State: "down", SubjectName: "checkout", ProjectName: "prod", IncidentRef: serviceRef, PublicBaseURL: exampleBase}
	step := PhoneAlert{Kind: KindEscalationStep, Step: 2, SubjectName: "payments-api", ProjectName: "prod", IncidentRef: monitorRef, PublicBaseURL: exampleBase}
	cases := []struct {
		name      string
		alert     PhoneAlert
		enc       Encoding
		max       int
		want      string
		units     int
		segs      int
		ucs2      bool
		wantNotes []string
	}{
		{"ladder", withCode(monitorDown("payments-api", "prod", monitorRef, exampleBase), true), translit, 1,
			"[cerbix] DOWN payments-api (prod) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM ACK or SNOOZE 482193", 114, 1, false, nil},
		{"no ladder", withCode(monitorDown("payments-api", "prod", monitorRef, exampleBase), false), translit, 1,
			"[cerbix] DOWN payments-api (prod) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM ACK 482193", 104, 1, false, nil},
		{"service", withCode(svc, true), translit, 1,
			"[cerbix] DOWN service checkout (prod) - incident 7MQ4H2ZD https://cerbix.example.com/i/7MQ4H2ZD ACK or SNOOZE 482193", 118, 1, false, nil},
		{"step", withCode(step, true), translit, 1,
			"[cerbix] ESCALATION step 2: payments-api (prod) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM ACK or SNOOZE 482193", 128, 1, false, nil},
		{"6l-4 mention dropped", withCode(monitorDown("payments-api-eu-central-1-card-authorisation-gateway-primary", "prod", monitorRef, exampleBase), true), translit, 1,
			"[cerbix] DOWN payments-api-eu-central-1-card-authorisation-gateway-primary (prod) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM ACK 482193", 152, 1, false, nil},
		{"6l-1 no incident", withCode(monitorDown("payments-api", "prod", "", ""), false), translit, 1,
			"[cerbix] DOWN payments-api (prod) ACK 482193", 46, 1, false, nil},
		{"6l-2 link dropped", withCode(monitorDown(cyrillicName, cyrillicProj, monitorRef, exampleBase), false), unicodeEnc, 1,
			"[cerbix] DOWN Платёжный шлюз (прод) - incident X7K2P9QM ACK 482193", 66, 1, true, []string{noteLinkOmit}},
		{"6l-3 shortened", withCode(monitorDown("payments-api-eu-central-1-primary-card-authorisation-gateway", longProject, monitorRef, exampleBase), true), translit, 1,
			"[cerbix] DOWN payments-... (production-europe-central-cluster-tenant-acme-retail-divi...) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM ACK 482193", 160, 1, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := RenderSMS(c.alert, c.enc, c.max)
			if err != nil {
				t.Fatal(err)
			}
			if got.Text != c.want || got.Units != c.units || got.Segments != c.segs || got.Unicode != c.ucs2 {
				t.Fatalf("got %q units=%d segs=%d ucs2=%v\nwant %q units=%d segs=%d ucs2=%v", got.Text, got.Units, got.Segments, got.Unicode, c.want, c.units, c.segs, c.ucs2)
			}
			if len(got.Notes) != len(c.wantNotes) || (len(c.wantNotes) == 1 && got.Notes[0] != c.wantNotes[0]) {
				t.Fatalf("notes = %v, want %v", got.Notes, c.wantNotes)
			}
		})
	}
}

// TestRenderSMSSnoozeMentionDroppedFirst: whatever the names, the code is in
// every output and ends it, and the mention is gone before any name is cut.
func TestRenderSMSSnoozeMentionDroppedFirst(t *testing.T) {
	rnd := rand.New(rand.NewSource(41))
	letters := "abcdefghijklmnopqrstuvwxyz-0123456789"
	mk := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = letters[rnd.Intn(len(letters))]
		}
		return string(b)
	}
	for i := 0; i < 400; i++ {
		name, project := mk(1+rnd.Intn(90)), mk(rnd.Intn(80))
		base := ""
		if rnd.Intn(4) > 0 {
			base = exampleBase
		}
		for max := 1; max <= 3; max++ {
			a := withCode(monitorDown(name, project, monitorRef, base), true)
			got, err := RenderSMS(a, translit, max)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(got.Text, " ACK 482193") && !strings.HasSuffix(got.Text, " ACK or SNOOZE 482193") {
				t.Fatalf("code missing or not last: %q", got.Text)
			}
			if strings.Contains(got.Text, "SNOOZE") {
				// a mention that stays means the names were not cut for it
				plain := a
				plain.AckSnooze = false
				p, _ := RenderSMS(plain, translit, max)
				if strings.Replace(got.Text, " ACK or SNOOZE ", " ACK ", 1) != p.Text {
					t.Fatalf("mention kept while a name was cut: %q vs %q", got.Text, p.Text)
				}
			}
		}
	}
}

func TestRenderSMSWithoutCodeIsPartA(t *testing.T) {
	a := monitorDown("payments-api", "prod", monitorRef, exampleBase)
	a.AckSnooze = true // meaningless without a code
	got, _ := RenderSMS(a, translit, 2)
	want := "[cerbix] DOWN payments-api (prod) - incident X7K2P9QM https://cerbix.example.com/i/X7K2P9QM"
	if got.Text != want {
		t.Fatalf("got %q", got.Text)
	}
}

func TestRenderVoiceKeys(t *testing.T) {
	a := PhoneAlert{Kind: KindEscalationStep, Step: 2, SubjectName: "payments-api", ProjectName: "prod"}
	say := `<Say language="en-US">cerbix alert. escalation step 2 for payments-api in prod.</Say>`
	keys := func(snooze bool, url string) string {
		a := a
		a.Keys = &VoiceKeys{GatherURL: url, Snooze: snooze}
		return RenderVoice(a, "en-US")
	}
	want := `<Response><Gather numDigits="1" action="https://x.example/in?d=1"><Say language="en-US">cerbix alert. escalation step 2 for payments-api in prod.</Say>` + say +
		`<Say language="en-US">Press 1 to acknowledge. Press 2 to snooze for 30 minutes.</Say></Gather></Response>`
	if got := keys(true, "https://x.example/in?d=1"); got != want {
		t.Fatalf("got %s", got)
	}
	if got := keys(false, "https://x.example/in?d=1"); !strings.Contains(got, `>Press 1 to acknowledge.</Say></Gather></Response>`) || strings.Contains(got, "snooze") {
		t.Fatalf("no snooze: %s", got)
	}
	if got := keys(true, `https://x.example/in?d=1&k="2"`); !strings.Contains(got, `action="https://x.example/in?d=1&amp;k=&#34;2&#34;"`) {
		t.Fatalf("url not escaped: %s", got)
	}
	// nil Keys: part (a) byte for byte.
	if got, wantA := RenderVoice(a, "en-US"), "<Response>"+say+say+"</Response>"; got != wantA {
		t.Fatalf("nil keys: %s", got)
	}
	// a repeat step: the facts are part (a)'s.
	a.Repeat, a.Step, a.IsService, a.SubjectName = true, 3, true, "checkout"
	a.Keys = &VoiceKeys{GatherURL: "u", Snooze: true}
	if got := RenderVoice(a, "en-US"); !strings.Contains(got, "escalation step 3, repeated, for service checkout in prod.") {
		t.Fatalf("repeat: %s", got)
	}
}

func TestSubjectLabel(t *testing.T) {
	if got := SubjectLabel("payments-api", false); got != "payments-api" {
		t.Fatal(got)
	}
	if got := SubjectLabel("checkout", true); got != "service checkout" {
		t.Fatal(got)
	}
	if got := SubjectLabel("  pay\nments   api ", false); got != "pay ments api" {
		t.Fatal(got)
	}
	// §5.2 revision 12: a name that is not ASCII is left out, not transliterated.
	if got := SubjectLabel("Платёж", true); got != "" {
		t.Fatal(got)
	}
}

func isASCII(s string) bool {
	for _, r := range s {
		if r >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// A message that had to lose its link has already lost the mention (§4.4).
func TestRenderSMSLinkOmittedDropsMention(t *testing.T) {
	base := "https://" + strings.Repeat("a", 130) + ".example.com"
	a := withCode(monitorDown("payments-api", "prod", monitorRef, base), true)
	got, err := RenderSMS(a, translit, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := "[cerbix] DOWN payments-api (prod) - incident X7K2P9QM ACK 482193"
	if got.Text != want || len(got.Notes) != 1 || got.Notes[0] != domain.PhoneNoteLinkOmitted {
		t.Fatalf("got %q notes %v", got.Text, got.Notes)
	}
}
