package domain

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// FR-046 I10, the server's half of "the SPA and the server agree on every limit of D1, on its
// unit, on the test for a data: logo and on the region's pattern": each limit the forms count
// against (frontend/src/lib/textBounds.ts) is read from its source line and compared with the
// server's constant; the unit each settings form counts a field in is read from the checkBound call
// that measures it (frontend/src/views/SettingsView.vue, frontend/src/components/settings/
// TelephonyPanel.vue) and compared with the server's — the issuer in bytes, every other field in
// characters; the region's pattern is compared with the server's regular expression, and the
// cases the SPA's test also reads (frontend/src/lib/fieldBounds.cases.json) are judged here by
// IsDataLogoURL and ValidRegion.
func TestFR046SPALimitsEqualTheServers(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "frontend", "src", "lib", "textBounds.ts"))
	if err != nil {
		t.Fatalf("read the SPA's limits: %v", err)
	}
	server := map[string]int{
		"SLUG_MAX":                  SlugMax,
		"POSTMORTEM_MAX":            PostmortemBodyMax,
		"REASON_MAX":                MaintenanceReasonMax,
		"COMPONENT_DESCRIPTION_MAX": ComponentDescriptionMax,
		"COMPONENT_GROUP_MAX":       ComponentGroupMax,
		"SERVICE_DESCRIPTION_MAX":   ServiceDescriptionMax,
		"TOKEN_NAME_MAX":            TokenNameMax,
		"PRODUCT_NAME_MAX":          ProductNameMax,
		"BRANDING_TEXT_MAX":         BrandingTextMax,
		"BUTTON_LABEL_MAX":          ButtonLabelMax,
		"URL_MAX":                   URLMax,
		"DATA_LOGO_URL_MAX":         DataLogoURLMax,
		"OIDC_ISSUER_MAX_BYTES":     OIDCIssuerMaxBytes,
		// FR-047 D1 (func-channel-config-bounds.md §4.2): a text notification channel's config keys.
		"CHANNEL_URL_MAX":           ChannelURLMax,
		"CHANNEL_BOT_TOKEN_MAX":     ChannelBotTokenMax,
		"CHANNEL_CHAT_ID_MAX":       ChannelChatIDMax,
		"CHANNEL_TO_MAX":            ChannelToMax,
		"CHANNEL_TO_ADDRESSES_MAX":  ChannelToAddressesMax,
		"CHANNEL_FROM_MAX":          ChannelFromMax,
		"CHANNEL_SMTP_HOST_MAX":     ChannelSMTPHostMax,
		"CHANNEL_SMTP_PORT_MIN":     ChannelSMTPPortMin,
		"CHANNEL_SMTP_PORT_MAX":     ChannelSMTPPortMax,
		"CHANNEL_SMTP_USERNAME_MAX": ChannelSMTPUsernameMax,
		"CHANNEL_SMTP_PASSWORD_MAX": ChannelSMTPPasswordMax,
	}
	for name, want := range server {
		re := regexp.MustCompile(`(?m)^export const ` + name + ` = ([0-9_]+)\s*;?\s*$`)
		all := re.FindAllSubmatch(src, -1)
		if len(all) != 1 {
			t.Errorf("%s: %d declarations of the form `export const %s = <number>`, want exactly one", name, len(all), name)
			continue
		}
		got, err := strconv.Atoi(strings.ReplaceAll(string(all[0][1]), "_", ""))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != want {
			t.Errorf("the SPA's %s = %d, the server's = %d", name, got, want)
		}
	}

	checkSettingsUnits(t.Errorf, filepath.Join("..", ".."))
	checkChannelFieldCall(t.Errorf, filepath.Join("..", ".."))

	re := regexp.MustCompile(`(?m)^export const REGION_PATTERN = "([^"]*)"\s*;?\s*$`)
	all := re.FindAllSubmatch(src, -1)
	if len(all) != 1 {
		t.Errorf("REGION_PATTERN: %d declarations of the form `export const REGION_PATTERN = \"…\"`, want exactly one", len(all))
	} else if got := string(all[0][1]); got != regionSlug.String() {
		t.Errorf("the SPA's REGION_PATTERN = %q, the server's = %q", got, regionSlug.String())
	}
}

// settingsUnit is what the server measures one settings field by: the limit's constant as the form
// names it (the logo's limit is chosen by logoUrlMax) and its unit — bytes for the issuer
// (OIDCIssuerMaxBytes, CheckNewTextBytes), characters for every other field (CheckNewText).
type settingsUnit struct {
	limit string
	bytes bool
}

// checkSettingsUnits reads every checkBound call of the settings forms and compares the unit it
// counts in — bytes when the call holds `unit: "bytes"` or names a top-level object constant of the
// same file that holds it (directly, or through another such constant it spreads), characters
// otherwise — with the server's, for every bounded settings field. Each field must be measured at
// least once, so the check cannot pass on a file it no longer understands.
func checkSettingsUnits(errorf func(format string, args ...any), root string) {
	brandingAndSSO := map[string]settingsUnit{
		"product_name":      {"PRODUCT_NAME_MAX", false},
		"logo_url":          {"logoUrlMax(", false},
		"support_url":       {"URL_MAX", false},
		"footer_text":       {"BRANDING_TEXT_MAX", false},
		"announcement.text": {"BRANDING_TEXT_MAX", false},
		"button_label":      {"BUTTON_LABEL_MAX", false},
		"issuer":            {"OIDC_ISSUER_MAX_BYTES", true},
		"public_base_url":   {"URL_MAX", false}, // the mail form
	}
	files := []struct {
		path   string
		fields map[string]settingsUnit
	}{
		{filepath.Join(root, "frontend", "src", "views", "SettingsView.vue"), brandingAndSSO},
		{filepath.Join(root, "frontend", "src", "components", "settings", "TelephonyPanel.vue"),
			map[string]settingsUnit{"public_base_url": {"URL_MAX", false}}},
	}
	for _, f := range files {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			errorf("read %s: %v", f.path, err)
			continue
		}
		src := string(raw)
		byteConsts := byteOptionConsts(src)
		seen := map[string]int{}
		for _, call := range checkBoundCalls(errorf, f.path, src) {
			want, ok := f.fields[call.key]
			if !ok {
				continue // a field that is not a bounded settings field (a channel's name, a token's name)
			}
			seen[call.key]++
			if strings.HasSuffix(want.limit, "(") {
				if !strings.HasPrefix(call.limit, want.limit) {
					errorf("%s: checkBound(%q, %s, …) — the limit should be %s…)", f.path, call.key, call.limit, want.limit)
				}
			} else if call.limit != want.limit {
				errorf("%s: checkBound(%q, %s, …) — the limit should be %s", f.path, call.key, call.limit, want.limit)
			}
			got := callCountsBytes(call.text, byteConsts)
			if got != want.bytes {
				errorf("%s: checkBound(%q, …) counts in %s, the server counts %s in %s", f.path, call.key,
					unitWord(got), call.key, unitWord(want.bytes))
			}
		}
		for key := range f.fields {
			if seen[key] == 0 {
				errorf("%s: no checkBound(%q, …) call found; the field's unit cannot be compared with the server's", f.path, key)
			}
		}
	}
}

// FR-047 §4.2: the channel form reaches the rules of a channel's config keys through one function of
// textBounds.ts, whose limits are compared above. The checkBound reader is not loosened for it (its
// first argument stays a string literal); instead the form must call checkChannelField( — in a
// <script> block, outside comments and string literals: a call only in the template, in a comment or
// in a string is no call.
var checkChannelFieldOpen = regexp.MustCompile(`\bcheckChannelField\s*\(`)

func checkChannelFieldCall(errorf func(format string, args ...any), root string) {
	path := filepath.Join(root, "frontend", "src", "views", "SettingsView.vue")
	raw, err := os.ReadFile(path)
	if err != nil {
		errorf("read %s: %v", path, err)
		return
	}
	src := stripStrings(blankComments(scriptBlocks(string(raw))))
	if !checkChannelFieldOpen.MatchString(src) {
		errorf("%s: no checkChannelField( call found; the channel form does not judge a channel's config keys", path)
	}
}

func unitWord(bytes bool) string {
	if bytes {
		return "bytes"
	}
	return "characters"
}

// boundCall is one checkBound(...) call: its whole text, the JSON key it names (its first argument,
// a string literal) and its second argument (the limit) as written.
type boundCall struct {
	text  string
	key   string
	limit string
}

var (
	checkBoundOpen = regexp.MustCompile(`\bcheckBound\s*\(`)
	bytesUnit      = regexp.MustCompile(`\bunit\s*:\s*["'\x60]bytes["'\x60]`)
	topLevelObject = regexp.MustCompile(`(?m)^(?:export\s+)?const\s+([A-Za-z_$][\w$]*)\s*(?::[^=\n]+)?=\s*\{`)
	identifier     = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
	stringLiteral  = regexp.MustCompile(`^"((?:[^"\\]|\\.)*)"$`)
)

// checkBoundCalls finds every checkBound( call in src — a call may span lines — and splits out its
// first two arguments. Comments are removed first, so a commented-out call is not read and a comment
// between two arguments, commas and all, does not move them.
func checkBoundCalls(errorf func(format string, args ...any), path, src string) []boundCall {
	src = stripComments(src)
	var calls []boundCall
	for _, loc := range checkBoundOpen.FindAllStringIndex(src, -1) {
		open := loc[1] - 1
		end := matchClose(src, open)
		if end < 0 {
			errorf("%s: a checkBound( call at byte %d has no closing parenthesis", path, open)
			continue
		}
		args := splitTopLevel(src[open+1 : end])
		if len(args) < 2 {
			errorf("%s: checkBound call %q has %d arguments", path, src[loc[0]:end+1], len(args))
			continue
		}
		m := stringLiteral.FindStringSubmatch(strings.TrimSpace(args[0]))
		if m == nil {
			errorf("%s: checkBound call %q: the first argument is not a string literal", path, src[loc[0]:end+1])
			continue
		}
		calls = append(calls, boundCall{text: src[loc[0] : end+1], key: m[1], limit: strings.TrimSpace(args[1])})
	}
	return calls
}

// byteOptionConsts names the top-level object constants of src that make a call count bytes: those
// whose literal holds `unit: "bytes"`, and those that spread or name such a constant.
func byteOptionConsts(src string) map[string]bool {
	src = stripComments(src)
	bodies := map[string]string{}
	for _, m := range topLevelObject.FindAllStringSubmatchIndex(src, -1) {
		name := src[m[2]:m[3]]
		open := m[1] - 1
		if end := matchClose(src, open); end > 0 {
			bodies[name] = src[open : end+1]
		}
	}
	bytes := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, body := range bodies {
			if !bytes[name] && callCountsBytes(body, bytes) {
				bytes[name] = true
				changed = true
			}
		}
	}
	return bytes
}

// callCountsBytes reports whether text holds `unit: "bytes"` or names one of the byte constants (an
// identifier outside string literals, a spread `...X` included).
func callCountsBytes(text string, byteConsts map[string]bool) bool {
	if bytesUnit.MatchString(text) {
		return true
	}
	for _, id := range identifier.FindAllString(stripStrings(text), -1) {
		if byteConsts[id] {
			return true
		}
	}
	return false
}

// matchClose returns the index of the bracket that closes the one at src[open], skipping string
// literals and comments, or -1.
func matchClose(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch c := src[i]; c {
		case '"', '\'', '\x60':
			i = skipString(src, i)
			if i < 0 {
				return -1
			}
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				if j := strings.IndexByte(src[i:], '\n'); j >= 0 {
					i += j
				} else {
					return -1
				}
			} else if i+1 < len(src) && src[i+1] == '*' {
				if j := strings.Index(src[i+2:], "*/"); j >= 0 {
					i += j + 3
				} else {
					return -1
				}
			}
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// skipString returns the index of the quote that closes the literal opened at src[i], or -1.
func skipString(src string, i int) int {
	q := src[i]
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case q:
			return j
		}
	}
	return -1
}

// splitTopLevel splits an argument list at its top-level commas.
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\'', '\x60':
			j := skipString(s, i)
			if j < 0 {
				return append(out, s[start:])
			}
			i = j
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	if rest := strings.TrimSpace(s[start:]); rest != "" {
		out = append(out, s[start:])
	}
	return out
}

// stripComments blanks the // and /* */ comments of the script — of every <script> block of a
// single-file component, or of the whole text when it has none (the template's text is left alone: an
// apostrophe in it is not a quote) — leaving string literals, line breaks and byte offsets as they are.
func stripComments(src string) string {
	if !strings.Contains(src, "<script") {
		return blankComments(src)
	}
	var b strings.Builder
	rest := src
	for {
		i := strings.Index(rest, "<script")
		if i < 0 {
			break
		}
		j := strings.IndexByte(rest[i:], '>')
		if j < 0 {
			break
		}
		j += i + 1
		k := strings.Index(rest[j:], "</script>")
		if k < 0 {
			b.WriteString(rest[:j])
			b.WriteString(blankComments(rest[j:]))
			return b.String()
		}
		k += j
		b.WriteString(rest[:j])
		b.WriteString(blankComments(rest[j:k]))
		rest = rest[k:]
		b.WriteString(rest[:len("</script>")])
		rest = rest[len("</script>"):]
	}
	b.WriteString(rest)
	return b.String()
}

// scriptBlocks is the text of every <script> block of a single-file component, joined by line breaks
// (the template and the style left out), or the whole text when it has none.
func scriptBlocks(src string) string {
	if !strings.Contains(src, "<script") {
		return src
	}
	var b strings.Builder
	rest := src
	for {
		i := strings.Index(rest, "<script")
		if i < 0 {
			break
		}
		j := strings.IndexByte(rest[i:], '>')
		if j < 0 {
			break
		}
		rest = rest[i+j+1:]
		k := strings.Index(rest, "</script>")
		if k < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:k])
		b.WriteByte('\n')
		rest = rest[k+len("</script>"):]
	}
	return b.String()
}

// blankComments replaces each comment of s with spaces (its line breaks kept), skipping string
// literals, so "https://…" stays whole.
func blankComments(s string) string {
	b := []byte(s)
	blank := func(from, to int) {
		for k := from; k < to; k++ {
			if b[k] != '\n' {
				b[k] = ' '
			}
		}
	}
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"' || c == '\'' || c == '\x60':
			j := skipString(s, i)
			if j < 0 {
				return string(b)
			}
			i = j
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				j = len(b) - i
			}
			blank(i, i+j)
			i += j
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			end := len(b)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			blank(i, end)
			i = end - 1
		}
	}
	return string(b)
}

// stripStrings blanks the string literals of s, so an identifier is not read out of a label.
func stripStrings(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if c := b[i]; c == '"' || c == '\'' || c == '\x60' {
			j := skipString(s, i)
			if j < 0 {
				j = len(b) - 1
			}
			for k := i; k <= j; k++ {
				b[k] = ' '
			}
			i = j
		}
	}
	return string(b)
}

// The reader of checkBound calls, on the shapes a settings form may take: the unit inline, through a
// top-level constant (named, spread, or spread by another constant), a call spanning lines with
// other options and labels, and the default.
func TestFR046SPACheckBoundUnitReader(t *testing.T) {
	src := `
const EXACT = { compare: "exact" } as const;
const BYTES = { unit: "bytes", compare: "exact" } as const;
const ISSUER_OPTS: BoundOptions = { ...BYTES, label: "Issuer" };
const scopeLabels: Record<string, string> = { openid: "BYTES" };
const a = computed(() => checkBound("product_name", PRODUCT_NAME_MAX, f.p, l.p, { ...EXACT, label: "Product name (BYTES)", trim: true }));
const b = computed(() =>
  checkBound(
    "issuer",
    OIDC_ISSUER_MAX_BYTES,
    f.issuer, // a comment with ) in it
    l.issuer,
    { unit: "bytes", compare: "exact", label: "Issuer, (URL)" },
  ),
);
const c = checkBound("issuer", OIDC_ISSUER_MAX_BYTES, f.i, l.i, BYTES);
const d = checkBound("issuer", OIDC_ISSUER_MAX_BYTES, f.i, l.i, { ...BYTES, label: "x" });
const e = checkBound("issuer", OIDC_ISSUER_MAX_BYTES, f.i, l.i, ISSUER_OPTS);
const g = checkBound("logo_url", logoUrlMax(f.logo), f.logo, l.logo, EXACT);
const h = checkBound("button_label", BUTTON_LABEL_MAX, f.b, l.b, { label: "unit: bytes", compare: "exact" });
`
	consts := byteOptionConsts(src)
	if !consts["BYTES"] || !consts["ISSUER_OPTS"] || consts["EXACT"] || consts["scopeLabels"] {
		t.Fatalf("byte constants = %v, want BYTES and ISSUER_OPTS only", consts)
	}
	want := []struct {
		key, limit string
		bytes      bool
	}{
		{"product_name", "PRODUCT_NAME_MAX", false},
		{"issuer", "OIDC_ISSUER_MAX_BYTES", true},
		{"issuer", "OIDC_ISSUER_MAX_BYTES", true},
		{"issuer", "OIDC_ISSUER_MAX_BYTES", true},
		{"issuer", "OIDC_ISSUER_MAX_BYTES", true},
		{"logo_url", "logoUrlMax(f.logo)", false},
		{"button_label", "BUTTON_LABEL_MAX", false},
	}
	calls := checkBoundCalls(t.Errorf, "synthetic", src)
	if len(calls) != len(want) {
		t.Fatalf("%d calls read, want %d", len(calls), len(want))
	}
	for i, w := range want {
		c := calls[i]
		if c.key != w.key || c.limit != w.limit || callCountsBytes(c.text, consts) != w.bytes {
			t.Errorf("call %d = key %q, limit %q, bytes %v; want %q, %q, %v", i, c.key, c.limit,
				callCountsBytes(c.text, consts), w.key, w.limit, w.bytes)
		}
	}
}

// The unit check is not vacuous: on copies of today's forms where the issuer's call no longer
// counts bytes it reports the issuer, and on forms with no checkBound call it reports every field.
func TestFR046SPAUnitCheckFailsOnAWrongOrMissingCall(t *testing.T) {
	read := func(rel ...string) string {
		raw, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, rel...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	view := read("frontend", "src", "views", "SettingsView.vue")
	panel := read("frontend", "src", "components", "settings", "TelephonyPanel.vue")
	write := func(view, panel string) string {
		root := t.TempDir()
		for rel, body := range map[string]string{
			filepath.Join("frontend", "src", "views", "SettingsView.vue"):                    view,
			filepath.Join("frontend", "src", "components", "settings", "TelephonyPanel.vue"): panel,
		} {
			p := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	collect := func(root string) []string {
		var got []string
		checkSettingsUnits(func(format string, args ...any) { got = append(got, fmt.Sprintf(format, args...)) }, root)
		return got
	}

	if got := collect(write(view, panel)); len(got) != 0 {
		t.Fatalf("today's forms: %v", got)
	}
	if !bytesUnit.MatchString(view) {
		t.Fatal(`SettingsView.vue holds no unit: "bytes"`)
	}
	chars := bytesUnit.ReplaceAllString(view, `unit: "characters"`)
	got := collect(write(chars, panel))
	if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), `checkBound("issuer", …) counts in characters`) {
		t.Errorf("an issuer counted in characters: %v", got)
	}
	got = collect(write("<script setup lang=\"ts\"></script>", ""))
	if len(got) != 9 { // eight fields of SettingsView.vue and the telephony base URL
		t.Errorf("forms with no checkBound call: %d findings, want 9: %v", len(got), got)
	}

	// A commented-out call is not a call: on forms with only commented calls every field is still
	// missing, and a commented call with a wrong limit beside today's calls is not judged.
	commented := "<script setup lang=\"ts\">\n" +
		"// const a = checkBound(\"issuer\", OIDC_ISSUER_MAX_BYTES, f.i, l.i, { unit: \"bytes\" });\n" +
		"/* const b = checkBound(\"product_name\", PRODUCT_NAME_MAX, f.p, l.p);\n" +
		"   const c = checkBound(\"public_base_url\", URL_MAX, f.u, l.u); */\n" +
		"</script>"
	got = collect(write(commented, "<script setup lang=\"ts\">\n// checkBound(\"public_base_url\", URL_MAX, f, l)\n</script>"))
	if len(got) != 9 {
		t.Errorf("forms with only commented-out calls: %d findings, want 9: %v", len(got), got)
	}
	extra := strings.Replace(view, "<script setup lang=\"ts\">",
		"<script setup lang=\"ts\">\n// const old = checkBound(\"issuer\", URL_MAX, f.i, l.i);\n"+
			"/* const older = checkBound(\"product_name\", URL_MAX, f.p, l.p, { unit: \"bytes\" }); */", 1)
	if extra == view {
		t.Fatal(`SettingsView.vue has no <script setup lang="ts">`)
	}
	if got := collect(write(extra, panel)); len(got) != 0 {
		t.Errorf("today's forms with commented-out wrong calls: %v", got)
	}

	// FR-047: the channel form's call to checkChannelField( is required — today's form passes, a form
	// without it, with it only in a comment of its script or of its template, or with the name alone
	// (an import, a reference) is reported.
	collectChannel := func(root string) []string {
		var got []string
		checkChannelFieldCall(func(format string, args ...any) { got = append(got, fmt.Sprintf(format, args...)) }, root)
		return got
	}
	if got := collectChannel(write(view, panel)); len(got) != 0 {
		t.Errorf("today's channel form: %v", got)
	}
	for name, form := range map[string]string{
		"no call":     "<script setup lang=\"ts\"></script>",
		"line":        "<script setup lang=\"ts\">\n// const c = checkChannelField(\"email\", \"to\", s, l);\n</script>",
		"block":       "<script setup lang=\"ts\">\n/* const c = checkChannelField(\"email\", \"to\", s, l); */\n</script>",
		"template":    "<template><!-- checkChannelField(\"email\", \"to\", s, l) --></template>\n<script setup lang=\"ts\"></script>",
		"name only":   "<script setup lang=\"ts\">\nimport { checkChannelField } from \"@/lib/textBounds\";\nconst f = checkChannelField;\n</script>",
		"string":      "<script setup lang=\"ts\">\nconst doc = \"call checkChannelField(type, key, sent) to judge\";\nconst t = `checkChannelField(${k})`;\n</script>",
		"in template": "<template><p :title=\"checkChannelField('email', 'to', s, l).error\">x</p></template>\n<script setup lang=\"ts\"></script>",
	} {
		got := collectChannel(write(form, panel))
		if len(got) != 1 || !strings.Contains(got[0], "no checkChannelField( call found") {
			t.Errorf("a channel form with %s: %v", name, got)
		}
	}

	// A comment with a comma between two arguments does not move the arguments.
	const issuerCall = `checkBound("issuer", OIDC_ISSUER_MAX_BYTES,`
	if strings.Count(view, issuerCall) != 1 {
		t.Fatalf("SettingsView.vue holds %d of %q, want one", strings.Count(view, issuerCall), issuerCall)
	}
	for name, withComment := range map[string]string{
		"block": `checkBound("issuer", /* the key, then the limit */ OIDC_ISSUER_MAX_BYTES, /* bytes, not characters */`,
		"line":  "checkBound(\"issuer\", // the key, then the limit\n    OIDC_ISSUER_MAX_BYTES, // a, b, c\n",
	} {
		if got := collect(write(strings.Replace(view, issuerCall, withComment, 1), panel)); len(got) != 0 {
			t.Errorf("a %s comment with commas inside the issuer's call: %v", name, got)
		}
	}
}

// The shared cases: the server judges each data: logo and each region exactly as the file says
// the SPA must.
func TestFR046SharedCasesJudgedByTheServer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "frontend", "src", "lib", "fieldBounds.cases.json"))
	if err != nil {
		t.Fatalf("read the shared cases: %v", err)
	}
	var cases struct {
		Logo []struct {
			Value string `json:"value"`
			Data  bool   `json:"data"`
		} `json:"logo"`
		Region []struct {
			Value string `json:"value"`
			OK    bool   `json:"ok"`
		} `json:"region"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("decode the shared cases: %v", err)
	}
	if len(cases.Logo) == 0 || len(cases.Region) == 0 {
		t.Fatalf("the shared cases hold %d logos and %d regions", len(cases.Logo), len(cases.Region))
	}
	for _, c := range cases.Logo {
		if got := IsDataLogoURL(c.Value); got != c.Data {
			t.Errorf("IsDataLogoURL(%q) = %v, the shared case says %v", c.Value, got, c.Data)
		}
	}
	for _, c := range cases.Region {
		if got := ValidRegion(c.Value); got != c.OK {
			t.Errorf("ValidRegion(%q) = %v, the shared case says %v", c.Value, got, c.OK)
		}
	}
}
