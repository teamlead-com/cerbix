package domain

import "time"

// PhoneDeliveryView is one row of a phone delivery as the operator reads it (FR-041a §4.5, R13): the
// reason and the facts of the attempt, the channel's name, and the number as its mask only. It
// never carries a number, a hash or a provider's answer text (P3, D34).
//
// IncidentID and IncidentRef are filled only by the channel's list, where the incident is not
// implied; a delivery with no incident leaves them out.
type PhoneDeliveryView struct {
	ID             string    `json:"id"`
	ChannelID      string    `json:"channel_id"`
	ChannelName    string    `json:"channel_name"`
	IncidentID     string    `json:"incident_id,omitempty"`
	IncidentRef    string    `json:"incident_ref,omitempty"`
	Kind           string    `json:"kind"`
	AlertKind      string    `json:"alert_kind"`
	NumberMasked   *string   `json:"number_masked"`
	Reason         string    `json:"reason"`
	Notes          []string  `json:"notes"`
	ProviderStatus *int      `json:"provider_status"`
	ProviderCode   *string   `json:"provider_code"`
	ProviderRef    *string   `json:"provider_ref"`
	Segments       int       `json:"segments"`
	Attempts       int       `json:"attempts"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`

	// What the delivery was about (§4.5), so a list reads without the incident beside it. Each is
	// null when there is none: Subject when the row names neither a monitor nor a service or it was
	// deleted; ServiceState for anything but a service's health onset; EscalationStep (1-based) for
	// anything but an escalation step; RecipientDisplayName for a `number` channel or a deleted
	// user — a display name, never an email.
	Subject              *PhoneDeliverySubject `json:"subject"`
	ServiceState         *string               `json:"service_state"`
	EscalationStep       *int                  `json:"escalation_step"`
	RecipientDisplayName *string               `json:"recipient_display_name"`
	// RecipientKind is who the delivery was addressed to at the send: PhoneRecipientUser (a person's
	// own verified number) or PhoneRecipientNumber (a fixed number, which names nobody and so never
	// carries a reply code, D13). Never empty. It is the channel's recipient mode, which is fixed at
	// the channel's creation, so it reads the same for a row whose user was deleted since, and for a
	// voice retry written while its channel named nobody.
	RecipientKind string `json:"recipient_kind"`

	// Part (b) (§4.5): what the provider reported afterwards and what followed. Each is null when there
	// is none: CallbackStatus until a callback arrives (as the provider spelled it), DurationS unless
	// CallbackStatus is `completed` (revision 13: the row may hold 0 for a call nobody answered, and
	// the reads do not return it), RetryAt once the second call was placed or closed (or when none
	// is due), RetryOf on every row but a retry. Ack is PhoneAckNone, PhoneAckOpen or PhoneAckClosed —
	// never the code itself.
	CallbackStatus *string    `json:"callback_status"`
	DurationS      *int       `json:"duration_s"`
	RetryAt        *time.Time `json:"retry_at"`
	RetryOf        *string    `json:"retry_of"`
	Ack            string     `json:"ack"`

	// Part (c) (§4.5, §6.3): the outcome of a row handed to its fallback — PhoneFallbackNone,
	// PhoneFallbackDelivered, PhoneFallbackFailed or PhoneFallbackUnavailable — null on every other row
	// (a phoned row has none, and a handed row whose fallback has not been judged yet neither); and the
	// name, as it is at the read, of the channel that took it — null when none did or it is gone.
	FallbackStatus      *string `json:"fallback_status"`
	FallbackChannelName *string `json:"fallback_channel_name"`
}

// PhoneActionView is one acknowledgement or snooze made from a phone (§5.5): who, when, by SMS or a
// keypress, from which delivery, and a snooze's minutes as GRANTED (what was asked is not stored).
// UserDisplayName is resolved at read (null for a deleted or nameless person); DeliveryID is null once
// the delivery row was purged (R26).
type PhoneActionView struct {
	ID              string    `json:"id"`
	Action          string    `json:"action"` // PhoneActionAck | PhoneActionSnooze
	Via             string    `json:"via"`    // PhoneViaSMS | PhoneViaVoice
	Minutes         *int      `json:"minutes"`
	CreatedAt       time.Time `json:"created_at"`
	UserDisplayName *string   `json:"user_display_name"`
	DeliveryID      *string   `json:"delivery_id"`
}

// IncidentSnoozeView is an incident's snooze as the Phone panel reads it (§5.5): the current (or last)
// snooze, whether it is in force now, the pause of §5.3 at the read (pause(now()), settled snoozes
// included), the pause granted in all (settled snoozes and the whole current window, run or not — what
// the SPA's limit line is computed from, never the reader's clock) and the cap. The phone-activity
// answer carries null for an incident never snoozed.
type IncidentSnoozeView struct {
	SnoozedAt      time.Time `json:"snoozed_at"`
	SnoozedUntil   time.Time `json:"snoozed_until"`
	Active         bool      `json:"active"`
	PausedSeconds  int64     `json:"paused_seconds"`
	GrantedSeconds int64     `json:"granted_seconds"`
	CapSeconds     int64     `json:"cap_seconds"`
}

// Kinds of a delivery's subject.
const (
	PhoneDeliverySubjectMonitor = "monitor"
	PhoneDeliverySubjectService = "service"
)

// PhoneDeliverySubject is the monitor or service a delivery was about, resolved at read.
type PhoneDeliverySubject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}
