package api_test

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.5, §9 (c rows), PLAN L14 — the project telephony API over the fake store: who reads
// `effective` and who `own`, the permission and 404/403 order of every route, the whole-block write's
// refusals, the quota keys' three states (absent keeps, null clears, 0 is a 400) for a block and for
// the instance's four, and the audit rows. The store's own behaviour — the 409, the route key, the codes
// it closes — is exercised on PostgreSQL (project_telephony_integration_test.go).

const ptPath = "/api/v1/projects/p1/telephony"

var (
	ptEditor = authz.Principal{UserID: "u-ed", AuditLabel: "ed@x", Memberships: []domain.Membership{{OrgID: "o1", ProjectID: "p1", Role: domain.RoleEditor}}}
	ptAdmin  = authz.Principal{UserID: "u-pa", AuditLabel: "pa@x", Memberships: []domain.Membership{{OrgID: "o1", ProjectID: "p1", Role: domain.RoleProjectAdmin}}}
)

// ptSaveBody is a whole-block write: Twilio under an account of repeated hex digits, a token and storm
// limits; extra JSON is spliced in before the closing brace.
func ptSaveBody(extra string) string {
	b := `{"enabled":true,"provider":"twilio","twilio":{"account_sid":"AC` + strings.Repeat("b", 32) +
		`","auth_token":"blk-secret","from":"+15005550007"},"voice_language":"de-DE","storm":{"per_number_per_hour":9}`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

type ptReadJSON struct {
	Own *struct {
		EncryptionKeyConfigured bool   `json:"encryption_key_configured"`
		Enabled                 bool   `json:"enabled"`
		Provider                string `json:"provider"`
		Twilio                  struct {
			AccountSID   string `json:"account_sid"`
			AuthTokenSet bool   `json:"auth_token_set"`
		} `json:"twilio"`
		VoiceLanguage    string `json:"voice_language"`
		QuotaSMSSegments *int   `json:"quota_sms_segments"`
		QuotaCallMinutes *int   `json:"quota_call_minutes"`
		Inbound          struct {
			State  string  `json:"state"`
			SMSURL *string `json:"sms_url"`
		} `json:"inbound"`
	} `json:"own"`
	Effective *struct {
		Enabled      bool   `json:"enabled"`
		CanCall      bool   `json:"can_call"`
		InboundState string `json:"inbound_state"`
		OwnBlock     bool   `json:"own_block"`
	} `json:"effective"`
}

func decodePT(t *testing.T, body string) ptReadJSON {
	t.Helper()
	var v ptReadJSON
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if v.Effective == nil {
		t.Fatalf("no effective in %s", body)
	}
	return v
}

func ptFixture(t *testing.T) (*fakeStore, http.Handler) {
	t.Helper()
	fs, _, h := phoneFixture()
	fs.instanceSettings.Telephony = domain.TelephonySettings{Configured: true, Enabled: true,
		Provider: domain.TelephonyProviderTwilio, PublicBaseURL: "https://cerbix.example"}
	return fs, h
}

// §6.5 (revision 15): a storm limit the block leaves empty is the instance's, read at delivery — the
// block stores it as 0 and the read answers 0, each bound on its own; a negative one is a 400.
func TestProjectTelephonyStormEmptyReadsZero(t *testing.T) {
	fs, h := ptFixture(t)
	fs.instanceSettings.Telephony.Storm = domain.TelephonyStorm{PerIncidentPerHour: 3, PerNumberPerHour: 11}

	type stormJSON struct {
		Own *struct {
			Storm map[string]int `json:"storm"`
		} `json:"own"`
	}
	read := func(label string) map[string]int {
		t.Helper()
		rec := do(h, ptAdmin, http.MethodGet, ptPath, "")
		var v stormJSON
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || rec.Code != http.StatusOK || v.Own == nil {
			t.Fatalf("%s: GET = %d %s (%v)", label, rec.Code, rec.Body.String(), err)
		}
		return v.Own.Storm
	}

	// per_incident_per_hour omitted, per_number_per_hour 9.
	if rec := do(h, ptAdmin, http.MethodPut, ptPath, ptSaveBody("")); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	if got := read("one empty"); got["per_incident_per_hour"] != 0 || got["per_number_per_hour"] != 9 {
		t.Fatalf("one empty: own.storm = %v, want 0 and 9", got)
	}
	if got := fs.projectBlocks["p1"].Storm; got != (domain.TelephonyStorm{PerIncidentPerHour: 0, PerNumberPerHour: 9}) {
		t.Fatalf("stored storm = %+v", got)
	}

	// No storm object at all, and both bounds sent as 0: both empty.
	for _, body := range []string{
		`{"enabled":true,"provider":"twilio","twilio":{"account_sid":"AC` + strings.Repeat("b", 32) + `","from":"+15005550007"}}`,
		`{"enabled":true,"provider":"twilio","twilio":{"account_sid":"AC` + strings.Repeat("b", 32) +
			`","from":"+15005550007"},"storm":{"per_incident_per_hour":0,"per_number_per_hour":0}}`,
	} {
		if rec := do(h, ptAdmin, http.MethodPut, ptPath, body); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, rec.Code, rec.Body.String())
		}
		if got := read("both empty"); got["per_incident_per_hour"] != 0 || got["per_number_per_hour"] != 0 {
			t.Fatalf("both empty: own.storm = %v, want 0 and 0", got)
		}
	}

	// A negative bound is refused.
	bad := `{"enabled":true,"provider":"twilio","twilio":{"account_sid":"AC` + strings.Repeat("b", 32) +
		`","from":"+15005550007"},"storm":{"per_incident_per_hour":-1}}`
	if rec := do(h, ptAdmin, http.MethodPut, ptPath, bad); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "storm") {
		t.Fatalf("negative storm: %d %s", rec.Code, rec.Body.String())
	}
}

// §6.5: the read is project:write's; `own` only project:manage's, and null without a block.
func TestProjectTelephonyReadMatrix(t *testing.T) {
	fs, h := ptFixture(t)

	for _, c := range []struct {
		name string
		p    authz.Principal
		want int
	}{
		{"viewer", p1Viewer, http.StatusForbidden},
		{"outsider", outsider, http.StatusNotFound},
		{"other org's admin", authz.Principal{UserID: "x", Memberships: []domain.Membership{{OrgID: "o2", Role: domain.RoleOrgAdmin}}}, http.StatusNotFound},
	} {
		if rec := do(h, c.p, http.MethodGet, ptPath, ""); rec.Code != c.want {
			t.Fatalf("%s: GET = %d, want %d", c.name, rec.Code, c.want)
		}
	}
	if rec := do(h, ptAdmin, http.MethodGet, "/api/v1/projects/nope/telephony", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project = %d", rec.Code)
	}

	// No block: effective follows the instance, own is null even for an admin.
	rec := do(h, ptAdmin, http.MethodGet, ptPath, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"own":null`) {
		t.Fatalf("admin, no block: %d %s", rec.Code, rec.Body.String())
	}
	if v := decodePT(t, rec.Body.String()); v.Own != nil || !v.Effective.Enabled || !v.Effective.CanCall || v.Effective.OwnBlock {
		t.Fatalf("no block: %+v", v.Effective)
	}

	if rec := do(h, ptAdmin, http.MethodPut, ptPath, ptSaveBody("")); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}

	// The editor reads effective only; the admin the block too — secrets as *_set, never the token.
	ed := do(h, ptEditor, http.MethodGet, ptPath, "")
	if ed.Code != http.StatusOK || !strings.Contains(ed.Body.String(), `"own":null`) {
		t.Fatalf("editor: %d %s", ed.Code, ed.Body.String())
	}
	if v := decodePT(t, ed.Body.String()); !v.Effective.OwnBlock || !v.Effective.Enabled {
		t.Fatalf("editor effective = %+v", v.Effective)
	}
	ad := do(h, ptAdmin, http.MethodGet, ptPath, "")
	v := decodePT(t, ad.Body.String())
	if v.Own == nil || !v.Own.Twilio.AuthTokenSet || v.Own.Twilio.AccountSID != "AC"+strings.Repeat("b", 32) ||
		v.Own.VoiceLanguage != "de-DE" || !v.Own.EncryptionKeyConfigured || v.Own.Inbound.State != domain.TelephonyInboundActive ||
		v.Own.Inbound.SMSURL == nil {
		t.Fatalf("admin own = %s", ad.Body.String())
	}
	for _, body := range []string{ad.Body.String(), ed.Body.String()} {
		if strings.Contains(body, "blk-secret") || strings.Contains(body, "auth_token\"") {
			t.Fatalf("a read carries the secret: %s", body)
		}
	}

	// The instance's switch is the master switch: a block on, the instance off — nothing in effect.
	fs.instanceSettings.Telephony.Enabled, fs.telephonyOn = false, false
	if v := decodePT(t, do(h, ptEditor, http.MethodGet, ptPath, "").Body.String()); v.Effective.Enabled || v.Effective.CanCall {
		t.Fatalf("instance off, block on: effective = %+v", v.Effective)
	}
}

// §9: PUT, DELETE, test-sms and regenerate-routes are project:manage's; 404 comes before 403.
func TestProjectTelephonyWritesNeedProjectManage(t *testing.T) {
	fs, h := ptFixture(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, ptPath, ptSaveBody("")},
		{http.MethodDelete, ptPath, ""},
		{http.MethodPost, ptPath + "/test-sms", ""},
		{http.MethodPost, ptPath + "/regenerate-routes", ""},
	} {
		if rec := do(h, ptEditor, c.method, c.path, c.body); rec.Code != http.StatusForbidden {
			t.Fatalf("editor %s %s = %d, want 403", c.method, c.path, rec.Code)
		}
		if rec := do(h, outsider, c.method, c.path, c.body); rec.Code != http.StatusNotFound {
			t.Fatalf("outsider %s %s = %d, want 404", c.method, c.path, rec.Code)
		}
	}
	if len(fs.projectBlockSaves) != 0 || len(fs.audit) != 0 {
		t.Fatalf("a refused write reached the store: %d saves, %d audits", len(fs.projectBlockSaves), len(fs.audit))
	}
}

// PLAN L14 for a block: an absent quota key keeps, null clears, a number sets, 0 and a negative are a
// 400 before anything is written; the write is audited `project.telephony.update`.
func TestProjectTelephonyQuotaKeys(t *testing.T) {
	fs, h := ptFixture(t)
	put := func(extra string, want int) ptReadJSON {
		t.Helper()
		rec := do(h, ptAdmin, http.MethodPut, ptPath, ptSaveBody(extra))
		if rec.Code != want {
			t.Fatalf("PUT %s = %d %s, want %d", extra, rec.Code, rec.Body.String(), want)
		}
		if want != http.StatusOK {
			return ptReadJSON{}
		}
		return decodePT(t, rec.Body.String())
	}
	v := put(`"quota_sms_segments":300,"quota_call_minutes":20`, http.StatusOK)
	if *v.Own.QuotaSMSSegments != 300 || *v.Own.QuotaCallMinutes != 20 {
		t.Fatalf("set: %+v", v.Own)
	}
	v = put(``, http.StatusOK) // both absent: kept
	if v.Own.QuotaSMSSegments == nil || *v.Own.QuotaSMSSegments != 300 || *v.Own.QuotaCallMinutes != 20 {
		t.Fatalf("absent keys did not keep the limits: %+v", v.Own)
	}
	v = put(`"quota_sms_segments":null`, http.StatusOK) // null clears; the other absent keeps
	if v.Own.QuotaSMSSegments != nil || v.Own.QuotaCallMinutes == nil || *v.Own.QuotaCallMinutes != 20 {
		t.Fatalf("null did not clear only its limit: %+v", v.Own)
	}
	saves := len(fs.projectBlockSaves)
	put(`"quota_call_minutes":0`, http.StatusBadRequest)
	put(`"quota_sms_segments":-3`, http.StatusBadRequest)
	put(`"quota_sms_segments":1.5`, http.StatusBadRequest)
	put(`"quota_sms_segments":1000000001`, http.StatusBadRequest) // P2-2: above the largest
	put(`"quota_call_minutes":1000000001`, http.StatusBadRequest)
	if len(fs.projectBlockSaves) != saves {
		t.Fatal("a refused quota reached the store")
	}
	v = put(`"quota_sms_segments":1000000000,"quota_call_minutes":1000000000`, http.StatusOK)
	if *v.Own.QuotaSMSSegments != 1_000_000_000 || *v.Own.QuotaCallMinutes != 1_000_000_000 {
		t.Fatalf("the largest: %+v", v.Own)
	}
	audits := 0
	for _, a := range fs.audit {
		if a.Action == "project.telephony.update" && a.Target == "telephony · project API" && a.OrgID == "o1" && a.ActorUserID == "u-pa" {
			audits++
		}
	}
	if audits != 4 {
		t.Fatalf("project.telephony.update rows = %d, want one per save (4): %+v", audits, fs.audit)
	}
	// public_base_url is the instance's: a block that names one is refused as an unknown field.
	if rec := do(h, ptAdmin, http.MethodPut, ptPath, ptSaveBody(`"public_base_url":"https://other.example"`)); rec.Code != http.StatusBadRequest {
		t.Fatalf("a block with public_base_url = %d", rec.Code)
	}
}

// PLAN L14 for the instance's four limits: absent keeps, null clears, 0 is a 400; the read returns them.
func TestInstanceTelephonyQuotaKeys(t *testing.T) {
	fs := seededStore()
	h := newSettingsHandler(fs)
	put := func(extra string, want int) telephonySettingsQuotaJSON {
		t.Helper()
		body := strings.TrimSuffix(telephonySaveBody, "}") + extra + "}"
		rec := do(h, globalAdmin, http.MethodPut, telephonyPath, body)
		if rec.Code != want {
			t.Fatalf("PUT %s = %d %s", extra, rec.Code, rec.Body.String())
		}
		var v telephonySettingsQuotaJSON
		if want == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
		}
		return v
	}
	v := put(`,"quota_sms_segments":1000,"quota_call_minutes":100,"project_quota_sms_segments":200,"project_quota_call_minutes":20`, http.StatusOK)
	if *v.SMS != 1000 || *v.Minutes != 100 || *v.ProjectSMS != 200 || *v.ProjectMinutes != 20 {
		t.Fatalf("set: %+v", v)
	}
	v = put(``, http.StatusOK)
	if v.SMS == nil || *v.SMS != 1000 || v.ProjectMinutes == nil || *v.ProjectMinutes != 20 {
		t.Fatalf("an older client's write (no quota keys) dropped the limits: %+v", v)
	}
	v = put(`,"quota_call_minutes":null,"project_quota_sms_segments":5`, http.StatusOK)
	if v.Minutes != nil || *v.SMS != 1000 || *v.ProjectSMS != 5 || *v.ProjectMinutes != 20 {
		t.Fatalf("null/number with the others absent: %+v", v)
	}
	before := len(fs.telephonySaves)
	put(`,"project_quota_call_minutes":0`, http.StatusBadRequest)
	for _, name := range []string{"quota_sms_segments", "quota_call_minutes", "project_quota_sms_segments", "project_quota_call_minutes"} {
		put(`,"`+name+`":1000000001`, http.StatusBadRequest) // P2-2: above the largest
	}
	if len(fs.telephonySaves) != before {
		t.Fatal("a 0 or too large limit reached the store")
	}
	v = put(`,"quota_sms_segments":1000000000,"quota_call_minutes":1000000000,"project_quota_sms_segments":1000000000,"project_quota_call_minutes":1000000000`, http.StatusOK)
	if *v.SMS != 1_000_000_000 || *v.Minutes != 1_000_000_000 || *v.ProjectSMS != 1_000_000_000 || *v.ProjectMinutes != 1_000_000_000 {
		t.Fatalf("the largest: %+v", v)
	}
	v = put(`,"quota_call_minutes":null,"project_quota_sms_segments":5,"project_quota_call_minutes":20`, http.StatusOK)
	get := do(h, globalAdmin, http.MethodGet, telephonyPath, "")
	if !strings.Contains(get.Body.String(), `"quota_call_minutes":null`) || !strings.Contains(get.Body.String(), `"project_quota_sms_segments":5`) {
		t.Fatalf("read = %s", get.Body.String())
	}
}

type telephonySettingsQuotaJSON struct {
	SMS            *int `json:"quota_sms_segments"`
	Minutes        *int `json:"quota_call_minutes"`
	ProjectSMS     *int `json:"project_quota_sms_segments"`
	ProjectMinutes *int `json:"project_quota_call_minutes"`
}

// §6.5: removal (409 unless confirmed, 404 without a block) and the project's route key (409 without
// one), each audited by the store.
func TestProjectTelephonyRemoveAndRegenerate(t *testing.T) {
	fs, h := ptFixture(t)
	assertReason(t, "regenerate without a block", do(h, ptAdmin, http.MethodPost, ptPath+"/regenerate-routes", ""),
		http.StatusConflict, "telephony_not_configured")
	if rec := do(h, ptAdmin, http.MethodDelete, ptPath, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE without a block = %d", rec.Code)
	}
	if rec := do(h, ptAdmin, http.MethodPut, ptPath, ptSaveBody("")); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d", rec.Code)
	}
	rec := do(h, ptAdmin, http.MethodPost, ptPath+"/regenerate-routes", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"active"`) {
		t.Fatalf("regenerate = %d %s", rec.Code, rec.Body.String())
	}

	fs.telephonyRefusal = &domain.ServicesWithoutRouteError{Services: []domain.ServiceWithoutRoute{{Project: "API", Service: "Checkout", Slug: "checkout"}}, Total: 1}
	assertReason(t, "remove unconfirmed", do(h, ptAdmin, http.MethodDelete, ptPath, ""), http.StatusConflict, "services_without_route")
	if _, ok := fs.projectBlocks["p1"]; !ok {
		t.Fatal("the refused removal removed the block")
	}
	if rec := do(h, ptAdmin, http.MethodDelete, ptPath+"?confirm_unroutable=true", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("confirmed DELETE = %d %s", rec.Code, rec.Body.String())
	}
	var actions []string
	for _, a := range fs.audit {
		actions = append(actions, a.Action+" | "+a.Target)
	}
	sort.Strings(actions)
	want := "project.telephony.delete | telephony · project API,project.telephony.routes.regenerate | telephony routes · project API," +
		"project.telephony.update | telephony · project API"
	if strings.Join(actions, ",") != want {
		t.Fatalf("audits = %v", actions)
	}
}

// §6.5, T4 review: a project's test SMS refuses a block switched off before it reads the caller's
// number — as the instance's test SMS answers telephony_disabled before the number — in the project's
// words; the master switch keeps the instance's words.
func TestProjectTestSMSRefusesABlockSwitchedOffBeforeTheNumber(t *testing.T) {
	fs, h := ptFixture(t)
	body := strings.Replace(ptSaveBody(""), `"enabled":true`, `"enabled":false`, 1)
	if rec := do(h, ptAdmin, http.MethodPut, ptPath, body); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec := do(h, ptAdmin, http.MethodPost, ptPath+"/test-sms", "") // the admin has no verified number
	assertReason(t, "block off", rec, http.StatusConflict, "telephony_disabled")
	if !strings.Contains(rec.Body.String(), "for this project") {
		t.Fatalf("block off answers %s; want the project's words", rec.Body.String())
	}
	fs.telephonyOn, fs.instanceSettings.Telephony.Enabled = false, false
	rec = do(h, ptAdmin, http.MethodPost, ptPath+"/test-sms", "")
	assertReason(t, "instance off", rec, http.StatusConflict, "telephony_disabled")
	if strings.Contains(rec.Body.String(), "for this project") {
		t.Fatalf("instance off answers %s", rec.Body.String())
	}
}

// Owner's answer O5: `effective` says whether the instance's at-rest key is configured, to every reader
// of `effective`, so a first block's form can be disabled before anything is typed (D29).
func TestProjectTelephonyEffectiveSaysWhetherTheKeyIsConfigured(t *testing.T) {
	fs, h := ptFixture(t)
	key := func(p authz.Principal) *bool {
		t.Helper()
		rec := do(h, p, http.MethodGet, ptPath, "")
		var v struct {
			Effective struct {
				EncryptionKeyConfigured *bool `json:"encryption_key_configured"`
			} `json:"effective"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
			t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
		}
		return v.Effective.EncryptionKeyConfigured
	}
	for _, p := range []authz.Principal{ptEditor, ptAdmin} {
		if k := key(p); k == nil || !*k {
			t.Fatalf("%s: encryption_key_configured = %v, want true", p.UserID, k)
		}
	}
	fs.telephonyNoKey = true
	for _, p := range []authz.Principal{ptEditor, ptAdmin} {
		if k := key(p); k == nil || *k {
			t.Fatalf("%s without the key: encryption_key_configured = %v, want false", p.UserID, k)
		}
	}
}
