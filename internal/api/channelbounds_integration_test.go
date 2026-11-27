package api_test

// FR-047 / NFR-040 (docs/specs/func-channel-config-bounds.md §4.1, §5 I1–I7, §6): the two doors of a
// text notification channel's config over the REAL store, the stored row read back through it
// (decrypted): I1 the limit of every key at create and at patch, I2 the port, I3 the address count,
// I4 the order, I5 an old value that breaks its rule stays editable, I6 a key the type does not
// have, I7 no answer and no log line holds a value of config. That the count is of characters and
// not bytes for every key is proved by the domain's unit tests (channelconfig_test.go), which judge
// a value before Validate; here each value is built inside its key's grammar.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// leakMarker is in every value a test expects refused: no answer and no log line may hold it (I7).
const leakMarker = "FR047LEAKMARKER"

// chanEnv is boundsDB whose router logs into a buffer, at debug level.
type chanEnv struct {
	*boundsDB
	logs *syncBuffer
}

func newChanEnv(t *testing.T) *chanEnv {
	t.Helper()
	d := newBoundsDB(t)
	logs := &syncBuffer{}
	d.h = api.New(d.st, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), 8).Router()
	e := &chanEnv{boundsDB: d, logs: logs}
	t.Cleanup(func() {
		if strings.Contains(logs.String(), leakMarker) {
			t.Errorf("I7: a log line holds a value of config:\n%s", truncate(logs.String()))
		}
	})
	return e
}

func (e *chanEnv) createChannel(typ string, cfg map[string]string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"type": typ, "name": e.uniq("fr047 " + typ), "config": cfg})
	return e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/notification-channels", string(raw))
}

func (e *chanEnv) patchChannel(id string, cfg map[string]string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"config": cfg})
	return e.do(http.MethodPatch, "/api/v1/notification-channels/"+id, string(raw))
}

// seed stores a channel through the store, bypassing the doors: how a channel stored before FR-047
// holds a value that breaks D1 or a key its type does not have (Validate, which the store runs, has
// no limit).
func (e *chanEnv) seed(typ domain.ChannelType, cfg map[string]string) string {
	e.t.Helper()
	ch, err := e.st.CreateNotificationChannel(e.ctx, domain.NotificationChannel{ProjectID: e.projID, Type: typ,
		Name: e.uniq("seeded " + string(typ)), Config: cfg, Enabled: true})
	if err != nil {
		e.t.Fatalf("seed %s channel: %v", typ, err)
	}
	return ch.ID
}

// config reads a channel's stored config back through the store, decrypted.
func (e *chanEnv) config(id string) map[string]string {
	e.t.Helper()
	ch, err := e.st.GetNotificationChannel(e.ctx, id)
	if err != nil {
		e.t.Fatalf("read channel %s: %v", id, err)
	}
	return ch.Config
}

func (e *chanEnv) channelCount() int {
	e.t.Helper()
	var n int
	if err := e.conn.QueryRow(e.ctx, `SELECT count(*) FROM notification_channels`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// refusedChannel asserts 400 {"error": want} exactly, and that the answer holds no value (I7).
func refusedChannel(t *testing.T, label string, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusBadRequest || body["error"] != want || len(body) != 1 {
		t.Errorf("%s = %d %s, want 400 {\"error\":%q}", label, rec.Code, truncate(rec.Body.String()), want)
	}
	if strings.Contains(rec.Body.String(), leakMarker) {
		t.Errorf("%s: I7: the answer holds a value of config: %s", label, truncate(rec.Body.String()))
	}
}

func lengthRefusal(key string, max int) string {
	return fmt.Sprintf("config.%s must be at most %d characters", key, max)
}

const (
	addressCountRefusal = "config.to must name at most 50 addresses"
	portRefusal         = "config.smtp_port must be a number from 1 to 65535"
)

func unknownKeyRefusal(typ string) string {
	article := "a"
	if typ == "email" {
		article = "an"
	}
	return fmt.Sprintf("config holds a key that %s %s channel does not have", article, typ)
}

func sameConfig(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: stored keys %v, want %v", label, keysOf(got), keysOf(want))
		return
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: stored %s = %q (%d characters), want %q (%d characters)", label, k, truncate(g),
				utf8.RuneCountInString(g), truncate(w), utf8.RuneCountInString(w))
		}
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func copyConfig(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// --- values of n characters inside each key's grammar ---

// fourByte is n characters: the marker (when asked) and four-byte characters after it.
func fourByte(n int, marked bool) string {
	head := ""
	if marked {
		head = leakMarker
	}
	return head + strings.Repeat("𝄞", n-len(head))
}

// httpsURL is a URL of n characters: the scheme, then four-byte characters.
func httpsURL(n int, marked bool) string { return "https://" + fourByte(n-len("https://"), marked) }

// paddedFrom is a valid sender address padded with spaces at both ends to n characters.
func paddedFrom(n int, marked bool) string {
	addr := "alerts@example.com"
	if marked {
		addr = "alerts-" + leakMarker + "@example.com"
	}
	pad := n - len(addr)
	return strings.Repeat(" ", pad/2) + addr + strings.Repeat(" ", pad-pad/2)
}

// paddedTo is a recipient list of n characters: valid addresses, empty elements, and spaces and
// separators up to the length.
func paddedTo(n int, marked bool) string {
	base := "ops@example.com, ,dev@example.com,, "
	if marked {
		base = "ops-" + leakMarker + "@example.com, ,dev@example.com,, "
	}
	pad := n - len(base)
	s := base + strings.Repeat(" ,", pad/2)
	if pad%2 == 1 {
		s += " "
	}
	return s
}

func listOf(n int, marked bool) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("u%d@example.com", i)
	}
	if marked {
		parts[0] = "u-" + leakMarker + "@example.com"
	}
	return strings.Join(parts, ",")
}

// chanKey is one row of D1 with a length, and a valid config of its type to carry it.
type chanKey struct {
	typ   string
	key   string
	max   int
	value func(n int, marked bool) string
	base  map[string]string
}

func chanKeys() []chanKey {
	hook := map[string]string{"url": "https://hooks.example.com/x"}
	tg := map[string]string{"bot_token": "10" + "20" + ":fake-token", "chat_id": "-100"}
	mail := map[string]string{"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp.example.com"}
	return []chanKey{
		{"webhook", "url", domain.ChannelURLMax, httpsURL, hook},
		{"slack", "url", domain.ChannelURLMax, httpsURL, hook},
		{"telegram", "bot_token", domain.ChannelBotTokenMax, fourByte, tg},
		{"telegram", "chat_id", domain.ChannelChatIDMax, fourByte, tg},
		{"email", "to", domain.ChannelToMax, paddedTo, mail},
		{"email", "from", domain.ChannelFromMax, paddedFrom, mail},
		{"email", "smtp_host", domain.ChannelSMTPHostMax, fourByte, mail},
		{"email", "smtp_username", domain.ChannelSMTPUsernameMax, fourByte, mail},
		{"email", "smtp_password", domain.ChannelSMTPPasswordMax, fourByte, mail},
	}
}

// I1: every row of D1 with a length, at create and at patch — at the limit accepted and stored byte
// for byte, one over refused with D2's sentence and nothing written.
func TestFR047EveryKeyAtItsLimitThroughBothDoors(t *testing.T) {
	e := newChanEnv(t)
	for _, k := range chanKeys() {
		label := k.typ + " " + k.key
		at, over := k.value(k.max, false), k.value(k.max+1, true)
		if utf8.RuneCountInString(at) != k.max || utf8.RuneCountInString(over) != k.max+1 {
			t.Fatalf("%s: built %d and %d characters", label, utf8.RuneCountInString(at), utf8.RuneCountInString(over))
		}

		// create
		cfg := copyConfig(k.base)
		cfg[k.key] = at
		rec := e.createChannel(k.typ, cfg)
		id := e.createdID("create "+label+" at the limit", rec)
		sameConfig(t, "create "+label+" at the limit", e.config(id), cfg)

		before := e.channelCount()
		cfg[k.key] = over
		refusedChannel(t, "create "+label+" one over", e.createChannel(k.typ, cfg), lengthRefusal(k.key, k.max))
		if n := e.channelCount(); n != before {
			t.Errorf("create %s one over: %d channels, want %d (nothing written)", label, n, before)
		}

		// patch
		id = e.createdID("create "+label, e.createChannel(k.typ, k.base))
		ok2xx(t, "patch "+label+" at the limit", e.patchChannel(id, map[string]string{k.key: at}))
		want := copyConfig(k.base)
		want[k.key] = at
		sameConfig(t, "patch "+label+" at the limit", e.config(id), want)
		refusedChannel(t, "patch "+label+" one over", e.patchChannel(id, map[string]string{k.key: over}), lengthRefusal(k.key, k.max))
		sameConfig(t, "patch "+label+" one over leaves the row", e.config(id), want)
	}
}

// I2: smtp_port through both doors.
func TestFR047SMTPPortThroughBothDoors(t *testing.T) {
	e := newChanEnv(t)
	mail := map[string]string{"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp.example.com"}
	id := e.createdID("create email", e.createChannel("email", mail))
	for _, port := range []string{"", "1", "587", "65535"} {
		cfg := copyConfig(mail)
		cfg["smtp_port"] = port
		cid := e.createdID(fmt.Sprintf("create port %q", port), e.createChannel("email", cfg))
		sameConfig(t, fmt.Sprintf("create port %q", port), e.config(cid), cfg)
		ok2xx(t, fmt.Sprintf("patch port %q", port), e.patchChannel(id, map[string]string{"smtp_port": port}))
		if got := e.config(id)["smtp_port"]; got != port {
			t.Errorf("patch port %q: stored %q", port, got)
		}
	}
	ok2xx(t, "patch port 25", e.patchChannel(id, map[string]string{"smtp_port": "25"}))
	refused := []string{"0", "65536", "99999", "abc", " 587", "587 ", "+587", "5.0", "0465", "0587", "٥٨٧",
		leakMarker, strings.Repeat("9", 100000), strings.Repeat("0", 99999) + "1"}
	for _, port := range refused {
		label := fmt.Sprintf("port %q", truncate(port))
		before := e.channelCount()
		cfg := copyConfig(mail)
		cfg["smtp_port"] = port
		refusedChannel(t, "create "+label, e.createChannel("email", cfg), portRefusal)
		if n := e.channelCount(); n != before {
			t.Errorf("create %s: %d channels, want %d", label, n, before)
		}
		refusedChannel(t, "patch "+label, e.patchChannel(id, map[string]string{"smtp_port": port}), portRefusal)
		if got := e.config(id)["smtp_port"]; got != "25" {
			t.Errorf("patch %s: stored port %q, want 25", label, got)
		}
	}
}

// I3: the address count of `to` through both doors; empty elements are not counted; over 15,000
// characters the length sentence whatever it holds.
func TestFR047RecipientCountThroughBothDoors(t *testing.T) {
	e := newChanEnv(t)
	mail := map[string]string{"from": "alerts@example.com", "smtp_host": "smtp.example.com"}
	with := func(to string) map[string]string {
		c := copyConfig(mail)
		c["to"] = to
		return c
	}
	fifty := ", ," + strings.ReplaceAll(listOf(50, false), ",", ", ,") + ",,"
	cid := e.createdID("create 50 addresses among empty elements", e.createChannel("email", with(fifty)))
	sameConfig(t, "create 50 addresses", e.config(cid), with(fifty))
	refusedChannel(t, "create 51 addresses", e.createChannel("email", with(listOf(51, true))), addressCountRefusal)
	refusedChannel(t, "create 51 addresses among empty elements",
		e.createChannel("email", with(",,"+strings.ReplaceAll(listOf(51, true), ",", ", ,"))), addressCountRefusal)
	refusedChannel(t, "create 51 addresses over the length",
		e.createChannel("email", with(listOf(51, true)+strings.Repeat(" ", domain.ChannelToMax))), lengthRefusal("to", domain.ChannelToMax))

	ok2xx(t, "patch 50 addresses", e.patchChannel(cid, map[string]string{"to": listOf(50, false)}))
	refusedChannel(t, "patch 51 addresses", e.patchChannel(cid, map[string]string{"to": listOf(51, true)}), addressCountRefusal)
	refusedChannel(t, "patch 15,001 commas", e.patchChannel(cid, map[string]string{"to": leakMarker + strings.Repeat(",", domain.ChannelToMax)}),
		lengthRefusal("to", domain.ChannelToMax))
	sameConfig(t, "patch refusals leave the row", e.config(cid), with(listOf(50, false)))
}

// I4: length first, then format; two rules broken give the first by D2's order.
func TestFR047OrderThroughTheDoors(t *testing.T) {
	e := newChanEnv(t)
	notHTTP := func(n int, marked bool) string {
		head := "ftp://"
		if marked {
			head += leakMarker
		}
		return head + strings.Repeat("h", n-len(head))
	}
	refusedChannel(t, "url of 2,001 not http", e.createChannel("webhook", map[string]string{"url": notHTTP(domain.ChannelURLMax+1, true)}),
		lengthRefusal("url", domain.ChannelURLMax))
	refusedChannel(t, "url of 2,000 not http", e.createChannel("webhook", map[string]string{"url": notHTTP(domain.ChannelURLMax, true)}),
		"notification channel: url must be http(s)")
	hook := e.createdID("create webhook", e.createChannel("webhook", map[string]string{"url": "https://hooks.example.com/x"}))
	refusedChannel(t, "patch url of 2,001 not http", e.patchChannel(hook, map[string]string{"url": notHTTP(domain.ChannelURLMax+1, true)}),
		lengthRefusal("url", domain.ChannelURLMax))
	refusedChannel(t, "patch url of 2,000 not http", e.patchChannel(hook, map[string]string{"url": notHTTP(domain.ChannelURLMax, true)}),
		"notification channel: url must be http(s)")
	// from within its length but not an address: today's answer.
	refusedChannel(t, "from within its length, not an address", e.createChannel("email", map[string]string{"to": "ops@example.com",
		"smtp_host": "h", "from": "Alerts <" + leakMarker + "@example.com>"}),
		"notification channel: email config.from must be a single bare address (e.g. alerts@example.com)")

	over := func(n int) string { return leakMarker + strings.Repeat("z", n+1-len(leakMarker)) }
	cases := []struct {
		name, typ string
		cfg       map[string]string
		want      string
	}{
		{"bot_token before chat_id", "telegram",
			map[string]string{"chat_id": over(domain.ChannelChatIDMax), "bot_token": over(domain.ChannelBotTokenMax)},
			lengthRefusal("bot_token", domain.ChannelBotTokenMax)},
		{"from before smtp_port", "email",
			map[string]string{"to": "ops@example.com", "smtp_host": "h", "smtp_port": leakMarker, "from": over(domain.ChannelFromMax)},
			lengthRefusal("from", domain.ChannelFromMax)},
		{"an unknown key before both", "telegram",
			map[string]string{"chat_id": over(domain.ChannelChatIDMax), "bot_token": over(domain.ChannelBotTokenMax), "extra": leakMarker},
			unknownKeyRefusal("telegram")},
		{"the length of to before its count", "email",
			map[string]string{"from": "a@example.com", "smtp_host": "h", "to": listOf(60, true) + strings.Repeat(" ", domain.ChannelToMax)},
			lengthRefusal("to", domain.ChannelToMax)},
	}
	for _, c := range cases {
		for run := 0; run < 10; run++ {
			refusedChannel(t, fmt.Sprintf("%s (run %d)", c.name, run), e.createChannel(c.typ, c.cfg), c.want)
		}
	}
}

// I5 / D3: an old value that breaks its rule — written by the test through the store — stays
// editable: a patch not naming it and one repeating it succeed and leave the stored bytes; another
// value that breaks the rule is refused; a value within it is accepted. A blank secret keeps the
// stored bytes even when they are over the limit; more spaces than the limit are refused. An optional
// key the channel does not hold stays absent.
func TestFR047OldValuesStayEditable(t *testing.T) {
	e := newChanEnv(t)
	// Marked: the refused "url repeated with a space more" is built from it (I7). A url is a secret, so no
	// answer carries the stored value.
	longURL := httpsURL(domain.ChannelURLMax+5, true)

	// An over-long url (a secret): webhook and slack.
	for _, typ := range []domain.ChannelType{domain.ChannelWebhook, domain.ChannelSlack} {
		label := string(typ)
		stored := map[string]string{"url": longURL}
		id := e.seed(typ, stored)
		ok2xx(t, label+": name only", e.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"name":"renamed `+label+`"}`))
		ok2xx(t, label+": config naming nothing", e.patchChannel(id, map[string]string{}))
		ok2xx(t, label+": url repeated", e.patchChannel(id, map[string]string{"url": longURL}))
		ok2xx(t, label+": url empty", e.patchChannel(id, map[string]string{"url": ""}))
		ok2xx(t, label+": url of 3 spaces", e.patchChannel(id, map[string]string{"url": "   "}))
		sameConfig(t, label+": kept", e.config(id), stored)
		refusedChannel(t, label+": another over-long url", e.patchChannel(id, map[string]string{"url": httpsURL(domain.ChannelURLMax+1, true)}),
			lengthRefusal("url", domain.ChannelURLMax))
		refusedChannel(t, label+": url repeated with a space more", e.patchChannel(id, map[string]string{"url": longURL + " "}),
			lengthRefusal("url", domain.ChannelURLMax))
		refusedChannel(t, label+": url of 2,001 spaces", e.patchChannel(id, map[string]string{"url": strings.Repeat(" ", domain.ChannelURLMax+1)}),
			lengthRefusal("url", domain.ChannelURLMax))
		sameConfig(t, label+": kept after refusals", e.config(id), stored)
		ok2xx(t, label+": a valid url", e.patchChannel(id, map[string]string{"url": "https://hooks.example.com/new"}))
		sameConfig(t, label+": changed", e.config(id), map[string]string{"url": "https://hooks.example.com/new"})
	}

	// Telegram: an over-long bot_token (a secret) and an over-long chat_id.
	tgStored := map[string]string{"bot_token": fourByte(domain.ChannelBotTokenMax+3, false), "chat_id": fourByte(domain.ChannelChatIDMax+3, false)}
	tg := e.seed(domain.ChannelTelegram, tgStored)
	ok2xx(t, "telegram: both repeated", e.patchChannel(tg, copyConfig(tgStored)))
	ok2xx(t, "telegram: bot_token of 3 spaces, chat_id repeated", e.patchChannel(tg, map[string]string{"bot_token": "   ", "chat_id": tgStored["chat_id"]}))
	sameConfig(t, "telegram: kept", e.config(tg), tgStored)
	refusedChannel(t, "telegram: bot_token of 201 spaces", e.patchChannel(tg, map[string]string{"bot_token": strings.Repeat(" ", domain.ChannelBotTokenMax+1)}),
		lengthRefusal("bot_token", domain.ChannelBotTokenMax))
	refusedChannel(t, "telegram: another over-long chat_id", e.patchChannel(tg, map[string]string{"chat_id": fourByte(domain.ChannelChatIDMax+1, true)}),
		lengthRefusal("chat_id", domain.ChannelChatIDMax))
	sameConfig(t, "telegram: kept after refusals", e.config(tg), tgStored)
	ok2xx(t, "telegram: a valid chat_id", e.patchChannel(tg, map[string]string{"chat_id": "-100"}))
	want := copyConfig(tgStored)
	want["chat_id"] = "-100"
	sameConfig(t, "telegram: chat_id changed", e.config(tg), want)

	// Email: a non-numeric port, a `to` of 51 short addresses, an over-long smtp_password; no username.
	mailStored := map[string]string{"to": listOf(51, false), "from": "alerts@example.com", "smtp_host": "smtp.example.com",
		"smtp_port": "abc", "smtp_password": fourByte(domain.ChannelSMTPPasswordMax+2, false)}
	mail := e.seed(domain.ChannelEmail, mailStored)
	ok2xx(t, "email: config naming another key", e.patchChannel(mail, map[string]string{"smtp_host": "smtp.example.com"}))
	ok2xx(t, "email: all repeated", e.patchChannel(mail, copyConfig(mailStored)))
	ok2xx(t, "email: password empty", e.patchChannel(mail, map[string]string{"smtp_password": ""}))
	ok2xx(t, "email: password of 3 spaces", e.patchChannel(mail, map[string]string{"smtp_password": "   ", "smtp_port": "abc"}))
	sameConfig(t, "email: kept, smtp_username still absent", e.config(mail), mailStored)
	refusedChannel(t, "email: another non-numeric port", e.patchChannel(mail, map[string]string{"smtp_port": leakMarker}), portRefusal)
	refusedChannel(t, "email: 52 addresses", e.patchChannel(mail, map[string]string{"to": listOf(52, true)}), addressCountRefusal)
	refusedChannel(t, "email: password of 1,025 spaces",
		e.patchChannel(mail, map[string]string{"smtp_password": strings.Repeat(" ", domain.ChannelSMTPPasswordMax+1)}),
		lengthRefusal("smtp_password", domain.ChannelSMTPPasswordMax))
	refusedChannel(t, "email: another over-long password",
		e.patchChannel(mail, map[string]string{"smtp_password": fourByte(domain.ChannelSMTPPasswordMax+1, true)}),
		lengthRefusal("smtp_password", domain.ChannelSMTPPasswordMax))
	sameConfig(t, "email: kept after refusals", e.config(mail), mailStored)
	ok2xx(t, "email: valid port and 50 addresses", e.patchChannel(mail, map[string]string{"smtp_port": "587", "to": listOf(50, false)}))
	want = copyConfig(mailStored)
	want["smtp_port"], want["to"] = "587", listOf(50, false)
	sameConfig(t, "email: changed", e.config(mail), want)

	// An optional key the channel does not hold stays absent through a patch that does not name it.
	bare := e.createdID("create bare email", e.createChannel("email",
		map[string]string{"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp.example.com"}))
	ok2xx(t, "bare email: host changed", e.patchChannel(bare, map[string]string{"smtp_host": "smtp2.example.com"}))
	sameConfig(t, "bare email: optional keys absent", e.config(bare),
		map[string]string{"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp2.example.com"})
}

// I6 / D4: a key the type does not have is refused at create and at patch, the sentence naming
// neither the key nor its value; a stored unknown key survives a patch that does not name it.
func TestFR047UnknownKeyThroughBothDoors(t *testing.T) {
	e := newChanEnv(t)
	valid := map[string]map[string]string{
		"webhook":  {"url": "https://hooks.example.com/x"},
		"slack":    {"url": "https://hooks.example.com/s"},
		"telegram": {"bot_token": "10" + "20" + ":fake-token", "chat_id": "-100"},
		"email":    {"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp.example.com"},
	}
	foreign := map[string]string{"webhook": "chat_id", "slack": "smtp_password", "telegram": "url", "email": "bot_token"}
	for _, typ := range []string{"webhook", "slack", "telegram", "email"} {
		id := e.createdID("create "+typ, e.createChannel(typ, valid[typ]))
		for _, extra := range []map[string]string{
			{"extra_" + leakMarker: leakMarker},         // with a value
			{"extra_" + leakMarker: ""},                 // empty
			{foreign[typ]: ""},                          // a key of another type, sent blank
			{foreign[typ]: "   "},                       // and of spaces
			{strings.ToUpper(foreign[typ]): leakMarker}, // another spelling
			{"": leakMarker},                            // an empty key
		} {
			label := fmt.Sprintf("%s %v", typ, keysOf(extra))
			before := e.channelCount()
			cfg := copyConfig(valid[typ])
			for k, v := range extra {
				cfg[k] = v
			}
			refusedChannel(t, "create "+label, e.createChannel(typ, cfg), unknownKeyRefusal(typ))
			if n := e.channelCount(); n != before {
				t.Errorf("create %s: %d channels, want %d", label, n, before)
			}
			refusedChannel(t, "patch "+label, e.patchChannel(id, extra), unknownKeyRefusal(typ))
			sameConfig(t, "patch "+label+" leaves the row", e.config(id), valid[typ])
		}
	}

	// A stored unknown key: refused when the patch repeats it, kept when the patch does not name it.
	stored := map[string]string{"url": "https://hooks.example.com/legacy", "legacy_" + leakMarker: leakMarker}
	id := e.seed(domain.ChannelWebhook, stored)
	refusedChannel(t, "patch repeating a stored unknown key", e.patchChannel(id, map[string]string{"legacy_" + leakMarker: leakMarker}),
		unknownKeyRefusal("webhook"))
	refusedChannel(t, "patch repeating a stored unknown key beside the url",
		e.patchChannel(id, map[string]string{"url": "https://hooks.example.com/new", "legacy_" + leakMarker: leakMarker}), unknownKeyRefusal("webhook"))
	sameConfig(t, "refused patches leave the row", e.config(id), stored)
	ok2xx(t, "patch not naming the stored unknown key", e.patchChannel(id, map[string]string{"url": "https://hooks.example.com/new"}))
	want := copyConfig(stored)
	want["url"] = "https://hooks.example.com/new"
	sameConfig(t, "the stored unknown key survives", e.config(id), want)
	ok2xx(t, "patch of the name alone", e.do(http.MethodPatch, "/api/v1/notification-channels/"+id, `{"name":"legacy hook"}`))
	sameConfig(t, "the stored unknown key survives a rename", e.config(id), want)
}

// I7: a value that breaks each rule, carrying the marker, refused at both doors — no answer holds
// it (refusedChannel) and no log line does (newChanEnv's cleanup reads the handler's log).
func TestFR047NoAnswerOrLogHoldsAConfigValue(t *testing.T) {
	e := newChanEnv(t)
	for _, k := range chanKeys() {
		label := k.typ + " " + k.key
		cfg := copyConfig(k.base)
		cfg[k.key] = k.value(k.max+1, true)
		refusedChannel(t, "create "+label, e.createChannel(k.typ, cfg), lengthRefusal(k.key, k.max))
		id := e.createdID("create "+label, e.createChannel(k.typ, k.base))
		refusedChannel(t, "patch "+label, e.patchChannel(id, map[string]string{k.key: k.value(k.max+1, true)}), lengthRefusal(k.key, k.max))
		refusedChannel(t, "patch unknown key "+label, e.patchChannel(id, map[string]string{"x" + leakMarker: leakMarker}), unknownKeyRefusal(k.typ))
	}
	mail := map[string]string{"to": "ops@example.com", "from": "alerts@example.com", "smtp_host": "smtp.example.com"}
	cfg := copyConfig(mail)
	cfg["smtp_port"] = leakMarker
	refusedChannel(t, "create port", e.createChannel("email", cfg), portRefusal)
	cfg = copyConfig(mail)
	cfg["to"] = listOf(51, true)
	refusedChannel(t, "create 51 addresses", e.createChannel("email", cfg), addressCountRefusal)
}
