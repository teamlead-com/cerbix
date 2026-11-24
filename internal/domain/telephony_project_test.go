package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// FR-041c §4.1, §6.1, §6.5: the quota fields, a project's own block and the effective configuration.

func intp(v int) *int { return &v }

// §4.1: each of the four limits is null (no limit) or a whole number from 1; 0 is refused — it would
// stop every phone alert without the 409 switching telephony off asks for — and Normalize never turns
// it into a default the way it does for the ints that have one.
func TestTelephonyQuotaLimitsValidate(t *testing.T) {
	ts := validTwilioTelephony()
	if err := ts.Validate(); err != nil {
		t.Fatalf("no limits: %v", err)
	}
	ts.QuotaSMSSegments, ts.QuotaCallMinutes = intp(1), intp(500)
	ts.ProjectQuotaSMSSegments, ts.ProjectQuotaCallMinutes = intp(100), intp(1)
	if err := ts.Validate(); err != nil {
		t.Fatalf("limits from 1: %v", err)
	}
	// P2-2: the largest is 1,000,000,000.
	ts.QuotaSMSSegments, ts.QuotaCallMinutes = intp(1_000_000_000), intp(1_000_000_000)
	ts.ProjectQuotaSMSSegments, ts.ProjectQuotaCallMinutes = intp(1_000_000_000), intp(1_000_000_000)
	if err := ts.Validate(); err != nil {
		t.Fatalf("limits at 1,000,000,000: %v", err)
	}
	if TelephonyQuotaMax != 1_000_000_000 {
		t.Fatalf("TelephonyQuotaMax = %d", TelephonyQuotaMax)
	}
	set := map[string]func(*TelephonySettings, *int){
		"quota_sms_segments":         func(t *TelephonySettings, v *int) { t.QuotaSMSSegments = v },
		"quota_call_minutes":         func(t *TelephonySettings, v *int) { t.QuotaCallMinutes = v },
		"project_quota_sms_segments": func(t *TelephonySettings, v *int) { t.ProjectQuotaSMSSegments = v },
		"project_quota_call_minutes": func(t *TelephonySettings, v *int) { t.ProjectQuotaCallMinutes = v },
	}
	for name, f := range set {
		for _, bad := range []int{0, -1, 1_000_000_001} {
			ts := validTwilioTelephony()
			f(&ts, intp(bad))
			ts.Normalize()
			err := ts.Validate()
			if !errors.Is(err, ErrInvalidTelephonySettings) || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s = %d: err = %v, want a refusal naming the field", name, bad, err)
			}
		}
	}
	// Normalize leaves them as they are.
	ts = TelephonySettings{QuotaSMSSegments: intp(0)}
	ts.Normalize()
	if ts.QuotaSMSSegments == nil || *ts.QuotaSMSSegments != 0 || ts.QuotaCallMinutes != nil {
		t.Fatalf("Normalize changed a quota: %+v", ts)
	}
	// The stored document carries them as null or a number.
	raw, _ := json.Marshal(TelephonySettings{QuotaCallMinutes: intp(7)})
	if !strings.Contains(string(raw), `"quota_sms_segments":null`) || !strings.Contains(string(raw), `"quota_call_minutes":7`) {
		t.Fatalf("document = %s", raw)
	}
}

func TestTelephonyCanPlaceCalls(t *testing.T) {
	for _, c := range []struct {
		provider, from string
		want           bool
	}{
		{TelephonyProviderTwilio, "+15005550006", true},
		{TelephonyProviderTwilio, testServiceSID, false},
		{TelephonyProviderGenericHTTP, "", false},
		{TelephonyProviderGenericHTTP, testServiceSID, false},
		{"", "", true}, // as the generated columns answer for a group with no provider
	} {
		if got := TelephonyCanPlaceCalls(c.provider, c.from); got != c.want {
			t.Errorf("TelephonyCanPlaceCalls(%q, %q) = %v, want %v", c.provider, c.from, got, c.want)
		}
	}
}

func validTwilioBlock() ProjectTelephony {
	pt := ProjectTelephony{
		Enabled: true, Provider: TelephonyProviderTwilio,
		Twilio: TelephonyTwilio{AccountSID: testAccountSID, AuthToken: "tok", From: "+15005550007"},
	}
	pt.Normalize()
	return pt
}

func validGenericBlock() ProjectTelephony {
	pt := ProjectTelephony{
		Enabled: true, Provider: TelephonyProviderGenericHTTP,
		GenericHTTP: TelephonyGenericHTTP{
			Method: "POST", URL: "https://sms.example/project", ContentType: "application/json",
			BodyTemplate: `{"to":"{{to}}","text":"{{text}}"}`,
		},
	}
	pt.Normalize()
	return pt
}

// §6.5: the block has §4.1's fields minus public_base_url, its own quota pair and storm limits, and
// is validated by the instance's rules.
func TestProjectTelephonyNormalizeAndValidate(t *testing.T) {
	pt := ProjectTelephony{Provider: " twilio ", Twilio: TelephonyTwilio{AccountSID: " " + testAccountSID + " "}}
	pt.Normalize()
	if pt.Provider != TelephonyProviderTwilio || pt.Twilio.AccountSID != testAccountSID || pt.VoiceLanguage != "en-US" ||
		pt.SMSEncoding != TelephonySMSTransliterate || pt.SMSMaxSegments != 2 ||
		pt.Storm.PerIncidentPerHour != 0 || pt.Storm.PerNumberPerHour != 0 || pt.QuotaSMSSegments != nil {
		t.Fatalf("normalized = %+v", pt)
	}
	if err := pt.Validate(); err != nil {
		t.Fatalf("a disabled draft: %v", err)
	}
	for _, ok := range []ProjectTelephony{validTwilioBlock(), validGenericBlock()} {
		if err := ok.Validate(); err != nil {
			t.Fatalf("%s: %v", ok.Provider, err)
		}
	}
	// The document has no public_base_url: the inbound URL is per instance.
	raw, _ := json.Marshal(validTwilioBlock())
	if strings.Contains(string(raw), "public_base_url") || strings.Contains(string(raw), `"tok"`) {
		t.Fatalf("document = %s", raw)
	}
	for _, c := range []struct {
		name string
		mod  func(*ProjectTelephony)
		want string
	}{
		{"enabled without a provider", func(p *ProjectTelephony) { p.Provider = "" }, "provider is required"},
		{"unknown provider", func(p *ProjectTelephony) { p.Provider = "sms-co" }, "provider must be"},
		{"twilio without from", func(p *ProjectTelephony) { p.Twilio.From = "" }, "twilio.account_sid and twilio.from"},
		{"bad sid", func(p *ProjectTelephony) { p.Twilio.AccountSID = "AC1" }, "account_sid"},
		{"segments", func(p *ProjectTelephony) { p.SMSMaxSegments = 5 }, "sms_max_segments"},
		{"storm", func(p *ProjectTelephony) { p.Storm.PerNumberPerHour = -1 }, "storm"},
		{"voice language", func(p *ProjectTelephony) { p.VoiceLanguage = "english please" }, "voice_language"},
		{"sms quota 0", func(p *ProjectTelephony) { p.QuotaSMSSegments = intp(0) }, "quota_sms_segments"},
		{"call quota 0", func(p *ProjectTelephony) { p.QuotaCallMinutes = intp(0) }, "quota_call_minutes"},
		{"sms quota above the largest", func(p *ProjectTelephony) { p.QuotaSMSSegments = intp(1_000_000_001) }, "quota_sms_segments"},
		{"call quota above the largest", func(p *ProjectTelephony) { p.QuotaCallMinutes = intp(1_000_000_001) }, "quota_call_minutes"},
		{"generic url", func(p *ProjectTelephony) {
			p.Provider = TelephonyProviderGenericHTTP
			p.GenericHTTP = validGenericBlock().GenericHTTP
			p.GenericHTTP.URL = "ftp://x"
		}, "generic_http.url"},
	} {
		pt := validTwilioBlock()
		c.mod(&pt)
		err := pt.Validate()
		if !errors.Is(err, ErrInvalidTelephonySettings) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	pt = validTwilioBlock()
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = intp(1), nil
	if err := pt.Validate(); err != nil {
		t.Fatalf("quota 1 and null: %v", err)
	}
	pt.QuotaSMSSegments, pt.QuotaCallMinutes = intp(1_000_000_000), intp(1_000_000_000)
	if err := pt.Validate(); err != nil {
		t.Fatalf("quota at the largest, 1,000,000,000: %v", err)
	}
	if err := validTwilioBlock().ValidateCredentials(false); !errors.Is(err, ErrInvalidTelephonySettings) {
		t.Fatalf("an enabled twilio block without a token: %v", err)
	}
	if err := validGenericBlock().ValidateCredentials(false); err != nil {
		t.Fatalf("generic_http needs no token: %v", err)
	}
}

// §6.5 (revision 15): a storm limit the block leaves empty is the instance's, read at delivery — not a
// default of the block's own. The block keeps 0 for each empty bound, on its own: Normalize never fills
// it, Validate takes 0 and refuses a negative, and the stored document carries the 0.
func TestProjectTelephonyStormEmptyIsKept(t *testing.T) {
	for _, storm := range []TelephonyStorm{{}, {PerIncidentPerHour: 0, PerNumberPerHour: 4}, {PerIncidentPerHour: 3, PerNumberPerHour: 0}} {
		pt := validTwilioBlock()
		pt.Storm = storm
		pt.Normalize()
		if pt.Storm != storm {
			t.Fatalf("Normalize turned %+v into %+v", storm, pt.Storm)
		}
		if err := pt.Validate(); err != nil {
			t.Fatalf("storm %+v: %v", storm, err)
		}
		raw, _ := json.Marshal(pt)
		var back ProjectTelephony
		if err := json.Unmarshal(raw, &back); err != nil || back.Storm != storm {
			t.Fatalf("document %s reads back %+v (%v)", raw, back.Storm, err)
		}
	}
	for _, bad := range []TelephonyStorm{{PerIncidentPerHour: -1}, {PerNumberPerHour: -1}} {
		pt := validTwilioBlock()
		pt.Storm = bad
		pt.Normalize()
		if err := pt.Validate(); !errors.Is(err, ErrInvalidTelephonySettings) || !strings.Contains(err.Error(), "storm") {
			t.Fatalf("storm %+v: err = %v, want a refusal naming storm", bad, err)
		}
	}
	// The instance keeps its own rules: an unset bound is §6.2's default, and 0 is refused.
	inst := validTwilioTelephony()
	inst.Storm = TelephonyStorm{}
	inst.Normalize()
	if inst.Storm != (TelephonyStorm{PerIncidentPerHour: 5, PerNumberPerHour: 20}) {
		t.Fatalf("the instance's normalized storm = %+v", inst.Storm)
	}
}

// §6.5 (revision 15): each storm bound is the block's when it is set, else the instance's — each on
// its own, and the instance's default when the instance has none stored.
func TestEffectiveTelephonyStormEmptyBoundIsInstances(t *testing.T) {
	inst := instanceForEffective(true, "+15005550006") // storm 3 / 9
	b := validTwilioBlock()
	b.Storm = TelephonyStorm{PerIncidentPerHour: 0, PerNumberPerHour: 4}
	if got := EffectiveTelephonyFor(inst, &b).Settings.Storm; got != (TelephonyStorm{PerIncidentPerHour: 3, PerNumberPerHour: 4}) {
		t.Fatalf("per-incident empty: %+v, want the instance's 3 and the block's 4", got)
	}
	b.Storm = TelephonyStorm{PerIncidentPerHour: 2, PerNumberPerHour: 0}
	if got := EffectiveTelephonyFor(inst, &b).Settings.Storm; got != (TelephonyStorm{PerIncidentPerHour: 2, PerNumberPerHour: 9}) {
		t.Fatalf("per-number empty: %+v, want the block's 2 and the instance's 9", got)
	}
	b.Storm = TelephonyStorm{}
	if got := EffectiveTelephonyFor(inst, &b).Settings.Storm; got != inst.Storm {
		t.Fatalf("both empty: %+v, want the instance's %+v", got, inst.Storm)
	}
	// An instance with no storm stored (a group never saved with one): §6.2's defaults.
	inst.Storm = TelephonyStorm{}
	b.Storm = TelephonyStorm{PerIncidentPerHour: 0, PerNumberPerHour: 4}
	if got := EffectiveTelephonyFor(inst, &b).Settings.Storm; got != (TelephonyStorm{PerIncidentPerHour: 5, PerNumberPerHour: 4}) {
		t.Fatalf("instance without storm: %+v, want 5 and the block's 4", got)
	}
	if got := EffectiveTelephonyFor(inst, nil).Settings.Storm; got != (TelephonyStorm{PerIncidentPerHour: 5, PerNumberPerHour: 20}) {
		t.Fatalf("no block, instance without storm: %+v, want 5 / 20", got)
	}
}

func instanceForEffective(enabled bool, from string) TelephonySettings {
	ts := validTwilioTelephony()
	ts.Configured = true
	ts.Enabled = enabled
	ts.Twilio.From = from
	ts.PublicBaseURL = "https://cerbix.example"
	ts.VoiceLanguage = "en-GB"
	ts.Storm = TelephonyStorm{PerIncidentPerHour: 3, PerNumberPerHour: 9}
	ts.QuotaSMSSegments, ts.QuotaCallMinutes = intp(1000), intp(200)
	ts.ProjectQuotaSMSSegments, ts.ProjectQuotaCallMinutes = intp(100), nil
	return ts
}

// §6.5, D31 rule 1: the instance's switch is the master switch. The table is the one the task names:
// {instance off, on} × {no block, block off, block on} × {twilio, twilio with a Messaging Service
// SID as from, generic_http}.
func TestEffectiveTelephonyTable(t *testing.T) {
	providers := []struct {
		name    string
		block   func() ProjectTelephony
		from    string // the instance's own from under the same name, for the no-block rows
		canCall bool
	}{
		{"twilio", validTwilioBlock, "+15005550006", true},
		{"twilio MG", func() ProjectTelephony {
			b := validTwilioBlock()
			b.Twilio.From = testServiceSID
			return b
		}, testServiceSID, false},
		{"generic_http", validGenericBlock, "", false},
	}
	for _, instOn := range []bool{false, true} {
		for _, blockState := range []string{"none", "off", "on"} {
			for _, p := range providers {
				inst := instanceForEffective(instOn, "+15005550006")
				var block *ProjectTelephony
				if blockState == "none" {
					// The instance's own provider varies instead.
					switch p.name {
					case "twilio MG":
						inst.Twilio.From = testServiceSID
					case "generic_http":
						g := validGenericTelephony()
						inst.Provider, inst.GenericHTTP = g.Provider, g.GenericHTTP
					}
				} else {
					b := p.block()
					b.Enabled = blockState == "on"
					b.VoiceLanguage = "tr-TR"
					b.Storm = TelephonyStorm{PerIncidentPerHour: 2, PerNumberPerHour: 4}
					b.QuotaSMSSegments, b.QuotaCallMinutes = intp(7), intp(8)
					block = &b
				}
				eff := EffectiveTelephonyFor(inst, block)
				label := strings.Join([]string{map[bool]string{false: "instance off", true: "instance on"}[instOn],
					"block " + blockState, p.name}, " / ")

				wantEnabled := instOn && (blockState == "none" || blockState == "on")
				wantCall := wantEnabled && p.canCall
				wantScope := PhoneProviderScopeInstance
				if blockState != "none" {
					wantScope = PhoneProviderScopeProject
				}
				if eff.Enabled != wantEnabled || eff.CanCall != wantCall || eff.ProviderScope != wantScope ||
					eff.OwnBlock != (blockState != "none") || eff.Settings.Enabled != wantEnabled {
					t.Errorf("%s: enabled %v can_call %v scope %q own %v; want %v %v %q %v", label,
						eff.Enabled, eff.CanCall, eff.ProviderScope, eff.OwnBlock, wantEnabled, wantCall, wantScope, blockState != "none")
				}
				// The inbound state: the provider, then the instance's URL, then the effective switch.
				wantInbound := TelephonyInboundActive
				switch {
				case p.name == "generic_http":
					wantInbound = TelephonyInboundUnsupportedByProvider
				case !wantEnabled:
					wantInbound = TelephonyInboundTelephonyDisabled
				}
				if eff.InboundState != wantInbound {
					t.Errorf("%s: inbound %q, want %q", label, eff.InboundState, wantInbound)
				}
				// What sends: the block's provider, language, storm and quota pair when there is a block;
				// the instance's (and its per-project pair, counted in both scopes) otherwise.
				if eff.Settings.PublicBaseURL != "https://cerbix.example" {
					t.Errorf("%s: public_base_url %q is not the instance's", label, eff.Settings.PublicBaseURL)
				}
				if block != nil {
					if eff.Settings.Provider != block.Provider || eff.Settings.Twilio != block.Twilio ||
						eff.Settings.VoiceLanguage != "tr-TR" || eff.Settings.Storm.PerNumberPerHour != 4 ||
						*eff.ProjectQuota.SMSSegments != 7 || *eff.ProjectQuota.CallMinutes != 8 || eff.InstanceQuota != nil {
						t.Errorf("%s: sends with %+v, project quota %+v, instance quota %+v", label, eff.Settings, eff.ProjectQuota, eff.InstanceQuota)
					}
				} else {
					if eff.Settings.Provider != inst.Provider || eff.Settings.VoiceLanguage != "en-GB" ||
						eff.Settings.Storm.PerNumberPerHour != 9 ||
						*eff.ProjectQuota.SMSSegments != 100 || eff.ProjectQuota.CallMinutes != nil ||
						eff.InstanceQuota == nil || *eff.InstanceQuota.SMSSegments != 1000 || *eff.InstanceQuota.CallMinutes != 200 {
						t.Errorf("%s: sends with %+v, project quota %+v, instance quota %+v", label, eff.Settings, eff.ProjectQuota, eff.InstanceQuota)
					}
				}
			}
		}
	}

	// The instance's own URL, not mail's: without it inbound is no_public_url whatever the block.
	inst := instanceForEffective(true, "+15005550006")
	inst.PublicBaseURL = ""
	b := validTwilioBlock()
	if got := EffectiveTelephonyFor(inst, &b).InboundState; got != TelephonyInboundNoPublicURL {
		t.Fatalf("no public URL: %q", got)
	}
	// A block's unreadable secret travels with the settings it sends with.
	b.AuthTokenUnreadable = true
	if !EffectiveTelephonyFor(instanceForEffective(true, "+15005550006"), &b).Settings.AuthTokenUnreadable {
		t.Fatal("the block's unreadable token is lost")
	}
}
