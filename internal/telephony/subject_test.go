package telephony

import (
	"strings"
	"testing"
)

// TestRenderSMSSubjectIsTheNameAsSent: RenderSMS returns the subject's name exactly as the text carries
// it (§5.2 revision 12) — normalised, transliterated or not, shortened with its "..." when the text cut
// it, whole when nothing was cut — and never with the "service " prefix the frame writes before it.
func TestRenderSMSSubjectIsTheNameAsSent(t *testing.T) {
	svc := PhoneAlert{Kind: KindServiceHealth, State: "down", SubjectName: "checkout", ProjectName: "prod", IncidentRef: serviceRef, PublicBaseURL: exampleBase}
	budget := PhoneAlert{Kind: KindEscalationStep, Step: 3, Repeat: true, IsService: true,
		SubjectName: "проверка-платежей", ProjectName: "продакшн", IncidentRef: serviceRef, PublicBaseURL: exampleBase}
	cases := []struct {
		name  string
		alert PhoneAlert
		enc   Encoding
		max   int
		want  string
	}{
		{"whole", withCode(monitorDown("payments-api", "prod", monitorRef, exampleBase), true), translit, 1, "payments-api"},
		{"service, without its prefix", withCode(svc, true), translit, 1, "checkout"},
		{"shortened with the code (6l-3)", withCode(monitorDown(longMonitor, longProject, monitorRef, exampleBase), true), translit, 1, "payments-..."},
		{"shortened without a code (6e)", monitorDown(longMonitor, longProject, monitorRef, exampleBase), translit, 1, "payments-api-eu-c..."},
		{"transliterated", withCode(monitorDown(cyrillicName, cyrillicProj, monitorRef, exampleBase), false), translit, 2, "Platezhnyy shlyuz"},
		{"unicode, as written", withCode(monitorDown(cyrillicName, cyrillicProj, monitorRef, exampleBase), false), unicodeEnc, 1, cyrillicName},
		{"unicode, shortened", budget, unicodeEnc, 1, "проверка-..."},
		{"normalised", withCode(monitorDown("  pay\n\tments​-api ", "prod", monitorRef, exampleBase), false), translit, 1, "pay ments-api"},
		{"never empty", withCode(monitorDown("\u0001", "prod", monitorRef, exampleBase), false), translit, 1, "?"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sms, err := RenderSMS(c.alert, c.enc, c.max)
			if err != nil {
				t.Fatal(err)
			}
			if sms.Subject != c.want {
				t.Fatalf("Subject = %q, want %q (text %q)", sms.Subject, c.want, sms.Text)
			}
			// The name stands in the text right after the head, followed by the project or the rest.
			if !strings.Contains(sms.Text, ": "+sms.Subject+" ") && !strings.Contains(sms.Text, "] DOWN "+sms.Subject+" ") &&
				!strings.Contains(sms.Text, " service "+sms.Subject+" ") {
				t.Errorf("text %q does not carry the subject %q where the frame puts it", sms.Text, sms.Subject)
			}
		})
	}
}

// TestRenderSubjectNameIsTheUnshortenedName: the fallback for a row that recorded no name — the current
// name rendered with the current encoding, never shortened.
func TestRenderSubjectNameIsTheUnshortenedName(t *testing.T) {
	for _, c := range []struct {
		name string
		enc  Encoding
		want string
	}{
		{cyrillicName, translit, "Platezhnyy shlyuz"},
		{cyrillicName, unicodeEnc, cyrillicName},
		{longMonitor, translit, longMonitor},
		{" a \n b ", unicodeEnc, "a b"},
		{"", translit, "?"},
	} {
		if got := RenderSubjectName(c.name, c.enc); got != c.want {
			t.Errorf("RenderSubjectName(%q, %s) = %q, want %q", c.name, c.enc, got, c.want)
		}
	}
}

// TestSubjectLabelLeavesOutANameThatIsNotASCII (§5.2 revision 12): the label takes the name as the SMS
// rendered it; one that is not ASCII — a `unicode` instance's — is left out, not transliterated.
func TestSubjectLabelLeavesOutANameThatIsNotASCII(t *testing.T) {
	for _, c := range []struct {
		name      string
		isService bool
		want      string
	}{
		{"payments-api", false, "payments-api"},
		{"checkout", true, "service checkout"},
		{"payments-...", false, "payments-..."},
		{"Platezhnyy shlyuz", true, "service Platezhnyy shlyuz"},
		{cyrillicName, false, ""},
		{cyrillicName, true, ""},
		{"проверка-...", true, ""},
		{"café", false, ""},
		// ASCII, but outside GSM-7: it would turn the reply into UCS-2 (§5.2: replies never do).
		{"pay`ments", false, ""},
		{"", false, ""},
	} {
		if got := SubjectLabel(c.name, c.isService); got != c.want {
			t.Errorf("SubjectLabel(%q, %v) = %q, want %q", c.name, c.isService, got, c.want)
		}
	}
}

// TestRepliesWithoutASubject: with no label every reply names the reference alone, a list entry is its
// code alone, and the no-incident replies say only that — never a double space, never " .".
func TestRepliesWithoutASubject(t *testing.T) {
	cases := []struct{ got, want string }{
		{ReplyAcknowledged(ref, ""), "Acknowledged: incident X7K2P9QM."},
		{ReplyAlreadyAcknowledged("Ann", ref, ""), "Already acknowledged by Ann: incident X7K2P9QM."},
		{ReplyAlreadyAcknowledged("", ref, ""), "Already acknowledged: incident X7K2P9QM."},
		{ReplyAlreadyResolved(ref, ""), "Already resolved: incident X7K2P9QM."},
		{ReplyNothingToAck(""), "Nothing to acknowledge: no open incident."},
		{ReplyNothingToSnooze(""), "Nothing to snooze: no open incident."},
		{ReplyAckPermissionGone(ref, ""), "Not acknowledged: you may no longer acknowledge incident X7K2P9QM."},
		{ReplySnoozePermissionGone(ref, ""), "Not snoozed: you may no longer snooze incident X7K2P9QM."},
		{ReplySnoozed(45, ref, ""), "Snoozed for 45 minutes: incident X7K2P9QM."},
		{ReplySnoozed(1, ref, ""), "Snoozed for 1 minute: incident X7K2P9QM."},
		{ReplySnoozeShortened(12, ref, ""), "Snoozed for 12 minutes - the 4 hour limit is reached: incident X7K2P9QM."},
		{ReplySeveralOpen("ACK", 2, []OpenCodeLabel{{"482193", "", false}, {"551020", "checkout", false}}), "2 open: ACK 482193, ACK 551020 checkout"},
		{ReplySeveralOpen("SNOOZE", 2, []OpenCodeLabel{{"482193", "checkout", true}, {"551020", "", false}}), "2 open: SNOOZE 482193 service checkout, SNOOZE 551020"},
		{ReplySeveralOpen("ACK", 5, []OpenCodeLabel{{"610447", "", false}, {"551020", "", false}, {"482193", "", false}}), "5 open: ACK 610447, ACK 551020, ACK 482193 and 2 more"},
		// with a label they stay as they were
		{ReplyNothingToAck("payments-api"), "Nothing to acknowledge: payments-api has no open incident."},
		{ReplyNothingToSnooze("service checkout"), "Nothing to snooze: service checkout has no open incident."},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got  %q\nwant %q", c.got, c.want)
		}
		for _, bad := range []string{"  ", " .", " ,", ": ."} {
			if strings.Contains(c.got, bad) {
				t.Errorf("%q contains %q", c.got, bad)
			}
		}
	}
}
