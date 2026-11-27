package domain

import (
	"fmt"
	"strings"
	"time"
)

// ChannelType is a notification delivery mechanism.
type ChannelType string

const (
	// ChannelWebhook POSTs a JSON event to a URL.
	ChannelWebhook ChannelType = "webhook"
	// ChannelSlack POSTs a Slack incoming-webhook message.
	ChannelSlack ChannelType = "slack"
	// ChannelTelegram sends a message via the Telegram Bot API.
	ChannelTelegram ChannelType = "telegram"
	// ChannelEmail sends an email via SMTP.
	ChannelEmail ChannelType = "email"
)

// Valid reports whether t is a known channel type.
func (t ChannelType) Valid() bool {
	switch t {
	case ChannelWebhook, ChannelSlack, ChannelTelegram, ChannelEmail, ChannelSMS, ChannelVoice:
		return true
	default:
		return false
	}
}

// NotificationChannel is a per-project delivery target that monitors can be linked to. Config holds
// the type-specific settings (a URL, or bot_token + chat_id for Telegram).
//
// The fields after CreatedAt belong to the phone types (sms, voice; FR-041a §4.3, FR-041c §6.3) and
// are typed columns, not config keys. Every one is omitempty, so the JSON of the four other types is
// byte for byte what it was. A phone channel's number is never a field here: the store keeps its
// ciphertext, and a reader sees the mask (D35).
type NotificationChannel struct {
	ID        string            `json:"id"`
	ProjectID string            `json:"project_id"`
	Type      ChannelType       `json:"type"`
	Name      string            `json:"name"`
	Config    map[string]string `json:"config"`
	Enabled   bool              `json:"enabled"`
	CreatedAt time.Time         `json:"created_at"`

	// Recipient is the mode, PhoneRecipientUser or PhoneRecipientNumber, fixed at creation.
	Recipient string `json:"recipient,omitempty"`
	// RecipientUserID is the person a `user` channel phones; empty once that user is deleted.
	RecipientUserID string `json:"recipient_user_id,omitempty"`
	// NumberMasked and NumberVerified describe a `number` channel's own number.
	NumberMasked   string `json:"number_masked,omitempty"`
	NumberVerified *bool  `json:"number_verified,omitempty"`
	// DisabledReason says why the server disabled the channel: DeliverableRecipientDeleted or
	// DeliverableNumberUnverified.
	DisabledReason string `json:"disabled_reason,omitempty"`
	// Deliverable is whether the channel is a route now (D31 rule 1, R11). Server only.
	Deliverable *ChannelDeliverable `json:"deliverable,omitempty"`
	// RecipientDisplayName is a `user` channel's recipient by display name, never an email: null
	// once the user is deleted, absent for a `number` channel and the four other types (§4.3).
	RecipientDisplayName RecipientName `json:"recipient_display_name,omitzero"`
	// OnlyRouteFor and OnlyRouteForTotal are the paging services for which this phone channel is the
	// only route (§4.3), at most 50, and how many there are; set by the API, nil on the other types.
	OnlyRouteFor      *[]ServiceWithoutRoute `json:"only_route_for,omitempty"`
	OnlyRouteForTotal *int                   `json:"only_route_for_total,omitempty"`
	FallbackChannelID NullableID             `json:"fallback_channel_id,omitzero"` // §6.3; null when none
	FallbackLive      *bool                  `json:"fallback_live,omitempty"`      // §6.3, server only
}

// SecretChannelConfigKeys are the channel config values that carry a credential
// (or a URL that embeds one, like a Slack/webhook token). They are blanked by
// Redacted() before a channel is returned to a client — list responses are
// visible to viewers, who must not read another team's bot token or SMTP password.
var SecretChannelConfigKeys = map[string]bool{
	"url":           true, // Slack/webhook URLs embed the auth token in the path
	"bot_token":     true, // Telegram
	"smtp_password": true, // email
}

// Redacted returns a copy of the channel with secret config values blanked, safe
// to serialize into an API response. The original is not mutated. A key that was
// set is replaced with the empty string (its presence is still observable via the
// key, but the value is gone); the corresponding create/edit UI re-collects the
// secret rather than round-tripping it.
func (c NotificationChannel) Redacted() NotificationChannel {
	if c.Config == nil {
		return c
	}
	cfg := make(map[string]string, len(c.Config))
	for k, v := range c.Config {
		if SecretChannelConfigKeys[k] {
			cfg[k] = ""
			continue
		}
		cfg[k] = v
	}
	c.Config = cfg
	return c
}

// MergeChannelConfig applies a client's config patch to the config a channel
// already has, and returns the result; stored is not mutated.
//
// The rule exists because Redacted() means a secret never reaches the client: an
// edit form has nothing to round-trip. So a SECRET key the client left blank —
// absent, or present and empty — keeps the value already stored, and only a
// non-empty one replaces it. Every other key is exactly what the client sent, so an
// optional field can still be cleared by sending it empty. A key the patch does not
// mention keeps its stored value; the type-specific required set is enforced by
// Validate on the merged result, so no edit can leave a channel undeliverable.
func MergeChannelConfig(stored, patch map[string]string) map[string]string {
	out := make(map[string]string, len(stored)+len(patch))
	for k, v := range stored {
		out[k] = v
	}
	for k, v := range patch {
		if SecretChannelConfigKeys[k] && strings.TrimSpace(v) == "" {
			continue
		}
		out[k] = v
	}
	return out
}

// Validate enforces channel invariants, including type-specific required config.
func (c NotificationChannel) Validate() error {
	if c.ProjectID == "" {
		return fmt.Errorf("notification channel: project_id is required")
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("notification channel: name is required")
	}
	if !c.Type.Valid() {
		return fmt.Errorf("notification channel: unknown type %q", c.Type)
	}
	if !IsPhoneChannelType(c.Type) && (c.Recipient != "" || c.RecipientUserID != "" || c.NumberMasked != "" ||
		c.NumberVerified != nil || c.DisabledReason != "") {
		return fmt.Errorf("notification channel: recipient and number belong to sms and voice channels only")
	}
	switch c.Type {
	case ChannelSMS, ChannelVoice:
		// What a phone channel holds is typed fields, never config keys (§4.3).
		if len(c.Config) > 0 {
			return fmt.Errorf("notification channel: %s carries no config", c.Type)
		}
		if c.Recipient != PhoneRecipientUser && c.Recipient != PhoneRecipientNumber {
			return fmt.Errorf("notification channel: %s requires recipient user or number", c.Type)
		}
	case ChannelWebhook, ChannelSlack:
		u := strings.TrimSpace(c.Config["url"])
		if u == "" {
			return fmt.Errorf("notification channel: %s requires config.url", c.Type)
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("notification channel: url must be http(s)")
		}
	case ChannelTelegram:
		if strings.TrimSpace(c.Config["bot_token"]) == "" || strings.TrimSpace(c.Config["chat_id"]) == "" {
			return fmt.Errorf("notification channel: telegram requires config.bot_token and config.chat_id")
		}
	case ChannelEmail:
		if strings.TrimSpace(c.Config["to"]) == "" || strings.TrimSpace(c.Config["smtp_host"]) == "" || strings.TrimSpace(c.Config["from"]) == "" {
			return fmt.Errorf("notification channel: email requires config.to, config.smtp_host and config.from")
		}
		// The address rule of every mail cerbix sends (sec-hardening-3 S18), on the values exactly as
		// the channel sender sends them: trimmed. The error names the field and position, never the value.
		if !ValidMailAddress(strings.TrimSpace(c.Config["from"])) {
			return fmt.Errorf("notification channel: email config.from must be a single bare address (e.g. alerts@example.com)")
		}
		position := 0
		for _, element := range strings.Split(c.Config["to"], ",") {
			element = strings.TrimSpace(element)
			if element == "" {
				continue
			}
			position++
			if !ValidMailAddress(element) {
				return fmt.Errorf("notification channel: email config.to address %d must be a single bare address (e.g. ops@example.com)", position)
			}
		}
		// A `to` of nothing but commas and spaces names no recipient: refused like an empty one, rather
		// than accepted to fail every send with "no recipients" (code review of sec-hardening-3, P3-1).
		if position == 0 {
			return fmt.Errorf("notification channel: email requires config.to, config.smtp_host and config.from")
		}
	}
	return nil
}

// channelConfigKeys are the keys of each text channel type, in the order of the table of FR-047 D1
// (docs/specs/func-channel-config-bounds.md §3): the order in which CheckChannelConfig judges them.
var channelConfigKeys = map[ChannelType][]string{
	ChannelWebhook:  {"url"},
	ChannelSlack:    {"url"},
	ChannelTelegram: {"bot_token", "chat_id"},
	ChannelEmail:    {"to", "from", "smtp_host", "smtp_port", "smtp_username", "smtp_password"},
}

// channelConfigKeyMax is the length limit of every key of D1 that has one, in code points.
var channelConfigKeyMax = map[string]int{
	"url":           ChannelURLMax,
	"bot_token":     ChannelBotTokenMax,
	"chat_id":       ChannelChatIDMax,
	"to":            ChannelToMax,
	"from":          ChannelFromMax,
	"smtp_host":     ChannelSMTPHostMax,
	"smtp_username": ChannelSMTPUsernameMax,
	"smtp_password": ChannelSMTPPasswordMax,
}

// channelTypeArticle is the type as D4's sentence names it.
var channelTypeArticle = map[ChannelType]string{
	ChannelWebhook:  "a webhook",
	ChannelSlack:    "a slack",
	ChannelTelegram: "a telegram",
	ChannelEmail:    "an email",
}

// CheckChannelConfig judges a text channel's config as a request sends it (FR-047 D1–D4, §4.1),
// BEFORE domain.MergeChannelConfig — the merge drops a blank secret, so a judgement of the merged
// result could see neither a foreign secret key sent blank nor tell an old unknown key repeated from
// one not named. sent is the request's config; stored is the channel's stored config on a patch and
// nil on a create.
//
// In order, the first rule broken decides (D2):
//
//  1. D4: a key the type does not have — whatever its value, an empty one too — is refused with
//     `config holds a key that <a webhook|a slack|a telegram|an email> channel does not have`; the
//     key is not echoed.
//  2. D1, the keys in the order of its table, each counted in code points on the value as sent (not
//     trimmed): `config.<key> must be at most <N> characters` (a TextTooLongError); for `to` the
//     length, then `config.to must name at most 50 addresses` (the elements non-empty after
//     strings.TrimSpace); `smtp_port` empty, or `config.smtp_port must be a number from 1 to 65535`.
//
// On a patch (D3) a key whose sent value is byte for byte its stored value is not judged by D1; D4
// still applies to every key the patch names. A blank secret is judged by its length like any value.
// Today's checks — the required keys, `http(s)`, the address rule — stay Validate's, on the merged
// result. Types other than the four text types are not judged here (nil): the phone types have their
// own door and an unknown type gets Validate's answer. No answer contains a value of config.
func CheckChannelConfig(channelType ChannelType, sent, stored map[string]string) error {
	keys, ok := channelConfigKeys[channelType]
	if !ok {
		return nil
	}
	for k := range sent {
		if !channelTypeHasKey(keys, k) {
			return fmt.Errorf("config holds a key that %s channel does not have", channelTypeArticle[channelType])
		}
	}
	for _, k := range keys {
		v, named := sent[k]
		if !named {
			continue
		}
		if stored != nil {
			if old, had := stored[k]; had && old == v {
				continue // D3: repeated, not judged
			}
		}
		field := "config." + k
		if max, bounded := channelConfigKeyMax[k]; bounded {
			if err := CheckNewText(field, v, max); err != nil {
				return err
			}
		}
		switch k {
		case "to":
			if channelAddressCount(v) > ChannelToAddressesMax {
				return fmt.Errorf("%s must name at most %d addresses", field, ChannelToAddressesMax)
			}
		case "smtp_port":
			if !validChannelSMTPPort(v) {
				return fmt.Errorf("%s must be a number from %d to %d", field, ChannelSMTPPortMin, ChannelSMTPPortMax)
			}
		}
	}
	return nil
}

// channelTypeHasKey reports whether key is one of a type's keys.
func channelTypeHasKey(keys []string, key string) bool {
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}

// channelAddressCount counts the elements of a `to` the sender mails: split at commas, each trimmed
// with strings.TrimSpace, the empty ones left out.
func channelAddressCount(to string) int {
	n := 0
	for _, element := range strings.Split(to, ",") {
		if strings.TrimSpace(element) != "" {
			n++
		}
	}
	return n
}

// validChannelSMTPPort is D1's port: empty, or one to five of the ASCII digits 0–9, the first not 0,
// whose value is from ChannelSMTPPortMin to ChannelSMTPPortMax. Judged on bytes, so a digit that is
// not ASCII, a sign, a space or a leading zero is refused before any number is read.
func validChannelSMTPPort(port string) bool {
	if port == "" {
		return true
	}
	if len(port) > 5 || port[0] == '0' {
		return false
	}
	n := 0
	for i := 0; i < len(port); i++ {
		c := port[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= ChannelSMTPPortMin && n <= ChannelSMTPPortMax
}
