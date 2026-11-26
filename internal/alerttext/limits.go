// Package alerttext bounds the names written into an outbound text and the finished text itself
// (FR-044 / NFR-037, docs/specs/func-alert-text-bounds.md). It is a leaf package — standard library
// only — so that internal/domain, internal/notify, internal/subscribe, internal/mailer and
// internal/telephony can all call it.
package alerttext

// The limits of FR-044, in one place. Each is counted in Unicode code points unless its name says
// otherwise.
const (
	// NameMax is the longest name a door accepts for a monitor, a service, a project, an
	// organisation, a notification channel, a status page (its title), a component, an escalation
	// policy and an on-call schedule (spec D1), and the length alerttext.Name cuts such a name to in
	// a chat, mail or webhook text (spec D4 step 5).
	NameMax = 120

	// DisplayNameMax is the longest user display name (spec D1); a sign-in cuts a longer one (D2),
	// and a text naming a person cuts it to this (D4 step 5).
	DisplayNameMax = 120

	// TitleMax is the longest incident title (spec D1): the length a mail subject is already cut to.
	TitleMax = 200

	// BodyMax is the longest incident update body, the opening one included (spec D1).
	BodyMax = 10000

	// TelegramMaxUTF16 bounds a finished Telegram text (spec D5). The provider's limit: "1-4096
	// characters after entities parsing", which its API counts in UTF-16 code units.
	TelegramMaxUTF16 = 4096

	// SlackMaxChars bounds a finished Slack text (spec D5). Ours: the provider advises 4,000
	// characters and truncates at 40,000.
	SlackMaxChars = 4000

	// WebhookTextMaxChars bounds the `text` key of a notification channel of type webhook (spec D5).
	// Ours; the `monitor` key keeps the stored name.
	WebhookTextMaxChars = 4000

	// MailSubjectMaxChars bounds a mail's subject (spec D5, sec-hardening-3 §4.2): the first line of
	// the text, at most this many characters; the body is not cut.
	MailSubjectMaxChars = 200

	// VoiceSentenceMaxChars bounds each sentence of a call before XML escaping (spec D5); the cut is
	// made on the sentence, without "…".
	VoiceSentenceMaxChars = 250

	// VoiceXMLMaxChars bounds the finished XML of a call (spec D5). The provider's limit: "Max 4000
	// characters" for a call's inline instructions.
	VoiceXMLMaxChars = 4000

	// PhoneNameMaxChars is the longest name a call says (the subject's and the project's), a spoken
	// answer says (the person's), and an SMS reply writes after transliteration (spec D4, phone
	// texts); a phone fallback line already cuts its name to the same length (func-phone-alerts.md).
	PhoneNameMaxChars = 60

	// SMSReplyMaxChars bounds a finished SMS reply to an inbound SMS (spec D4, phone texts). The
	// provider's limit for one message: a message body is at most 1,600 characters
	// (func-phone-alerts.md §5.2); a longer reply is cut to it, ending in ASCII "...".
	SMSReplyMaxChars = 1600
)
