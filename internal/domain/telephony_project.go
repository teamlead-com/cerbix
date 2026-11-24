package domain

import "time"

// A project's own telephony block (FR-041c §6.5) and the project's EFFECTIVE configuration.
//
// The block has §4.1's fields minus public_base_url — the inbound URL, and so the base the provider
// calls back on, is per instance — plus the project's own quota pair (§6.1) and its own storm limits
// (§6.2). A storm limit the block leaves empty (0) is the instance's, read at delivery
// (EffectiveTelephonyFor) — never a default of the block's own: a project that brings an account must
// not ring a number more often than the instance's admin allowed by leaving a field blank. It is
// stored like the instance's group (R1): a jsonb document with the two secrets encrypted inside it,
// here AEAD-bound to the project id (D29), and the typed columns the SQL predicates read.
//
// The instance's switch is the master switch (owner, 2026-11-23; D31 rule 1): a block chooses the
// account and can switch its project off, but no project's telephony is in effect while the
// instance's is off.

// ProjectTelephony is a project's own block. The secrets are never serialized from this type
// (`json:"-"` on the shared field types); the store keeps them encrypted and reports, per secret, when
// a stored one cannot be opened.
type ProjectTelephony struct {
	Enabled        bool                 `json:"enabled"`
	Provider       string               `json:"provider"`
	Twilio         TelephonyTwilio      `json:"twilio"`
	GenericHTTP    TelephonyGenericHTTP `json:"generic_http"`
	VoiceLanguage  string               `json:"voice_language"`
	SMSEncoding    string               `json:"sms_encoding"`
	SMSMaxSegments int                  `json:"sms_max_segments"`
	// Storm is the block's own storm limits (§6.2), each 0 when the block leaves it empty — the
	// instance's limit then applies (§6.5) — or a whole number from 1.
	Storm TelephonyStorm `json:"storm"`
	// The project's own monthly quota pair (§6.1): nil for no limit, else a whole number from 1.
	QuotaSMSSegments *int `json:"quota_sms_segments"`
	QuotaCallMinutes *int `json:"quota_call_minutes"`

	// Set by the store, each for its own secret, as TelephonySettings' are.
	AuthTokenUnreadable bool `json:"-"`
	HeadersUnreadable   bool `json:"-"`
	// UpdatedAt is the block's last save as the store read it (never part of the document): what names
	// the account a provider was built from, so a delivery's reservation can tell a block saved after
	// the provider was built (domain.PhoneProviderUsed).
	UpdatedAt time.Time `json:"-"`
}

// AuthTokenStored reports whether a Twilio auth token is stored, readable or not.
func (p ProjectTelephony) AuthTokenStored() bool {
	return p.Twilio.AuthToken != "" || p.AuthTokenUnreadable
}

// HeadersStored reports whether generic_http headers are stored, readable or not.
func (p ProjectTelephony) HeadersStored() bool {
	return len(p.GenericHTTP.Headers) > 0 || p.HeadersUnreadable
}

// asSettings is the block in the instance group's shape — the one the provider is built from and the
// instance's rules judge — with the given public_base_url and switch.
func (p ProjectTelephony) asSettings(publicBaseURL string, enabled bool) TelephonySettings {
	return TelephonySettings{
		Configured: true, Enabled: enabled, Provider: p.Provider, Twilio: p.Twilio, GenericHTTP: p.GenericHTTP,
		PublicBaseURL: publicBaseURL, VoiceLanguage: p.VoiceLanguage, SMSEncoding: p.SMSEncoding,
		SMSMaxSegments: p.SMSMaxSegments, Storm: p.Storm,
		AuthTokenUnreadable: p.AuthTokenUnreadable, HeadersUnreadable: p.HeadersUnreadable,
	}
}

// fromSettings copies back what Normalize changed.
func (p *ProjectTelephony) fromSettings(ts TelephonySettings) {
	p.Provider, p.Twilio, p.GenericHTTP = ts.Provider, ts.Twilio, ts.GenericHTTP
	p.VoiceLanguage, p.SMSEncoding, p.SMSMaxSegments, p.Storm = ts.VoiceLanguage, ts.SMSEncoding, ts.SMSMaxSegments, ts.Storm
}

// Normalize is TelephonySettings.Normalize on the block's fields: trimmed, the method upper-cased,
// every unset field that has a default filled — except the storm limits, whose empty bound stays 0
// (the instance's, §6.5). The quotas are left as they are (0 stays a refusal).
func (p *ProjectTelephony) Normalize() {
	storm := p.Storm
	ts := p.asSettings("", p.Enabled)
	ts.Normalize()
	p.fromSettings(ts)
	p.Storm = storm
}

// validateBlockStorm is the block's own rule for its storm limits (§6.5): each bound 0 — empty, the
// instance's — or a whole number from 1.
func validateBlockStorm(s TelephonyStorm) error {
	if s.PerIncidentPerHour < 0 || s.PerNumberPerHour < 0 {
		return telephonyInvalid("storm bounds must be empty (0: the instance's) or at least 1")
	}
	return nil
}

// RulesSettings is the block in the instance group's shape as the instance's rules judge it
// (TelephonySettings.Validate, telephony.ValidateSettings): an empty storm bound is judged as the
// instance's, which the instance's own rules already hold to at least 1 — a negative one is the
// block's rule to refuse (Validate). Never the configuration anything sends with.
func (p ProjectTelephony) RulesSettings() TelephonySettings {
	ts := p.asSettings("", p.Enabled)
	ts.Storm = ts.Storm.WithDefaults()
	return ts
}

// Validate is the instance's Validate on the block (§6.5: the same fields, the same rules) and the
// project's quota pair (§6.1). As for the instance, the body template's grammar and the header names
// are telephony.ValidateProjectSettings', and the credential's presence ValidateCredentials'.
func (p ProjectTelephony) Validate() error {
	if err := validateBlockStorm(p.Storm); err != nil {
		return err
	}
	if err := p.RulesSettings().Validate(); err != nil {
		return err
	}
	if err := validateQuotaLimit("quota_sms_segments", p.QuotaSMSSegments); err != nil {
		return err
	}
	return validateQuotaLimit("quota_call_minutes", p.QuotaCallMinutes)
}

// ValidateCredentials is the instance's: an enabled Twilio block needs its auth token —
// authTokenPresent is what the write will leave stored.
func (p ProjectTelephony) ValidateCredentials(authTokenPresent bool) error {
	return p.asSettings("", p.Enabled).ValidateCredentials(authTokenPresent)
}

// Settings is the block as the group a provider is built from (telephony.Service): public_base_url
// is the instance's, and the switch the one given — the EFFECTIVE switch, never the block's own alone.
// Its storm limits are the block's own, 0 where the block leaves one empty: the limits a delivery is
// bounded by are EffectiveTelephonyFor's.
func (p ProjectTelephony) Settings(publicBaseURL string, enabled bool) TelephonySettings {
	return p.asSettings(publicBaseURL, enabled)
}

// TelephonyQuotaLimits is one scope's pair of monthly limits (§6.1); nil is "no limit".
type TelephonyQuotaLimits struct {
	SMSSegments *int
	CallMinutes *int
}

// EffectiveTelephony is what a project's phone delivery uses (§6.5): whether its telephony is in
// effect, whether it can place calls, its inbound state, whether it has its own block, which account
// sends (PLAN L1), the group a provider is built from (provider, credentials, voice language and SMS
// options — the block's when it has one, else the instance's — under the instance's public_base_url and
// the effective switch), the storm limits that bound a delivery (each the block's when the block sets
// it, else the instance's, §6.5) and the quota limits that apply.
type EffectiveTelephony struct {
	Enabled      bool
	CanCall      bool
	InboundState string
	OwnBlock     bool
	// ProviderScope is PhoneProviderScopeProject whenever the project has a block — enabled or not:
	// the block chose the account — and PhoneProviderScopeInstance otherwise.
	ProviderScope string
	Settings      TelephonySettings
	// ProjectQuota is the project's limits: the block's own pair, or the instance's per-project pair
	// (project_quota_*) when the project sends through the instance's provider.
	ProjectQuota TelephonyQuotaLimits
	// InstanceQuota is the instance's own pair when a delivery also counts in the instance's scope —
	// through the instance's provider — and nil through the project's own account (§6.1).
	InstanceQuota *TelephonyQuotaLimits
	// BlockUpdatedAt is the block's UpdatedAt; zero without a block.
	BlockUpdatedAt time.Time
}

// Used is the configuration a provider built from eff is built from (PhoneProviderUsed): the scope,
// and the block's save for a project's own account.
func (eff EffectiveTelephony) Used() PhoneProviderUsed {
	return PhoneProviderUsed{Scope: eff.ProviderScope, BlockUpdatedAt: eff.BlockUpdatedAt}
}

// EffectiveTelephonyFor is a project's effective configuration from the instance's group and its own
// block (nil when it has none). Enabled is the instance's switch AND the block's when there is one
// (D31 rule 1); CanCall is Enabled AND D3's rule over the provider in force; the inbound state is
// §5.1's over the provider in force, the instance's own public_base_url and the effective switch.
// Settings.Storm is the storm limits in force (§6.2, §6.5): each bound the block's when it sets one
// (> 0), else the instance's — §6.2's default when the instance has none — so the instance's limit,
// read with the instance's group, bounds a project whose block leaves it empty without the block being
// saved again.
func EffectiveTelephonyFor(instance TelephonySettings, block *ProjectTelephony) EffectiveTelephony {
	var eff EffectiveTelephony
	if block == nil {
		eff.Enabled = instance.Enabled
		eff.ProviderScope = PhoneProviderScopeInstance
		eff.Settings = instance
		eff.ProjectQuota = TelephonyQuotaLimits{
			SMSSegments: instance.ProjectQuotaSMSSegments, CallMinutes: instance.ProjectQuotaCallMinutes,
		}
		eff.InstanceQuota = &TelephonyQuotaLimits{
			SMSSegments: instance.QuotaSMSSegments, CallMinutes: instance.QuotaCallMinutes,
		}
	} else {
		eff.Enabled = instance.Enabled && block.Enabled
		eff.OwnBlock = true
		eff.ProviderScope = PhoneProviderScopeProject
		eff.Settings = block.Settings(instance.PublicBaseURL, eff.Enabled)
		eff.ProjectQuota = TelephonyQuotaLimits{SMSSegments: block.QuotaSMSSegments, CallMinutes: block.QuotaCallMinutes}
		eff.BlockUpdatedAt = block.UpdatedAt
	}
	eff.Settings.Enabled = eff.Enabled
	eff.Settings.Storm = effectiveStorm(instance.Storm, block)
	eff.CanCall = eff.Enabled && TelephonyCanPlaceCalls(eff.Settings.Provider, eff.Settings.Twilio.From)
	eff.InboundState = TelephonyInboundState(eff.Settings)
	return eff
}

// effectiveStorm is the storm limits in force for a project (§6.5): each bound the block's when the
// block sets it, else the instance's, with §6.2's default for one the instance has none of.
func effectiveStorm(instance TelephonyStorm, block *ProjectTelephony) TelephonyStorm {
	s := instance.WithDefaults()
	if block == nil {
		return s
	}
	if block.Storm.PerIncidentPerHour > 0 {
		s.PerIncidentPerHour = block.Storm.PerIncidentPerHour
	}
	if block.Storm.PerNumberPerHour > 0 {
		s.PerNumberPerHour = block.Storm.PerNumberPerHour
	}
	return s
}

// TelephonyProviderSupportsInbound reports whether provider has replies, keypresses and status
// callbacks (§5.1): Twilio only. A block whose provider has none holds no route key.
func TelephonyProviderSupportsInbound(provider string) bool {
	return telephonyProviderSupportsInbound(provider)
}
