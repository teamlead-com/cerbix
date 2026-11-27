package domain

import "strings"

// FR-046 / NFR-039 (docs/specs/func-field-bounds.md §3 D1–D3): the limits of the remaining typed
// fields, counted in code points of the value as the door stores it unless the name says bytes.
// The SPA counts against the same numbers (frontend/src/lib/textBounds.ts); a Go test reads its
// lines and compares them with these (I10). The limits of the machine doors — the check message,
// the OIDC subject, the Alertmanager key threshold — live in fieldbounds_machine.go.
const (
	// SlugMax bounds an organisation's, a project's and a status page's slug — the limit monitor
	// and service slugs already have.
	SlugMax = 63
	// PostmortemBodyMax bounds a postmortem's body (the text the form sends).
	PostmortemBodyMax = 100000
	// MaintenanceReasonMax bounds a maintenance window's reason.
	MaintenanceReasonMax = 500
	// ComponentDescriptionMax and ComponentGroupMax bound a status page component's description and
	// group.
	ComponentDescriptionMax = 500
	ComponentGroupMax       = 120
	// ServiceDescriptionMax bounds a service's description, through the API and a bundle. It was 500
	// bytes in a bundle; counting characters only admits more.
	ServiceDescriptionMax = 500
	// TokenNameMax bounds an API token's and an agent token's name.
	TokenNameMax = 120
	// ProductNameMax bounds the branding's product name (it was 60 bytes in Branding.Validate).
	ProductNameMax = 60
	// BrandingTextMax bounds the branding's footer text and announcement text.
	BrandingTextMax = 500
	// ButtonLabelMax bounds the SSO button's label.
	ButtonLabelMax = 60
	// URLMax bounds a URL a person types: the branding's support and logo URLs, the mail settings'
	// and the instance telephony settings' public base URL, a webhook's URL.
	URLMax = 2000
	// DataLogoURLMax bounds a branding logo given as a data: URI (IsDataLogoURL).
	DataLogoURLMax = 100000
	// AgentIDMax bounds the agent id of an agent's heartbeat: `<host name>/<region>`, a DNS name
	// being up to 253 characters.
	AgentIDMax = 300
	// OIDCIssuerMaxBytes bounds the OIDC issuer IN BYTES: it shares one index entry with a user's
	// subject, and only a byte limit can promise the entry fits.
	OIDCIssuerMaxBytes = 1024
)

// FR-047 / NFR-040 (docs/specs/func-channel-config-bounds.md §3 D1): the rules of a text
// notification channel's config keys, counted in code points of the value as the door stores it —
// as sent, not trimmed. The SPA counts against the same numbers (frontend/src/lib/textBounds.ts);
// TestFR046SPALimitsEqualTheServers reads its lines and compares them with these.
const (
	// ChannelURLMax bounds a webhook's and a Slack channel's url: the limit of every typed URL.
	ChannelURLMax = URLMax
	// ChannelBotTokenMax and ChannelChatIDMax bound a Telegram channel's bot_token and chat_id.
	ChannelBotTokenMax = 200
	ChannelChatIDMax   = 100
	// ChannelToMax bounds an email channel's to, and ChannelToAddressesMax the number of its
	// non-empty trimmed elements — the addresses the sender mails.
	ChannelToMax          = 15000
	ChannelToAddressesMax = 50
	// ChannelFromMax bounds an email channel's from: a 254-byte address and the spaces the sender trims.
	ChannelFromMax = 320
	// ChannelSMTPHostMax bounds an email channel's smtp_host: a DNS name.
	ChannelSMTPHostMax = 253
	// ChannelSMTPPortMin and ChannelSMTPPortMax are the ends of an email channel's smtp_port: empty, or
	// one to five ASCII digits, the first not 0, from Min to Max.
	ChannelSMTPPortMin = 1
	ChannelSMTPPortMax = 65535
	// ChannelSMTPUsernameMax and ChannelSMTPPasswordMax bound an email channel's SMTP credentials.
	ChannelSMTPUsernameMax = 255
	ChannelSMTPPasswordMax = 1024
)

// The unit a refusal names (D2): `<field> must be at most <N> characters` or `… bytes`.
const (
	UnitCharacters = "characters"
	UnitBytes      = "bytes"
)

// The field words of D2 beyond FR-044's three (TextFieldName, TextFieldTitle, TextFieldBody): the
// JSON key of the request, with its parent where the key is nested.
const (
	FieldSlug             = "slug"
	FieldReason           = "reason"
	FieldDescription      = "description"
	FieldGroup            = "group"
	FieldProductName      = "product_name"
	FieldFooterText       = "footer_text"
	FieldAnnouncementText = "announcement.text"
	FieldButtonLabel      = "button_label"
	FieldLogoURL          = "logo_url"
	FieldSupportURL       = "support_url"
	FieldPublicBaseURL    = "public_base_url"
	FieldURL              = "url"
	FieldIssuer           = "issuer"
	FieldAgentID          = "agent_id"
)

// RegionRuleSentence is the one answer to a new agent token whose region does not match ValidRegion
// (D2): its length is part of its pattern, so there is no separate length sentence.
const RegionRuleSentence = "region must be 1 to 40 lower-case letters, digits or hyphens"

// IsDataLogoURL reports whether a branding logo URL is a data: URI, which D1 lets be as long as
// DataLogoURLMax: the prefix `data:` compared without regard to case, on the value as sent — not
// trimmed, so " data:…" is an ordinary URL. The SPA applies the same test to the same cases
// (frontend/src/lib/fieldBounds.cases.json).
func IsDataLogoURL(s string) bool {
	return len(s) >= len("data:") && strings.EqualFold(s[:len("data:")], "data:")
}

// LogoURLMax is the limit of a branding logo URL: DataLogoURLMax for a data: URI, else URLMax.
func LogoURLMax(s string) int {
	if IsDataLogoURL(s) {
		return DataLogoURLMax
	}
	return URLMax
}
