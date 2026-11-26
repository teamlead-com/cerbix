package telephony

// FR-044 D4 / D5 (docs/specs/func-alert-text-bounds.md), phone texts: a call's names are cut to 60
// without "…", each spoken sentence to 250 characters before escaping, and the finished XML is at most
// 4,000 characters — the facts said once when twice does not fit, the keypress offer left out when even
// that does not; a spoken answer names a person in at most 60 characters; an SMS reply in at most 60
// after transliteration, ending in "..." and staying GSM-7.

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// fr044Says parses a call's XML and returns the text of each <Say> (unescaped) and whether it has a
// <Gather>; ok is false when the XML is not well-formed.
func fr044Says(s string) (says []string, gather, ok bool) {
	dec := xml.NewDecoder(strings.NewReader(s))
	in := false
	var cur strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return says, gather, true
		}
		if err != nil {
			return nil, false, false
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			if tk.Name.Local == "Say" {
				in = true
				cur.Reset()
			}
			if tk.Name.Local == "Gather" {
				gather = true
			}
		case xml.EndElement:
			if tk.Name.Local == "Say" {
				in = false
				says = append(says, cur.String())
			}
		case xml.CharData:
			if in {
				cur.Write(tk)
			}
		}
	}
}

func fr044MaxRun(s string, r rune) int {
	best, cur := 0, 0
	for _, c := range s {
		if c == r {
			cur++
			best = max(best, cur)
		} else {
			cur = 0
		}
	}
	return best
}

func fr044Kinds() map[string]PhoneAlert {
	return map[string]PhoneAlert{
		"monitor_down":      {Kind: KindMonitorDown},
		"monitor_recovered": {Kind: KindMonitorRecovered},
		"service_down":      {Kind: KindServiceHealth, State: "down"},
		"service_unknown":   {Kind: KindServiceHealth, State: "unknown"},
		"service_recovered": {Kind: KindServiceRecovered},
		"step_repeat":       {Kind: KindEscalationStep, Step: 3, Repeat: true, IsService: true},
		"step":              {Kind: KindEscalationStep, Step: 1},
		"monitor_burn":      {Kind: KindMonitorBurn, BurnRate: 14.4, Window: "1h"},
		"service_burn":      {Kind: KindServiceBurn, BurnRate: 6, Window: "30d"},
	}
}

func fr044Keys() map[string]*VoiceKeys {
	const g = "https://cerbix.example.com/api/v1/telephony/voice/gather?d=child-1&sig=abc"
	return map[string]*VoiceKeys{"none": nil, "ack": {GatherURL: g}, "ack_snooze": {GatherURL: g, Snooze: true}}
}

// TestFR044I8CallFits (I8): RenderVoice with and without keys, for names of 100,000 characters and
// for names made of `"` and of `&`: the XML parses and is at most 4,000 characters, each name at most
// 60, each sentence at most 250 characters before escaping, and no cut adds "…".
func TestFR044I8CallFits(t *testing.T) {
	names := map[string]rune{"cyrillic": 'ж', "quotes": '"', "ampersands": '&'}
	for nk, r := range names {
		name := strings.Repeat(string(r), 100000)
		for kk, a := range fr044Kinds() {
			for keyName, keys := range fr044Keys() {
				a.SubjectName, a.ProjectName, a.IncidentRef, a.Keys = name, name, "X7K2P9QM", keys
				xmlText := RenderVoice(a, "en-US")
				k := nk + "/" + kk + "/" + keyName
				says, gather, ok := fr044Says(xmlText)
				if !ok {
					t.Fatalf("%s: the XML does not parse", k)
				}
				if n := utf8.RuneCountInString(xmlText); n > 4000 {
					t.Errorf("%s: the XML is %d characters", k, n)
				}
				if gather != (keys != nil) {
					t.Errorf("%s: Gather %v with keys %v", k, gather, keys != nil)
				}
				for _, s := range says {
					if n := utf8.RuneCountInString(s); n > 250 {
						t.Errorf("%s: a sentence of %d characters", k, n)
					}
					if fr044MaxRun(s, r) > 60 {
						t.Errorf("%s: a name of %d characters", k, fr044MaxRun(s, r))
					}
					if strings.Contains(s, "…") {
						t.Errorf("%s: a spoken …", k)
					}
				}
				if !strings.HasPrefix(says[0], "cerbix alert. ") {
					t.Errorf("%s: the call does not say the alert: %q", k, says[0])
				}
			}
		}
	}
}

// TestFR044I8LongPublicAddress (I8, D5): a public address of 10,000 characters in the keypress
// address: the call's XML is at most 4,000 characters, parses, has no keypress offer, and says the alert.
func TestFR044I8LongPublicAddress(t *testing.T) {
	gather := "https://cerbix.example.com/" + strings.Repeat("p", 10000) + "/api/v1/telephony/voice/gather?d=child-1"
	for kk, a := range fr044Kinds() {
		for _, snooze := range []bool{false, true} {
			a.SubjectName, a.ProjectName = "payments-api", "prod"
			a.Keys = &VoiceKeys{GatherURL: gather, Snooze: snooze}
			x := RenderVoice(a, "en-US")
			says, g, ok := fr044Says(x)
			if !ok || utf8.RuneCountInString(x) > 4000 || g || strings.Contains(x, "Press 1") {
				t.Fatalf("%s: %d characters, parses %v, Gather %v", kk, utf8.RuneCountInString(x), ok, g)
			}
			if len(says) == 0 || !strings.HasPrefix(says[0], "cerbix alert. ") {
				t.Fatalf("%s: the alert is not said: %q", kk, x)
			}
		}
	}
}

// TestFR044I8FactsOnceWhenTwiceDoesNotFit (D5): names made of `&` (five characters each once escaped)
// and a long keypress address: said twice the XML would pass 4,000 characters, so the facts are said
// once and the keypress offer is kept. With a short address they are said twice, as today.
func TestFR044I8FactsOnceWhenTwiceDoesNotFit(t *testing.T) {
	a := PhoneAlert{Kind: KindEscalationStep, Step: 3, Repeat: true, IsService: true,
		SubjectName: strings.Repeat("&", 60), ProjectName: strings.Repeat("&", 60)}
	short := "https://cerbix.example.com/g?d=1"
	a.Keys = &VoiceKeys{GatherURL: short, Snooze: true}
	if says, g, _ := fr044Says(RenderVoice(a, "en-US")); len(says) != 3 || !g {
		t.Fatalf("short address: %d sentences, Gather %v; want the facts twice and the offer", len(says), g)
	}
	twice := utf8.RuneCountInString(RenderVoice(a, "en-US"))
	long := "https://cerbix.example.com/" + strings.Repeat("g", 4000-twice+200) + "?d=1"
	a.Keys = &VoiceKeys{GatherURL: long, Snooze: true}
	x := RenderVoice(a, "en-US")
	says, g, ok := fr044Says(x)
	if !ok || utf8.RuneCountInString(x) > 4000 || !g || len(says) != 2 || !strings.HasPrefix(says[0], "cerbix alert. ") ||
		!strings.HasPrefix(says[1], "Press 1") {
		t.Fatalf("long address: %d characters, parses %v, Gather %v, sentences %q", utf8.RuneCountInString(x), ok, g, says)
	}
}

// TestFR044I8SentenceBound (D5): a sentence made long by a value other than a name (a burn's window) is
// cut at 250 characters before escaping, without "…".
func TestFR044I8SentenceBound(t *testing.T) {
	for _, ch := range []string{"w", "&"} {
		a := PhoneAlert{Kind: KindServiceBurn, BurnRate: 6, Window: strings.Repeat(ch, 1000), SubjectName: "checkout", ProjectName: "prod"}
		says, _, ok := fr044Says(RenderVoice(a, "en-US"))
		if !ok || len(says) != 2 {
			t.Fatalf("%q: parses %v, %d sentences", ch, ok, len(says))
		}
		want := "cerbix alert. budget burn on service checkout in prod. burn rate 6 times over "
		want += strings.Repeat(ch, 250-utf8.RuneCountInString(want))
		if says[0] != want || says[1] != want {
			t.Fatalf("%q: sentence %q", ch, says[0])
		}
	}
}

// TestFR044I8SpokenAnswers (I8, D4): a spoken answer names a person in at most 60 characters, cut
// without "…"; within 60 the answer is as before.
func TestFR044I8SpokenAnswers(t *testing.T) {
	long := strings.Repeat("ж", 100000)
	want60 := strings.Repeat("ж", 60)
	if got := VoiceAlreadyAcknowledged(long); got != "Already acknowledged by "+want60+"." {
		t.Errorf("VoiceAlreadyAcknowledged: %d characters", utf8.RuneCountInString(got))
	}
	if got := VoiceSnoozeAlreadyAcknowledged(long); got != "Not snoozed. Already acknowledged by "+want60+"." {
		t.Errorf("VoiceSnoozeAlreadyAcknowledged: %d characters", utf8.RuneCountInString(got))
	}
	for _, q := range []string{`"`, "&"} {
		x := GatherAnswer(VoiceAlreadyAcknowledged(strings.Repeat(q, 100000)), "en-US")
		says, _, ok := fr044Says(x)
		if !ok || len(says) != 1 || fr044MaxRun(says[0], rune(q[0])) != 60 || strings.Contains(x, "…") {
			t.Errorf("%q: parses %v, %q", q, ok, says)
		}
	}
	// A cut of a normalised name: white space runs collapse first, then the cut.
	if got := VoiceAlreadyAcknowledged("  Ada \n Lovelace  "); got != "Already acknowledged by Ada Lovelace." {
		t.Errorf("short name: %q", got)
	}
}

// TestFR044I8SMSRepliesStayGSM7 (I8, D4): an SMS reply naming a person with a 500-character Cyrillic
// name is GSM-7, and the name is its first 57 transliterated characters and "...".
func TestFR044I8SMSRepliesStayGSM7(t *testing.T) {
	by := strings.Repeat("ж", 500)
	name := strings.Repeat("zh", 30)[:57] + "..."
	for k, got := range map[string]string{
		"ack":    ReplyAlreadyAcknowledged(by, "X7K2P9QM", "payments-api"),
		"snooze": ReplySnoozeAlreadyAcknowledged("X7K2P9QM", by),
	} {
		if _, _, ucs2 := smsCost(got); ucs2 {
			t.Errorf("%s: %q is not GSM-7", k, got)
		}
		if !strings.Contains(got, "by "+name+":") && !strings.Contains(got, "by "+name+".") {
			t.Errorf("%s: %q does not name the person in 60 characters ending in ...", k, got)
		}
	}
	if got := ReplyAlreadyAcknowledged(strings.Repeat("Щукин Иван ", 50), "X7K2P9QM", ""); utf8.RuneCountInString(got) > 200 {
		t.Errorf("a reply of %d characters", utf8.RuneCountInString(got))
	}

	// A long subject in every reply that names one (first code review, P2-1). As the inbound handler
	// names it: the current name rendered by ReplySubjectName, labelled; and, for the belt, a label of
	// 100,000 characters no path builds today. Every reply goes through BoundReply, as each one sent does.
	stored := string([]rune(strings.Repeat("Платёжный шлюз ", 6700))[:100000])
	rendered := "Platezhnyy shlyuz Platezhnyy shlyuz Platezhnyy shlyuz Pla..."
	huge := strings.Repeat("payments-api-eu-", 6250)
	replies := func(subj string, svc bool) map[string]string {
		list := []OpenCodeLabel{{"610447", stored, svc}, {"551020", huge, svc}, {"482193", strings.TrimPrefix(subj, "service "), svc}}
		return map[string]string{
			"acknowledged":            ReplyAcknowledged("X7K2P9QM", subj),
			"already acknowledged":    ReplyAlreadyAcknowledged(by, "X7K2P9QM", subj),
			"already resolved":        ReplyAlreadyResolved("X7K2P9QM", subj),
			"nothing to ack":          ReplyNothingToAck(subj),
			"several open":            ReplySeveralOpen("ACK", 5, list),
			"ack permission gone":     ReplyAckPermissionGone("X7K2P9QM", subj),
			"snooze permission gone":  ReplySnoozePermissionGone("X7K2P9QM", subj),
			"snoozed":                 ReplySnoozed(45, "X7K2P9QM", subj),
			"snooze shortened":        ReplySnoozeShortened(12, "X7K2P9QM", subj),
			"nothing to snooze":       ReplyNothingToSnooze(subj),
			"several open, by snooze": ReplySeveralOpen("SNOOZE", 3, list),
		}
	}
	for _, svc := range []bool{false, true} {
		subj := SubjectLabel(ReplySubjectName(stored, EncodingTransliterate), svc)
		if want := map[bool]string{false: rendered, true: "service " + rendered}[svc]; subj != want {
			t.Errorf("the rendered label = %.80q, want %q", subj, want)
		}
		for k, raw := range replies(subj, svc) {
			got := BoundReply(raw)
			if _, _, ucs2 := smsCost(got); ucs2 || utf8.RuneCountInString(got) > alerttext.SMSReplyMaxChars {
				t.Errorf("rendered, %s: %d characters, UCS-2 %v", k, utf8.RuneCountInString(got), ucs2)
			}
			if got != raw {
				t.Errorf("rendered, %s: a reply naming a name of 60 was cut: %.200q", k, got)
			}
			if !strings.Contains(got, rendered) {
				t.Errorf("rendered, %s: %.200q does not name the subject in 60 characters", k, got)
			}
		}
		for k, raw := range replies(huge, svc) {
			got := BoundReply(raw)
			if _, _, ucs2 := smsCost(got); ucs2 || utf8.RuneCountInString(got) > alerttext.SMSReplyMaxChars {
				t.Errorf("huge label, %s: %d characters, UCS-2 %v", k, utf8.RuneCountInString(got), ucs2)
			}
			if utf8.RuneCountInString(raw) > alerttext.SMSReplyMaxChars && !strings.HasSuffix(got, "...") {
				t.Errorf("huge label, %s: cut without \"...\"", k)
			}
		}
	}
}

// TestFR044ReplySubjectName (D4, first code review P2-1): the current name a reply renders itself is cut
// to 60 characters AFTER transliteration, ending in ASCII "..."; within 60 it is RenderSubjectName's,
// byte for byte.
func TestFR044ReplySubjectName(t *testing.T) {
	ascii := strings.Repeat("payments-api-eu-", 6250)
	cyr := string([]rune(strings.Repeat("Платёжный шлюз ", 6700))[:100000])
	for _, c := range []struct {
		name string
		enc  Encoding
		want string
	}{
		{ascii, translit, ascii[:57] + "..."},
		{ascii, unicodeEnc, ascii[:57] + "..."},
		{cyr, translit, "Platezhnyy shlyuz Platezhnyy shlyuz Platezhnyy shlyuz Pla..."},
		{cyr, unicodeEnc, string([]rune(cyr)[:57]) + "..."},
		// 40 characters before transliteration, 160 after: the cut is made after it.
		{strings.Repeat("Щ", 40), translit, strings.Repeat("Shch", 15)[:57] + "..."},
		{strings.Repeat("x", 61), translit, strings.Repeat("x", 57) + "..."},
		// A run of white space is collapsed before the cut is counted.
		{strings.Repeat("ab \n ", 30), translit, strings.Repeat("ab ", 19) + "..."},
	} {
		got := ReplySubjectName(c.name, c.enc)
		if got != c.want || utf8.RuneCountInString(got) > alerttext.PhoneNameMaxChars {
			t.Errorf("ReplySubjectName(%.20q…, %s) = %q, want %q", c.name, c.enc, got, c.want)
		}
	}
	within := []string{"", "?", " a \n b ", "Payments API", "API  Gateway", "API\u00A0Gateway", "db 👨\u200D👩\u200D👧 primary",
		cyrillicName, longMonitor, strings.Repeat("x", 60), strings.Repeat("Щ", 15)}
	for _, n := range within {
		for _, enc := range []Encoding{translit, unicodeEnc} {
			if got, want := ReplySubjectName(n, enc), RenderSubjectName(n, enc); got != want {
				t.Errorf("ReplySubjectName(%q, %s) = %q, want RenderSubjectName's %q", n, enc, got, want)
			}
		}
	}
}

// TestFR044ListReplyCutsEachName (D4, first code review P2-1): each of the three names a list reply shows
// is cut to 60 ending in "...", a name the alert SMS recorded too; the cut is the name's, never the
// "service " prefix's; the reply is then far within 1,600 characters.
func TestFR044ListReplyCutsEachName(t *testing.T) {
	var labels []OpenCodeLabel
	var cut []string
	for i, l := range []string{"a", "b", "c"} {
		name := strings.Repeat(l+"-recorded-", 57)[:566]
		labels = append(labels, OpenCodeLabel{Code: "48219" + string(rune('0'+i)), Name: name, IsService: i == 1})
		cut = append(cut, name[:57]+"...")
	}
	got := ReplySeveralOpen("ACK", 5, labels)
	want := "5 open: ACK 482190 " + cut[0] + ", ACK 482191 service " + cut[1] + ", ACK 482192 " + cut[2] + " and 2 more"
	if got != want {
		t.Errorf("got  %.300q (%d characters)\nwant %q", got, utf8.RuneCountInString(got), want)
	}
	if n := utf8.RuneCountInString(got); n > alerttext.SMSReplyMaxChars {
		t.Errorf("a list reply of %d characters", n)
	}
	// Within 60 a name is shown as it is: 60 exactly, and a name that is not ASCII still has no label.
	if got, want := ReplySeveralOpen("SNOOZE", 2, []OpenCodeLabel{{"482193", longMonitor, false}, {"551020", cyrillicName, true}}),
		"2 open: SNOOZE 482193 "+longMonitor+", SNOOZE 551020"; got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// TestFR044BoundReply (D4): a finished reply of more than 1,600 characters — the provider's limit for
// one message — is cut to 1,600 ending in ASCII "..."; one of 1,600 or fewer is left as it is.
func TestFR044BoundReply(t *testing.T) {
	for _, c := range []struct {
		n    int
		want string
	}{
		{0, ""},
		{1599, strings.Repeat("a", 1599)},
		{1600, strings.Repeat("a", 1600)},
		{1601, strings.Repeat("a", 1597) + "..."},
		{100000, strings.Repeat("a", 1597) + "..."},
	} {
		if got := BoundReply(strings.Repeat("a", c.n)); got != c.want {
			t.Errorf("BoundReply of %d characters: %d characters, want %d", c.n, len(got), len(c.want))
		}
	}
	if alerttext.SMSReplyMaxChars != 1600 {
		t.Errorf("SMSReplyMaxChars = %d", alerttext.SMSReplyMaxChars)
	}
}
