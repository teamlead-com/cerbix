package domain

import (
	"fmt"
	"strings"
	"testing"
)

// FR-047 / NFR-040 (docs/specs/func-channel-config-bounds.md §3 D1–D4, §5 I1–I6): CheckChannelConfig,
// the one judgement of a text channel's config that both doors call before the merge. Counted in
// code points of the value as sent; four-byte characters prove the count is of characters and not
// of bytes for every key, `from` and `to` included — the function runs before Validate, so the
// grammar of a key does not hide its length here.

// channelBoundRow is one row of D1's table that has a length.
type channelBoundRow struct {
	typ ChannelType
	key string
	max int
}

func channelBoundRows() []channelBoundRow {
	return []channelBoundRow{
		{ChannelWebhook, "url", ChannelURLMax},
		{ChannelSlack, "url", ChannelURLMax},
		{ChannelTelegram, "bot_token", ChannelBotTokenMax},
		{ChannelTelegram, "chat_id", ChannelChatIDMax},
		{ChannelEmail, "to", ChannelToMax},
		{ChannelEmail, "from", ChannelFromMax},
		{ChannelEmail, "smtp_host", ChannelSMTPHostMax},
		{ChannelEmail, "smtp_username", ChannelSMTPUsernameMax},
		{ChannelEmail, "smtp_password", ChannelSMTPPasswordMax},
	}
}

func lengthSentence(key string, max int) string {
	return fmt.Sprintf("config.%s must be at most %d characters", key, max)
}

const (
	sentenceAddressCount = "config.to must name at most 50 addresses"
	sentencePort         = "config.smtp_port must be a number from 1 to 65535"
)

func wantChannelConfig(t *testing.T, label string, err error, want string) {
	t.Helper()
	got := ""
	if err != nil {
		got = err.Error()
	}
	if got != want {
		t.Errorf("%s: err = %q, want %q", label, abbrev(got), want)
	}
}

// I1 in characters: every row at its limit in four-byte characters (four times the limit in bytes)
// is accepted, one character more is refused with D2's sentence — at create and at patch, where the
// stored value differs from the sent one.
func TestFR047ChannelConfigCountsCharactersForEveryKey(t *testing.T) {
	for _, r := range channelBoundRows() {
		for _, ch := range []string{"a", "Ж", "𝄞"} {
			at := strings.Repeat(ch, r.max)
			over := at + ch
			for _, stored := range []map[string]string{nil, {r.key: "stored-before"}} {
				label := fmt.Sprintf("%s %s %q×%d stored=%v", r.typ, r.key, ch, r.max, stored != nil)
				wantChannelConfig(t, label+" at the limit", CheckChannelConfig(r.typ, map[string]string{r.key: at}, stored), "")
				wantChannelConfig(t, label+" one over", CheckChannelConfig(r.typ, map[string]string{r.key: over}, stored),
					lengthSentence(r.key, r.max))
			}
		}
		// The value as sent, not trimmed: one space at the end of a value at the limit is one over.
		wantChannelConfig(t, fmt.Sprintf("%s %s a trailing space counts", r.typ, r.key),
			CheckChannelConfig(r.typ, map[string]string{r.key: strings.Repeat("x", r.max) + " "}, nil), lengthSentence(r.key, r.max))
	}
}

// I2: the port is empty, or one to five ASCII digits, the first not 0, from 1 to 65535.
func TestFR047ChannelConfigPort(t *testing.T) {
	for _, ok := range []string{"", "1", "25", "465", "587", "2525", "65535"} {
		wantChannelConfig(t, fmt.Sprintf("port %q", ok), CheckChannelConfig(ChannelEmail, map[string]string{"smtp_port": ok}, nil), "")
	}
	refused := []string{"0", "00", "65536", "99999", "100000", "123456", "abc", " 587", "587 ", "+587", "-1", "5.0",
		"0465", "0587", "٥٨٧", "５８７", "58７", "\t587", "587\n", "5 87",
		strings.Repeat("9", 100000), strings.Repeat("0", 99999) + "1"}
	for _, bad := range refused {
		for _, stored := range []map[string]string{nil, {"smtp_port": "587"}} {
			wantChannelConfig(t, fmt.Sprintf("port %q stored=%v", abbrev(bad), stored != nil),
				CheckChannelConfig(ChannelEmail, map[string]string{"smtp_port": bad}, stored), sentencePort)
		}
	}
}

func addresses(n int, sep string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("u%d@example.com", i)
	}
	return strings.Join(parts, sep)
}

// I3: 50 addresses are accepted, 51 refused; an element empty once trimmed with strings.TrimSpace is
// not counted; a value over 15,000 characters gets the length sentence whatever it holds.
func TestFR047ChannelConfigAddressCount(t *testing.T) {
	cases := []struct {
		name string
		to   string
		want string
	}{
		{"50 addresses", addresses(50, ","), ""},
		{"50 addresses with spaces", addresses(50, " , "), ""},
		{"51 addresses", addresses(51, ","), sentenceAddressCount},
		{"50 addresses and empty elements", ", ," + addresses(50, ",,") + ", \t, ,　,", ""},
		{"51 addresses among empty elements", ",," + addresses(51, ", ,"), sentenceAddressCount},
		{"commas only", strings.Repeat(",", 200), ""},
		{"51 elements that are not addresses", strings.Repeat("x,", 51), sentenceAddressCount},
		{"15,001 commas", strings.Repeat(",", ChannelToMax+1), lengthSentence("to", ChannelToMax)},
		{"51 addresses padded over the length", addresses(51, ",") + strings.Repeat(" ", ChannelToMax), lengthSentence("to", ChannelToMax)},
		{"50 addresses padded to the length", func() string {
			s := addresses(50, ",")
			return s + strings.Repeat(" ", ChannelToMax-len(s))
		}(), ""},
	}
	for _, c := range cases {
		wantChannelConfig(t, c.name, CheckChannelConfig(ChannelEmail, map[string]string{"to": c.to}, nil), c.want)
	}
}

// I4: the first rule broken decides — an unknown key before any limit, the keys in the order of D1's
// table, the length of `to` before its count — the same on every run whatever the map's order; and
// length first, then format: a value within its length goes on to Validate's answer unchanged.
func TestFR047ChannelConfigOrder(t *testing.T) {
	notHTTP := func(n int) string { return "ftp://" + strings.Repeat("h", n-len("ftp://")) }
	if err := CheckChannelConfig(ChannelWebhook, map[string]string{"url": notHTTP(ChannelURLMax + 1)}, nil); err == nil ||
		err.Error() != lengthSentence("url", ChannelURLMax) {
		t.Errorf("url of 2,001 characters not beginning http: %v, want the length sentence", err)
	}
	within := map[string]string{"url": notHTTP(ChannelURLMax)}
	if err := CheckChannelConfig(ChannelWebhook, within, nil); err != nil {
		t.Errorf("url of 2,000 characters not beginning http: %v, want no answer of its own", err)
	}
	ch := NotificationChannel{ProjectID: "p", Name: "n", Type: ChannelWebhook, Config: within}
	if err := ch.Validate(); err == nil || err.Error() != "notification channel: url must be http(s)" {
		t.Errorf("Validate of that url = %v, want today's answer", err)
	}
	// A from within its length that is not an address, and a to within its length naming 50 that are
	// not: no answer here, Validate's own.
	if err := CheckChannelConfig(ChannelEmail, map[string]string{"from": "Alerts <a@example.com>", "to": strings.Repeat("x,", 50)}, nil); err != nil {
		t.Errorf("from and to within their rules: %v, want no answer of their own", err)
	}

	over := func(n int) string { return strings.Repeat("z", n+1) }
	cases := []struct {
		name string
		typ  ChannelType
		cfg  map[string]string
		want string
	}{
		{"bot_token before chat_id", ChannelTelegram,
			map[string]string{"chat_id": over(ChannelChatIDMax), "bot_token": over(ChannelBotTokenMax)}, lengthSentence("bot_token", ChannelBotTokenMax)},
		{"from before smtp_port", ChannelEmail,
			map[string]string{"smtp_port": "abc", "from": over(ChannelFromMax)}, lengthSentence("from", ChannelFromMax)},
		{"an unknown key before both", ChannelTelegram,
			map[string]string{"chat_id": over(ChannelChatIDMax), "bot_token": over(ChannelBotTokenMax), "extra": "v"},
			"config holds a key that a telegram channel does not have"},
		{"an unknown key before from and smtp_port", ChannelEmail,
			map[string]string{"smtp_port": "abc", "from": over(ChannelFromMax), "zzz": ""}, "config holds a key that an email channel does not have"},
		{"the length of to before its count", ChannelEmail,
			map[string]string{"to": addresses(60, ",") + strings.Repeat(" ", ChannelToMax)}, lengthSentence("to", ChannelToMax)},
		{"the count of to before from", ChannelEmail,
			map[string]string{"from": over(ChannelFromMax), "to": addresses(51, ",")}, sentenceAddressCount},
		{"smtp_host before smtp_port", ChannelEmail,
			map[string]string{"smtp_port": "0", "smtp_host": over(ChannelSMTPHostMax)}, lengthSentence("smtp_host", ChannelSMTPHostMax)},
		{"smtp_port before smtp_username", ChannelEmail,
			map[string]string{"smtp_username": over(ChannelSMTPUsernameMax), "smtp_port": "0"}, sentencePort},
		{"smtp_username before smtp_password", ChannelEmail,
			map[string]string{"smtp_password": over(ChannelSMTPPasswordMax), "smtp_username": over(ChannelSMTPUsernameMax)},
			lengthSentence("smtp_username", ChannelSMTPUsernameMax)},
	}
	for _, c := range cases {
		for run := 0; run < 50; run++ { // Go randomises map order: the answer must not follow it
			if err := CheckChannelConfig(c.typ, c.cfg, nil); err == nil || err.Error() != c.want {
				t.Errorf("%s (run %d): %v, want %q", c.name, run, err, c.want)
				break
			}
		}
	}
}

// I5 / D3: on a patch, a key whose sent value is byte for byte the stored one is not judged; any
// other value is — a blank secret by its length, like any other.
func TestFR047ChannelConfigStoredValueRule(t *testing.T) {
	longURL := "https://" + strings.Repeat("u", ChannelURLMax)
	otherLongURL := "https://" + strings.Repeat("v", ChannelURLMax)
	fiftyOne := addresses(51, ",")
	cases := []struct {
		name   string
		typ    ChannelType
		stored map[string]string
		sent   map[string]string
		want   string
	}{
		{"over-long url not named", ChannelWebhook, map[string]string{"url": longURL}, map[string]string{}, ""},
		{"over-long url repeated", ChannelWebhook, map[string]string{"url": longURL}, map[string]string{"url": longURL}, ""},
		{"over-long url changed to another over-long", ChannelWebhook, map[string]string{"url": longURL},
			map[string]string{"url": otherLongURL}, lengthSentence("url", ChannelURLMax)},
		{"over-long url repeated with a space more", ChannelWebhook, map[string]string{"url": longURL},
			map[string]string{"url": longURL + " "}, lengthSentence("url", ChannelURLMax)},
		{"over-long url changed to a valid one", ChannelWebhook, map[string]string{"url": longURL},
			map[string]string{"url": "https://hooks.example.com/x"}, ""},
		{"non-numeric port repeated", ChannelEmail, map[string]string{"smtp_port": "abc"}, map[string]string{"smtp_port": "abc"}, ""},
		{"non-numeric port not named", ChannelEmail, map[string]string{"smtp_port": "abc"}, map[string]string{"smtp_host": "h"}, ""},
		{"non-numeric port changed to another", ChannelEmail, map[string]string{"smtp_port": "abc"},
			map[string]string{"smtp_port": "abd"}, sentencePort},
		{"non-numeric port changed to a number", ChannelEmail, map[string]string{"smtp_port": "abc"}, map[string]string{"smtp_port": "25"}, ""},
		{"51 addresses repeated", ChannelEmail, map[string]string{"to": fiftyOne}, map[string]string{"to": fiftyOne}, ""},
		{"51 addresses changed to 52", ChannelEmail, map[string]string{"to": fiftyOne},
			map[string]string{"to": addresses(52, ",")}, sentenceAddressCount},
		{"51 addresses changed to 50", ChannelEmail, map[string]string{"to": fiftyOne}, map[string]string{"to": addresses(50, ",")}, ""},
		// Blank secrets: judged by their length, whatever is stored.
		{"url empty over a long stored one", ChannelWebhook, map[string]string{"url": longURL}, map[string]string{"url": ""}, ""},
		{"url of 3 spaces over a long stored one", ChannelSlack, map[string]string{"url": longURL}, map[string]string{"url": "   "}, ""},
		{"url of 2,001 spaces", ChannelWebhook, map[string]string{"url": longURL},
			map[string]string{"url": strings.Repeat(" ", ChannelURLMax+1)}, lengthSentence("url", ChannelURLMax)},
		{"bot_token of 3 spaces", ChannelTelegram, map[string]string{"bot_token": strings.Repeat("b", 300)}, map[string]string{"bot_token": "   "}, ""},
		{"bot_token of 201 spaces", ChannelTelegram, map[string]string{"bot_token": "t"},
			map[string]string{"bot_token": strings.Repeat(" ", ChannelBotTokenMax+1)}, lengthSentence("bot_token", ChannelBotTokenMax)},
		{"smtp_password of 3 spaces", ChannelEmail, map[string]string{"smtp_password": strings.Repeat("p", 2000)},
			map[string]string{"smtp_password": "   "}, ""},
		{"smtp_password of 1,025 spaces", ChannelEmail, map[string]string{"smtp_password": "p"},
			map[string]string{"smtp_password": strings.Repeat(" ", ChannelSMTPPasswordMax+1)}, lengthSentence("smtp_password", ChannelSMTPPasswordMax)},
		{"smtp_password of 1,025 spaces equal to the stored bytes", ChannelEmail,
			map[string]string{"smtp_password": strings.Repeat(" ", ChannelSMTPPasswordMax+1)},
			map[string]string{"smtp_password": strings.Repeat(" ", ChannelSMTPPasswordMax+1)}, ""},
		{"a key the stored channel lacks, sent empty", ChannelEmail, map[string]string{}, map[string]string{"smtp_port": ""}, ""},
	}
	for _, c := range cases {
		wantChannelConfig(t, c.name, CheckChannelConfig(c.typ, c.sent, c.stored), c.want)
	}
	// At create the same blank secrets are judged by their length too.
	wantChannelConfig(t, "create: url of 3 spaces", CheckChannelConfig(ChannelWebhook, map[string]string{"url": "   "}, nil), "")
	wantChannelConfig(t, "create: url of 2,001 spaces",
		CheckChannelConfig(ChannelWebhook, map[string]string{"url": strings.Repeat(" ", ChannelURLMax+1)}, nil), lengthSentence("url", ChannelURLMax))
}

// I6 / D4: a key the type does not have is refused with one of four sentences, which name neither
// the key nor its value — with a value, empty, a secret of another type sent blank, and a key the
// stored channel already holds repeated. Other types are not this function's.
func TestFR047ChannelConfigUnknownKeys(t *testing.T) {
	want := map[ChannelType]string{
		ChannelWebhook:  "config holds a key that a webhook channel does not have",
		ChannelSlack:    "config holds a key that a slack channel does not have",
		ChannelTelegram: "config holds a key that a telegram channel does not have",
		ChannelEmail:    "config holds a key that an email channel does not have",
	}
	const marker = "MARKER-fr047-unit"
	for typ, sentence := range want {
		for _, key := range []string{"extra" + marker, "URL", "url ", "", "smtp_port_" + marker} {
			for _, v := range []string{marker, ""} {
				for _, stored := range []map[string]string{nil, {key: v}} {
					err := CheckChannelConfig(typ, map[string]string{key: v}, stored)
					wantChannelConfig(t, fmt.Sprintf("%s key %q value %q stored=%v", typ, key, v, stored != nil), err, sentence)
					if err != nil && strings.Contains(err.Error(), marker) {
						t.Errorf("%s: the answer %q holds the key or the value", typ, err)
					}
				}
			}
		}
	}
	// A key of another text type, a secret sent blank included.
	wantChannelConfig(t, "url sent blank on telegram",
		CheckChannelConfig(ChannelTelegram, map[string]string{"url": "", "bot_token": "t", "chat_id": "c"}, nil), want[ChannelTelegram])
	wantChannelConfig(t, "url of spaces on telegram, patch",
		CheckChannelConfig(ChannelTelegram, map[string]string{"url": "   "}, map[string]string{"bot_token": "t", "chat_id": "c"}), want[ChannelTelegram])
	wantChannelConfig(t, "bot_token on email", CheckChannelConfig(ChannelEmail, map[string]string{"bot_token": ""}, nil), want[ChannelEmail])
	wantChannelConfig(t, "smtp_password on webhook", CheckChannelConfig(ChannelWebhook, map[string]string{"smtp_password": "x"}, nil), want[ChannelWebhook])
	wantChannelConfig(t, "chat_id on slack", CheckChannelConfig(ChannelSlack, map[string]string{"chat_id": "1"}, nil), want[ChannelSlack])
	// A stored unknown key the patch does not name is not judged.
	wantChannelConfig(t, "stored unknown key not named",
		CheckChannelConfig(ChannelWebhook, map[string]string{"url": "https://x"}, map[string]string{"url": "https://y", "extra": "v"}), "")
	// The types that are not this function's: unchanged, whatever is sent.
	for _, typ := range []ChannelType{ChannelSMS, ChannelVoice, "pager", ""} {
		wantChannelConfig(t, fmt.Sprintf("type %q", typ),
			CheckChannelConfig(typ, map[string]string{"extra": "v", "url": strings.Repeat("u", 3000)}, nil), "")
	}
	// No config at all.
	wantChannelConfig(t, "nil config", CheckChannelConfig(ChannelWebhook, nil, nil), "")
	wantChannelConfig(t, "empty config", CheckChannelConfig(ChannelEmail, map[string]string{}, map[string]string{"to": "a@b.c"}), "")
}
