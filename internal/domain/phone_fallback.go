package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// A phone channel's fallback channel (FR-041c §6.3): a non-phone channel of the same project that the
// channel's alerts go to when they are not phoned. It is a typed column with a composite foreign key
// (migration 00122); that the target is not itself a phone channel and is enabled is checked at write
// (here, the refusals) and again at send.
//
// A fallback is LIVE when it exists, is enabled and is not a phone channel; nothing else is asked of it
// (D31 rule 1). A phone channel that fails ONLY the telephony clause of rule 1 — telephony not in
// effect for its project, or a voice channel under a provider that cannot place calls — is still a
// route while its fallback is live: the route predicates read it so (store/phoneroute.go), and the
// channel's `deliverable` says so with `via: "fallback"` and the reason that would otherwise
// disqualify it.

// DeliverableViaFallback is ChannelDeliverable.Via on a phone channel that is a route only through its
// live fallback (§6.3).
const DeliverableViaFallback = "fallback"

// Refusals of a phone channel's fallback at write (§6.3 "On the channel"). Each is a 400 with its own
// reason; none names the target's project, so a channel of another project reads as one that does
// not exist.
var (
	// ErrPhoneFallbackNotFound: no channel of the phone channel's project has that id — never one,
	// one of another project, or one deleted meanwhile.
	ErrPhoneFallbackNotFound = errors.New("the fallback must be a channel of the same project")
	// ErrPhoneFallbackIsPhone: an SMS or voice channel, the channel itself included, is no fallback:
	// a fallback is where an alert goes when it is not phoned.
	ErrPhoneFallbackIsPhone = errors.New("the fallback cannot be an SMS or voice channel")
	// ErrPhoneFallbackDisabled: a disabled channel is not set as a fallback.
	ErrPhoneFallbackDisabled = errors.New("the fallback channel is disabled; enable it first")
)

// ChannelRef names a channel by id and name — what a 409 `fallback_in_use` lists.
type ChannelRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// FallbackInUseError refuses the deletion of a channel that phone channels name as their fallback
// (§6.3): nothing was changed. PhoneChannels are those channels, by name then id.
type FallbackInUseError struct {
	PhoneChannels []ChannelRef
}

func (e *FallbackInUseError) Error() string {
	return "this channel is the fallback of a phone channel; choose another fallback there first"
}

// NullableID is an id a phone channel answers with that may be null (§4.3 `fallback_channel_id`):
// absent from the JSON when Present is false (omitzero) — the four other channel types — null when
// Present and ID is "", else the id.
type NullableID struct {
	Present bool
	ID      string
}

// IsZero reports an absent id, which `omitzero` leaves out of the JSON.
func (n NullableID) IsZero() bool { return !n.Present }

// MarshalJSON writes the id, or null.
func (n NullableID) MarshalJSON() ([]byte, error) {
	if n.ID == "" {
		return []byte("null"), nil
	}
	return json.Marshal(n.ID)
}

// UnmarshalJSON reads an id or null; either is present.
func (n *NullableID) UnmarshalJSON(b []byte) error {
	n.Present, n.ID = true, ""
	if string(b) == "null" {
		return nil
	}
	return json.Unmarshal(b, &n.ID)
}

// phoneWordedError is a refusal of D27's barrier worded for a project whose OWN block decides it
// (§6.5 "Words": "for this project", "the provider in use" — never whose switch or whose provider). It
// is the instance's refusal for errors.Is, so every caller that maps the instance's maps it too; only
// the sentence differs.
type phoneWordedError struct {
	msg  string
	base error
}

func (e *phoneWordedError) Error() string        { return e.msg }
func (e *phoneWordedError) Is(target error) bool { return target == e.base }

// The D27/D3 refusals of a project whose own block switched it off or whose block's provider cannot
// place calls. While the instance's own switch is off the instance's refusal is the honest one.
var (
	ErrPhoneProjectTelephonyDisabled error = &phoneWordedError{
		msg: "phone alerts are off for this project", base: ErrPhoneTelephonyDisabled}
	ErrPhoneProjectVoiceUnsupported error = &phoneWordedError{
		msg:  "the provider in use cannot place calls; a voice channel cannot be created or enabled",
		base: ErrPhoneVoiceUnsupported}
)

// PhoneFallbackClaimStaleAfter is how long a sender's claim on a fallback (phone_deliveries.
// fallback_claimed_at) keeps another sender away (§6.3, PLAN T1 review). A sender that holds one posts
// within what is left of its delivery budget — a webhook, Slack or Telegram post within 10 s, an email
// within 40 s (a 10 s dial and a 30 s session) — and records the outcome within 5 s more, so a claim
// older than this belongs to a sender that died. It is D33's stale age, so one number answers "is this
// attempt still in flight" for the phone and for its fallback alike. The outbox's leases (10 s, 20 s,
// 40 s …) bring the event back at about 0, 10, 30 and 70 s, so the attempt that takes a dead sender's
// claim over is the fourth. The leader's sweep (SweepPhoneFallbacks) takes one over only once no
// attempt of the row's event is due or leased any more — never while the event is leased, whatever the
// claim's age.
const PhoneFallbackClaimStaleAfter = PhoneDeliveryStaleAfter

// The leader's sweep of the rows handed to a fallback that no outbox attempt will come back to (PLAN
// L15, owner answer O2): a row is taken once it has not changed for PhoneFallbackSweepMargin — the
// closer that wrote it (a voice retry, an outbox attempt) hands it within seconds, and the margin keeps
// the sweep from racing it — and only while it is younger than PhoneFallbackSweepWindow: the outbox
// dead-letters an event within about 2.4 hours of its first attempt (ten attempts, backoff capped at an
// hour), so the window gives the sweep several hours after the last attempt, and a row older than that
// — one written before FR-041c, or one the sweep could not judge for hours — is history, not an alert
// to post.
const (
	PhoneFallbackSweepMargin = 2 * time.Minute
	PhoneFallbackSweepWindow = 6 * time.Hour
)

// PhoneFallbackDue is a row the leader's sweep hands to its channel's fallback: its project, channel
// and event ("" for a voice retry's row, which has none), the fallback its channel names now ("" for
// none) and whether that one is live as the sweep read it (judged again by the claim).
type PhoneFallbackDue struct {
	ID                string
	ProjectID         string
	ChannelID         string
	OutboxEventID     string
	FallbackChannelID string
	FallbackLive      bool
}

// PhoneFallbackSource is what a fallback sent from outside the outbox — a voice retry's row, the
// leader's sweep — renders its message from (owner answer O1): the outbox event the row's alert came
// from — the row's own, or, for a voice retry, its first call's — read now, and the row's incident.
type PhoneFallbackSource struct {
	// EventFound is false when the row names no event or the event was purged.
	EventFound bool
	Topic      string
	Payload    []byte
	// Monitor is the event's monitor as the outbox reads it (OutboxEventMonitorID): nil when the topic
	// names none, or the monitor is gone.
	Monitor *Monitor
	// IncidentRef is the reference of the row's incident ("" when it has none).
	IncidentRef string
}

// ErrPhoneFallbackInFlight: another sender holds a fresh claim on the fallback of a row of this event
// (a worker whose lease overlapped this one). Nothing was sent; the event is retried, as for a
// `sending` row too young to judge (D33), and must not be reported delivered.
var ErrPhoneFallbackInFlight = errors.New("the fallback of a phone delivery of this event is being sent by another attempt")

// PhoneFallbackClaimInput names the delivery rows handed to ONE fallback channel — one message (§6.3
// "one message per event and fallback channel"). The rows are an event's rows of ChannelIDs
// (OutboxEventID), and/or DeliveryIDs (a row without an event, a voice retry's); only those whose
// reason is handed over (IsPhoneFallbackReason) are judged.
type PhoneFallbackClaimInput struct {
	ProjectID string
	// FallbackChannelID is the fallback the rows' channels name; "" for none (`none`).
	FallbackChannelID string
	// FallbackLive is the sender's own judgement of it at send (it read the channel): false makes the
	// rows `unavailable` whatever the store reads; true is judged again under the store's lock.
	FallbackLive  bool
	OutboxEventID string
	ChannelIDs    []string
	DeliveryIDs   []string
	// Final: nothing will retry this message — a voice retry's row (§5.4: "a fallback that fails is
	// final"), the leader's sweep (O2, L15). The claim then leaves alone every row whose event an outbox
	// attempt will still come back to (pending, due or leased) — that attempt hands it — and every row
	// whose final message already failed; and a failed send is recorded as spent: `failed`, with the
	// claim's time kept on the row (FinishPhoneFallback), which no later claim of the scheduler takes.
	Final bool
}

// PhoneFallbackRow is one handed row as a claim met it: its channel by id and current name, its
// reason, and its fallback_status after the claim ("" — NULL — while it waits for, or is claimed for,
// its message).
type PhoneFallbackRow struct {
	ID          string
	ChannelID   string
	ChannelName string
	Reason      string
	Status      string
}

// PhoneFallbackClaim is what ClaimPhoneFallback decided.
type PhoneFallbackClaim struct {
	ProjectID         string
	FallbackChannelID string
	// ClaimedAt is the claim's token (the fallback_claimed_at it wrote): the outcome is recorded only
	// on rows that still carry it. Zero when nothing was claimed.
	ClaimedAt time.Time
	// Claimed are the rows this claim holds, in id order: one message carries a line for each.
	Claimed []PhoneFallbackRow
	// Rows are every handed row met, with its status after the claim (the claimed ones "").
	Rows []PhoneFallbackRow
	// Busy: another sender holds a fresh claim on one of the rows; nothing was claimed or written.
	Busy bool
	// Final is the input's: a failed send of this claim is spent, not retried.
	Final bool
}

// Delivered counts the rows whose fallback an earlier send delivered (D20).
func (c PhoneFallbackClaim) Delivered() int {
	n := 0
	for _, r := range c.Rows {
		if r.Status == PhoneFallbackDelivered {
			n++
		}
	}
	return n
}

// EventMessageForm is which of the text paths' messages an event is (internal/notify): each keeps
// its own webhook body and email subject.
type EventMessageForm string

const (
	// EventMessageTransition: a monitor transition (notify.Dispatcher.Deliver).
	EventMessageTransition EventMessageForm = "transition"
	// EventMessageMonitorAlert: a monitor's free text, a burn alert (DeliverText).
	EventMessageMonitorAlert EventMessageForm = "monitor_alert"
	// EventMessageAlert: a context-free alert text, a service alert or an escalation step
	// (DeliverChannels).
	EventMessageAlert EventMessageForm = "alert"
	// EventMessageGone: the event is gone (purged) or cannot be rendered any more (its monitor was
	// deleted): the fallback carries its reason lines and, in Text, the incident's link — nothing else
	// (owner answer O1). Text is "" when there is no link to give.
	EventMessageGone EventMessageForm = "gone"
)

// EventMessage is an event's ordinary message as its text channels receive it — what a phone
// channel's fallback repeats, byte for byte, after its reason lines (§6.3). It is rendered per channel
// by the same code the event's text channels are rendered by.
type EventMessage struct {
	Form     EventMessageForm
	Monitor  Monitor           // a transition's and a monitor alert's
	Up       bool              // a transition's
	Recovery *RecoverySnapshot // a transition's snapshot (FR-043), nil when none
	Text     string            // a monitor alert's and an alert's
}

// TransitionMessage is a monitor transition's ordinary message.
func TransitionMessage(m Monitor, up bool, recovery *RecoverySnapshot) *EventMessage {
	return &EventMessage{Form: EventMessageTransition, Monitor: m, Up: up, Recovery: recovery}
}

// MonitorAlertMessage is a monitor's free-text alert (a burn alert).
func MonitorAlertMessage(m Monitor, text string) *EventMessage {
	return &EventMessage{Form: EventMessageMonitorAlert, Monitor: m, Text: text}
}

// AlertMessage is a context-free alert text (a service alert, an escalation step).
func AlertMessage(text string) *EventMessage {
	return &EventMessage{Form: EventMessageAlert, Text: text}
}

// GoneEventMessage is the message of an event that is gone: the incident's link alone ("" for none).
func GoneEventMessage(link string) *EventMessage {
	return &EventMessage{Form: EventMessageGone, Text: link}
}

// The ordinary message of each outbox topic that reaches a phone channel, built from the event's
// payload and, for a monitor's, the monitor as the outbox reads it. The outbox sends its text channels
// exactly this message and hands it to the phone half for the fallback (§6.3); a fallback sent from
// outside the outbox — a voice retry's, the leader's sweep — rebuilds it from the stored event with the
// same functions (owner answer O1), so the two cannot drift apart.

// TransitionEventMessage is a monitor transition's.
func TransitionEventMessage(mt MonitorTransition, m Monitor) *EventMessage {
	return TransitionMessage(m, mt.Cur == StatusUp, mt.Recovery())
}

// BurnEventMessage is a burn alert's.
func BurnEventMessage(a SLOBurnAlert, m Monitor) *EventMessage {
	return MonitorAlertMessage(m, a.Message(m.Name))
}

// ServiceAlertEventMessage is a service alert's.
func ServiceAlertEventMessage(a ServiceAlert) *EventMessage { return AlertMessage(a.Message()) }

// EscalationStepEventMessage is an escalation step's.
func EscalationStepEventMessage(a EscalationStepAlert) *EventMessage {
	return AlertMessage(a.Message())
}

// ErrNoEventMessage: the topic has no ordinary message a phone channel's fallback repeats, or the
// monitor its message names is missing.
var ErrNoEventMessage = errors.New("the outbox event has no ordinary message for a phone channel's fallback")

// OutboxEventMonitorID is the monitor whose message the event (topic, payload) is — the one
// OutboxEventMessage needs — or "" for a topic whose message names none.
func OutboxEventMonitorID(topic string, payload []byte) (string, error) {
	switch topic {
	case TopicMonitorTransition:
		var mt MonitorTransition
		err := json.Unmarshal(payload, &mt)
		return mt.MonitorID, err
	case TopicSLOBurnAlert:
		var a SLOBurnAlert
		err := json.Unmarshal(payload, &a)
		return a.MonitorID, err
	case TopicServiceAlert, TopicEscalationStep:
		return "", nil
	}
	return "", ErrNoEventMessage
}

// OutboxEventMessage is the ordinary message of the stored event (topic, payload), built by the
// topic's function above; m is the event's monitor (OutboxEventMonitorID), nil for a topic that names
// none. ErrNoEventMessage for a topic that never reaches a phone channel, or a monitor's topic without
// its monitor; a payload that does not decode is its error.
func OutboxEventMessage(topic string, payload []byte, m *Monitor) (*EventMessage, error) {
	switch topic {
	case TopicMonitorTransition:
		var mt MonitorTransition
		if err := json.Unmarshal(payload, &mt); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, ErrNoEventMessage
		}
		return TransitionEventMessage(mt, *m), nil
	case TopicSLOBurnAlert:
		var a SLOBurnAlert
		if err := json.Unmarshal(payload, &a); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, ErrNoEventMessage
		}
		return BurnEventMessage(a, *m), nil
	case TopicServiceAlert:
		var a ServiceAlert
		if err := json.Unmarshal(payload, &a); err != nil {
			return nil, err
		}
		return ServiceAlertEventMessage(a), nil
	case TopicEscalationStep:
		var a EscalationStepAlert
		if err := json.Unmarshal(payload, &a); err != nil {
			return nil, err
		}
		return EscalationStepEventMessage(a), nil
	}
	return nil, ErrNoEventMessage
}
