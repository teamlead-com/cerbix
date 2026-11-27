package api_test

// FR-046 / NFR-039 (docs/specs/func-field-bounds.md §4.1, §5, §6): the doors of §4.1 that are API
// handlers, over the REAL store — I1 (the limit, one over, the sentence, the unit, length before
// format), I2 (100,000 characters of text that does not compress never answer 500), I3 (an old
// over-long value stays editable; the settings compare with what their GET returns, read for the
// request and not from the settings cache) and I9 (the public reads serve an old long value whole).
// The bundle's service description is tested where it is applied (internal/store).

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/settings"
)

// noisy is n characters of random letters, digits and spaces: text PostgreSQL cannot compress under
// the index limit, as real text of that length cannot (a run of one character would compress and
// hide the fault, §1).
func noisy(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 "
	var b strings.Builder
	b.Grow(n)
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < n; i++ {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b.WriteByte(alphabet[k.Int64()])
	}
	// No white space at the ends, so a door that trims stores exactly this.
	s := []byte(b.String())
	s[0], s[len(s)-1] = 'x', 'y'
	return string(s)
}

// refusedUnit asserts D2's refusal exactly, in the unit given.
func refusedUnit(t *testing.T, label string, rec *httptest.ResponseRecorder, field string, max int, unit string) {
	t.Helper()
	want := fmt.Sprintf("%s must be at most %d %s", field, max, unit)
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusBadRequest || body["error"] != want || len(body) != 1 {
		t.Errorf("%s = %d %s, want 400 {\"error\":%q}", label, rec.Code, truncate(rec.Body.String()), want)
	}
}

func respPath(rec *httptest.ResponseRecorder, path ...string) string {
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		return ""
	}
	for _, p := range path[:len(path)-1] {
		m, _ = m[p].(map[string]any)
	}
	v, _ := m[path[len(path)-1]].(string)
	return v
}

// --- the doors ---

// fieldDoor is one field at one door of §4.1. value builds a value of n characters inside the
// field's grammar from a filler of n characters; write sends it; read returns the value as stored.
type fieldDoor struct {
	name  string
	field string
	max   int
	unit  string // domain.UnitCharacters or domain.UnitBytes
	// value wraps a filler into the field's grammar keeping the total length the filler's: a URL
	// field puts it after its scheme and host, the rest use it as it is. nil = the filler.
	value func(filler string) string
	write func(e *fieldEnv, v string) *httptest.ResponseRecorder
	read  func(e *fieldEnv, rec *httptest.ResponseRecorder) string
	// bad, for a field with a format check, is a value of n characters that fails the format (I1:
	// over the limit it gets the length sentence, within it today's format answer).
	bad func(n int) string
	// four is false where the grammar admits no four-byte character.
	four bool
	// capped: the door's request body cap (64 KiB for a service) is below 100,000 characters, so I2's
	// value is refused by the cap before the field is read — a 400 all the same.
	capped bool
}

func urlOf(prefix string) func(string) string {
	return func(filler string) string {
		r, n := []rune(filler), utf8.RuneCountInString(prefix)
		if len(r) < n {
			return prefix // buildBytes asks for the prefix alone
		}
		return prefix + string(r[n:])
	}
}

func filler(n int, r rune) string { return strings.Repeat(string(r), n) }

func (e *fieldEnv) resolvedIncident() string {
	id := e.createdID("create incident", e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/incidents", `{"title":"t","body":"b"}`))
	ok2xx(e.t, "resolve", e.do(http.MethodPost, "/api/v1/incidents/"+id+"/updates", `{"body":"done","status":"resolved"}`))
	return id
}

func (e *fieldEnv) brandingPut(field, v string) *httptest.ResponseRecorder {
	b := map[string]any{"product_name": "Acme", "announcement": map[string]any{"level": "info"}}
	switch field {
	case "announcement.text":
		b["announcement"] = map[string]any{"enabled": true, "text": v, "level": "info"}
	default:
		b[field] = v
	}
	raw, _ := json.Marshal(b)
	return e.do(http.MethodPut, "/api/v1/settings/branding", string(raw))
}

func brandingRead(field string) func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
	return func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
		if field == "announcement.text" {
			return respPath(rec, "announcement", "text")
		}
		return respPath(rec, field)
	}
}

func (e *fieldEnv) oidcPut(issuer, label string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"enabled": false, "issuer": issuer, "button_label": label})
	return e.do(http.MethodPut, "/api/v1/settings/oidc", string(raw))
}

// oidcRow reads an SSO column from the database after a successful PUT ("" after any other answer).
func oidcRow(col string) func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
	return func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
		if rec.Code != http.StatusOK {
			return ""
		}
		return e.storedOne(`SELECT ` + col + ` FROM oidc_settings WHERE id = true`)
	}
}

func (e *fieldEnv) mailPut(base string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"enabled": false, "public_base_url": base})
	return e.do(http.MethodPut, "/api/v1/settings/mail", string(raw))
}

func (e *fieldEnv) telephonyPut(base string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"enabled": true, "provider": "generic_http",
		"generic_http": map[string]any{"method": "POST", "url": "https://sms.example/send",
			"content_type": "application/x-www-form-urlencoded", "body_template": "To={{to}}&Body={{text}}"},
		"public_base_url": base, "confirm_unroutable": true})
	return e.do(http.MethodPut, "/api/v1/settings/telephony", string(raw))
}

func (e *fieldEnv) newAgentToken() string {
	rec := e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":"eu-west-1"}`)
	tok := respPath(rec, "token")
	if tok == "" {
		e.t.Fatalf("create agent token = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	return tok
}

func fieldDoors() []fieldDoor {
	C, B := domain.UnitCharacters, domain.UnitBytes
	resp := func(key ...string) func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
		return func(e *fieldEnv, rec *httptest.ResponseRecorder) string { return respPath(rec, key...) }
	}
	return []fieldDoor{
		{name: "POST organization slug", field: domain.FieldSlug, max: domain.SlugMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/organizations", `{"slug":`+js(v)+`,"name":"Org"}`)
			}, read: resp("slug")},
		{name: "POST project slug", field: domain.FieldSlug, max: domain.SlugMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/projects", `{"slug":`+js(v)+`,"name":"Project"}`)
			}, read: resp("slug")},
		{name: "POST status page slug", field: domain.FieldSlug, max: domain.SlugMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/status-pages", `{"slug":`+js(v)+`,"title":"Status"}`)
			}, read: resp("slug")},
		{name: "PUT postmortem (create)", field: domain.TextFieldBody, max: domain.PostmortemBodyMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPut, "/api/v1/incidents/"+e.resolvedIncident()+"/postmortem", `{"body":`+js(v)+`}`)
			}, read: resp("body")},
		{name: "PUT postmortem (update)", field: domain.TextFieldBody, max: domain.PostmortemBodyMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				id := e.resolvedIncident()
				ok2xx(e.t, "first postmortem", e.do(http.MethodPut, "/api/v1/incidents/"+id+"/postmortem", `{"body":"short"}`))
				return e.do(http.MethodPut, "/api/v1/incidents/"+id+"/postmortem", `{"body":`+js(v)+`}`)
			}, read: resp("body")},
		{name: "POST maintenance reason", field: domain.FieldReason, max: domain.MaintenanceReasonMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/maintenance",
					`{"starts_at":"2031-01-01T00:00:00Z","ends_at":"2031-01-01T01:00:00Z","reason":`+js(v)+`}`)
			}, read: resp("reason")},
		{name: "POST component description", field: domain.FieldDescription, max: domain.ComponentDescriptionMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/status-pages/"+e.newStatusPage()+"/components", `{"name":"api","description":`+js(v)+`}`)
			}, read: resp("description")},
		{name: "POST component group", field: domain.FieldGroup, max: domain.ComponentGroupMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/status-pages/"+e.newStatusPage()+"/components", `{"name":"api","group":`+js(v)+`}`)
			}, read: resp("group")},
		{name: "PATCH component description", field: domain.FieldDescription, max: domain.ComponentDescriptionMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPatch, "/api/v1/components/"+e.newComponent(), `{"name":"api","description":`+js(v)+`}`)
			}, read: resp("description")},
		{name: "PATCH component group", field: domain.FieldGroup, max: domain.ComponentGroupMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPatch, "/api/v1/components/"+e.newComponent(), `{"name":"api","group":`+js(v)+`}`)
			}, read: resp("group")},
		{name: "POST service description", field: domain.FieldDescription, max: domain.ServiceDescriptionMax, unit: C, four: true, capped: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/projects/"+e.projID+"/services", `{"slug":`+js(e.uniq("svc"))+`,"description":`+js(v)+`}`)
			}, read: resp("description")},
		{name: "POST API token name", field: domain.TextFieldName, max: domain.TokenNameMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/tokens", `{"name":`+js(v)+`,"role":"viewer"}`)
			}, read: resp("api_token", "name")},
		{name: "POST agent token name", field: domain.TextFieldName, max: domain.TokenNameMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":`+js(v)+`,"region":"eu-west-1"}`)
			}, read: resp("name")},
		{name: "POST agent heartbeat agent_id", field: domain.FieldAgentID, max: domain.AgentIDMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.agentDo(http.MethodPost, "/api/v1/agent/heartbeat?region=eu-west-1&agent_id="+url.QueryEscape(v), e.newAgentToken(), "")
			}, read: func(e *fieldEnv, rec *httptest.ResponseRecorder) string {
				if rec.Code != http.StatusNoContent {
					return ""
				}
				return e.storedOne(`SELECT agent_id FROM agent_heartbeats ORDER BY seen_at DESC LIMIT 1`)
			}},
		{name: "POST webhook url", field: domain.FieldURL, max: domain.URLMax, unit: C, four: true,
			value: urlOf("https://hooks.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder {
				return e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/webhooks", `{"url":`+js(v)+`}`)
			}, read: resp("url"),
			bad: func(n int) string { return urlOf("ftp://hooks.example.com/")(filler(n, 'a')) }},
		{name: "PUT branding product_name", field: domain.FieldProductName, max: domain.ProductNameMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("product_name", v) },
			read:  brandingRead("product_name")},
		{name: "PUT branding footer_text", field: domain.FieldFooterText, max: domain.BrandingTextMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("footer_text", v) },
			read:  brandingRead("footer_text")},
		{name: "PUT branding announcement.text", field: domain.FieldAnnouncementText, max: domain.BrandingTextMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("announcement.text", v) },
			read:  brandingRead("announcement.text")},
		{name: "PUT branding support_url", field: domain.FieldSupportURL, max: domain.URLMax, unit: C, four: true,
			value: urlOf("https://support.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("support_url", v) },
			read:  brandingRead("support_url"),
			bad:   func(n int) string { return urlOf("javascript:alert(1)//")(filler(n, 'a')) }},
		{name: "PUT branding logo_url", field: domain.FieldLogoURL, max: domain.URLMax, unit: C, four: true,
			value: urlOf("https://cdn.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("logo_url", v) },
			read:  brandingRead("logo_url")},
		{name: "PUT branding logo_url data:", field: domain.FieldLogoURL, max: domain.DataLogoURLMax, unit: C, four: true,
			value: urlOf("data:image/svg+xml,"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.brandingPut("logo_url", v) },
			read:  brandingRead("logo_url")},
		// The OIDC PUT answers a view built from the request, not read back, so the value as stored
		// is read from the row.
		{name: "PUT oidc button_label", field: domain.FieldButtonLabel, max: domain.ButtonLabelMax, unit: C, four: true,
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.oidcPut("", v) },
			read:  oidcRow("button_label")},
		{name: "PUT oidc issuer", field: domain.FieldIssuer, max: domain.OIDCIssuerMaxBytes, unit: B, four: true,
			value: urlOf("https://id.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.oidcPut(v, "") },
			read:  oidcRow("issuer")},
		{name: "PUT mail public_base_url", field: domain.FieldPublicBaseURL, max: domain.URLMax, unit: C, four: true,
			value: urlOf("https://status.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.mailPut(v) },
			read:  resp("public_base_url")},
		{name: "PUT telephony public_base_url", field: domain.FieldPublicBaseURL, max: domain.URLMax, unit: C, four: true,
			value: urlOf("https://cerbix.example.com/"),
			write: func(e *fieldEnv, v string) *httptest.ResponseRecorder { return e.telephonyPut(v) },
			read:  resp("public_base_url"),
			bad:   func(n int) string { return urlOf("http://cerbix.example.com/")(filler(n, 'a')) }},
	}
}

func (dr fieldDoor) build(f string) string {
	if dr.value == nil {
		return f
	}
	return dr.value(f)
}

// fillerFor is a filler of n units of the door's unit: characters, or bytes made of four-byte
// characters where four is set (n a multiple of 4) and ASCII after.
func (dr fieldDoor) fillerFor(n int, four bool) string {
	if dr.unit == domain.UnitBytes {
		if four {
			return filler(n/4, '𝄞') + filler(n%4, 'a')
		}
		return filler(n, 'a')
	}
	if four {
		return filler(n, '𝄞')
	}
	return filler(n, 'a')
}

// build for a byte limit keeps the byte length: the prefix replaces the filler's first bytes.
func (dr fieldDoor) buildBytes(n int, four bool) string {
	if dr.unit != domain.UnitBytes || dr.value == nil {
		return dr.build(dr.fillerFor(n, four))
	}
	prefix := dr.value("")
	return prefix + dr.fillerFor(n-len(prefix), four)
}

// I1: at every door of §4.1 reached through the API — exactly the limit is accepted and stored
// unchanged, in four-byte characters too where the grammar admits them; one more is refused with
// D2's sentence, its field word and its unit; for a field with a format check, a value over the
// limit that also fails the format gets the length sentence, and one within the limit that fails
// it gets today's format answer.
func TestFR046EveryDoorBoundsItsField(t *testing.T) {
	e := newFieldEnv(t)
	for _, dr := range fieldDoors() {
		for _, four := range []bool{false, true} {
			if four && !dr.four {
				continue
			}
			label := dr.name
			if four {
				label += " (four-byte characters)"
			}
			at := dr.buildBytes(dr.max, four)
			if dr.unit == domain.UnitCharacters && utf8.RuneCountInString(at) != dr.max {
				t.Fatalf("%s: test value has %d characters, want %d", label, utf8.RuneCountInString(at), dr.max)
			}
			rec := dr.write(e, at)
			if got := dr.read(e, rec); got != at {
				t.Errorf("%s: exactly the limit = %d %s, stored %d characters, want it whole", label, rec.Code,
					truncate(rec.Body.String()), utf8.RuneCountInString(got))
			}
			refusedUnit(t, label+" one over", dr.write(e, dr.buildBytes(dr.max+1, four)), dr.field, dr.max, dr.unit)
		}
		if dr.bad != nil {
			refusedUnit(t, dr.name+" over the limit and malformed", dr.write(e, dr.bad(dr.max+1)), dr.field, dr.max, dr.unit)
			rec := dr.write(e, dr.bad(40))
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusBadRequest || strings.Contains(body["error"], "must be at most") {
				t.Errorf("%s within the limit and malformed = %d %s, want today's format answer", dr.name, rec.Code, truncate(rec.Body.String()))
			}
		}
	}
}

// I1, D2: a new agent token's region has one rule and one answer.
func TestFR046AgentTokenRegionOneSentence(t *testing.T) {
	e := newFieldEnv(t)
	const want = "region must be 1 to 40 lower-case letters, digits or hyphens"
	for _, region := range []string{"EU", "eu_west", "eu west", "é", strings.Repeat("a", 41), " eu", "eu-west-1\n"} {
		rec := e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":`+js(region)+`}`)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusBadRequest || body["error"] != want {
			t.Errorf("region %q = %d %s, want 400 %q", region, rec.Code, truncate(rec.Body.String()), want)
		}
	}
	for _, region := range []string{"a", "-", strings.Repeat("z", 40), "eu-west-1"} {
		if rec := e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":`+js(region)+`}`); rec.Code != http.StatusCreated || respPath(rec, "region") != region {
			t.Errorf("region %q = %d %s, want 201", region, rec.Code, truncate(rec.Body.String()))
		}
	}
	// The required check stays first, with its own answer.
	rec := e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":"  "}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "name and region are required") {
		t.Errorf("blank region = %d %s", rec.Code, truncate(rec.Body.String()))
	}
}

// I2: 100,000 characters of text that does not compress, at every door: never a 500 — the door's own
// sentence, never the safety net's.
func TestFR046IncompressibleValuesNeverAnswer500(t *testing.T) {
	e := newFieldEnv(t)
	huge := noisy(100000)
	for _, dr := range fieldDoors() {
		v := dr.build(huge)
		rec := dr.write(e, v)
		if rec.Code >= 500 {
			t.Errorf("%s: 100,000 random characters = %d %s", dr.name, rec.Code, truncate(rec.Body.String()))
			continue
		}
		if dr.capped {
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid request body") {
				t.Errorf("%s: 100,000 random characters over the body cap = %d %s", dr.name, rec.Code, truncate(rec.Body.String()))
			}
			// Under the cap, random text far over the limit gets the field's own sentence.
			refusedUnit(t, dr.name+" 30,000 random characters", dr.write(e, dr.build(huge[:30000])), dr.field, dr.max, dr.unit)
			continue
		}
		if dr.max >= 100000 {
			// The postmortem and a data: logo hold 100,000 characters.
			if got := dr.read(e, rec); got != v {
				t.Errorf("%s: 100,000 random characters = %d, not stored whole", dr.name, rec.Code)
			}
			continue
		}
		refusedUnit(t, dr.name+" 100,000 random characters", rec, dr.field, dr.max, dr.unit)
	}
	// One over the two 100,000 limits, random.
	refusedUnit(t, "postmortem 100,001 random characters",
		e.do(http.MethodPut, "/api/v1/incidents/"+e.resolvedIncident()+"/postmortem", `{"body":`+js(huge+"z")+`}`),
		domain.TextFieldBody, domain.PostmortemBodyMax, domain.UnitCharacters)
	refusedUnit(t, "data: logo 100,001 random characters", e.brandingPut("logo_url", "data:"+huge[5:]+"zz"),
		domain.FieldLogoURL, domain.DataLogoURLMax, domain.UnitCharacters)
	// A region of 100,000 characters answers its one sentence.
	if rec := e.do(http.MethodPost, "/api/v1/agent-tokens", `{"name":"edge","region":`+js(huge)+`}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "region must be 1 to 40") {
		t.Errorf("region of 100,000 random characters = %d %s", rec.Code, truncate(rec.Body.String()))
	}
}

// --- I3 ---

func (e *fieldEnv) setPostmortem(incidentID, body string) {
	e.t.Helper()
	if _, err := e.conn.Exec(e.ctx, `UPDATE postmortems SET body = $2 WHERE incident_id = $1`, incidentID, body); err != nil {
		e.t.Fatalf("set postmortem: %v", err)
	}
}

// I3 for the postmortem and a component's description and group: the writes of FR-044 I2.
func TestFR046OldLongValuesSurviveEdits(t *testing.T) {
	e := newFieldEnv(t)

	// The postmortem: a PUT always names the body.
	incID := e.resolvedIncident()
	ok2xx(t, "first postmortem", e.do(http.MethodPut, "/api/v1/incidents/"+incID+"/postmortem", `{"body":"short"}`))
	long := "  " + strings.Repeat("Ł", domain.PostmortemBodyMax+30) + " "
	other := strings.Repeat("Ж", domain.PostmortemBodyMax+30)
	e.setPostmortem(incID, long)
	pmPath := "/api/v1/incidents/" + incID + "/postmortem"
	pmStored := func() string { return e.storedOne(`SELECT body FROM postmortems WHERE incident_id = $1`, incID) }
	ok2xx(t, "postmortem as stored", e.do(http.MethodPut, pmPath, `{"body":`+js(long)+`}`))
	if pmStored() != long {
		t.Errorf("postmortem as stored: bytes changed")
	}
	ok2xx(t, "postmortem with other white space", e.do(http.MethodPut, pmPath, `{"body":`+js("\n"+strings.TrimSpace(long)+"\t")+`}`))
	if pmStored() != long {
		t.Errorf("postmortem with other white space: bytes changed")
	}
	refusedUnit(t, "postmortem changed to another long value", e.do(http.MethodPut, pmPath, `{"body":`+js(other)+`}`),
		domain.TextFieldBody, domain.PostmortemBodyMax, domain.UnitCharacters)
	if pmStored() != long {
		t.Errorf("a refused postmortem wrote")
	}

	// The component's description and group.
	for _, f := range []struct {
		key, col, field string
		max             int
	}{
		{"description", "description", domain.FieldDescription, domain.ComponentDescriptionMax},
		{"group", "group_name", domain.FieldGroup, domain.ComponentGroupMax},
	} {
		id := e.newComponent()
		long := "  " + strings.Repeat("Ł", f.max+30) + " "
		other := strings.Repeat("Ж", f.max+30)
		e.setStored("components", f.col, id, long)
		path := "/api/v1/components/" + id
		ok2xx(t, f.key+" omitted", e.do(http.MethodPatch, path, `{"name":"renamed"}`))
		if got := e.stored("components", f.col, id); got != long {
			t.Errorf("%s omitted changed the stored bytes", f.key)
		}
		ok2xx(t, f.key+" as stored", e.do(http.MethodPatch, path, `{"name":"api",`+js(f.key)+`:`+js(long)+`}`))
		if got := e.stored("components", f.col, id); got != long {
			t.Errorf("%s as stored changed the stored bytes", f.key)
		}
		ok2xx(t, f.key+" with other white space", e.do(http.MethodPatch, path, `{"name":"api",`+js(f.key)+`:`+js("\t"+strings.TrimSpace(long))+`}`))
		if got := e.stored("components", f.col, id); got != long {
			t.Errorf("%s with other white space changed the stored bytes", f.key)
		}
		refusedUnit(t, f.key+" changed to another long value", e.do(http.MethodPatch, path, `{"name":"api",`+js(f.key)+`:`+js(other)+`}`),
			f.field, f.max, domain.UnitCharacters)
		if got := e.stored("components", f.col, id); got != long {
			t.Errorf("a refused %s wrote", f.key)
		}
	}
}

// settingsField is one D1 field of an instance-settings group, for I3: how to put an old value in
// its row by SQL, and a PUT of the whole group that sends v for it and changes another field.
type settingsField struct {
	name  string
	field string
	max   int
	unit  string
	old   string // an old over-long value today's path accepts and does not change
	other string // another over-long value
	// trimmed: the door stores the value trimmed (and measures it so), so a value that differs from
	// the one in force only by white space at its ends is not byte for byte what the GET returns.
	trimmed bool
	// setRow writes v into the row behind every door and the cache.
	setRow func(e *fieldEnv, v string)
	// put sends v for the field and changes a field that is not bounded (marker).
	put  func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder
	read func(e *fieldEnv) (value, marker string)
}

func (e *fieldEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.conn.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatalf("exec %q: %v", q, err)
	}
}

func longURL(prefix string, n int, r rune) string {
	return prefix + strings.Repeat(string(r), n-utf8.RuneCountInString(prefix))
}

func brandingField(name, key string, max int, old, other string) settingsField {
	path := "{" + strings.ReplaceAll(key, ".", ",") + "}"
	return settingsField{name: "branding " + name, field: name, max: max, unit: domain.UnitCharacters, old: old, other: other,
		setRow: func(e *fieldEnv, v string) {
			e.exec(`UPDATE instance_settings SET branding = jsonb_set(branding, $1::text[], to_jsonb($2::text)) WHERE id = true`, path, v)
		},
		put: func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder {
			b := map[string]any{"product_name": "Acme", "accent_color": marker, "logo_url": "", "footer_text": "", "support_url": "",
				"announcement": map[string]any{"enabled": false, "text": "", "level": "info"}}
			if key == "announcement.text" {
				b["announcement"] = map[string]any{"enabled": v != "", "text": v, "level": "info"}
			} else {
				b[key] = v
			}
			raw, _ := json.Marshal(b)
			return e.do(http.MethodPut, "/api/v1/settings/branding", string(raw))
		},
		read: func(e *fieldEnv) (string, string) {
			return e.storedOne(`SELECT branding #>> $1::text[] FROM instance_settings WHERE id = true`, path),
				e.storedOne(`SELECT branding->>'accent_color' FROM instance_settings WHERE id = true`)
		}}
}

func trimmedField(f settingsField) settingsField {
	f.trimmed = true
	return f
}

func settingsFields() []settingsField {
	return []settingsField{
		brandingField("product_name", "product_name", domain.ProductNameMax,
			strings.Repeat("Ł", domain.ProductNameMax+20), strings.Repeat("Ж", domain.ProductNameMax+20)),
		brandingField("footer_text", "footer_text", domain.BrandingTextMax,
			strings.Repeat("Ł", domain.BrandingTextMax+20), strings.Repeat("Ж", domain.BrandingTextMax+20)),
		brandingField("announcement.text", "announcement.text", domain.BrandingTextMax,
			strings.Repeat("Ł", domain.BrandingTextMax+20), strings.Repeat("Ж", domain.BrandingTextMax+20)),
		trimmedField(brandingField("support_url", "support_url", domain.URLMax,
			longURL("https://support.example.com/", domain.URLMax+20, 'a'), longURL("https://support.example.com/", domain.URLMax+20, 'b'))),
		brandingField("logo_url", "logo_url", domain.URLMax,
			longURL("https://cdn.example.com/", domain.URLMax+20, 'a'), longURL("https://cdn.example.com/", domain.URLMax+20, 'b')),
		brandingField("logo_url", "logo_url", domain.DataLogoURLMax,
			longURL("data:image/png;base64,", domain.DataLogoURLMax+20, 'A'), longURL("data:image/png;base64,", domain.DataLogoURLMax+20, 'B')),
		{name: "oidc button_label", trimmed: true, field: domain.FieldButtonLabel, max: domain.ButtonLabelMax, unit: domain.UnitCharacters,
			old: strings.Repeat("Ł", domain.ButtonLabelMax+20), other: strings.Repeat("Ж", domain.ButtonLabelMax+20),
			setRow: func(e *fieldEnv, v string) { e.exec(`UPDATE oidc_settings SET button_label = $1 WHERE id = true`, v) },
			put: func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(map[string]any{"enabled": false, "client_id": marker, "button_label": v})
				return e.do(http.MethodPut, "/api/v1/settings/oidc", string(raw))
			},
			read: func(e *fieldEnv) (string, string) {
				return e.storedOne(`SELECT button_label FROM oidc_settings`), e.storedOne(`SELECT client_id FROM oidc_settings`)
			}},
		{name: "oidc issuer", trimmed: true, field: domain.FieldIssuer, max: domain.OIDCIssuerMaxBytes, unit: domain.UnitBytes,
			old: longURL("https://id.example.com/", domain.OIDCIssuerMaxBytes+20, 'a'), other: longURL("https://id.example.com/", domain.OIDCIssuerMaxBytes+20, 'b'),
			setRow: func(e *fieldEnv, v string) { e.exec(`UPDATE oidc_settings SET issuer = $1 WHERE id = true`, v) },
			put: func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(map[string]any{"enabled": false, "client_id": marker, "issuer": v})
				return e.do(http.MethodPut, "/api/v1/settings/oidc", string(raw))
			},
			read: func(e *fieldEnv) (string, string) {
				return e.storedOne(`SELECT issuer FROM oidc_settings`), e.storedOne(`SELECT client_id FROM oidc_settings`)
			}},
		{name: "mail public_base_url", trimmed: true, field: domain.FieldPublicBaseURL, max: domain.URLMax, unit: domain.UnitCharacters,
			old: longURL("https://status.example.com/", domain.URLMax+20, 'a'), other: longURL("https://status.example.com/", domain.URLMax+20, 'b'),
			setRow: func(e *fieldEnv, v string) {
				e.exec(`UPDATE instance_settings SET mail = jsonb_set(mail, '{public_base_url}', to_jsonb($1::text)) WHERE id = true`, v)
			},
			put: func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(map[string]any{"enabled": false, "smtp_host": marker, "public_base_url": v})
				return e.do(http.MethodPut, "/api/v1/settings/mail", string(raw))
			},
			read: func(e *fieldEnv) (string, string) {
				return e.storedOne(`SELECT mail->>'public_base_url' FROM instance_settings WHERE id = true`),
					e.storedOne(`SELECT mail->>'smtp_host' FROM instance_settings WHERE id = true`)
			}},
		{name: "telephony public_base_url", trimmed: true, field: domain.FieldPublicBaseURL, max: domain.URLMax, unit: domain.UnitCharacters,
			old: longURL("https://cerbix.example.com/", domain.URLMax+20, 'a'), other: longURL("https://cerbix.example.com/", domain.URLMax+20, 'b'),
			setRow: func(e *fieldEnv, v string) {
				e.exec(`UPDATE instance_settings SET telephony = jsonb_set(telephony, '{public_base_url}', to_jsonb($1::text)) WHERE id = true`, v)
			},
			put: func(e *fieldEnv, v, marker string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(map[string]any{"enabled": true, "provider": "generic_http",
					"generic_http": map[string]any{"method": "POST", "url": "https://sms.example/send",
						"content_type": "application/x-www-form-urlencoded", "body_template": "To={{to}}&Body={{text}}", "from": marker},
					"public_base_url": v, "confirm_unroutable": true})
				return e.do(http.MethodPut, "/api/v1/settings/telephony", string(raw))
			},
			read: func(e *fieldEnv) (string, string) {
				return e.storedOne(`SELECT telephony->>'public_base_url' FROM instance_settings WHERE id = true`),
					e.storedOne(`SELECT telephony->'generic_http'->>'from' FROM instance_settings WHERE id = true`)
			}},
	}
}

// I3 for every settings field of D1 (D3): with an old over-long value in force, a PUT that repeats
// it byte for byte and changes another field succeeds and leaves its bytes; one that changes it to
// another over-long value is refused and writes nothing; and the same right after the row was
// changed behind the settings cache — the value compared with is the one in force now, not the
// cached one, so repeating the cached value is measured and refused.
func TestFR046SettingsRepeatTheValueInForce(t *testing.T) {
	e := newFieldEnv(t)
	// A first save of every group, so each row exists to be changed by SQL.
	ok2xx(t, "seed branding", e.brandingPut("product_name", "Acme"))
	ok2xx(t, "seed oidc", e.oidcPut("", ""))
	ok2xx(t, "seed mail", e.mailPut(""))
	ok2xx(t, "seed telephony", e.telephonyPut(""))
	markers := []string{"#111111", "#222222", "#333333", "#444444"}
	for _, f := range settingsFields() {
		marker := func(i int) string {
			if strings.HasPrefix(f.name, "branding") {
				return markers[i]
			}
			return fmt.Sprintf("m%d", i)
		}
		// The old value in force: the row, and the cache reloaded from it.
		f.setRow(e, f.old)
		if err := e.set.Load(e.ctx); err != nil {
			t.Fatal(err)
		}
		ok2xx(t, f.name+": the old value repeated", f.put(e, f.old, marker(0)))
		if v, m := f.read(e); v != f.old || m != marker(0) {
			t.Errorf("%s: repeating the old value stored %d characters and marker %q", f.name, utf8.RuneCountInString(v), m)
		}
		refusedUnit(t, f.name+": changed to another long value", f.put(e, f.other, marker(1)), f.field, f.max, f.unit)
		if v, m := f.read(e); v != f.old || m != marker(0) {
			t.Errorf("%s: a refused change wrote (marker %q)", f.name, m)
		}
		if f.trimmed {
			// D3: " " + the value in force is not byte for byte what the GET returns, so it is
			// measured — as the door stores it, trimmed: the old value, over the limit, refused.
			refusedUnit(t, f.name+": the old value with a leading space", f.put(e, " "+f.old, marker(1)), f.field, f.max, f.unit)
			if v, m := f.read(e); v != f.old || m != marker(0) {
				t.Errorf("%s: a refused padded repeat wrote (marker %q)", f.name, m)
			}
		}

		// The row changed behind the cache: the value in force is now `other`.
		f.setRow(e, f.other)
		ok2xx(t, f.name+": the value in force after a change behind the cache", f.put(e, f.other, marker(2)))
		if v, m := f.read(e); v != f.other || m != marker(2) {
			t.Errorf("%s: repeating the value in force stored %d characters and marker %q", f.name, utf8.RuneCountInString(v), m)
		}
		f.setRow(e, f.old) // the cache still holds an earlier value; the row holds old
		refusedUnit(t, f.name+": the cached value is not the one in force", f.put(e, f.other, marker(3)), f.field, f.max, f.unit)
		if v, _ := f.read(e); v != f.old {
			t.Errorf("%s: a refused change wrote", f.name)
		}
		// Within the limit is always accepted: put the field back to short for the next case.
		ok2xx(t, f.name+": back to short", f.put(e, "", marker(0)))
	}
}

// I3, D3: SSO values that exist only in the configuration file are returned empty by the GET until
// first saved, so their first save is measured like new values; mail values of the configuration
// file ARE returned by the mail GET, so repeating one is not measured.
func TestFR046SettingsFromTheFile(t *testing.T) {
	longBase := longURL("https://status.example.com/", domain.URLMax+20, 'a')
	e := newFieldEnvBoot(t, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600,
		Mail: domain.MailSettings{PublicBaseURL: longBase}})
	if got := respPath(e.do(http.MethodGet, "/api/v1/settings/mail", ""), "public_base_url"); got != longBase {
		t.Fatalf("the mail GET returns %d characters, want the file's value", utf8.RuneCountInString(got))
	}
	ok2xx(t, "the file's mail public_base_url repeated", e.mailPut(longBase))
	if got := e.storedOne(`SELECT mail->>'public_base_url' FROM instance_settings WHERE id = true`); got != longBase {
		t.Errorf("the file's value was not stored as it was")
	}
	refusedUnit(t, "another long mail public_base_url", e.mailPut(longBase+"b"), domain.FieldPublicBaseURL, domain.URLMax, domain.UnitCharacters)

	// SSO: the file's block is in force (the authenticator's bootstrap) and nothing is saved; the
	// GET returns empty, so a first save that repeats the file's long label or issuer is measured.
	fileLabel := strings.Repeat("Ł", domain.ButtonLabelMax+20)
	fileIssuer := longURL("https://id.example.com/", domain.OIDCIssuerMaxBytes+20, 'a')
	o := newFieldEnvWith(t, settings.Bootstrap{MinPasswordLen: 8, SessionTTLSeconds: 3600}, func(d *boundsDB) api.OIDCController {
		a, err := auth.New(d.ctx, &config.Config{OIDC: config.OIDCConfig{Issuer: fileIssuer, ClientID: "cerbix", ButtonLabel: fileLabel}}, d.st,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("auth.New: %v", err)
		}
		return a
	})
	get := o.do(http.MethodGet, "/api/v1/settings/oidc", "")
	if get.Code != http.StatusOK || respPath(get, "issuer") != "" || respPath(get, "button_label") != "" {
		t.Fatalf("the SSO GET with only the file's block = %d %s, want empty issuer and label", get.Code, truncate(get.Body.String()))
	}
	refusedUnit(t, "first save of the file's long SSO label", o.oidcPut("", fileLabel),
		domain.FieldButtonLabel, domain.ButtonLabelMax, domain.UnitCharacters)
	refusedUnit(t, "first save of the file's long issuer", o.oidcPut(fileIssuer, ""),
		domain.FieldIssuer, domain.OIDCIssuerMaxBytes, domain.UnitBytes)
	if n := o.storedOne(`SELECT count(*)::text FROM oidc_settings`); n != "0" {
		t.Errorf("a refused first save wrote an SSO row (%s rows)", n)
	}
}

// I9 (D7): the public status page and the public branding read serve an old over-long value whole.
func TestFR046PublicReadsServeOldLongValuesWhole(t *testing.T) {
	e := newFieldEnv(t)
	pageRec := e.do(http.MethodPost, "/api/v1/organizations/"+e.orgID+"/status-pages",
		`{"slug":"public-long","title":"Public","visibility":"public","project_id":"`+e.projID+`"}`)
	pageID := respPath(pageRec, "id")
	compID := e.createdID("component", e.do(http.MethodPost, "/api/v1/status-pages/"+pageID+"/components", `{"name":"api"}`))
	desc := strings.Repeat("Ł", domain.ComponentDescriptionMax+700)
	group := strings.Repeat("Ж", domain.ComponentGroupMax+300)
	e.setStored("components", "description", compID, desc)
	e.setStored("components", "group_name", compID, group)

	incID := e.resolvedIncident()
	ok2xx(t, "postmortem", e.do(http.MethodPut, "/api/v1/incidents/"+incID+"/postmortem", `{"body":"short"}`))
	pm := noisy(domain.PostmortemBodyMax + 50000)
	e.setPostmortem(incID, pm)

	reason := strings.Repeat("R", domain.MaintenanceReasonMax+1500)
	e.exec(`INSERT INTO maintenance_windows (project_id, starts_at, ends_at, reason) VALUES ($1, now() - interval '1 hour', now() + interval '1 hour', $2)`,
		e.projID, reason)

	rec := e.publicDo(http.MethodGet, "/api/v1/public/status-pages/public-long", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public page = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	var page struct {
		Components []struct {
			Description string `json:"description"`
			Group       string `json:"group"`
		} `json:"components"`
		Maintenance []struct {
			Reason string `json:"reason"`
		} `json:"maintenance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Components) != 1 || page.Components[0].Description != desc || page.Components[0].Group != group {
		t.Errorf("the public page did not serve the component's description and group whole")
	}
	if len(page.Maintenance) != 1 || page.Maintenance[0].Reason != reason {
		t.Errorf("the public page did not serve the maintenance reason whole (%d windows)", len(page.Maintenance))
	}
	if !strings.Contains(rec.Body.String(), pm) {
		t.Errorf("the public page did not serve the postmortem whole")
	}

	// Branding: old long footer, announcement, product name, logo and support URL, in force. The
	// support URL passes today's support-URL rule, or the public read would serve it as "" (S10).
	ok2xx(t, "branding", e.brandingPut("product_name", "Acme"))
	footer := strings.Repeat("F", domain.BrandingTextMax+900)
	ann := strings.Repeat("A", domain.BrandingTextMax+900)
	product := strings.Repeat("P", domain.ProductNameMax+40)
	support := longURL("https://support.example.com/", domain.URLMax+700, 's')
	if !domain.SupportURLAllowed(support) {
		t.Fatal("the old support URL must pass the support-URL rule")
	}
	logo := longURL("https://cdn.example.com/", domain.URLMax+700, 'l')
	dataLogo := longURL("data:image/png;base64,", domain.DataLogoURLMax+5000, 'D')
	setBranding := func(logo string) {
		e.exec(`UPDATE instance_settings SET branding = branding || jsonb_build_object('footer_text', $1::text, 'product_name', $3::text,
			'support_url', $4::text, 'logo_url', $5::text,
			'announcement', jsonb_build_object('enabled', true, 'text', $2::text, 'level', 'info')) WHERE id = true`, footer, ann, product, support, logo)
		if err := e.set.Load(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []struct{ name, logo string }{{"plain logo", logo}, {"data: logo", dataLogo}} {
		setBranding(l.logo)
		brec := e.publicDo(http.MethodGet, "/api/v1/public/branding", "")
		if brec.Code != http.StatusOK {
			t.Fatalf("public branding = %d %s", brec.Code, truncate(brec.Body.String()))
		}
		if respPath(brec, "footer_text") != footer || respPath(brec, "announcement", "text") != ann || respPath(brec, "product_name") != product {
			t.Errorf("%s: the public branding read did not serve the old long texts whole: %s", l.name, truncate(brec.Body.String()))
		}
		if got := respPath(brec, "support_url"); got != support {
			t.Errorf("%s: the public branding read served a support_url of %d characters, want the old %d whole",
				l.name, utf8.RuneCountInString(got), utf8.RuneCountInString(support))
		}
		if got := respPath(brec, "logo_url"); got != l.logo {
			t.Errorf("%s: the public branding read served a logo_url of %d characters, want the old %d whole",
				l.name, utf8.RuneCountInString(got), utf8.RuneCountInString(l.logo))
		}
	}
}
