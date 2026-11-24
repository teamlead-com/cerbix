package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The two operator reads of phone_deliveries (FR-041a §4.5, R13). They return the mask and the
// provider's status, code and reference — never the number, its hash or an answer text (P3, D34) —
// and what the delivery was about (revision 7): its subject, resolved now from the row's monitor or
// service, the service state and escalation step stored with it, and the recipient's display name,
// resolved now from the row's user — never an email.

// phoneDeliveryViewColumns reads a row aliased d with its channel c. The subject is the service when
// the row names one — an escalation step of a service incident names both, and is about the service,
// as its message is (R17) — else the monitor; NULL when the one named is gone. Both lookups stay in
// the row's project. The recipient is named by recipientNameSQL, as on the channel. Part (b) (§4.5)
// ends the list: the provider's report, the retry still due, the first call a retry repeats, and the
// code's state — the code itself is never selected, and a call (which carries none) reads `none`; an
// open code reads `closed` once 24 hours old, whether or not the leader's pass has caught up (R16).
// duration_s is read only for a call whose callback_status is `completed` (§4.5 revision 13): the row
// keeps the 0 of a call nobody answered (§5.1, §6.1 — it gives the reserved minute back), and that
// is not the length of a conversation.
//
// FR-041c (§4.5, §6.3) ends it: the fallback's outcome — NULL on a row that was phoned, or not handed
// over — and the name of the channel that took it as it is now, NULL when none did or it was deleted
// (the row stores its id, L3; the key's SET NULL forgets a deleted one).
//
// The recipient kind (owner ruling 2026-11-20) is the channel's `recipient`, not the row's user_id. The
// column cannot decide it: a voice retry claimed while its `user` channel is switched off is written
// with the target the pass read — none, a disabled channel is not a target — so it names nobody
// (ClaimPhoneRetry). The channel's mode is the mode at the send: it is fixed at the channel's creation
// (UpdatePhoneChannel refuses to change it, ErrPhoneRecipientFixed, and no statement writes the column
// after the INSERT), and a row lives only as long as its channel (channel_id NOT NULL, ON DELETE
// CASCADE). Both reads join the channel already, so it costs no extra lookup. The CHECK
// notification_channels_phone_recipient_chk keeps it non-NULL on an sms or voice channel; a NULL would
// fail the scan rather than read as either kind.
var phoneDeliveryViewColumns = `d.id::text, d.channel_id::text, c.name, d.kind, d.alert_kind, d.number_masked,
	d.reason, d.notes, d.provider_status, d.provider_code, d.provider_ref, d.segments, d.attempts,
	d.created_at, d.updated_at,
	CASE WHEN d.service_id IS NOT NULL THEN '` + domain.PhoneDeliverySubjectService + `'
	     WHEN d.monitor_id IS NOT NULL THEN '` + domain.PhoneDeliverySubjectMonitor + `' END,
	CASE WHEN d.service_id IS NOT NULL
	     THEN (SELECT ds.name FROM services ds WHERE ds.id = d.service_id AND ds.project_id = d.project_id)
	     ELSE (SELECT dm.name FROM monitors dm WHERE dm.id = d.monitor_id AND dm.project_id = d.project_id) END,
	d.service_state, d.escalation_step,
	(SELECT ` + recipientNameSQL("du") + ` FROM users du WHERE du.id = d.user_id),
	d.callback_status, CASE WHEN d.callback_status = 'completed' THEN d.duration_s END,
	CASE WHEN d.retry_claimed_at IS NULL THEN d.retry_at END, d.retry_of::text,
	CASE WHEN d.ack_code IS NULL THEN '` + domain.PhoneAckNone + `'
	     WHEN d.ack_open AND d.created_at > now() - interval '24 hours' THEN '` + domain.PhoneAckOpen + `'
	     ELSE '` + domain.PhoneAckClosed + `' END,
	c.recipient,
	d.fallback_status, (SELECT fc.name FROM notification_channels fc WHERE fc.id = d.fallback_channel_id)`

// ListIncidentPhoneDeliveries returns every phone delivery of an incident, oldest first — the order of
// the incident's timeline it is shown under (FR-041a review P3-2). An incident with none (or none at
// all) answers an empty, non-nil list.
func (s *Store) ListIncidentPhoneDeliveries(ctx context.Context, incidentID string) ([]domain.PhoneDeliveryView, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+phoneDeliveryViewColumns+`
		  FROM phone_deliveries d
		  JOIN notification_channels c ON c.id = d.channel_id
		 WHERE d.incident_id = $1
		 ORDER BY d.created_at, d.id`, incidentID)
	if err != nil {
		return nil, fmt.Errorf("store: list incident phone deliveries: %w", err)
	}
	defer rows.Close()
	return scanPhoneDeliveryViews(rows, false)
}

// ListChannelPhoneDeliveries returns a channel's last limit phone deliveries, newest first, each
// with the incident it concerned (id and reference) when it still exists.
func (s *Store) ListChannelPhoneDeliveries(ctx context.Context, channelID string, limit int) ([]domain.PhoneDeliveryView, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+phoneDeliveryViewColumns+`, i.id::text, i.ref
		  FROM phone_deliveries d
		  JOIN notification_channels c ON c.id = d.channel_id
		  LEFT JOIN incidents i ON i.id = d.incident_id
		 WHERE d.channel_id = $1
		 ORDER BY d.created_at DESC, d.id
		 LIMIT $2`, channelID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list channel phone deliveries: %w", err)
	}
	defer rows.Close()
	return scanPhoneDeliveryViews(rows, true)
}

func scanPhoneDeliveryViews(rows pgx.Rows, withIncident bool) ([]domain.PhoneDeliveryView, error) {
	out := []domain.PhoneDeliveryView{}
	for rows.Next() {
		var v domain.PhoneDeliveryView
		var subjectKind, subjectName *string
		dest := []any{&v.ID, &v.ChannelID, &v.ChannelName, &v.Kind, &v.AlertKind, &v.NumberMasked, &v.Reason,
			&v.Notes, &v.ProviderStatus, &v.ProviderCode, &v.ProviderRef, &v.Segments, &v.Attempts,
			&v.CreatedAt, &v.UpdatedAt, &subjectKind, &subjectName, &v.ServiceState, &v.EscalationStep,
			&v.RecipientDisplayName, &v.CallbackStatus, &v.DurationS, &v.RetryAt, &v.RetryOf, &v.Ack, &v.RecipientKind,
			&v.FallbackStatus, &v.FallbackChannelName}
		var incID, incRef *string
		if withIncident {
			dest = append(dest, &incID, &incRef)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("store: scan phone delivery: %w", err)
		}
		if incID != nil {
			v.IncidentID = *incID
		}
		if incRef != nil {
			v.IncidentRef = *incRef
		}
		if v.Notes == nil {
			v.Notes = []string{}
		}
		if subjectKind != nil && subjectName != nil {
			v.Subject = &domain.PhoneDeliverySubject{Kind: *subjectKind, Name: *subjectName}
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate phone deliveries: %w", err)
	}
	return out, nil
}

// ListIncidentPhoneActions returns the acknowledgements and snoozes made from a phone on an incident,
// oldest first (§5.5). The person is named as every phone surface names one — a display name, never an
// email, null for a deleted or nameless user; delivery_id is null once the delivery was purged (R26).
// An incident with none answers an empty, non-nil list.
func (s *Store) ListIncidentPhoneActions(ctx context.Context, incidentID string) ([]domain.PhoneActionView, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id::text, a.action, a.via, a.minutes, a.created_at,
		       (SELECT `+recipientNameSQL("au")+` FROM users au WHERE au.id = a.user_id), a.delivery_id::text
		  FROM phone_actions a
		 WHERE a.incident_id = $1
		 ORDER BY a.created_at, a.id`, incidentID)
	if err != nil {
		return nil, fmt.Errorf("store: list incident phone actions: %w", err)
	}
	defer rows.Close()
	out := []domain.PhoneActionView{}
	for rows.Next() {
		var v domain.PhoneActionView
		if err := rows.Scan(&v.ID, &v.Action, &v.Via, &v.Minutes, &v.CreatedAt, &v.UserDisplayName, &v.DeliveryID); err != nil {
			return nil, fmt.Errorf("store: scan phone action: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate phone actions: %w", err)
	}
	return out, nil
}

// IncidentSnooze is the incident's current (or last) snooze as the Phone panel reads it (§5.5): nil
// for an incident never snoozed — or one that does not exist. PausedSeconds is pause(now()) of §5.3:
// the settled total plus the running window up to now (or to its end, once past); Active is whether the
// window is still open. CapSeconds is the total a ladder may be paused (§5.3).
//
// GrantedSeconds is the pause granted in all (revision 14): the settled total plus the WHOLE current
// window, run or not — escalation_paused_total + (snoozed_until - snoozed_at), no function of now(), so
// the SPA says what is left of the limit from the server's numbers alone, never from the reader's
// clock. It is rounded UP to a whole second, where PausedSeconds is rounded down: the settled total
// carries fractions of a second (a replaced snooze settles its elapsed part to the microsecond), and
// for the integer cap C, floor((C - ceil(g)) / 60) = floor((C - g) / 60) — the whole minutes the SPA
// calls left are exactly what the door grants once the window has run (snoozeGrant). Rounded down, it
// would promise a minute the door refuses whenever (C - g) mod 60 lies strictly between 59 and 60 s
// (TestIncidentSnoozeGrantedSecondsFollowsTheDoor).
func (s *Store) IncidentSnooze(ctx context.Context, incidentID string) (*domain.IncidentSnoozeView, error) {
	var v domain.IncidentSnoozeView
	err := s.pool.QueryRow(ctx, `
		SELECT escalation_snoozed_at, escalation_snoozed_until, escalation_snoozed_until > now(),
		       floor(EXTRACT(EPOCH FROM escalation_paused_total
		                     + (LEAST(now(), escalation_snoozed_until) - escalation_snoozed_at)))::bigint,
		       ceil(EXTRACT(EPOCH FROM escalation_paused_total
		                    + (escalation_snoozed_until - escalation_snoozed_at)))::bigint
		  FROM incidents
		 WHERE id = $1 AND escalation_snoozed_at IS NOT NULL`, incidentID).
		Scan(&v.SnoozedAt, &v.SnoozedUntil, &v.Active, &v.PausedSeconds, &v.GrantedSeconds)
	if noRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: incident snooze: %w", err)
	}
	v.CapSeconds = int64(domain.SnoozeCap / time.Second)
	return &v, nil
}
