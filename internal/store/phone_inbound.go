package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.2, P11, P21, D32, R33 — what the inbound handlers read before they act: who sent a reply,
// which ACK codes are open for that person on that number, and what a reply or a keypress acts on,
// resolved at the moment it arrives. All three are reads: the acknowledge and snooze doors write.
//
// A code leaves the store here only inside domain.PhoneOpenCode, for the SMS reply to the number it was
// issued to. No error below quotes a number or a code.

// phoneAckCodeTTLSecsSQL is domain.PhoneAckCodeTTL in seconds, for the lookups' age limit (R16).
var phoneAckCodeTTLSecsSQL = fmt.Sprint(int(domain.PhoneAckCodeTTL / time.Second))

// phoneSubjectNameSQL names the subject of the delivery row aliased d as the alert SMS named it
// (§5.2, internal/outbox/phone.go): a service by its slug (its name when it has none), a monitor by
// its name; "" when the row has no subject or it was deleted. A row with a service is the service's,
// whatever monitor it also names — as the alert names it.
const phoneSubjectNameSQL = `COALESCE(CASE
	WHEN d.service_id IS NOT NULL THEN (SELECT COALESCE(NULLIF(sn.slug, ''), sn.name) FROM services sn WHERE sn.id = d.service_id)
	WHEN d.monitor_id IS NOT NULL THEN (SELECT mn.name FROM monitors mn WHERE mn.id = d.monitor_id)
	END, '')`

// phoneReplySubjectSQL are the subject's name a reply names and whether it is the one sent (§5.2
// revision 12): the name the row's coded SMS carried, as recorded with the provider's answer, while the
// row has one; otherwise the current name (phoneSubjectNameSQL), which the caller renders as the
// instance renders a name now — a row that never finished, or one from before the name was recorded.
const phoneReplySubjectSQL = `COALESCE(d.sms_subject_name, ` + phoneSubjectNameSQL + `), d.sms_subject_name IS NOT NULL`

// phoneActionIncidentJoinSQL joins, as ai(id, ref, open), the incident a reply or a keypress about the
// delivery row aliased d acts on NOW (§5.2, D32, P21, R33): an escalation step's own incident while it
// exists — resolved or not; for any other row, or a step whose incident was deleted, the subject's open
// auto-incident (a service's when the row names one, else the monitor's: openMonitorAutoIncidentFrom's
// rule, from the same fragments); no row when there is none. open is "not resolved" — an acknowledged
// incident is open. Whether the row's KIND is one a person can act on is phoneActsOn's, in Go.
//
// PhoneActionTarget (what the act takes) and OpenPhoneAckCodes (what decides whether a bare ACK acts,
// §5.2 revision 12) both read this one text, so the two cannot disagree about an incident.
const phoneActionIncidentJoinSQL = `LEFT JOIN LATERAL (
	SELECT x.id, x.ref, x.status <> 'resolved' AS open FROM (
		SELECT si.id, si.ref, si.status, 0 AS pick FROM incidents si
		 WHERE d.alert_kind = '` + domain.PhoneAlertEscalationStep + `' AND si.id = d.incident_id
		UNION ALL
		(SELECT id, ref, status, 1 FROM incidents
		  WHERE d.service_id IS NOT NULL AND service_id = d.service_id AND ` + autoIncidentSQL + ` AND ` + incidentUnresolvedSQL + `
		  ORDER BY started_at DESC LIMIT 1)
		UNION ALL
		(SELECT id, ref, status, 1 FROM incidents
		  WHERE d.service_id IS NULL AND monitor_id = d.monitor_id AND ` + autoIncidentSQL + ` AND ` + incidentUnresolvedSQL + `
		  ORDER BY started_at DESC LIMIT 1)
	) x ORDER BY x.pick LIMIT 1) ai ON true`

// phoneActionIncidentColumnsSQL are ai's columns as phoneActsOn scans them.
const phoneActionIncidentColumnsSQL = `COALESCE(ai.id::text, ''), COALESCE(ai.ref, ''), COALESCE(ai.open, false)`

// phoneActsOn is the incident a row of alertKind acts on, from phoneActionIncidentJoinSQL's columns:
// none, whatever the join found, for a kind nothing acts on (a recovery, a burn alert).
func phoneActsOn(alertKind, id, ref string, open bool) (string, string, bool) {
	if !domain.PhoneAckKind(alertKind) {
		return "", "", false
	}
	return id, ref, open
}

// VerifiedPhoneSender is the person an inbound SMS came from (§5.2, P11): the user whose VERIFIED
// number hashes to number under any configured key — a stored hash of the old key still matches
// during a rotation (D35). Hashes is the number's hash under every configured key, the primary first,
// which is what the codes issued to it are matched by. false for a number that is nobody's current
// verified number (unknown, unverified, removed, replaced) and for one that is not a phone number at
// all. Should two people hold the number under two keys' hashes (a rotation not yet settled by
// `cerbix reencrypt`), the holder under the primary key's hash is the sender. domain.ErrPhoneKeyMissing
// without the at-rest key (D29). No error carries the number.
func (s *Store) VerifiedPhoneSender(ctx context.Context, number string) (domain.PhoneSender, bool, error) {
	_, hashes, err := s.phoneNumberHashes(number)
	if errors.Is(err, domain.ErrInvalidPhone) {
		return domain.PhoneSender{}, false, nil
	}
	if err != nil {
		return domain.PhoneSender{}, false, err
	}
	sender := domain.PhoneSender{Hashes: hashes}
	err = s.pool.QueryRow(ctx, `SELECT user_id::text, COALESCE(language, '') FROM user_phones
		 WHERE number_hash = ANY($1) AND verified_at IS NOT NULL
		 ORDER BY array_position($1, number_hash), user_id LIMIT 1`, hashes).Scan(&sender.UserID, &sender.Language)
	if noRows(err) {
		return domain.PhoneSender{}, false, nil
	}
	if err != nil {
		return domain.PhoneSender{}, false, fmt.Errorf("store: phone sender: %w", err)
	}
	return sender, true, nil
}

// OpenPhoneAckCodes lists the ACK codes open for sender (§5.2): open (`ack_open`), younger than 24 hours
// (R16 — the leader's pass may not have closed an older one yet), issued to one of the sender's hashes
// AND to the sender — a code issued to the number while it was someone else's is not open for its
// present holder (P11). Every one of them, newest first (the reply lists three); a call never carries
// one. During a rolling key change two open rows may hold one code for one number, one under each
// key's hash: both are listed, in the same order every time, and the caller decides (Task 3 review).
// Each says which incident a reply about it would act on now, as PhoneActionTarget would resolve it,
// and names its subject as the SMS carrying the code did when the row recorded that (§5.2 revision 12).
func (s *Store) OpenPhoneAckCodes(ctx context.Context, sender domain.PhoneSender) ([]domain.PhoneOpenCode, error) {
	if !validJobUUID(sender.UserID) || len(sender.Hashes) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.ack_code, d.project_id::text, d.provider_scope, d.alert_kind,
		       COALESCE(d.incident_id::text, ''), COALESCE(d.monitor_id::text, ''), COALESCE(d.service_id::text, ''),
		       `+phoneReplySubjectSQL+`, d.service_id IS NOT NULL, d.created_at, `+phoneActionIncidentColumnsSQL+`
		  FROM phone_deliveries d
		  `+phoneActionIncidentJoinSQL+`
		 WHERE d.ack_open AND d.kind = 'sms' AND d.user_id = $1::uuid AND d.number_hash = ANY($2)
		   AND d.created_at > now() - make_interval(secs => `+phoneAckCodeTTLSecsSQL+`)
		 ORDER BY d.created_at DESC, d.id DESC`, sender.UserID, sender.Hashes)
	if err != nil {
		return nil, fmt.Errorf("store: open phone ACK codes: %w", err)
	}
	defer rows.Close()
	var out []domain.PhoneOpenCode
	for rows.Next() {
		var (
			c      domain.PhoneOpenCode
			aiID   string
			aiRef  string
			aiOpen bool
		)
		if err := rows.Scan(&c.DeliveryID, &c.Code, &c.ProjectID, &c.ProviderScope, &c.AlertKind, &c.IncidentID, &c.MonitorID,
			&c.ServiceID, &c.SubjectName, &c.SubjectAsSent, &c.IsService, &c.CreatedAt, &aiID, &aiRef, &aiOpen); err != nil {
			return nil, fmt.Errorf("store: scan open phone ACK code: %w", err)
		}
		c.ActsOnIncidentID, _, c.ActsOnIncidentOpen = phoneActsOn(c.AlertKind, aiID, aiRef, aiOpen)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: open phone ACK codes: %w", err)
	}
	return out, nil
}

// PhoneActionTarget is what a reply or a keypress about the delivery deliveryID acts on, resolved now
// (§5.2, D32, P21, R33). The incident: an escalation step's own incident while it exists; for any other
// row of a kind a person can act on — or a step whose incident was deleted — the subject's open
// auto-incident (a service's when the row names one, else the monitor's); "" when there is none (no
// incident yet, or no longer one) and always for a recovery or a burn alert, which nothing acts on.
//
// NumberCurrent is P11: the number the row went to is still its person's verified number, compared
// under every configured key — the row's hash and the person's stored one may be under different keys
// during a rotation, so the person's number is opened in memory and hashed under each (never returned).
// A number that cannot be opened is not current (fail closed). KeysOffered: a user-bound call of an
// actionable kind — a signed Gather request names such a call only (R31); the row's `ack` is `none` by
// design. ErrNotFound for an unknown or malformed id; domain.ErrPhoneKeyMissing without the at-rest key
// when the row's person has a verified number to compare.
func (s *Store) PhoneActionTarget(ctx context.Context, deliveryID string) (domain.PhoneActionTarget, error) {
	if !validJobUUID(deliveryID) {
		return domain.PhoneActionTarget{}, ErrNotFound
	}
	var (
		t           domain.PhoneActionTarget
		numberHash  string
		enc         *string
		aiID, aiRef string
		aiOpen      bool
	)
	err := s.pool.QueryRow(ctx, `SELECT d.id::text, d.project_id::text, d.provider_scope, p.org_id::text, COALESCE(d.user_id::text, ''),
		       d.kind, d.alert_kind, `+phoneReplySubjectSQL+`, d.service_id IS NOT NULL,
		       COALESCE(d.number_hash, ''), COALESCE(up.language, ''),
		       CASE WHEN up.verified_at IS NOT NULL THEN up.number_enc END, `+phoneActionIncidentColumnsSQL+`
		  FROM phone_deliveries d
		  JOIN projects p ON p.id = d.project_id
		  LEFT JOIN user_phones up ON up.user_id = d.user_id
		  `+phoneActionIncidentJoinSQL+`
		 WHERE d.id = $1`, deliveryID).Scan(&t.DeliveryID, &t.ProjectID, &t.ProviderScope, &t.OrgID, &t.UserID, &t.ChannelKind,
		&t.AlertKind, &t.SubjectName, &t.SubjectAsSent, &t.IsService, &numberHash, &t.Language, &enc, &aiID, &aiRef, &aiOpen)
	if noRows(err) {
		return domain.PhoneActionTarget{}, ErrNotFound
	}
	if err != nil {
		return domain.PhoneActionTarget{}, fmt.Errorf("store: phone action target: %w", err)
	}
	t.UserBound = t.UserID != ""
	t.KeysOffered = t.UserBound && t.ChannelKind == string(domain.ChannelVoice) && domain.PhoneAckKind(t.AlertKind)
	if t.UserBound && enc != nil && numberHash != "" {
		if t.NumberCurrent, err = s.phoneNumberStillCurrent(t.UserID, *enc, numberHash); err != nil {
			return domain.PhoneActionTarget{}, err
		}
	}
	t.IncidentID, t.IncidentRef, _ = phoneActsOn(t.AlertKind, aiID, aiRef, aiOpen)
	return t, nil
}

// phoneNumberStillCurrent reports whether rowHash — a delivery row's number hash, under whichever key
// was primary when the row was written — is a hash of the person's verified number enc under any
// configured key. The number is opened into memory, hashed and wiped; one that will not open (a key
// gone, damaged ciphertext) is not current.
func (s *Store) phoneNumberStillCurrent(userID, enc, rowHash string) (bool, error) {
	if s.cipher == nil {
		return false, domain.ErrPhoneKeyMissing
	}
	pt, err := s.cipher.DecryptBytes(enc, userPhoneAAD(userID))
	if err != nil {
		return false, nil
	}
	defer wipe(pt)
	hashes, err := s.cipher.KeyedHashes(phoneNumberHashLabel, pt)
	if err != nil {
		return false, fmt.Errorf("store: hash the person's phone number: %w", err)
	}
	return slices.Contains(hashes, rowHash), nil
}
