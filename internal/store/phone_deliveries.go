package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The write side of phone_deliveries (FR-041a §4.5): the reservation committed before a provider is
// called (D33), the storm guard counted inside it (§6.2), the attachment of a monitor's DOWN rows to
// the auto-incident that opens for the outage (D32), the provider's answer, and the passes the
// scheduler leader runs. The rows are read elsewhere.
//
// Locks, always in this order: the monitor's (a monitor DOWN only), then the number's hashes sorted
// (a reservation only), then — a reservation, FR-041c — FOR KEY SHARE on the project, FOR KEY SHARE on
// the instance's settings and FOR SHARE on its own telephony block (phoneDeliveryConfigTx,
// phone_effective.go), then — for an SMS that may carry an ACK code, for a monitor DOWN whose open
// incident of its outage was found, and for an existing row about to name an incident — FOR KEY SHARE
// on the project and the channel and FOR SHARE on the incident the delivery belongs to, in that order
// (lockPhoneDeliveryIncidentTx), then a delivery row (FOR UPDATE), then — FR-041c §6.1, a delivery
// about to send — the quota counters LAST, the project's before the instance's (phone_quota.go), after
// which only a NEW row is inserted. Finish takes its row, then its counters. The opener of a monitor's
// auto-incident (createIncident's system door) takes the monitor's D32 advisory lock, then — finding
// the auto-incident open by an unlocked read (raiseMonitorAutoIncidentTx) — FOR KEY SHARE on the
// project, FOR KEY SHARE on the monitor's row, and FOR NO KEY UPDATE on that incident, judged again
// once granted; then it raises the incident's monitor_seq, or — the incident resolved or gone
// meanwhile, or none found — INSERTs a new one, whose foreign-key checks take KEY SHARE on the project
// and the monitor (already held when the raise got that far); then the outage's delivery rows in id
// order (attachMonitorPhoneDeliveriesTx). Finish takes only its row. The D32 attachment locks its rows
// in id order, so it cannot deadlock another write of this file.
//
// The leader's two passes never wait for a row (FR-041a review P1-3): the stale sweep and the 90-day
// purge take their rows FOR UPDATE SKIP LOCKED, and a row another transaction holds is left to the
// next pass. That matters for cascades: deleting a channel, a project or an organization deletes its
// delivery rows in the order its scan meets them — not in id order — so a pass that waited could hold
// one row and wait for another the cascade holds while the cascade waits for its row (40P01, and a
// delete answered 500). A pass that never waits is no side of such a cycle. A project's and an
// organization's cascade find the rows through phone_deliveries_project_idx.
//
// The D32 attachment is the one multi-row writer that still waits, and a delete can still meet it:
// deleting an incident sets incident_id NULL in scan order, and deleting a channel, a project or an
// organization deletes rows in scan order, so either can hold one of a monitor's DOWN rows while the
// attachment, holding a lower one in id order, waits for it — when the outage being attached holds two
// or more rows the delete touches (two channels of the monitor, or two events on one channel). That
// cycle is 40P01: if the attachment is the victim, it recovers through the auto-incident opener's
// bounded retry; if the delete is, that delete fails (a 500 to an API caller) and can simply be sent
// again. It is left as it is: FR-041a review P1-3 and §14 take only the leader's passes.
//
// FR-041c (migration 00122) adds scan-order writers of the same class. Deleting a non-phone channel
// SET-NULLs phone_deliveries.fallback_channel_id and notification_channels.fallback_channel_id through
// their composite keys, in the order its scan meets the rows, so a multi-row writer that locks
// delivery rows in id order (the D32 attachment, and §6.3's fallback-outcome writer) can meet it as it
// meets the cascades above: 40P01, the same class as the D32 attachment, with the same remedy (the
// victim retries or is sent again). And a rule for every write that SETS a phone channel's
// fallback_channel_id (the channel PATCH of §6.3, T3): it takes the project's FOR KEY SHARE before it
// locks the phone channel's row. Without it, PATCH-fallback (phone channel row, then the key check's
// KEY SHARE through the target channel) and DeleteProject (project row, then the cascade into the
// phone channel) deadlock — the T1 review reproduced it; with it, the PATCH waits for the delete at
// the project, before it holds anything the delete needs.

// phoneSlotReasons are the reasons that hold a storm-guard slot (§6.2): a reserved call in flight
// and every call the provider received or may have received. `provider_unreachable` frees its slot.
const phoneSlotReasons = `('sending', 'sent', 'provider_rejected', 'outcome_unknown')`

// phoneDeliveryColumns is what a reservation reads of a row: what it reports, and the row's ACK code
// (a re-arm keeps it, R7).
var phoneDeliveryColumns = `id::text, reason, COALESCE(incident_id::text, ''), attempts,
	updated_at > now() - make_interval(secs => ` + phoneStaleSecsSQL + `), COALESCE(ack_code, ''), created_at`

// phoneStaleSecsSQL is domain.PhoneDeliveryStaleAfter in SQL.
var phoneStaleSecsSQL = fmt.Sprint(int(domain.PhoneDeliveryStaleAfter / time.Second))

// mergePhoneNotesSQL appends the text[] parameter $n to `notes`, keeping the first occurrence of each
// note in its order.
func mergePhoneNotesSQL(param string) string {
	return `ARRAY(SELECT n FROM unnest(phone_deliveries.notes || ` + param + `::text[]) WITH ORDINALITY AS t(n, o)
	              GROUP BY n ORDER BY min(o))`
}

// phoneDeliveryRow is a row as a reservation meets it.
type phoneDeliveryRow struct {
	id, reason, incidentID string
	attempts               int
	young                  bool   // updated_at within domain.PhoneDeliveryStaleAfter
	ackCode                string // "" when the row has none
	createdAt              time.Time
}

func scanPhoneDeliveryRow(row pgx.Row) (phoneDeliveryRow, error) {
	var r phoneDeliveryRow
	err := row.Scan(&r.id, &r.reason, &r.incidentID, &r.attempts, &r.young, &r.ackCode, &r.createdAt)
	return r, err
}

// phoneQuotaHeld is what a reservation took from the quotas (§6.1): the units of its kind, in its
// scopes and month. A nil one took nothing.
type phoneQuotaHeld struct {
	scopes []phoneQuotaScope
	kind   string
	n      int
	month  time.Time
}

// amount is the row's quota_reserved: nil when nothing was taken.
func (h *phoneQuotaHeld) amount() *int {
	if h == nil {
		return nil
	}
	return &h.n
}

// release gives what was taken back in tx.
func (h *phoneQuotaHeld) release(ctx context.Context, tx pgx.Tx) error {
	if h == nil {
		return nil
	}
	return releasePhoneQuotaTx(ctx, tx, h.scopes, h.kind, h.n, h.month)
}

// phoneDeliveryQuotaAmount is what a delivery reserves (§6.1): a call one minute; an SMS the segments
// it will be sent in — with its code when it carries one (issue) — and at least one.
func phoneDeliveryQuotaAmount(in domain.PhoneReserveInput, issue bool) int {
	if in.Kind == domain.ChannelVoice {
		return 1
	}
	n := in.Segments
	if issue && in.SegmentsWithCode > n {
		n = in.SegmentsWithCode
	}
	return max(n, 1)
}

// lockPhoneInsertRefsTx takes, before a new row's quota counters, the FOR KEY SHARE locks its insert's
// foreign-key checks would take — on the channel, then on the incident it names ("" for none) — after
// the project's, which the reservation holds (the references' order, lockPhoneReferencesTx). They are
// the same locks the insert takes anyway, taken before the counters instead of after them: the
// counters are then the last locks, no counter is held while a foreign-key check waits (a channel's
// deletion, a leader's FOR UPDATE of the incident), and the instance's hot counter is held for no
// wait. A channel gone is domain.ErrPhoneChannelGone; an incident gone is left to the insert, as before.
func lockPhoneInsertRefsTx(ctx context.Context, tx pgx.Tx, channelID, incidentID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM notification_channels WHERE id = $1 FOR KEY SHARE`, channelID).Scan(&one)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.ErrPhoneChannelGone
	}
	if err != nil {
		return fmt.Errorf("store: lock the phone delivery's channel: %w", err)
	}
	if incidentID == "" {
		return nil
	}
	err = tx.QueryRow(ctx, `SELECT 1 FROM incidents WHERE id = $1 FOR KEY SHARE`, incidentID).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: lock the phone delivery's incident: %w", err)
	}
	return nil
}

// reservePhoneDeliveryQuotaTx reserves a delivery that is about to send (§6.1), as the reservation's
// last locks: in the month of at (the row's created_at; nil for a new row, now()), in its project's
// counter and — through the instance's provider — the instance's. It returns what it took, or, refused,
// nothing and the scope that refused (the project's reservation given back when the instance's refused).
func reservePhoneDeliveryQuotaTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, cfg phoneDeliveryConfig,
	issue bool, at *time.Time) (*phoneQuotaHeld, string, error) {
	month, err := phoneQuotaMonthTx(ctx, tx, at)
	if err != nil {
		return nil, "", err
	}
	kind, n := domain.PhoneQuotaKindOf(in.Kind), phoneDeliveryQuotaAmount(in, issue)
	qe, err := cfg.reserveQuota(ctx, tx, in.ProjectID, kind, n, month)
	if err != nil {
		return nil, "", err
	}
	if qe != nil {
		return nil, qe.Scope, nil
	}
	return &phoneQuotaHeld{scopes: cfg.quota.scopes(in.ProjectID, cfg.throughInstance, kind), kind: kind, n: n, month: month}, "", nil
}

// reservation reports the row under status. The ACK code only with Proceed: it goes into the text of
// the SMS about to be sent, and a reservation that sends nothing (Existing, ClosedStale, StormLimited)
// has no message to put it in.
func (r phoneDeliveryRow) reservation(status domain.PhoneReservationStatus) domain.PhoneReservation {
	res := domain.PhoneReservation{ID: r.id, Status: status, Reason: r.reason, IncidentID: r.incidentID, Attempts: r.attempts}
	if status == domain.PhoneReservationProceed {
		res.AckCode = r.ackCode
	}
	return res
}

// phoneDeliveryTarget is a delivery's number as stored, and the incident the row carries.
type phoneDeliveryTarget struct {
	hashes     []string // every configured key, primary first; nil without a number
	masked     string
	incidentID string
	// lookedUp: incidentID is the monitor's open auto-incident of the row's outage that D32's lookup
	// found for a monitor DOWN (not one the event carries), so it is judged again once its row lock is
	// granted (lockPhoneDeliveryIncidentTx).
	lookedUp bool
}

func (t phoneDeliveryTarget) hash() *string {
	if len(t.hashes) == 0 {
		return nil
	}
	return &t.hashes[0]
}

func validPhoneDeliveryInput(in domain.PhoneReserveInput) error {
	if in.ProjectID == "" || in.ChannelID == "" {
		return errors.New("store: phone delivery: project and channel are required")
	}
	if !domain.IsPhoneChannelType(in.Kind) {
		return fmt.Errorf("store: phone delivery: kind %q is not sms or voice", in.Kind)
	}
	if !domain.ValidPhoneAlertKind(in.AlertKind) {
		return fmt.Errorf("store: phone delivery: unknown alert kind %q", in.AlertKind)
	}
	if in.AlertKind == domain.PhoneAlertMonitorDown && in.MonitorID == "" {
		return errors.New("store: phone delivery: a monitor DOWN names its monitor (D32)")
	}
	// D32 revision 14 matches a DOWN's row to the incident of its own outage by the sequence its event
	// carries. Its only producer is a monitor transition (outbox monitorPhone), whose Seq every
	// transition has carried since the counter (bumpStateSequenceTx: 1 or more); a reminder is never
	// phoned (telephony.PhoneKindFor). Without one the row could join any outage's incident.
	if in.AlertKind == domain.PhoneAlertMonitorDown && in.MonitorSeq <= 0 {
		return errors.New("store: phone delivery: a monitor DOWN carries its outage's sequence (D32 revision 14)")
	}
	return nil
}

// prepareTx hashes the number (when there is one) and, for a monitor DOWN, takes the monitor's lock
// and looks up its open auto-incident of the row's own outage (D32 revision 14,
// openMonitorAutoIncidentTx). Any other alert keeps the incident it carries.
func (s *Store) preparePhoneDeliveryTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput) (phoneDeliveryTarget, error) {
	var t phoneDeliveryTarget
	if in.Number != "" {
		normalized, hashes, err := s.phoneNumberHashes(in.Number)
		if err != nil {
			return t, err
		}
		t.hashes, t.masked = hashes, domain.MaskPhone(normalized)
	}
	t.incidentID = in.IncidentID
	if in.AlertKind == domain.PhoneAlertMonitorDown && in.MonitorID != "" {
		if err := lockPhoneMonitorTx(ctx, tx, in.MonitorID); err != nil {
			return t, err
		}
		id, err := openMonitorAutoIncidentTx(ctx, tx, in.MonitorID, in.MonitorSeq)
		if err != nil {
			return t, err
		}
		t.incidentID, t.lookedUp = id, id != ""
	}
	return t, nil
}

// lockPhoneMonitorTx takes the monitor's D32 lock for the transaction: an advisory lock keyed by the
// monitor's id rather than the monitor's row, which every check result updates. Taken by a monitor
// DOWN reservation and by the opening of the monitor's auto-incident, and by nothing else.
func lockPhoneMonitorTx(ctx context.Context, tx pgx.Tx, monitorID string) error {
	// Keyed by the CANONICAL uuid text, so any spelling of one id (case, braces) takes the same lock —
	// as the change ledger's service lock does (change.go).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('phone_delivery_monitor'), hashtext($1::uuid::text))`,
		monitorID); err != nil {
		return fmt.Errorf("store: lock phone delivery monitor: %w", err)
	}
	return nil
}

// lockPhoneNumberTx takes the storm guard's lock on the number under every configured key, in sorted
// order. A process restarted with a new primary key and one not yet restarted share the old key's
// hash, so they still exclude each other during a rotation (D35).
func lockPhoneNumberTx(ctx context.Context, tx pgx.Tx, hashes []string) error {
	sorted := append([]string(nil), hashes...)
	sort.Strings(sorted)
	for _, h := range sorted {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('phone_delivery_number'), hashtext($1))`, h); err != nil {
			return fmt.Errorf("store: lock phone delivery number: %w", err)
		}
	}
	return nil
}

// openMonitorAutoIncidentTx returns the monitor's open auto-incident when it is the incident of the
// outage seq (D32 revision 14), or "" when there is none: the incident FindOpenAutoIncidentByMonitor
// finds (openMonitorAutoIncidentFrom — one per monitor, incidents_one_open_auto), taken when its
// incidents.monitor_seq equals seq or it has none (opened before the column existed). An open incident
// of another outage — an earlier one whose resolve is late or failed — is not the row's. seq is always
// positive here: validPhoneDeliveryInput refuses a DOWN without one. The caller holds the monitor's
// D32 lock, under which the incident's number cannot change (raiseMonitorAutoIncidentTx takes the
// same lock).
func openMonitorAutoIncidentTx(ctx context.Context, tx pgx.Tx, monitorID string, seq int64) (string, error) {
	var id string
	var incSeq *int64
	err := tx.QueryRow(ctx, `SELECT id::text, monitor_seq `+openMonitorAutoIncidentFrom, monitorID).Scan(&id, &incSeq)
	if noRows(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: phone delivery incident: %w", err)
	}
	if !incidentOfOutage(incSeq, seq) {
		return "", nil
	}
	return id, nil
}

// incidentOfOutage is D32's "of the row's own outage" (revision 14): the incident's monitor_seq equals
// the row's seq, or the incident has none (opened before the column existed). A row always has one
// (validPhoneDeliveryInput).
func incidentOfOutage(incidentSeq *int64, seq int64) bool {
	return incidentSeq == nil || *incidentSeq == seq
}

// phoneStormLimitedTx counts the slots held on the number in the last hour (§6.2), excluding the row
// excludeID (a re-armed row), and reports which bound one more would exceed — the note the row then
// carries (§4.5), PhoneNoteStormPerNumber or PhoneNoteStormPerIncident — or "" when none. The number's
// bound is checked first and named when both are reached. The bounds are storm, the limits of the
// reserving project's effective configuration as the caller's transaction read them
// (phoneDeliveryConfigTx: the project's own block's when it has one, else the instance's — §6.2, §6.5):
// under the number's lock they are as current as the count, whatever settings snapshot the calling
// process holds (P13). The COUNT is over every slot-holding row of the number, whatever its project:
// a phone does not ring less because two projects share it (§6.2). The subject bound
// is per incident when the delivery has one; else per monitor for a monitor alert other than burn —
// a DOWN whose incident is not found yet (D32), counted over the monitor's rows that have no
// incident either; else per service for a service's health or recovery alert whose incident is not
// found (§6.2, FR-041a review P2-7), counted over the service's such rows without an incident; both
// named storm_per_incident too. Else there is none, and only the number's bound applies (a burn
// alert). The caller holds the number's lock, so the count and the insert that follows are one step
// for every other reservation of the number.
func phoneStormLimitedTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, t phoneDeliveryTarget,
	excludeID string, storm domain.TelephonyStorm) (string, error) {
	subjectMonitor, subjectService := "", ""
	switch {
	case t.incidentID != "" || domain.IsPhoneBurnAlert(in.AlertKind):
	case in.MonitorID != "":
		subjectMonitor = in.MonitorID
	case in.ServiceID != "" && (in.AlertKind == domain.PhoneAlertServiceHealth || in.AlertKind == domain.PhoneAlertServiceRecovered):
		subjectService = in.ServiceID
	}
	var perNumber, perSubject int
	if err := tx.QueryRow(ctx, `SELECT count(*),
		       count(*) FILTER (WHERE incident_id = NULLIF($2, '')::uuid
		                           OR (monitor_id = NULLIF($3, '')::uuid AND incident_id IS NULL
		                               AND alert_kind NOT IN ('`+domain.PhoneAlertMonitorBurn+`', '`+domain.PhoneAlertServiceBurn+`'))
		                           OR (service_id = NULLIF($5, '')::uuid AND incident_id IS NULL
		                               AND alert_kind IN ('`+domain.PhoneAlertServiceHealth+`', '`+domain.PhoneAlertServiceRecovered+`')))
		  FROM phone_deliveries
		 WHERE number_hash = ANY($1) AND reason IN `+phoneSlotReasons+`
		   AND created_at > now() - interval '1 hour'
		   AND id <> COALESCE(NULLIF($4, '')::uuid, '00000000-0000-0000-0000-000000000000')`,
		t.hashes, t.incidentID, subjectMonitor, excludeID, subjectService).Scan(&perNumber, &perSubject); err != nil {
		return "", fmt.Errorf("store: count phone storm: %w", err)
	}
	if perNumber >= storm.PerNumberPerHour {
		return domain.PhoneNoteStormPerNumber, nil
	}
	if (t.incidentID != "" || subjectMonitor != "" || subjectService != "") && perSubject >= storm.PerIncidentPerHour {
		return domain.PhoneNoteStormPerIncident, nil
	}
	return "", nil
}

// phoneDeliveryVerdictTx judges, under the number's lock, whether the delivery in rings, in §6.3's order
// after the telephony and provider checks (made before the reservation, D31): the recipient's quiet
// hours (FR-041c §6.4, D17) first, then the storm guard (§6.2) counted without the row excludeID (a
// re-armed row). It returns the row's reason and the reservation's status — `sending`/Proceed,
// `quiet_hours_deferred`, or `storm_limited` — and the note the row carries: the storm limit that
// refused it, or on a call or an SMS let through quiet hours the rule that let it (§6.4). A deferred alert is
// never counted by the storm guard and holds no slot, since `quiet_hours_deferred` is not among
// phoneSlotReasons (and, from T6, no quota).
func phoneDeliveryVerdictTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, t phoneDeliveryTarget,
	excludeID string, cfg phoneDeliveryConfig) (string, domain.PhoneReservationStatus, string, error) {
	quiet, err := phoneQuietHoursTx(ctx, tx, phoneQuietFactsOf(in, cfg.log))
	if err != nil {
		return "", "", "", err
	}
	if quiet.deferred {
		return domain.PhoneReasonQuietHoursDeferred, domain.PhoneReservationQuietHoursDeferred, "", nil
	}
	limit, err := phoneStormLimitedTx(ctx, tx, in, t, excludeID, cfg.storm)
	if err != nil {
		return "", "", "", err
	}
	if limit != "" {
		return domain.PhoneReasonStormLimited, domain.PhoneReservationStormLimited, limit, nil
	}
	return domain.PhoneReasonSending, domain.PhoneReservationProceed, quiet.note(), nil
}

// withPhoneNote is in with note appended to a copy of its notes; in itself is not changed.
func withPhoneNote(in domain.PhoneReserveInput, note string) domain.PhoneReserveInput {
	if note != "" {
		in.Notes = append(append([]string(nil), in.Notes...), note)
	}
	return in
}

// phoneServiceState is the row's service_state: the input's state when it is one of the service
// alert vocabulary (the column's CHECK), else NULL — a label is never worth losing a page over.
func phoneServiceState(in domain.PhoneReserveInput) *string {
	if in.ServiceState == "" || !domain.ValidServiceAlertState(domain.ServiceAlertState(in.ServiceState)) {
		return nil
	}
	return &in.ServiceState
}

// phoneEscalationStep is the row's escalation_step: the 1-based step, NULL for 0 (no step).
func phoneEscalationStep(in domain.PhoneReserveInput) *int {
	if in.EscalationStep < 1 {
		return nil
	}
	return &in.EscalationStep
}

// ReservePhoneDelivery reserves one delivery before its provider call (D33) and commits, so that a
// retry, a callback and the leader's pass all find the row. In one transaction it takes the locks,
// finds the incident of a monitor DOWN (D32), and then:
//
//   - no row for (OutboxEventID, ChannelID): judges the recipient's quiet hours (FR-041c §6.4, D17)
//     and then counts the storm guard (§6.2) — phoneDeliveryVerdictTx — and, about to send, reserves
//     the monthly quota (FR-041c §6.1: an SMS its segments, with its code when it will carry one; a
//     call one minute; through the instance's provider in the project's and the instance's counters);
//     it inserts the row as `sending` (Proceed; a call or an SMS let through quiet hours names its
//     rule in notes), as the final `quiet_hours_deferred` (QuietHoursDeferred: no slot, no code, no
//     quota), as the final `storm_limited` (StormLimited) with the bound named in its notes (§4.5), or
//     as the final `quota_exceeded` (QuotaExceeded: no code, nothing reserved, notes quota_project or
//     quota_instance);
//   - a final row: changes nothing (Existing);
//   - a `sending` row younger than domain.PhoneDeliveryStaleAfter: domain.ErrPhoneDeliveryInFlight,
//     nothing changed — the event must be retried, not reported delivered;
//   - an older `sending` row: closes it as `outcome_unknown` (ClosedStale) and makes no call;
//   - a `provider_unreachable` row: judges quiet hours and counts the guard again without the row
//     itself, reserves the quota again in the month of the row's created_at, and sets the SAME row back
//     to `sending` with one more attempt and updated_at now (Proceed), or to `quiet_hours_deferred`
//     (QuietHoursDeferred), `storm_limited` (StormLimited) or `quota_exceeded` (QuotaExceeded).
//
// FR-041b (§5.2, R4–R7, R34): the same transaction reads the inbound route — FR-041c §6.5: of the
// project's effective configuration, its block read FOR SHARE after the project's KEY SHARE
// (phoneDeliveryConfigTx), which also gives the storm limits and the account the row records; a row
// about to send through another account than in.Provider is domain.ErrPhoneProviderChanged, nothing
// written.
// A Proceed row of a user-bound SMS of an actionable kind (phoneAckWanted) carries an open ACK code,
// minted under the number's lock unique among the number's open codes under every key — unless the
// incident the row belongs to is already acknowledged or resolved (§5.2 revision 13, phoneAckGate);
// a re-armed row keeps its code unless it collides (then it is re-minted in place) and loses it when
// the rule no longer holds; every other row has none. A Proceed reservation reports the code, the route and
// whether the subject has a ladder; the others report none of them.
//
// in.Number is required (it is hashed and masked, never stored); domain.ErrPhoneKeyMissing without
// the at-rest key; domain.ErrPhoneChannelGone when the channel or its project was deleted meanwhile
// (FR-041a review P3-4).
func (s *Store) ReservePhoneDelivery(ctx context.Context, in domain.PhoneReserveInput) (domain.PhoneReservation, error) {
	if err := validPhoneDeliveryInput(in); err != nil {
		return domain.PhoneReservation{}, err
	}
	if in.Number == "" {
		return domain.PhoneReservation{}, errors.New("store: reserve phone delivery: a number is required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.PhoneReservation{}, fmt.Errorf("store: begin reserve phone delivery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	t, err := s.preparePhoneDeliveryTx(ctx, tx, in)
	if err != nil {
		return domain.PhoneReservation{}, err
	}
	if err := lockPhoneNumberTx(ctx, tx, t.hashes); err != nil {
		return domain.PhoneReservation{}, err
	}
	// FR-041c §6.5: the project's effective configuration, its block read FOR SHARE after the
	// project's KEY SHARE and before any delivery row (phone_effective.go).
	if err := lockPhoneDeliveryProjectTx(ctx, tx, in.ProjectID); err != nil {
		return domain.PhoneReservation{}, err
	}
	cfg, err := phoneDeliveryConfigTx(ctx, tx, in.ProjectID)
	if err != nil {
		return domain.PhoneReservation{}, err
	}
	cfg.log = s.log()
	if phoneReserveStep != nil {
		phoneReserveStep(in.OutboxEventID, "config_read")
	}
	route := cfg.route
	wanted := phoneAckWanted(in, route)
	gate, err := lockPhoneDeliveryIncidentTx(ctx, tx, in, &t, wanted)
	if err != nil {
		return domain.PhoneReservation{}, err
	}
	if wanted && phoneReserveStep != nil {
		phoneReserveStep(in.OutboxEventID, "incident_locked")
	}
	res, err := reservePhoneDeliveryTx(ctx, tx, in, t, gate, cfg)
	if err != nil {
		return domain.PhoneReservation{}, err
	}
	if res.Status == domain.PhoneReservationProceed {
		res.Inbound = route
		if res.HasLadder, err = subjectHasLadderTx(ctx, tx, in, res.IncidentID); err != nil {
			return domain.PhoneReservation{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.PhoneReservation{}, fmt.Errorf("store: commit reserve phone delivery: %w", err)
	}
	return res, nil
}

// reservePhoneDeliveryTx is the reservation under the locks; gate says whether a Proceed row carries a
// code, and cfg is the project's effective configuration this transaction read: its storm limits bound
// the count, its scope is recorded on the row, and a row that would send through another account than
// the caller's provider (in.Provider) is refused with domain.ErrPhoneProviderChanged, nothing written.
func reservePhoneDeliveryTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, t phoneDeliveryTarget,
	gate phoneAckGate, cfg phoneDeliveryConfig) (domain.PhoneReservation, error) {
	// Two passes at most: the second only when a concurrent reservation of the same key — one hashed
	// under other keys, so not excluded by the number's lock — inserted between our look and our
	// insert. The INSERT waited for it to commit; the second look sees its row.
	for pass := 0; pass < 2; pass++ {
		if in.OutboxEventID != "" {
			existing, err := scanPhoneDeliveryRow(tx.QueryRow(ctx, `SELECT `+phoneDeliveryColumns+`
				  FROM phone_deliveries WHERE outbox_event_id = $1 AND channel_id = $2 FOR UPDATE`,
				in.OutboxEventID, in.ChannelID))
			if err == nil {
				if phoneReserveStep != nil {
					phoneReserveStep(in.OutboxEventID, "row_locked")
				}
				return retryPhoneDeliveryTx(ctx, tx, in, t, existing, gate, cfg)
			}
			if !noRows(err) {
				return domain.PhoneReservation{}, fmt.Errorf("store: find phone delivery: %w", err)
			}
		}
		reason, status, note, err := phoneDeliveryVerdictTx(ctx, tx, in, t, "", cfg)
		if err != nil {
			return domain.PhoneReservation{}, err
		}
		code := ""
		var held *phoneQuotaHeld
		quotaScope := ""
		if status == domain.PhoneReservationProceed {
			if err := cfg.sends(in.Provider); err != nil {
				return domain.PhoneReservation{}, err
			}
			issue, err := gate.issue(ctx, tx, t.incidentID)
			if err != nil {
				return domain.PhoneReservation{}, err
			}
			// FR-041c §6.1, §6.3: the quota last, once the code is decided — an SMS that will carry one
			// reserves its segments with it — in this month, the month the row's created_at falls in.
			// The insert's foreign-key checks are taken first (lockPhoneInsertRefsTx), so that after the
			// counters nothing is waited for.
			if err := lockPhoneInsertRefsTx(ctx, tx, in.ChannelID, t.incidentID); err != nil {
				return domain.PhoneReservation{}, err
			}
			if held, quotaScope, err = reservePhoneDeliveryQuotaTx(ctx, tx, in, cfg, issue, nil); err != nil {
				return domain.PhoneReservation{}, err
			}
			if quotaScope != "" {
				reason, status, note, issue = domain.PhoneReasonQuotaExceeded, domain.PhoneReservationQuotaExceeded,
					domain.PhoneQuotaNote(quotaScope), false
			}
			if issue {
				if code, err = mintPhoneAckCodeTx(ctx, tx, t.hashes, "", ""); err != nil {
					return domain.PhoneReservation{}, err
				}
			}
		}
		row, err := insertPhoneDeliveryTx(ctx, tx, withPhoneNote(in, note), t, reason, code, cfg.used.ScopeOrInstance(),
			held.amount())
		if noRows(err) {
			// Another reservation of the key inserted meanwhile: what this pass reserved goes back, and
			// the second pass judges the row it wrote.
			if err := held.release(ctx, tx); err != nil {
				return domain.PhoneReservation{}, err
			}
			continue
		}
		if err != nil {
			return domain.PhoneReservation{}, err
		}
		res := row.reservation(status)
		res.QuotaScope = quotaScope
		return res, nil
	}
	return domain.PhoneReservation{}, errors.New("store: reserve phone delivery: the row vanished during the reservation")
}

// retryPhoneDeliveryTx is D33's judgement of the row a redelivered event meets (locked FOR UPDATE).
// gate says whether a re-armed Proceed row carries a code (R7, §5.2 revision 13).
func retryPhoneDeliveryTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, t phoneDeliveryTarget,
	r phoneDeliveryRow, gate phoneAckGate, cfg phoneDeliveryConfig) (domain.PhoneReservation, error) {
	switch r.reason {
	case domain.PhoneReasonSending:
		if r.young {
			return domain.PhoneReservation{}, domain.ErrPhoneDeliveryInFlight
		}
		closed, err := scanPhoneDeliveryRow(tx.QueryRow(ctx, `UPDATE phone_deliveries
			   SET reason = 'outcome_unknown', updated_at = now()
			 WHERE id = $1 RETURNING `+phoneDeliveryColumns, r.id))
		if err != nil {
			return domain.PhoneReservation{}, fmt.Errorf("store: close stale phone delivery: %w", err)
		}
		return closed.reservation(domain.PhoneReservationClosedStale), nil
	case domain.PhoneReasonProviderUnreachable:
		// The row keeps an incident it already has; a monitor DOWN's lookup can only add one.
		if r.incidentID != "" {
			t.incidentID = r.incidentID
		}
		reason, status, note, err := phoneDeliveryVerdictTx(ctx, tx, in, t, r.id, cfg)
		if err != nil {
			return domain.PhoneReservation{}, err
		}
		if status == domain.PhoneReservationProceed {
			// FR-041c §6.5: this attempt goes through the account its provider was built from, or not
			// at all — the row stays provider_unreachable and the event is retried.
			if err := cfg.sends(in.Provider); err != nil {
				return domain.PhoneReservation{}, err
			}
		}
		// R7: the row keeps its code for this attempt unless the code is open on another delivery of
		// this attempt's number (the number changed, or the code was issued again meanwhile) — then it
		// is re-minted in place; a row that will not send, or no longer may carry one, loses it.
		// The row itself is excluded from the check, so its own code never blocks itself (Finish closed it
		// anyway, R8). The incident is the row's (it keeps the one it has): settled meanwhile, the row
		// loses its code (§5.2 revision 13).
		code := ""
		var held *phoneQuotaHeld
		quotaScope := ""
		if status == domain.PhoneReservationProceed {
			issue, err := gate.issue(ctx, tx, t.incidentID)
			if err != nil {
				return domain.PhoneReservation{}, err
			}
			// FR-041c §6.1: the quota last, in the month of the row's created_at (T1 review) — the
			// month its earlier attempt reserved in and gave back to, and its adjustments go to.
			if held, quotaScope, err = reservePhoneDeliveryQuotaTx(ctx, tx, in, cfg, issue, &r.createdAt); err != nil {
				return domain.PhoneReservation{}, err
			}
			if quotaScope != "" {
				reason, status, note, issue = domain.PhoneReasonQuotaExceeded, domain.PhoneReservationQuotaExceeded,
					domain.PhoneQuotaNote(quotaScope), false
			}
			if issue {
				if code, err = mintPhoneAckCodeTx(ctx, tx, t.hashes, r.ackCode, r.id); err != nil {
					return domain.PhoneReservation{}, err
				}
			}
		}
		attempt := 0
		if status == domain.PhoneReservationProceed {
			attempt = 1
		}
		in = withPhoneNote(in, note)
		// The row is this attempt's (FR-041a review P2-6): the person and the number it calls — a
		// `user` channel follows its user, retargeted or with a new number (P4) — and its notes, which
		// replace the earlier attempt's (a `no_incident_ref` of an attempt before the incident opened
		// does not outlive the attempt that linked it). The previous attempt's answer goes: this
		// attempt has none yet, and a row closed later as outcome_unknown must not show a status
		// beside it. Its callback state goes too (final review M2): the earlier attempt's
		// callback_status and duration_s, and a retry it scheduled that was not yet claimed — else
		// that no-answer retries a call this attempt may get answered, and this call's duration is
		// never written (`WHERE duration_s IS NULL`). A claimed retry keeps its retry_at beside its
		// retry_claimed_at: its child row exists. The name the earlier attempt's SMS carried goes too
		// (§5.2 revision 12): this attempt renders its own, and its finish records it. The account is
		// this attempt's too (provider_scope, PLAN L1).
		rearmed, err := scanPhoneDeliveryRow(tx.QueryRow(ctx, `UPDATE phone_deliveries
			   SET reason = $2, attempts = attempts + $3, updated_at = now(), provider_scope = $10, quota_reserved = $11,
			       provider_status = NULL, provider_code = NULL, provider_ref = NULL,
			       callback_status = NULL, duration_s = NULL, sms_subject_name = NULL,
			       retry_at = CASE WHEN retry_claimed_at IS NULL THEN NULL ELSE retry_at END,
			       incident_id = COALESCE(incident_id, NULLIF($4, '')::uuid),
			       user_id = NULLIF($8, '')::uuid,
			       number_hash = $5, number_masked = $6, notes = $7::text[],
			       ack_code = NULLIF($9::text, ''), ack_open = ($9::text <> '')
			 WHERE id = $1 RETURNING `+phoneDeliveryColumns,
			r.id, reason, attempt, t.incidentID, t.hash(), t.masked, notesOrEmpty(in.Notes), in.UserID, code,
			cfg.used.ScopeOrInstance(), held.amount()))
		if err != nil {
			return domain.PhoneReservation{}, fmt.Errorf("store: re-arm phone delivery: %w", err)
		}
		res := rearmed.reservation(status)
		res.QuotaScope = quotaScope
		return res, nil
	default:
		return r.reservation(domain.PhoneReservationExisting), nil
	}
}

// phoneAckGate decides whether a Proceed row carries an ACK code (§5.2): wanted is phoneAckWanted, and
// incidentID is the incident lockPhoneDeliveryIncidentTx locked FOR SHARE ("" for none), settled when it
// was already acknowledged or resolved. The zero gate issues no code.
type phoneAckGate struct {
	wanted     bool
	incidentID string
	settled    bool
}

// issue reports whether the row, belonging to incidentID ("" for none yet) at reservation, gets a
// code: none when it is not wanted, or when its incident is already acknowledged or resolved (§5.2
// revision 13: a repeated DOWN of an acknowledged incident, a re-sent event); a row with no incident
// yet gets one. The incident is the one the gate locked in every case the reservation can meet (see
// lockPhoneDeliveryIncidentTx); for any other the state is read without a lock — a lock taken now, with a
// delivery row held, would be the cycle the lock order exists to avoid — and the leader's catch-up
// (ClosePhoneAckCodes) closes a code a settle committed meanwhile.
func (g phoneAckGate) issue(ctx context.Context, tx pgx.Tx, incidentID string) (bool, error) {
	if !g.wanted {
		return false, nil
	}
	if incidentID == "" {
		return true, nil
	}
	if incidentID == g.incidentID {
		return !g.settled, nil
	}
	settled, err := phoneIncidentSettledTx(ctx, tx, incidentID, "")
	return !settled, err
}

// phoneIncidentSettledTx reports whether the incident is acknowledged or resolved, read with lock (""
// or " FOR SHARE"); false for an incident that no longer exists.
func phoneIncidentSettledTx(ctx context.Context, tx pgx.Tx, incidentID, lock string) (bool, error) {
	var settled bool
	err := tx.QueryRow(ctx, `SELECT status = 'resolved' OR acknowledged_at IS NOT NULL
		  FROM incidents WHERE id = $1`+lock, incidentID).Scan(&settled)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: read the phone delivery's incident: %w", err)
	}
	return settled, nil
}

// phoneReserveStep is a test-only seam: called with the event's id and the step the reservation
// reached ("config_read": the project's KEY SHARE and its block's FOR SHARE are held, on every path;
// "incident_locked": the ACK gate holds its locks, no delivery row written yet). nil in
// production. It is a package variable, so a test that sets it must not run in parallel (no
// t.Parallel()) with any other test that reserves a delivery.
var phoneReserveStep func(eventID, step string)

// lockPhoneDeliveryIncidentTx takes, after the number's lock and BEFORE any delivery row is locked or
// written, the locks on what the row will name, and judges the incident as it is once they are granted.
// It returns the gate of an SMS that may carry a code (wanted, §5.2 revision 13); t.incidentID is
// cleared when the incident D32's lookup found is no incident after all (below).
//
// The incident is the one the event's existing row names (a re-arm keeps it), else the one the
// reservation found or carries (t.incidentID). The existing row is read without a lock here; under the
// monitor's lock (a DOWN), or for one event carrying one incident (every other alert), what it names
// cannot change before the reservation locks it, except by the incident's deletion (phoneAckGate.issue).
// The references are locked — FOR KEY SHARE on the project, then on the channel, then FOR SHARE on the
// incident (lockPhoneReferencesTx, as the voice retry's claim takes them) — when:
//
//   - the SMS may carry a code (wanted): the gate. The lock is what makes the decision hold against an
//     acknowledgement or a resolve committing concurrently. Both lock the incident FOR NO KEY UPDATE,
//     write it, and then close its codes, locking delivery rows in id order
//     (closeIncidentAckCodesLockingTx); FOR SHARE conflicts with that lock. Either the writer holds it
//     first — the reservation waits, holding only advisory locks (the monitor's, the number's) and two
//     key-share locks that no acknowledge or resolve path conflicts with, and then reads the incident as
//     the writer committed it: settled, no code — or the reservation holds it first, and the writer
//     waits for the reservation to commit. An acknowledgement and an incident update run at READ
//     COMMITTED: their close, a statement that starts after that commit, sees the new row and closes
//     its code. A service resolve (resolveServiceIncidentTx) runs inside the evaluator's REPEATABLE READ
//     transaction, whose snapshot predates the wait: its close does not see the new row, and the code
//     stays open until the leader's catch-up (ClosePhoneAckCodes) closes it — the window
//     closeIncidentAckCodesDeferrableTx already accepts. No serialization failure is added: FOR SHARE
//     does not modify the incident;
//   - the incident is the one D32's lookup found for a monitor DOWN (t.lookedUp): D32 revision 14 judges
//     it as it is once its row lock is granted. The lookup read it open, but its resolve may have been
//     committing; FOR SHARE waits for that resolve, and a resolved incident — or one deleted meanwhile —
//     is then no incident for the row: it is written unattached, and with its code when it may carry
//     one (a row without an incident gets one). The lock is held to the commit, so a resolve that starts
//     later waits for the row and its close sees it;
//   - the event already has a row that names no incident and is about to name this one (a re-arm, or
//     RecordUnsentPhoneDelivery settling a provider_unreachable row): that write is a foreign-key check
//     on the incident made while the row is locked (§14 second pass, the note on a re-armed row). A
//     delete of the project locks the project, cascades into the incident and then into the delivery
//     rows; a row locked first and the incident asked for after is the opposite order — 40P01. With the
//     references taken first the delete waits for the reservation at the project, or the reservation
//     waits for the delete there and then finds its channel gone.
//
// The order is the one a delete cascades in, from the top. A delete of the project or of its
// organization locks the project row and then cascades into the incident; were the incident locked
// first, the insert's foreign-key check on the project would wait for the delete while the delete's
// cascade waited for the incident — 40P01. Taken in this order, the delete waits for the reservation to
// commit and then cascades through its row; an acknowledgement or a resolve takes the incident and then
// delivery rows, the reservation's own order. A row that names no incident (a burn alert, a DOWN before
// its incident opens) and a new row of an event carrying its incident with no code to issue (a call, a
// number channel's row, a recovery) take no lock here — only the unlocked read of the event's row; a
// project without phones never reaches here.
func lockPhoneDeliveryIncidentTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput,
	t *phoneDeliveryTarget, wanted bool) (phoneAckGate, error) {
	g := phoneAckGate{wanted: wanted}
	rowIncident, rowExists := "", false
	if in.OutboxEventID != "" {
		err := tx.QueryRow(ctx, `SELECT COALESCE(incident_id::text, '') FROM phone_deliveries
			 WHERE outbox_event_id = $1 AND channel_id = $2`, in.OutboxEventID, in.ChannelID).Scan(&rowIncident)
		switch {
		case err == nil:
			rowExists = true
		case !noRows(err):
			return g, fmt.Errorf("store: find phone delivery's incident: %w", err)
		}
	}
	// writes: the reservation is about to write id into the row — a new row, or one that names none.
	id, writes := t.incidentID, true
	if rowIncident != "" {
		id, writes = rowIncident, false
	}
	if id == "" || !(wanted || (writes && (t.lookedUp || rowExists))) {
		return g, nil
	}
	// A reference that is gone is left to the insert: a project or a channel deleted meanwhile is
	// domain.ErrPhoneChannelGone there; an incident deleted meanwhile reads as not settled, as it did
	// before the lock, and a looked-up one as no incident.
	if _, err := lockPhoneReferencesTx(ctx, tx, in.ProjectID, in.ChannelID, id); err != nil {
		return g, err
	}
	var resolved, acknowledged bool
	err := tx.QueryRow(ctx, `SELECT status = 'resolved', acknowledged_at IS NOT NULL FROM incidents WHERE id = $1`,
		id).Scan(&resolved, &acknowledged)
	gone := noRows(err)
	if err != nil && !gone {
		return g, fmt.Errorf("store: read the phone delivery's incident: %w", err)
	}
	if writes && t.lookedUp && (gone || resolved) {
		t.incidentID, t.lookedUp = "", false
		return g, nil
	}
	g.incidentID, g.settled = id, resolved || acknowledged
	return g, nil
}

// lockPhoneReferencesTx takes FOR KEY SHARE on the project and the channel, and FOR SHARE on the
// incident ("" for none), that a delivery row will name, before any delivery row is locked or written.
// Its callers: the reservation and RecordUnsentPhoneDelivery (lockPhoneDeliveryIncidentTx), the voice
// retry's claim (phone_retry.go), and a phone's acknowledgement or snooze (lockPhoneActionTenantTx,
// phone_actions.go: the project only, after its organisation, before the incident). Reports false
// when one of them is gone (the locks taken up to it are kept).
func lockPhoneReferencesTx(ctx context.Context, tx pgx.Tx, projectID, channelID, incidentID string) (bool, error) {
	// One statement each, so the order is the order written: the project, the channel, the incident —
	// a cascade's order from the top.
	refs := []struct{ table, id, mode string }{
		{"projects", projectID, "KEY SHARE"},
		{"notification_channels", channelID, "KEY SHARE"},
		{"incidents", incidentID, "SHARE"},
	}
	for _, r := range refs {
		if r.id == "" {
			continue
		}
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM `+r.table+` WHERE id = $1 FOR `+r.mode, r.id).Scan(&one)
		if noRows(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("store: lock the phone delivery's references: %w", err)
		}
	}
	return true, nil
}

// insertPhoneDeliveryTx inserts the row with reason, the account scope (provider_scope, PLAN L1) and,
// when ackCode is not "", that code open; pgx.ErrNoRows when the (event, channel) key is already taken
// (ON CONFLICT DO NOTHING).
func insertPhoneDeliveryTx(ctx context.Context, tx pgx.Tx, in domain.PhoneReserveInput, t phoneDeliveryTarget,
	reason, ackCode, scope string, quotaReserved *int) (phoneDeliveryRow, error) {
	var seq *int64
	if in.MonitorSeq > 0 {
		seq = &in.MonitorSeq
	}
	row, err := scanPhoneDeliveryRow(tx.QueryRow(ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, incident_id, monitor_id, monitor_seq, service_id, user_id,
		     number_hash, number_masked, kind, alert_kind, reason, notes, service_state, escalation_step,
		     ack_code, ack_open, provider_scope, quota_reserved)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, $6,
		        NULLIF($7, '')::uuid, NULLIF($8, '')::uuid, $9, NULLIF($10, ''), $11, $12, $13, $14, $15, $16,
		        NULLIF($17::text, ''), ($17::text <> ''), $18, $19)
		ON CONFLICT (outbox_event_id, channel_id) WHERE outbox_event_id IS NOT NULL DO NOTHING
		RETURNING `+phoneDeliveryColumns,
		in.ProjectID, in.ChannelID, in.OutboxEventID, t.incidentID, in.MonitorID, seq, in.ServiceID, in.UserID,
		t.hash(), t.masked, string(in.Kind), in.AlertKind, reason, notesOrEmpty(in.Notes),
		phoneServiceState(in), phoneEscalationStep(in), ackCode, scope, quotaReserved))
	if isPhoneChannelGone(err) {
		return row, domain.ErrPhoneChannelGone
	}
	if err != nil && !noRows(err) {
		return row, fmt.Errorf("store: insert phone delivery: %w", err)
	}
	return row, err
}

// isPhoneChannelGone reports a delivery row refused because its channel or its project no longer
// exists — deleted after the delivery read its targets (FR-041a review P3-4). Not the incident's key:
// that one is ON DELETE SET NULL and is looked up again by the retry.
func isPhoneChannelGone(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" &&
		(pgErr.ConstraintName == "phone_deliveries_channel_id_fkey" || pgErr.ConstraintName == "phone_deliveries_project_id_fkey")
}

func notesOrEmpty(notes []string) []string {
	if notes == nil {
		return []string{}
	}
	return notes
}

// RecordUnsentPhoneDelivery writes the final row of a channel that is not a route at send (§4.5
// "when a row is written"): `not_deliverable` (the cause in in.Notes), `telephony_disabled` or
// `voice_unsupported_by_provider`. No storm count and no number lock — nothing is sent. in.Number is
// optional (R9: a user without a verified number has none to record). A monitor DOWN takes D32's
// lock and incident like a reservation, so the row joins its incident either way.
//
// Idempotent on (OutboxEventID, ChannelID): an existing final or `sending` row is left alone, and a
// `provider_unreachable` row of an earlier attempt is settled with this reason rather than left
// retryable for ever — with this attempt's person, number and notes, and without the earlier
// attempt's provider answer (FR-041a review P2-6), and without a code (§5.2: an unsent row carries none;
// the earlier attempt's was closed by Finish and is cleared). Reports whether a row was written, and
// the reason the event's row for the channel has afterwards — this one, or the existing row's: a
// retry that meets an earlier `sent` row learns that the person was reached (D20). A channel — or
// project — deleted meanwhile is domain.ErrPhoneChannelGone (FR-041a review P3-4).
func (s *Store) RecordUnsentPhoneDelivery(ctx context.Context, in domain.PhoneReserveInput, reason string) (wrote bool, rowReason string, err error) {
	switch reason {
	case domain.PhoneReasonNotDeliverable, domain.PhoneReasonTelephonyDisabled, domain.PhoneReasonVoiceUnsupportedByProvider:
	default:
		return false, "", fmt.Errorf("store: record unsent phone delivery: %q is not a reason for an unsent delivery", reason)
	}
	if err := validPhoneDeliveryInput(in); err != nil {
		return false, "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, "", fmt.Errorf("store: begin record unsent phone delivery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	t, err := s.preparePhoneDeliveryTx(ctx, tx, in)
	if err != nil {
		return false, "", err
	}
	// The references before the row (lockPhoneDeliveryIncidentTx): the ON CONFLICT below locks an
	// existing row and may then name the incident in it. No code: an unsent row carries none.
	if _, err := lockPhoneDeliveryIncidentTx(ctx, tx, in, &t, false); err != nil {
		return false, "", err
	}
	var seq *int64
	if in.MonitorSeq > 0 {
		seq = &in.MonitorSeq
	}
	tag, err := tx.Exec(ctx, `INSERT INTO phone_deliveries
		    (project_id, channel_id, outbox_event_id, incident_id, monitor_id, monitor_seq, service_id, user_id,
		     number_hash, number_masked, kind, alert_kind, reason, notes, service_state, escalation_step)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, $6,
		        NULLIF($7, '')::uuid, NULLIF($8, '')::uuid, $9, NULLIF($10, ''), $11, $12, $13, $14, $15, $16)
		ON CONFLICT (outbox_event_id, channel_id) WHERE outbox_event_id IS NOT NULL DO UPDATE
		   SET reason = EXCLUDED.reason, updated_at = now(),
		       incident_id = COALESCE(phone_deliveries.incident_id, EXCLUDED.incident_id),
		       user_id = EXCLUDED.user_id, number_hash = EXCLUDED.number_hash,
		       number_masked = EXCLUDED.number_masked, notes = EXCLUDED.notes,
		       provider_status = NULL, provider_code = NULL, provider_ref = NULL,
		       ack_code = NULL, ack_open = false
		 WHERE phone_deliveries.reason = 'provider_unreachable'`,
		in.ProjectID, in.ChannelID, in.OutboxEventID, t.incidentID, in.MonitorID, seq, in.ServiceID, in.UserID,
		t.hash(), t.masked, string(in.Kind), in.AlertKind, reason, notesOrEmpty(in.Notes),
		phoneServiceState(in), phoneEscalationStep(in))
	if isPhoneChannelGone(err) {
		return false, "", domain.ErrPhoneChannelGone
	}
	if err != nil {
		return false, "", fmt.Errorf("store: record unsent phone delivery: %w", err)
	}
	wrote, rowReason = tag.RowsAffected() == 1, reason
	if !wrote {
		err := tx.QueryRow(ctx, `SELECT reason FROM phone_deliveries
			 WHERE outbox_event_id = $1::uuid AND channel_id = $2`, in.OutboxEventID, in.ChannelID).Scan(&rowReason)
		if noRows(err) {
			// The row the INSERT met is gone: its channel was deleted, and the cascade took it.
			return false, "", domain.ErrPhoneChannelGone
		}
		if err != nil {
			return false, "", fmt.Errorf("store: read the existing phone delivery: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", fmt.Errorf("store: commit record unsent phone delivery: %w", err)
	}
	return wrote, rowReason, nil
}

// FinishPhoneDelivery stores the provider's answer on a reserved row: `sent`, `provider_unreachable`
// or `provider_rejected`, the HTTP status (0 → NULL), the code and reference ("" → NULL: the column
// refuses an empty code, and a 2xx or a transport failure has none), the segments, and out.Notes
// appended. Only a `sending` row is finished: ErrNotFound when the id names no such row (unknown, or
// already closed — by a retry or the leader's pass — as `outcome_unknown`), which also matches
// domain.ErrPhoneDeliveryClosed for a caller that cannot import this package (notify).
//
// FR-041c §6.1: in one transaction, the row and then its quota counters — `provider_rejected` and
// `provider_unreachable` give back what the row holds (quota_reserved), in the month of its created_at
// and the scopes of its provider_scope; a `sent` SMS keeps the segments it was sent in. A row that
// reserved nothing gives nothing back.
//
// The row's ACK code (R8): `sent` leaves it open; `provider_unreachable` closes it and keeps it for the
// re-arm, which reopens it (R7); `provider_rejected` clears it — the message was refused, so its `ack`
// is none. An undelivered code is never among the open ones a reply lists.
//
// out.Subject, the name the coded SMS carried (§5.2 revision 12), is recorded for the replies to name;
// "" records nothing, and so does a name longer than any SMS can carry — the provider's answer is
// never lost to a name the column would refuse.
func (s *Store) FinishPhoneDelivery(ctx context.Context, id string, out domain.PhoneOutcome) error {
	switch out.Reason {
	case domain.PhoneReasonSent, domain.PhoneReasonProviderUnreachable, domain.PhoneReasonProviderRejected:
	default:
		return fmt.Errorf("store: finish phone delivery: %q is not a provider outcome", out.Reason)
	}
	subject := out.Subject
	if utf8.RuneCountInString(subject) > domain.PhoneSMSSubjectMaxRunes {
		subject = ""
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin finish phone delivery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// FR-041c §6.1: the row first, then its counters (the quotas' lock order). What the row holds goes
	// back when the provider rejected it or was not reached; a sent SMS keeps the segments it was sent
	// in — its reservation corrected to them, unconditionally (the probe it reserved by is the longest
	// the message can be). A row that reserved nothing (quota_reserved NULL) gives nothing back.
	var (
		kind, projectID, scope string
		createdAt              time.Time
		reserved               *int
	)
	err = tx.QueryRow(ctx, `SELECT kind, project_id::text, provider_scope, created_at, quota_reserved
		  FROM phone_deliveries WHERE id = $1 AND reason = 'sending' FOR UPDATE`, id).
		Scan(&kind, &projectID, &scope, &createdAt, &reserved)
	if noRows(err) {
		return fmt.Errorf("store: finish phone delivery %s: no sending row: %w (%w)", id, ErrNotFound, domain.ErrPhoneDeliveryClosed)
	}
	if err != nil {
		return fmt.Errorf("store: finish phone delivery: %w", err)
	}
	keep, delta := reserved, 0
	if reserved != nil {
		switch {
		case out.Reason != domain.PhoneReasonSent:
			keep, delta = nil, -*reserved
		case kind == string(domain.ChannelSMS) && out.Segments > 0 && out.Segments != *reserved:
			n := out.Segments
			keep, delta = &n, n-*reserved
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE phone_deliveries
		   SET reason = $2, provider_status = NULLIF($3, 0), provider_code = NULLIF($4, ''),
		       provider_ref = NULLIF($5, ''), segments = $6, notes = `+mergePhoneNotesSQL("$7")+`,
		       updated_at = now(),
		       ack_code = CASE WHEN $2 = 'provider_rejected' THEN NULL ELSE ack_code END,
		       ack_open = ack_open AND $2 = 'sent',
		       sms_subject_name = CASE WHEN kind = 'sms' THEN NULLIF($8::text, '') END,
		       quota_reserved = $9
		 WHERE id = $1`,
		id, out.Reason, out.HTTPStatus, out.Code, out.Ref, out.Segments, notesOrEmpty(out.Notes), subject, keep); err != nil {
		return fmt.Errorf("store: finish phone delivery: %w", err)
	}
	if delta != 0 {
		month, err := phoneQuotaMonthTx(ctx, tx, &createdAt)
		if err != nil {
			return err
		}
		if err := adjustPhoneQuotaTx(ctx, tx, rowQuotaScopes(projectID, scope), domain.PhoneQuotaKindOf(domain.ChannelType(kind)),
			delta, month); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit finish phone delivery: %w", err)
	}
	return nil
}

// ClosedPhoneDelivery is a row CloseStalePhoneDeliveries closed, as the leader counts it in
// cerbix_phone_deliveries_total (P7): its channel kind, and the provider in force when it was closed
// ("" when none is stored) — the label a retry that closes a stale row gives it too: the provider of
// the account the row went through (FR-041c, PLAN L1) — the project's own block's for a
// `provider_scope = 'project'` row (none when the block was removed since), else the instance's.
type ClosedPhoneDelivery struct {
	Kind     domain.ChannelType
	Provider string
}

// CloseStalePhoneDeliveries is the leader's pass of D33: every `sending` row whose updated_at is
// older than domain.PhoneDeliveryStaleAfter becomes `outcome_unknown` — the rows no retry comes back
// to. updated_at, not created_at: a row re-armed for its fourth attempt is older than that by its
// creation and has a call in flight. Returns one entry per row closed.
//
// A row another transaction holds is skipped (FR-041a review P1-3): it is being finished by its
// delivery, re-armed by a retry or deleted by a cascade, and if it is still stale the next pass, 15 s
// later, closes it. Nothing in D33 needs the pass to wait, and a pass that never waits cannot deadlock.
//
// outcome_unknown is handed to the channel's fallback (FR-041c §6.3, owner answer O2), but not from
// here: the pass stays one statement that never waits and posts nothing. A row of an event an outbox
// attempt will come back to is handed by that attempt, with the event's other rows, in one message; any
// other — a voice retry's, a dead-lettered or delivered event's — is taken by the leader's fallback
// sweep (DuePhoneFallbacks) once domain.PhoneFallbackSweepMargin has passed since this pass closed it.
// The claim on the row's fallback is what keeps the two from both posting.
func (s *Store) CloseStalePhoneDeliveries(ctx context.Context) ([]ClosedPhoneDelivery, error) {
	rows, err := s.pool.Query(ctx, `WITH stale AS (
		    SELECT id FROM phone_deliveries
		     WHERE reason = 'sending' AND updated_at < now() - make_interval(secs => `+phoneStaleSecsSQL+`)
		     ORDER BY id FOR UPDATE SKIP LOCKED)
		UPDATE phone_deliveries d SET reason = 'outcome_unknown', updated_at = now()
		  FROM stale WHERE d.id = stale.id
		RETURNING d.kind, COALESCE(CASE WHEN d.provider_scope = 'project'
		        THEN (SELECT pt.provider FROM project_telephony pt WHERE pt.project_id = d.project_id)
		        ELSE (SELECT ts.telephony_provider FROM instance_settings ts WHERE ts.id) END, '')`)
	if err != nil {
		return nil, fmt.Errorf("store: close stale phone deliveries: %w", err)
	}
	defer rows.Close()
	var out []ClosedPhoneDelivery
	for rows.Next() {
		var c ClosedPhoneDelivery
		if err := rows.Scan(&c.Kind, &c.Provider); err != nil {
			return nil, fmt.Errorf("store: scan closed phone delivery: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: close stale phone deliveries: %w", err)
	}
	return out, nil
}

// phonePurgeBatch is how many rows one statement of PurgePhoneDeliveries deletes.
var phonePurgeBatch = 1000

// PurgePhoneDeliveries deletes delivery rows created more than olderThan ago (§8: kept 90 days); a
// non-positive olderThan is 90 days. Returns the number deleted. Leader tick.
//
// It deletes in batches of phonePurgeBatch, each its own statement, so no single statement holds the
// locks of a whole day's rows; and it skips a row another transaction holds (FR-041a review P1-3),
// which the next day's purge takes. It stops at the first batch that deletes nothing.
func (s *Store) PurgePhoneDeliveries(ctx context.Context, olderThan time.Duration) (int, error) {
	secs := int(olderThan.Seconds())
	if secs <= 0 {
		secs = 90 * 24 * 3600
	}
	total := 0
	for {
		tag, err := s.pool.Exec(ctx, `DELETE FROM phone_deliveries WHERE id IN (
			    SELECT id FROM phone_deliveries
			     WHERE created_at < now() - make_interval(secs => $1)
			     LIMIT $2 FOR UPDATE SKIP LOCKED)`, secs, phonePurgeBatch)
		if err != nil {
			return total, fmt.Errorf("store: purge phone deliveries: %w", err)
		}
		n := int(tag.RowsAffected())
		total += n
		if n == 0 {
			return total, nil
		}
	}
}

// PurgePhoneVerifications deletes verification codes created more than olderThan ago (R6: the send
// limits look back 24 hours, so nothing older counts); a non-positive olderThan is 24 hours. Returns
// the number deleted. Leader tick.
func (s *Store) PurgePhoneVerifications(ctx context.Context, olderThan time.Duration) (int, error) {
	secs := int(olderThan.Seconds())
	if secs <= 0 {
		secs = 24 * 3600
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM phone_verifications WHERE created_at < now() - make_interval(secs => $1)`, secs)
	if err != nil {
		return 0, fmt.Errorf("store: purge phone verifications: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// attachMonitorPhoneDeliveriesTx is the opener's half of D32, run by the transaction that opens a
// monitor's auto-incident after it took lockPhoneMonitorTx and inserted the incident — or found it
// already open and raised its monitor_seq (raiseMonitorAutoIncidentTx): the monitor's
// DOWN rows of THIS outage — no incident yet, and the monitor_seq of the monitor's current
// state_sequence — join the incident. A row of an earlier outage (an older seq) and a burn alert stay
// out. updated_at is not touched: it times a `sending` row's call (D33), and an attachment is not one.
func attachMonitorPhoneDeliveriesTx(ctx context.Context, tx pgx.Tx, incidentID, monitorID string) error {
	// The rows are locked in id order first (only them: never the monitor's row, which every check
	// result updates), as the leader's sweep locks its rows, so the two cannot deadlock.
	if _, err := tx.Exec(ctx, `WITH outage AS (
		    SELECT d.id FROM phone_deliveries d JOIN monitors m ON m.id = d.monitor_id
		     WHERE m.id = $2 AND d.incident_id IS NULL
		       AND d.alert_kind = '`+domain.PhoneAlertMonitorDown+`' AND d.monitor_seq = m.state_sequence
		     ORDER BY d.id FOR UPDATE OF d)
		UPDATE phone_deliveries d SET incident_id = $1
		  FROM outage WHERE d.id = outage.id`,
		incidentID, monitorID); err != nil {
		return fmt.Errorf("store: attach phone deliveries to incident: %w", err)
	}
	return nil
}

// raiseMonitorAutoIncidentTx is the opener's half of D32 when the monitor's auto-incident is already
// open (revision 14): a monitor disabled and enabled again while failing, an earlier outage whose
// resolve never happened. The caller — the transaction that would open the monitor's auto-incident —
// holds lockPhoneMonitorTx. The open incident goes on covering the monitor's current outage: its
// monitor_seq is raised to the monitor's current state_sequence, and the rows of that number are
// attached (attachMonitorPhoneDeliveriesTx), as the opening of a new incident attaches them. Without it
// the rows of such an outage would never find the one incident there is, and their codes would outlive
// its acknowledgement. Reports whether an open incident was found (then the caller opens none).
//
// The number only rises: it is not written when it already is the current one (the same outage's
// opener again), so that opener writes nothing. An incident without a number — opened before the
// column existed — keeps none: §8 keeps NULL for such an incident, which attaches every outage's DOWN
// row at reservation as before revision 14 and closes unattached codes by revision 12's time bound; a
// number written now would narrow both. Its rows of the current outage are still attached, which is
// what its reservation would have done.
//
// The incident is found by an unlocked read and judged again once its lock is granted (D32 revision
// 14: an incident is judged as it is once its lock is granted). One resolved while the opener waited
// — by hand, or by the reconciler's late resolve of the previous outage — or gone is not raised: the
// function reports none found, and the caller opens a new incident, whose insert gives it the current
// state_sequence and attaches the outage's rows. The re-read takes the lock whatever the incident's
// number, NULL and the current one included.
//
// Locks, in a delete's cascade order from the top, as the opening's insert takes them through its
// foreign-key checks: FOR KEY SHARE on the incident's project first, then FOR KEY SHARE on the
// monitor, then the incident (FOR NO KEY UPDATE, taken by the re-read and held by the UPDATE), then
// the rows in id order. A delete of the project, or of the monitor, then waits for this transaction at
// the project or the monitor rather than holding the incident while it waits for a row this
// transaction holds, or for the monitor the insert of a new incident asks for when the one found was
// resolved meanwhile; the insert's own foreign-key checks find both locks held. An acknowledgement or
// a resolve of the incident takes it, then its rows: the same order. Every reservation of the
// monitor's DOWN waits for the monitor's lock first. The raise conflicts with an acknowledgement or a
// resolve holding the incident, so their close reads the number as it is before or after the raise,
// never between (closeIncidentAckCodesLockingTx).
func raiseMonitorAutoIncidentTx(ctx context.Context, tx pgx.Tx, monitorID string) (bool, error) {
	var id, projectID string
	err := tx.QueryRow(ctx, `SELECT id::text, project_id::text `+openMonitorAutoIncidentFrom, monitorID).Scan(&id, &projectID)
	if noRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: find the open auto-incident: %w", err)
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
	if noRows(err) {
		// Deleted meanwhile, its incident with it: the opening's insert reports the project gone.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock the open auto-incident's project: %w", err)
	}
	// The monitor next, before its incident, as a delete of the monitor takes them (the monitor, then
	// its incidents through ON DELETE SET NULL): an opener that judges the incident resolved goes on to
	// insert a new one, whose foreign-key check asks for the monitor while the old incident's lock is
	// held. KEY SHARE does not conflict with a check result's update of the row.
	err = tx.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR KEY SHARE`, monitorID).Scan(&one)
	if noRows(err) {
		// Deleted meanwhile: the opening's insert reports the monitor gone.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock the open auto-incident's monitor: %w", err)
	}
	// The lookup above is unlocked: the incident is judged again as it is once its lock is granted. A
	// resolve that was committing when it was found has committed by now, and a resolved incident — or
	// one gone, or no longer the monitor's open auto-incident — is not raised: the caller opens a new
	// one, which takes the current outage's rows. Taken whatever the incident's number, so an incident
	// without one, or already of the current outage, is judged the same way.
	var stillOpen bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(monitor_id = $2::uuid AND `+autoIncidentSQL+` AND `+incidentUnresolvedSQL+`, false)
		  FROM incidents WHERE id = $1 FOR NO KEY UPDATE`, id, monitorID).Scan(&stillOpen)
	if noRows(err) || err == nil && !stillOpen {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock the open auto-incident: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE incidents i SET monitor_seq = m.state_sequence
		  FROM monitors m
		 WHERE i.id = $1 AND m.id = $2 AND i.monitor_seq < m.state_sequence`, id, monitorID); err != nil {
		return false, fmt.Errorf("store: raise the open auto-incident's monitor_seq: %w", err)
	}
	if err := attachMonitorPhoneDeliveriesTx(ctx, tx, id, monitorID); err != nil {
		return false, err
	}
	return true, nil
}
