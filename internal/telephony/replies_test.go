package telephony

import (
	"strings"
	"testing"
)

const (
	pay = "payments-api"
	chk = "service checkout"
	ref = "X7K2P9QM"
)

func TestRepliesVerbatim(t *testing.T) {
	three := []OpenCodeLabel{{"610447", "search", false}, {"551020", "checkout", true}, {"482193", pay, false}}
	cases := []struct {
		got, want string
		septets   int // 0: not pinned by the mock
	}{
		{ReplyAcknowledged(ref, pay), "Acknowledged: incident X7K2P9QM payments-api.", 45},
		{ReplyAlreadyAcknowledged("Chen Li", ref, pay), "Already acknowledged by Chen Li: incident X7K2P9QM payments-api.", 64},
		{ReplyAlreadyAcknowledged("", ref, pay), "Already acknowledged: incident X7K2P9QM payments-api.", 53},
		{ReplyAlreadyResolved(ref, pay), "Already resolved: incident X7K2P9QM payments-api.", 49},
		{ReplyNothingToAck(pay), "Nothing to acknowledge: payments-api has no open incident.", 58},
		{ReplySeveralOpen("ACK", 2, []OpenCodeLabel{{"482193", pay, false}, {"551020", "checkout", true}}), "2 open: ACK 482193 payments-api, ACK 551020 service checkout", 60},
		{ReplySeveralOpen("ACK", 5, three), "5 open: ACK 610447 search, ACK 551020 service checkout, ACK 482193 payments-api and 2 more", 90},
		{ReplySeveralOpen("ACK", 3, three), "3 open: ACK 610447 search, ACK 551020 service checkout, ACK 482193 payments-api", 0},
		{ReplySeveralOpen("SNOOZE", 2, []OpenCodeLabel{{"482193", pay, false}, {"551020", "checkout", true}}), "2 open: SNOOZE 482193 payments-api, SNOOZE 551020 service checkout", 66},
		{ReplyWrongCode("ACK", "482139"), "ACK 482139: no open alert has this code.", 40},
		{ReplyWrongCode("SNOOZE", "482139"), "SNOOZE 482139: no open alert has this code.", 0},
		{ReplyNoOpenCode(), "No open alert for this number.", 30},
		{ReplyAckPermissionGone(ref, pay), "Not acknowledged: you may no longer acknowledge incident X7K2P9QM payments-api.", 79},
		{ReplySnoozePermissionGone(ref, pay), "Not snoozed: you may no longer snooze incident X7K2P9QM payments-api.", 69},
		{ReplySnoozed(45, ref, pay), "Snoozed for 45 minutes: incident X7K2P9QM payments-api.", 55},
		{ReplySnoozed(30, ref, pay), "Snoozed for 30 minutes: incident X7K2P9QM payments-api.", 55},
		{ReplySnoozed(1, ref, pay), "Snoozed for 1 minute: incident X7K2P9QM payments-api.", 0},
		{ReplySnoozeShortened(12, ref, pay), "Snoozed for 12 minutes - the 4 hour limit is reached: incident X7K2P9QM payments-api.", 85},
		{ReplySnoozeShortened(1, ref, pay), "Snoozed for 1 minute - the 4 hour limit is reached: incident X7K2P9QM payments-api.", 0},
		{ReplySnoozeLimit(ref), "Not snoozed: incident X7K2P9QM has used its 4 hour snooze limit.", 64},
		{ReplySnoozeNoLadder(ref), "Not snoozed: no escalation is scheduled for incident X7K2P9QM.", 62},
		{ReplySnoozeAlreadyAcknowledged(ref, "Chen Li"), "Not snoozed: incident X7K2P9QM is already acknowledged by Chen Li.", 66},
		{ReplySnoozeAlreadyAcknowledged(ref, ""), "Not snoozed: incident X7K2P9QM is already acknowledged.", 0},
		{ReplySnoozeAlreadyResolved(ref), "Not snoozed: incident X7K2P9QM is already resolved.", 51},
		{ReplyNothingToSnooze(pay), "Nothing to snooze: payments-api has no open incident.", 53},
		{ReplyMinutesOutOfRange("482193"), "SNOOZE takes 1 to 120 minutes, e.g. SNOOZE 482193 45", 52},
		{ReplyMinutesOutOfRangeNoCode(), "Minutes must be 1-120. Reply SNOOZE <code> <minutes>.", 0},
		{ReplyHelp(), "cerbix: reply ACK <code> to acknowledge, or SNOOZE <code> <minutes> (1-120) to pause escalation. With one open alert the code can be left out.", 142},
		// voice
		{VoiceAcknowledged, "Acknowledged.", 0},
		{VoiceAlreadyAcknowledged("Chen Li"), "Already acknowledged by Chen Li.", 0},
		{VoiceAlreadyAcknowledged(""), "Already acknowledged.", 0},
		{VoiceAlreadyResolved, "This incident is already resolved.", 0},
		{VoiceNothingToAck, "There is nothing to acknowledge.", 0},
		{VoiceAckPermissionGone, "You may no longer acknowledge this incident.", 0},
		{VoiceSnoozed(30), "Snoozed for 30 minutes.", 0},
		{VoiceSnoozed(1), "Snoozed for 1 minute.", 0},
		{VoiceSnoozeShortened(12), "Snoozed for 12 minutes. The 4 hour limit is reached.", 0},
		{VoiceSnoozeLimit, "Not snoozed. The 4 hour limit is reached.", 0},
		{VoiceSnoozeNoLadder, "Not snoozed. No escalation is scheduled.", 0},
		{VoiceSnoozeAlreadyAcknowledged("Chen Li"), "Not snoozed. Already acknowledged by Chen Li.", 0},
		{VoiceSnoozeAlreadyAcknowledged(""), "Not snoozed. Already acknowledged.", 0},
		{VoiceSnoozeAlreadyResolved, "Not snoozed. This incident is already resolved.", 0},
		{VoiceSnoozePermissionGone, "Not snoozed. You may no longer snooze this incident.", 0},
		{VoiceNothingToSnooze, "Not snoozed. There is nothing to snooze.", 0},
		{VoiceGoodbye, "Goodbye.", 0},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got  %q\nwant %q", c.got, c.want)
			continue
		}
		if c.septets != 0 {
			if u, _, ucs2 := smsCost(c.got); u != c.septets || ucs2 {
				t.Errorf("%q: %d septets (ucs2 %v), mock says %d", c.got, u, ucs2, c.septets)
			}
		}
	}
}

func TestRepliesAreASCIIAndNameNoTimeOfDay(t *testing.T) {
	subj := SubjectLabel("Платёжный шлюз", true)
	by := "Чен Ли"
	all := []string{
		ReplyAcknowledged(ref, subj), ReplyAlreadyAcknowledged(by, ref, subj), ReplyAlreadyResolved(ref, subj),
		ReplyNothingToAck(subj), ReplySeveralOpen("SNOOZE", 4, []OpenCodeLabel{{"123456", "Платёжный шлюз", true}}),
		ReplyAckPermissionGone(ref, subj), ReplySnoozePermissionGone(ref, subj), ReplySnoozed(1, ref, subj),
		ReplySnoozeShortened(12, ref, subj), ReplySnoozeLimit(ref), ReplySnoozeNoLadder(ref),
		ReplySnoozeAlreadyAcknowledged(ref, by), ReplyNothingToSnooze(subj), ReplyMinutesOutOfRange("123456"),
		ReplyMinutesOutOfRangeNoCode(), ReplyHelp(), ReplyNoOpenCode(), ReplyWrongCode("ACK", "123456"),
	}
	for _, s := range all {
		if !isASCII(s) {
			t.Errorf("not ASCII: %q", s)
		}
		if _, _, ucs2 := smsCost(s); ucs2 {
			t.Errorf("UCS-2: %q", s)
		}
		for _, bad := range []string{" AM", " PM", "am ", "pm ", "UTC", "o'clock"} {
			if strings.Contains(s, bad) {
				t.Errorf("time of day in %q", s)
			}
		}
	}
	// a nameless acknowledger once transliteration empties the name
	if got := ReplyAlreadyAcknowledged("\u0001 ", ref, pay); got != "Already acknowledged: incident X7K2P9QM payments-api." {
		t.Errorf("got %q", got)
	}
}

func TestReplyTwiMLEscapes(t *testing.T) {
	if got, want := SMSReplyTwiML(`a <b> & "c"`), `<Response><Message>a &lt;b&gt; &amp; &#34;c&#34;</Message></Response>`; got != want {
		t.Errorf("got %s", got)
	}
	if EmptyTwiML != "<Response/>" {
		t.Error(EmptyTwiML)
	}
	if got, want := GatherAnswer("Acknowledged & done.", `en"US`), `<Response><Say language="en&#34;US">Acknowledged &amp; done.</Say></Response>`; got != want {
		t.Errorf("got %s", got)
	}
}
