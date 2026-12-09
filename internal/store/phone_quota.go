package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// The monthly phone quotas (FR-041c §6.1, P13, O3, O4): one `phone_quota_usage` row per (scope,
// month, kind), reserved with one conditional UPDATE before the provider is called.
//
// Locks. The counter rows are ALWAYS the last rows a transaction locks, and within it the project's
// row before the instance's — a reservation (after its delivery row, or before inserting a new one), a
// voice retry's claim (after its parent), a finish's give-back and a callback's adjustment (after their
// own row), a verification code (after its subject's, requester's and number's advisory locks and the
// row that owns the number: a person's user_phones row, or a fixed-number channel's row — which comes
// after its project's row FOR KEY SHARE, SendChannelVerificationCode), a test SMS and a reply (nothing
// before), a save that changes a limit (after everything else it locks and writes, its audit row included;
// rejudgePhoneQuotaTx), a warning's claim (nothing before, nothing after: it only reads once it holds
// its counter). A transaction that locks several projects' counters — the instance's save of the
// per-project pair — takes them in scope_id order, and every project's before the instance's. No
// transaction locks counters of two months. So no transaction holding a counter ever waits for a lock
// another counter-holder takes after its counters: the only things after them are the insert of a NEW
// delivery row — which nothing else can hold, save a concurrent insert of the same (event, channel),
// which would have had to pass the same project's counter first — and the commit.
//
// Limits. Whatever reserves — a reservation and a voice retry's claim (phoneDeliveryConfigTx), a code, a
// test SMS and a reply (chargePhoneQuotaTx), the record of a refusal whose transaction rolled back —
// holds the limits it judged by until its commit: the instance's settings FOR KEY SHARE and the
// project's block FOR SHARE, before its counters (code review 2, P2-2) — and the project's row FOR KEY
// SHARE before both, as whoever locks a project's block has the project's row first (FR-041c §14,
// code review 2 of the backend): a reservation's lockPhoneDeliveryProjectTx, a retry claim's
// lockPhoneReferencesTx, everything else's lockPhoneQuotaLimitsTx — and a code of a fixed-number
// channel before the channel's row, which a deletion of the project also cascades into. Every writer
// of a limit takes the instance's settings FOR UPDATE and judges the counters anew after it
// (rejudgePhoneQuotaTx), so a refusal under an old limit is either judged by that save or never
// written after it.
//
// The instance's counter row is a hot row: every delivery through the instance's provider holds it
// from its reservation to its commit. The reservation keeps that span short — after the counters come
// only the code's mint, the insert and the ladder's read.
//
// A refusal is the UPDATE that matched no row (`used + n <= limit` false at the row's newest version:
// PostgreSQL re-checks the predicate after waiting for a concurrent reservation, so N parallel
// reservations of the last unit produce one success, P13). It records the scope's first refusal of the
// month (refused_at, O4) — the 100 % warning's other trigger.

// phoneQuotaScope is one counter a reservation goes through: its scope, its id and the limit in force
// (nil: no limit — usage is still counted, §6.1).
type phoneQuotaScope struct {
	kind  string // domain.PhoneQuotaScopeProject or domain.PhoneQuotaScopeInstance
	id    string
	limit *int
}

// phoneQuotaLimits are the limits a project's messages meet (§6.1, §6.5): its own — its block's pair,
// or the instance's per-project pair when it has no block — and the instance's own pair; ownBlock says
// whether the project sends through its own account.
type phoneQuotaLimits struct {
	project, instance domain.TelephonyQuotaLimits
	ownBlock          bool
}

// quotaLimitOf is the pair's limit of kind.
func quotaLimitOf(l domain.TelephonyQuotaLimits, kind string) *int {
	if kind == domain.PhoneQuotaCallMinutes {
		return l.CallMinutes
	}
	return l.SMSSegments
}

// scopes are the counters of a message of kind for projectID ("" for none) and, when instance, the
// instance's — the project's first.
func (l phoneQuotaLimits) scopes(projectID string, instance bool, kind string) []phoneQuotaScope {
	var out []phoneQuotaScope
	if projectID != "" {
		out = append(out, phoneQuotaScope{kind: domain.PhoneQuotaScopeProject, id: projectID, limit: quotaLimitOf(l.project, kind)})
	}
	if instance {
		out = append(out, phoneQuotaScope{kind: domain.PhoneQuotaScopeInstance, id: domain.PhoneQuotaInstanceScopeID,
			limit: quotaLimitOf(l.instance, kind)})
	}
	return out
}

// rowQuotaScopes are the counters a delivery row reserved in (PLAN L1): its project's and, through the
// instance's provider, the instance's. A give-back and an adjustment need no limit.
func rowQuotaScopes(projectID, providerScope string) []phoneQuotaScope {
	return phoneQuotaLimits{}.scopes(projectID, providerScope != domain.PhoneProviderScopeProject, "")
}

// queryer is what a read runs on: a transaction or the pool.
type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readInstanceTelephonyDoc is the instance's telephony group as stored (no secret opened): the defaults
// for a group never saved, whose storm limits are read as they stand (§6.2).
func readInstanceTelephonyDoc(ctx context.Context, q queryer) (domain.TelephonySettings, error) {
	inst := domain.DefaultTelephonySettings()
	var raw []byte
	err := q.QueryRow(ctx, `SELECT telephony FROM instance_settings WHERE id = true`).Scan(&raw)
	if err != nil && !noRows(err) {
		return inst, fmt.Errorf("store: read telephony: %w", err)
	}
	if len(raw) > 0 {
		var stored domain.TelephonySettings
		if err := json.Unmarshal(raw, &stored); err != nil {
			return inst, fmt.Errorf("store: decode telephony: %w", err)
		}
		if stored.Configured {
			inst = stored
		} else {
			inst.Storm = stored.Storm
		}
	}
	return inst, nil
}

// decodeProjectBlockDoc decodes a project block's stored document (no secret opened).
func decodeProjectBlockDoc(raw []byte) (*domain.ProjectTelephony, error) {
	var b domain.ProjectTelephony
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("store: decode the project's telephony: %w", err)
	}
	return &b, nil
}

// quotaLimitsFor is the limits of a project from the instance's group and its block (nil: none).
func quotaLimitsFor(inst domain.TelephonySettings, block *domain.ProjectTelephony) phoneQuotaLimits {
	l := phoneQuotaLimits{instance: domain.TelephonyQuotaLimits{SMSSegments: inst.QuotaSMSSegments, CallMinutes: inst.QuotaCallMinutes}}
	if block != nil {
		l.ownBlock = true
		l.project = domain.TelephonyQuotaLimits{SMSSegments: block.QuotaSMSSegments, CallMinutes: block.QuotaCallMinutes}
	} else {
		l.project = domain.TelephonyQuotaLimits{SMSSegments: inst.ProjectQuotaSMSSegments, CallMinutes: inst.ProjectQuotaCallMinutes}
	}
	return l
}

// phoneQuotaLimitsTx reads the limits of projectID ("" for none) in q, without a lock: the instance's
// group and the project's block as stored now.
func phoneQuotaLimitsTx(ctx context.Context, q queryer, projectID string) (phoneQuotaLimits, error) {
	inst, err := readInstanceTelephonyDoc(ctx, q)
	if err != nil {
		return phoneQuotaLimits{}, err
	}
	var block *domain.ProjectTelephony
	// A malformed id has no block, decided before the query: its 22P02 would abort a caller's
	// transaction (lockPhoneQuotaLimitsTx's).
	if projectID != "" && pgUUIDText(projectID) {
		var raw []byte
		err := q.QueryRow(ctx, `SELECT telephony FROM project_telephony WHERE project_id = $1`, projectID).Scan(&raw)
		switch {
		case err == nil:
			if block, err = decodeProjectBlockDoc(raw); err != nil {
				return phoneQuotaLimits{}, err
			}
		case noRows(err) || isInvalidTextRepresentation(err):
		default:
			return phoneQuotaLimits{}, fmt.Errorf("store: read the project's telephony: %w", err)
		}
	}
	return quotaLimitsFor(inst, block), nil
}

// keyShareInstanceTelephonyTx takes the instance's settings row FOR KEY SHARE (none stored: nothing to
// lock — telephony was never saved, and its first save creates the row before it locks it). Every
// writer of a limit locks that row FOR UPDATE — the instance's save (SaveTelephonySettings) and a
// block's writer (lockInstanceTelephonyTx) — which conflicts with KEY SHARE alone: the other settings
// groups' writers take FOR NO KEY UPDATE, and a block's gate FOR SHARE, which do not wait for it.
func keyShareInstanceTelephonyTx(ctx context.Context, tx pgx.Tx) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM instance_settings WHERE id = true FOR KEY SHARE`).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the instance's telephony: %w", err)
	}
	return nil
}

// lockPhoneQuotaLimitsTx reads the limits of projectID ("" for none) in tx as phoneQuotaLimitsTx does,
// holding them until the commit (code review 2, P2-2): the project's row FOR KEY SHARE, then the
// instance's settings FOR KEY SHARE, then the project's block FOR SHARE — the order of a block's
// writers (project_telephony.go) and of a reservation (phone_effective.go). A save of a limit waits
// for the transaction, so a refusal it records under these limits cannot land after that save judged
// the counter anew.
//
// The project's row comes first because whoever locks a project's block has the project's row first
// (FR-041c §14, code review 2 of the backend): DeleteProject and DeleteOrganization hold the project
// and cascade into its block. A caller that holds nothing before — a test SMS, a reply, a refusal's
// record — takes it here; a caller that already holds a row such a cascade reaches — a fixed-number
// channel's code holds the channel's row — must have taken the project before that row
// (SendChannelVerificationCode), and re-taking it here is free. An unknown or malformed project locks
// nothing, as its block's read below then finds nothing. A malformed one is decided before any query
// (pgUUIDText): its 22P02 would abort the caller's transaction, and every statement after it would
// answer 25P02.
func lockPhoneQuotaLimitsTx(ctx context.Context, tx pgx.Tx, projectID string) (phoneQuotaLimits, error) {
	lockProject := projectID != "" && pgUUIDText(projectID)
	if lockProject {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
		if err != nil && !noRows(err) && !isInvalidTextRepresentation(err) {
			return phoneQuotaLimits{}, fmt.Errorf("store: key-share the project of the quota: %w", err)
		}
	}
	if err := keyShareInstanceTelephonyTx(ctx, tx); err != nil {
		return phoneQuotaLimits{}, err
	}
	if lockProject {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM project_telephony WHERE project_id = $1 FOR SHARE`, projectID).Scan(&one)
		if err != nil && !noRows(err) && !isInvalidTextRepresentation(err) {
			return phoneQuotaLimits{}, fmt.Errorf("store: share the project's telephony: %w", err)
		}
	}
	return phoneQuotaLimitsTx(ctx, tx, projectID)
}

// phoneQuotaMonthTx is the first day of the UTC month of at — of now() when at is nil — by the
// database's clock: the month a new message counts in, or a row's created_at month.
func phoneQuotaMonthTx(ctx context.Context, q queryer, at *time.Time) (time.Time, error) {
	var m time.Time
	if err := q.QueryRow(ctx, `SELECT date_trunc('month', COALESCE($1::timestamptz, now()) AT TIME ZONE 'UTC')::date`, at).Scan(&m); err != nil {
		return time.Time{}, fmt.Errorf("store: phone quota month: %w", err)
	}
	return domain.PhoneQuotaMonthOf(m), nil
}

// ensurePhoneQuotaRowTx makes the counter row exist (at zero), taking no lock on an existing one.
func ensurePhoneQuotaRowTx(ctx context.Context, tx pgx.Tx, sc phoneQuotaScope, month time.Time, kind string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind) VALUES ($1, $2, $3, $4)
		ON CONFLICT (scope_kind, scope_id, month, kind) DO NOTHING`, sc.kind, sc.id, month, kind); err != nil {
		return fmt.Errorf("store: phone quota counter: %w", err)
	}
	return nil
}

// reservePhoneQuotaTx reserves n units of kind in each scope, in order, in month: one statement per
// scope that succeeds only if it fits (P13). The first scope that refuses is returned as the refusal,
// with the units the earlier scopes took given back in this transaction and the refusal recorded on its
// counter (refused_at, O4); nil when every scope took them.
func reservePhoneQuotaTx(ctx context.Context, tx pgx.Tx, scopes []phoneQuotaScope, kind string, n int,
	month time.Time) (*domain.PhoneQuotaExceededError, error) {
	for i, sc := range scopes {
		if err := ensurePhoneQuotaRowTx(ctx, tx, sc, month, kind); err != nil {
			return nil, err
		}
		limit := limit64(sc.limit)
		var used int64
		err := tx.QueryRow(ctx, `UPDATE phone_quota_usage SET used = used + $5
			 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4
			   AND ($6::bigint IS NULL OR used + $5 <= $6::bigint)
			RETURNING used`, sc.kind, sc.id, month, kind, n, limit).Scan(&used)
		if err == nil {
			continue
		}
		if !noRows(err) {
			return nil, fmt.Errorf("store: reserve phone quota: %w", err)
		}
		if err := releasePhoneQuotaTx(ctx, tx, scopes[:i], kind, n, month); err != nil {
			return nil, err
		}
		if err := tx.QueryRow(ctx, `UPDATE phone_quota_usage SET refused_at = COALESCE(refused_at, now())
			 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4 RETURNING used`,
			sc.kind, sc.id, month, kind).Scan(&used); err != nil {
			return nil, fmt.Errorf("store: record phone quota refusal: %w", err)
		}
		qe := &domain.PhoneQuotaExceededError{Scope: sc.kind, Kind: kind, Used: used, Month: month}
		if limit != nil {
			qe.Limit = *limit
		}
		if sc.kind == domain.PhoneQuotaScopeProject {
			qe.ProjectID = sc.id
		}
		return qe, nil
	}
	return nil, nil
}

// releasePhoneQuotaTx gives n units of kind back to each scope in month, never below zero.
func releasePhoneQuotaTx(ctx context.Context, tx pgx.Tx, scopes []phoneQuotaScope, kind string, n int, month time.Time) error {
	return adjustPhoneQuotaTx(ctx, tx, scopes, kind, -n, month)
}

// adjustPhoneQuotaTx adds delta units of kind to each scope in month — unconditionally, the limit
// notwithstanding (§6.1: the minutes were spoken), and never below zero.
func adjustPhoneQuotaTx(ctx context.Context, tx pgx.Tx, scopes []phoneQuotaScope, kind string, delta int, month time.Time) error {
	if delta == 0 {
		return nil
	}
	for _, sc := range scopes {
		if err := ensurePhoneQuotaRowTx(ctx, tx, sc, month, kind); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE phone_quota_usage SET used = GREATEST(used + $5, 0)
			 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4`,
			sc.kind, sc.id, month, kind, delta); err != nil {
			return fmt.Errorf("store: adjust phone quota: %w", err)
		}
	}
	return nil
}

// recordPhoneQuotaRefusal records qe's refusal on its counter in its own transaction — for a refusal
// whose transaction rolled back (a verification code: nothing of it may be stored, and O4 still counts
// it). Its limits are released with that rollback, so a save may have changed them since: the refusal
// is recorded only while the limit it was refused under is still the one in force, read and held by
// lockPhoneQuotaLimitsTx (code review 2, P2-2). Under a changed limit it is no news.
func (s *Store) recordPhoneQuotaRefusal(ctx context.Context, qe *domain.PhoneQuotaExceededError) {
	id, projectID := domain.PhoneQuotaInstanceScopeID, ""
	if qe.Scope == domain.PhoneQuotaScopeProject {
		id, projectID = qe.ProjectID, qe.ProjectID
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		limits, err := lockPhoneQuotaLimitsTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		limit := quotaLimitOf(limits.instance, qe.Kind)
		if qe.Scope == domain.PhoneQuotaScopeProject {
			limit = quotaLimitOf(limits.project, qe.Kind)
		}
		if limit == nil || int64(*limit) != qe.Limit {
			return nil
		}
		_, err = tx.Exec(ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, refused_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (scope_kind, scope_id, month, kind) DO UPDATE SET refused_at = COALESCE(phone_quota_usage.refused_at, now())`,
			qe.Scope, id, qe.Month, qe.Kind)
		return err
	})
	if err != nil {
		s.log().Warn("phone_quota_refusal_not_recorded", "scope", qe.Scope, "kind", qe.Kind, "error", err.Error())
	}
}

// chargePhoneQuotaTx reserves charge in tx in this month (§6.1 "What else counts"), its limits read and
// held by lockPhoneQuotaLimitsTx: nil and charge.Month set when it fits (or charges nothing), the
// refusal otherwise.
func chargePhoneQuotaTx(ctx context.Context, tx pgx.Tx, charge *domain.PhoneQuotaCharge) (*domain.PhoneQuotaExceededError, error) {
	if charge == nil {
		return nil, nil
	}
	charge.Month = time.Time{}
	if !charge.Charges() {
		return nil, nil
	}
	if charge.Kind != domain.PhoneQuotaSMSSegments && charge.Kind != domain.PhoneQuotaCallMinutes {
		return nil, fmt.Errorf("store: phone quota: unknown kind %q", charge.Kind)
	}
	limits, err := lockPhoneQuotaLimitsTx(ctx, tx, charge.ProjectID)
	if err != nil {
		return nil, err
	}
	if phoneQuotaChargeLimitsRead != nil {
		phoneQuotaChargeLimitsRead(ctx)
	}
	month, err := phoneQuotaMonthTx(ctx, tx, nil)
	if err != nil {
		return nil, err
	}
	qe, err := reservePhoneQuotaTx(ctx, tx, limits.scopes(charge.ProjectID, charge.Instance, charge.Kind), charge.Kind, charge.Amount, month)
	if err != nil || qe != nil {
		return qe, err
	}
	charge.Month = month
	return nil, nil
}

// firstCharge is the variadic charge of a code-issuing write: the first non-nil, or nil.
func firstCharge(charges []*domain.PhoneQuotaCharge) *domain.PhoneQuotaCharge {
	for _, c := range charges {
		if c != nil {
			return c
		}
	}
	return nil
}

// afterPhoneCodeError ends a code-issuing transaction refused by a quota: it is rolled back — nothing
// of it is stored, no allowance spent — and the refusal is then recorded on its own (O4). err is
// returned unchanged.
func (s *Store) afterPhoneCodeError(ctx context.Context, tx pgx.Tx, charge *domain.PhoneQuotaCharge, err error) error {
	if charge != nil {
		charge.Month = time.Time{}
	}
	var qe *domain.PhoneQuotaExceededError
	if errors.As(err, &qe) {
		_ = tx.Rollback(ctx)
		s.recordPhoneQuotaRefusal(ctx, qe)
	}
	return err
}

// ReservePhoneQuota reserves a message that is not an alert and has no transaction of its own — the
// instance's or a project's test SMS, a reply to an inbound SMS (§6.1 "What else counts") — in this
// month, and commits. charge.Month is set when it reserved. A spent quota is a
// *domain.PhoneQuotaExceededError (errors.Is domain.ErrPhoneQuotaExceeded), its refusal recorded.
func (s *Store) ReservePhoneQuota(ctx context.Context, charge *domain.PhoneQuotaCharge) error {
	if charge == nil || !charge.Charges() {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin phone quota: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	qe, err := chargePhoneQuotaTx(ctx, tx, charge)
	if err != nil {
		charge.Month = time.Time{}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		charge.Month = time.Time{}
		return fmt.Errorf("store: commit phone quota: %w", err)
	}
	if qe != nil {
		return qe
	}
	return nil
}

// ReleasePhoneQuota gives a reserved charge back (PLAN L10: a code or a test SMS the provider rejected
// or never answered), to the month it was reserved in. A charge that reserved nothing (zero Month) gives
// nothing.
func (s *Store) ReleasePhoneQuota(ctx context.Context, charge domain.PhoneQuotaCharge) error {
	if !charge.Charges() || charge.Month.IsZero() {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin phone quota release: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	scopes := phoneQuotaLimits{}.scopes(charge.ProjectID, charge.Instance, charge.Kind)
	if err := releasePhoneQuotaTx(ctx, tx, scopes, charge.Kind, charge.Amount, charge.Month); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit phone quota release: %w", err)
	}
	return nil
}

// phoneQuotaCounters reads this month's two counters of a scope: used and warned (zero and nil
// without a row).
func phoneQuotaCounters(ctx context.Context, q queryer, scopeKind, scopeID string, month time.Time) (sms, minutes domain.PhoneQuotaCounter, err error) {
	var smsWarned, minWarned *int16
	err = q.QueryRow(ctx, `SELECT
		    COALESCE(max(used) FILTER (WHERE kind = 'sms_segments'), 0),
		    max(warned) FILTER (WHERE kind = 'sms_segments'),
		    COALESCE(max(used) FILTER (WHERE kind = 'call_minutes'), 0),
		    max(warned) FILTER (WHERE kind = 'call_minutes')
		  FROM phone_quota_usage WHERE scope_kind = $1 AND scope_id = $2 AND month = $3`,
		scopeKind, scopeID, month).Scan(&sms.Used, &smsWarned, &minutes.Used, &minWarned)
	if err != nil {
		return sms, minutes, fmt.Errorf("store: read phone quota usage: %w", err)
	}
	sms.Warned, minutes.Warned = warnedLevel(smsWarned), warnedLevel(minWarned)
	return sms, minutes, nil
}

func warnedLevel(w *int16) *int {
	if w == nil {
		return nil
	}
	v := int(*w)
	return &v
}

func limit64(l *int) *int64 {
	if l == nil {
		return nil
	}
	v := int64(*l)
	return &v
}

// phoneQuotaUsageOf is a scope's read: its counters this month against limits.
func phoneQuotaUsageOf(ctx context.Context, q queryer, scopeKind, scopeID string, month time.Time,
	limits domain.TelephonyQuotaLimits) (domain.PhoneQuotaUsage, error) {
	u := domain.PhoneQuotaUsage{Month: month, ResetsAt: month.AddDate(0, 1, 0)}
	sms, minutes, err := phoneQuotaCounters(ctx, q, scopeKind, scopeID, month)
	if err != nil {
		return u, err
	}
	sms.Limit, minutes.Limit = limit64(limits.SMSSegments), limit64(limits.CallMinutes)
	u.SMSSegments, u.CallMinutes = sms, minutes
	return u, nil
}

// InstancePhoneQuotaUsage is the instance's usage this month against its own limits (§6.1 "The
// read-out"), and every project that sends through its own account — not in the instance's count — with
// its usage against its block's limits (PLAN L6), by name. The list is empty, not nil, without one.
func (s *Store) InstancePhoneQuotaUsage(ctx context.Context) (domain.PhoneQuotaUsage, []domain.PhoneQuotaProjectUsage, error) {
	month, err := phoneQuotaMonthTx(ctx, s.pool, nil)
	if err != nil {
		return domain.PhoneQuotaUsage{}, nil, err
	}
	limits, err := phoneQuotaLimitsTx(ctx, s.pool, "")
	if err != nil {
		return domain.PhoneQuotaUsage{}, nil, err
	}
	inst, err := phoneQuotaUsageOf(ctx, s.pool, domain.PhoneQuotaScopeInstance, domain.PhoneQuotaInstanceScopeID, month, limits.instance)
	if err != nil {
		return domain.PhoneQuotaUsage{}, nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT p.id::text, p.name, p.slug, pt.telephony
		  FROM project_telephony pt JOIN projects p ON p.id = pt.project_id
		 ORDER BY lower(p.name), p.slug, p.id`)
	if err != nil {
		return domain.PhoneQuotaUsage{}, nil, fmt.Errorf("store: list own-provider projects: %w", err)
	}
	type blockRow struct {
		usage domain.PhoneQuotaProjectUsage
		block *domain.ProjectTelephony
	}
	var blocks []blockRow
	for rows.Next() {
		var (
			b   blockRow
			raw []byte
		)
		if err := rows.Scan(&b.usage.ProjectID, &b.usage.Project, &b.usage.Slug, &raw); err != nil {
			rows.Close()
			return domain.PhoneQuotaUsage{}, nil, fmt.Errorf("store: scan own-provider project: %w", err)
		}
		if b.block, err = decodeProjectBlockDoc(raw); err != nil {
			rows.Close()
			return domain.PhoneQuotaUsage{}, nil, err
		}
		blocks = append(blocks, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.PhoneQuotaUsage{}, nil, fmt.Errorf("store: list own-provider projects: %w", err)
	}
	own := make([]domain.PhoneQuotaProjectUsage, 0, len(blocks))
	for _, b := range blocks {
		u, err := phoneQuotaUsageOf(ctx, s.pool, domain.PhoneQuotaScopeProject, b.usage.ProjectID, month,
			domain.TelephonyQuotaLimits{SMSSegments: b.block.QuotaSMSSegments, CallMinutes: b.block.QuotaCallMinutes})
		if err != nil {
			return domain.PhoneQuotaUsage{}, nil, err
		}
		b.usage.SMSSegments, b.usage.CallMinutes = u.SMSSegments, u.CallMinutes
		own = append(own, b.usage)
	}
	return inst, own, nil
}

// ProjectPhoneQuotaUsage is a project's usage this month (§6.1 "The read-out") against its limits: its
// block's pair when it has a block, else the instance's per-project pair.
func (s *Store) ProjectPhoneQuotaUsage(ctx context.Context, projectID string) (domain.PhoneQuotaUsage, error) {
	month, err := phoneQuotaMonthTx(ctx, s.pool, nil)
	if err != nil {
		return domain.PhoneQuotaUsage{}, err
	}
	limits, err := phoneQuotaLimitsTx(ctx, s.pool, projectID)
	if err != nil {
		return domain.PhoneQuotaUsage{}, err
	}
	return phoneQuotaUsageOf(ctx, s.pool, domain.PhoneQuotaScopeProject, projectID, month, limits.project)
}

// PhoneInstanceQuotaUsed is the instance's two counters this month: the leader's gauge
// cerbix_phone_instance_quota_used{kind} (§9).
func (s *Store) PhoneInstanceQuotaUsed(ctx context.Context) (sms, minutes int64, err error) {
	month, err := phoneQuotaMonthTx(ctx, s.pool, nil)
	if err != nil {
		return 0, 0, err
	}
	sc, mc, err := phoneQuotaCounters(ctx, s.pool, domain.PhoneQuotaScopeInstance, domain.PhoneQuotaInstanceScopeID, month)
	if err != nil {
		return 0, 0, err
	}
	return sc.Used, mc.Used, nil
}

// phoneQuotaAt80 is the 80 % test of a counter (§6.1 "Warning"): used*10 >= limit*8, in whole numbers.
// rejudgePhoneQuotaTx spells the same arithmetic in SQL, so the warning pass and a changed limit never
// disagree about a counter at the edge. With a limit of at most domain.TelephonyQuotaMax (§4.1, P2-2)
// neither side can overflow.
func phoneQuotaAt80(used, limit int64) bool {
	return used*10 >= limit*8
}

// phoneQuotaWarnLevel is the warning a counter is due (§6.1, O4), 0 for none: 100 when usage reached
// the limit or the quota refused this month, else 80 at 80 % of it — each only above the level already
// sent. Without a limit nothing is due. A counter that goes from under 80 % to the limit between two
// passes is sent the 100 % warning alone.
func phoneQuotaWarnLevel(used int64, limit *int, refused bool, warned *int16) int {
	if limit == nil {
		return 0
	}
	sent := 0
	if warned != nil {
		sent = int(*warned)
	}
	l := int64(*limit)
	switch {
	case used >= l || refused:
		if sent < domain.PhoneQuotaWarn100 {
			return domain.PhoneQuotaWarn100
		}
	case phoneQuotaAt80(used, l):
		if sent < domain.PhoneQuotaWarn80 {
			return domain.PhoneQuotaWarn80
		}
	}
	return 0
}

// phoneQuotaWarningBeforeClaim, when set by a test, runs in ClaimPhoneQuotaWarning between its read of
// the counters due and its claim.
var phoneQuotaWarningBeforeClaim func(ctx context.Context)

// phoneQuotaClaimBeforeCommit, when set by a test, runs in claimPhoneQuotaWarning after its write and
// before its commit, while it holds the counter.
var phoneQuotaClaimBeforeCommit func(ctx context.Context)

// phoneQuotaChargeLimitsRead, when set by a test, runs in chargePhoneQuotaTx after it read its limits
// and before it reserves.
var phoneQuotaChargeLimitsRead func(ctx context.Context)

// ClaimPhoneQuotaWarning claims ONE warning mail due this month (§6.1 "Warning", O4), false when none is
// due: for a counter with a limit, the 80 % warning at 80 % of it, the 100 % one when usage reached it or
// the quota refused — each once per month per scope and kind. It is claimed by a compare-and-set on the
// counter's `warned` and committed BEFORE any mail is sent, so two leaders (a leadership change, two
// processes) never both claim one; the caller sends it outside any transaction and only then claims the
// next (T6 review), so a crash or a hung mail server loses at most the warning in hand — that month's
// mail of it, never a second copy. A leader that STOPS before anyone received the warning gives the
// claim back (ReleasePhoneQuotaWarning), and the next leader sends it (iter-0232 round 2). A counter of
// a project that no longer exists is not warned (the purge takes it).
//
// Recipients: a project's quota — the members who hold the project-admin role on that project, people
// with an address (not organisation or global admins); the instance's — the global admins.
func (s *Store) ClaimPhoneQuotaWarning(ctx context.Context) (domain.PhoneQuotaWarning, bool, error) {
	month, err := phoneQuotaMonthTx(ctx, s.pool, nil)
	if err != nil {
		return domain.PhoneQuotaWarning{}, false, err
	}
	inst, err := readInstanceTelephonyDoc(ctx, s.pool)
	if err != nil {
		return domain.PhoneQuotaWarning{}, false, err
	}
	rows, err := s.pool.Query(ctx, `SELECT u.scope_kind, u.scope_id::text, u.kind, u.used, u.warned,
		       u.refused_at IS NOT NULL, COALESCE(p.name, ''), p.id IS NOT NULL, pt.telephony
		  FROM phone_quota_usage u
		  LEFT JOIN projects p ON u.scope_kind = 'project' AND p.id = u.scope_id
		  LEFT JOIN project_telephony pt ON u.scope_kind = 'project' AND pt.project_id = u.scope_id
		 WHERE u.month = $1 AND (u.warned IS NULL OR u.warned < 100)
		 ORDER BY u.scope_kind, u.scope_id, u.kind`, month)
	if err != nil {
		return domain.PhoneQuotaWarning{}, false, fmt.Errorf("store: phone quota warnings: %w", err)
	}
	var due []domain.PhoneQuotaWarning
	for rows.Next() {
		var (
			w       domain.PhoneQuotaWarning
			scopeID string
			warned  *int16
			refused bool
			exists  bool
			raw     []byte
		)
		if err := rows.Scan(&w.Scope, &scopeID, &w.Kind, &w.Used, &warned, &refused, &w.ProjectName, &exists, &raw); err != nil {
			rows.Close()
			return domain.PhoneQuotaWarning{}, false, fmt.Errorf("store: scan phone quota warning: %w", err)
		}
		var limits domain.TelephonyQuotaLimits
		if w.Scope == domain.PhoneQuotaScopeInstance {
			limits = quotaLimitsFor(inst, nil).instance
		} else {
			if !exists {
				continue
			}
			w.ProjectID = scopeID
			var block *domain.ProjectTelephony
			if raw != nil {
				if block, err = decodeProjectBlockDoc(raw); err != nil {
					rows.Close()
					return domain.PhoneQuotaWarning{}, false, err
				}
			}
			w.OwnBlock = block != nil
			limits = quotaLimitsFor(inst, block).project
		}
		limit := quotaLimitOf(limits, w.Kind)
		if w.Level = phoneQuotaWarnLevel(w.Used, limit, refused, warned); w.Level == 0 {
			continue
		}
		w.Limit, w.Month = int64(*limit), month
		due = append(due, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.PhoneQuotaWarning{}, false, fmt.Errorf("store: phone quota warnings: %w", err)
	}
	if phoneQuotaWarningBeforeClaim != nil {
		phoneQuotaWarningBeforeClaim(ctx)
	}

	for _, w := range due {
		w, ok, err := s.claimPhoneQuotaWarning(ctx, w)
		if err != nil {
			return domain.PhoneQuotaWarning{}, false, err
		}
		if !ok {
			continue // another leader claimed it, or the limit changed since the read
		}
		return w, true, nil
	}
	return domain.PhoneQuotaWarning{}, false, nil
}

// claimPhoneQuotaWarning claims the warning w's counter is due, judged anew in one transaction (§6.1 "A
// changed limit is judged anew"): the counter FOR UPDATE first — the transaction's only lock — and the
// limits in force read only then. A save that changes the limit locks this counter in its own
// transaction (rejudgePhoneQuotaTx), so it either committed before the lock was granted, and its limit
// is what this reads, or it waits for this claim to commit and judges what was claimed. The level is
// judged again under that limit and claimed only when due — so two leaders never both claim one, and a
// pass that read the counter under an old limit claims nothing the new one does not make due. false
// when nothing is due any more.
//
// The recipients are read in the claim's transaction, so a claim always comes with them: one whose
// recipients cannot be read is not claimed. A claim is committed only while ctx is live, and the
// commit itself runs on a context the caller's stop does not cut (bounded by phoneQuotaClaimCommitBound):
// the caller always knows whether it holds the claim — a commit cut halfway would leave a claim nobody
// knows of, and so nobody sends or gives back.
func (s *Store) claimPhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning) (domain.PhoneQuotaWarning, bool, error) {
	scopeID, projectID := domain.PhoneQuotaInstanceScopeID, ""
	if w.Scope == domain.PhoneQuotaScopeProject {
		scopeID, projectID = w.ProjectID, w.ProjectID
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return w, false, fmt.Errorf("store: begin phone quota warning claim: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var (
		used    int64
		warned  *int16
		refused bool
	)
	err = tx.QueryRow(ctx, `SELECT used, warned, refused_at IS NOT NULL FROM phone_quota_usage
		 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4 FOR UPDATE`,
		w.Scope, scopeID, w.Month, w.Kind).Scan(&used, &warned, &refused)
	if noRows(err) {
		return w, false, nil // purged meanwhile
	}
	if err != nil {
		return w, false, fmt.Errorf("store: lock phone quota counter for its warning: %w", err)
	}
	limits, err := phoneQuotaLimitsTx(ctx, tx, projectID)
	if err != nil {
		return w, false, err
	}
	limit := quotaLimitOf(limits.instance, w.Kind)
	if w.Scope == domain.PhoneQuotaScopeProject {
		limit, w.OwnBlock = quotaLimitOf(limits.project, w.Kind), limits.ownBlock
	}
	level := phoneQuotaWarnLevel(used, limit, refused, warned)
	if level == 0 {
		return w, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE phone_quota_usage SET warned = $5
		 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4`,
		w.Scope, scopeID, w.Month, w.Kind, level); err != nil {
		return w, false, fmt.Errorf("store: claim phone quota warning: %w", err)
	}
	recipients, err := phoneQuotaWarningRecipients(ctx, tx, w)
	if err != nil {
		return w, false, err
	}
	if phoneQuotaClaimBeforeCommit != nil {
		phoneQuotaClaimBeforeCommit(ctx)
	}
	if err := ctx.Err(); err != nil {
		return w, false, fmt.Errorf("store: commit phone quota warning claim: %w", err)
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneQuotaClaimCommitBound)
	defer cancel()
	if err := tx.Commit(cctx); err != nil {
		return w, false, fmt.Errorf("store: commit phone quota warning claim: %w", err)
	}
	w.Level, w.Used, w.Limit, w.Recipients = level, used, int64(*limit), recipients
	w.Prior = 0
	if warned != nil {
		w.Prior = int(*warned)
	}
	return w, true, nil
}

// phoneQuotaClaimCommitBound bounds the commit of a warning's claim, which a stop does not cut.
const phoneQuotaClaimCommitBound = 5 * time.Second

// ReleasePhoneQuotaWarning gives back the claim of w, a warning ClaimPhoneQuotaWarning returned that
// nobody received — its leader stopped before the first recipient accepted the mail — so the next
// leader's pass claims and sends it again (iter-0232 round 2, defect 13). The counter's `warned`
// returns to w.Prior only while it still holds w's level: a limit saved since judged the counter
// anew (rejudgePhoneQuotaTx), or a later claim raised it, and that verdict stands. Reports whether it
// gave the claim back.
func (s *Store) ReleasePhoneQuotaWarning(ctx context.Context, w domain.PhoneQuotaWarning) (bool, error) {
	scopeID := domain.PhoneQuotaInstanceScopeID
	if w.Scope == domain.PhoneQuotaScopeProject {
		scopeID = w.ProjectID
	}
	var prior *int
	if w.Prior > 0 {
		prior = &w.Prior
	}
	tag, err := s.pool.Exec(ctx, `UPDATE phone_quota_usage SET warned = $5
		 WHERE scope_kind = $1 AND scope_id = $2 AND month = $3 AND kind = $4 AND warned = $6`,
		w.Scope, scopeID, w.Month, w.Kind, prior, w.Level)
	if err != nil {
		return false, fmt.Errorf("store: give back phone quota warning claim: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// phoneQuotaRejudged names the counters a changed limit applies to (§6.1 "Who sets them", §6.5).
type phoneQuotaRejudged int

const (
	// rejudgeInstance: the instance's own counter — the instance's pair changed.
	rejudgeInstance phoneQuotaRejudged = iota
	// rejudgeProjectsOnInstance: the counter of every project that sends through the instance's
	// provider — a project with no block of its own (quotaLimitsFor) — the per-project pair changed.
	rejudgeProjectsOnInstance
	// rejudgeProject: one project's counter — the limit in force for it changed: its block's pair, or
	// its block came or went.
	rejudgeProject
)

// rejudgeChangedPhoneQuotaTx judges this month's counters of which anew (rejudgePhoneQuotaTx) for each
// kind whose limit differs between before and after; a kind whose limit did not change touches
// nothing. projectID is rejudgeProject's project.
func rejudgeChangedPhoneQuotaTx(ctx context.Context, tx pgx.Tx, which phoneQuotaRejudged, projectID string,
	before, after domain.TelephonyQuotaLimits) error {
	for _, kind := range []string{domain.PhoneQuotaSMSSegments, domain.PhoneQuotaCallMinutes} {
		limit := quotaLimitOf(after, kind)
		if sameQuotaLimit(quotaLimitOf(before, kind), limit) {
			continue
		}
		if err := rejudgePhoneQuotaTx(ctx, tx, which, projectID, kind, limit); err != nil {
			return err
		}
	}
	return nil
}

func sameQuotaLimit(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// rejudgePhoneQuotaTx judges this month's counters of which and kind anew under the new limit (§6.1 "A
// changed limit is judged anew", code review P2-1), in the save's transaction: the refusal's mark is
// cleared — it was a refusal under the old limit — and a warning stays only while the usage reaches its
// threshold under the new one: 100 while used >= limit, else 80 while used reaches 80 % of it (the
// arithmetic of phoneQuotaAt80), else none. No limit clears both. The usage is never touched.
//
// Every counter of the selection is locked, in scope_id order, before any is written — also one that
// carries no mark now: a warning's claim that read the old limit and holds the counter is waited for,
// and what it claimed is judged here (claimPhoneQuotaWarning). Only a counter with a mark is written.
// A reservation or a charge cannot add a mark under the old limit after this: each holds the instance's
// settings FOR KEY SHARE (and a block FOR SHARE) from its read of the limits to its commit
// (lockPhoneQuotaLimitsTx), which every writer of a limit waits for.
func rejudgePhoneQuotaTx(ctx context.Context, tx pgx.Tx, which phoneQuotaRejudged, projectID, kind string, limit *int) error {
	// sel(p) is the selection with the project's id as parameter p.
	var sel func(p string) string
	switch which {
	case rejudgeInstance:
		sel = func(p string) string { return `u.scope_kind = 'instance' AND ` + p + `::text = ''` }
	case rejudgeProjectsOnInstance:
		sel = func(p string) string {
			return `u.scope_kind = 'project' AND ` + p + `::text = ''
		       AND NOT EXISTS (SELECT 1 FROM project_telephony pt WHERE pt.project_id = u.scope_id)`
		}
	case rejudgeProject:
		sel = func(p string) string { return `u.scope_kind = 'project' AND u.scope_id = ` + p + `::uuid` }
	default:
		return fmt.Errorf("store: judge phone quota anew: unknown selection %d", which)
	}
	month, err := phoneQuotaMonthTx(ctx, tx, nil)
	if err != nil {
		return err
	}
	// Two statements, on purpose (code review 2, P2-1). The lock waits for a claim that holds a counter;
	// the write is a NEW statement, so its snapshot sees what that claim committed. In one statement the
	// write's scan would keep the snapshot taken before the wait, find no mark on a counter the claim
	// marked meanwhile, and leave the claim's warning standing under the new limit — EvalPlanQual
	// re-checks only the rows the scan matched.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM phone_quota_usage u
		 WHERE u.month = $1 AND u.kind = $2 AND `+sel("$3")+`
		 ORDER BY u.scope_id FOR UPDATE`, month, kind, projectID); err != nil {
		return fmt.Errorf("store: lock phone quota counters to judge them anew: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE phone_quota_usage u SET refused_at = NULL,
		       warned = CASE WHEN $3::bigint IS NULL THEN NULL
		                     WHEN u.warned >= 100 AND u.used >= $3::bigint THEN 100
		                     WHEN u.warned >= 80 AND u.used * 10 >= $3::bigint * 8 THEN 80
		                END
		 WHERE u.month = $1 AND u.kind = $2 AND `+sel("$4")+`
		   AND (u.warned IS NOT NULL OR u.refused_at IS NOT NULL)`,
		month, kind, limit64(limit), projectID); err != nil {
		return fmt.Errorf("store: judge phone quota anew: %w", err)
	}
	return nil
}

// phoneQuotaWarningRecipients is who a warning goes to (§6.1): a project's project admins, or the
// global admins — people (never a machine user) with an address, each once, in address order. It is
// read in the claim's transaction.
func phoneQuotaWarningRecipients(ctx context.Context, tx pgx.Tx, w domain.PhoneQuotaWarning) ([]string, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if w.Scope == domain.PhoneQuotaScopeProject {
		rows, err = tx.Query(ctx, `SELECT DISTINCT u.email FROM memberships m JOIN users u ON u.id = m.user_id
			 WHERE m.project_id = $1 AND m.role = $2 AND u.kind = $3 AND u.email <> ''`,
			w.ProjectID, string(domain.RoleProjectAdmin), domain.UserKindHuman)
	} else {
		rows, err = tx.Query(ctx, `SELECT DISTINCT email FROM users WHERE is_global_admin AND kind = $1 AND email <> ''`,
			domain.UserKindHuman)
	}
	if err != nil {
		return nil, fmt.Errorf("store: phone quota warning recipients: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, fmt.Errorf("store: scan phone quota warning recipient: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: phone quota warning recipients: %w", err)
	}
	sort.Strings(out)
	return out, nil
}

// PurgeOrphanPhoneQuotaUsage deletes the counters of projects that no longer exist (T1 review: the
// counter has no foreign key, by design) — a leader pass. A row another transaction holds is skipped
// and taken by the next pass. Returns the number deleted.
func (s *Store) PurgeOrphanPhoneQuotaUsage(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM phone_quota_usage WHERE (scope_kind, scope_id, month, kind) IN (
		    SELECT scope_kind, scope_id, month, kind FROM phone_quota_usage u
		     WHERE u.scope_kind = 'project' AND NOT EXISTS (SELECT 1 FROM projects p WHERE p.id = u.scope_id)
		     FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return 0, fmt.Errorf("store: purge phone quota counters: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
