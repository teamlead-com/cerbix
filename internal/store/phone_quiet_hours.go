package store

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// Quiet hours (FR-041c §6.4, D17, D23, D24, D32): whether a person's window is in force, and what a
// delivery to their own number does about it. One engine judges both the zone a person stores and the
// window at an instant — PostgreSQL's time zone database (PLAN L9): SetUserPhonePreferences accepts a
// zone pg_timezone_names lists, and every judgement below is `instant AT TIME ZONE tz` in SQL. So the
// read a person gets (`active`) and the decision a delivery makes cannot disagree about a zone, and a
// binary installed with `go install` on a host without zoneinfo judges as the image does.

// quietHoursNow is a TEST-ONLY seam: the instant quiet hours are judged at, instead of the
// database's now(). nil in production. A package variable, so a test that sets it must not run in
// parallel with another that reads quiet hours.
var quietHoursNow func() time.Time

// quietHoursAt is the argument of quietHoursAtSQL: NULL in production (the database's now()), the
// pinned instant under the test seam.
func quietHoursAt() *time.Time {
	if quietHoursNow == nil {
		return nil
	}
	at := quietHoursNow()
	return &at
}

// quietHoursAtSQL is the instant quiet hours are judged at, given the placeholder param that carries
// quietHoursAt(): the database's now() — the transaction's start — unless a test pinned one.
func quietHoursAtSQL(param string) string {
	return `COALESCE(` + param + `::timestamptz, now())`
}

// quietHoursActiveSQL is whether the window qh (a jsonb expression of domain.QuietHours) is in force
// at the instant at (a timestamptz expression), NULL when qh is NULL. Wall-clock time (§6.4): the
// instant's time of day in the window's zone is compared with start (inclusive) and end (exclusive);
// a window whose start is after its end crosses midnight. On a daylight-saving change the window is
// therefore an hour shorter or longer, as the clock on the wall is. start = end never reaches here
// (refused at the write).
//
// A zone the database can no longer load — accepted when it was stored, dropped since by an update of
// the server's time zone data — is NULL too, never an error (T5 review): `AT TIME ZONE` would raise
// 22023, failing every delivery to the person and their own reads. Callers take NULL as "not in
// force": an alert rings (when in doubt, page), and the owner reads the window with active false and
// can change it. The CASE tests the zone first, so `AT TIME ZONE` never meets it; the lookup runs only
// for a row that has quiet hours.
func quietHoursActiveSQL(qh, at string) string {
	local := `((` + at + `) AT TIME ZONE (` + qh + ` ->> 'tz'))::time`
	start := `(` + qh + ` ->> 'start')::time`
	end := `(` + qh + ` ->> 'end')::time`
	return `(CASE WHEN ` + qh + ` IS NULL THEN NULL
	              WHEN NOT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = ` + qh + ` ->> 'tz') THEN NULL
	              WHEN ` + start + ` < ` + end + ` THEN ` + local + ` >= ` + start + ` AND ` + local + ` < ` + end + `
	              ELSE ` + local + ` >= ` + start + ` OR ` + local + ` < ` + end + ` END)`
}

// phoneQuietFacts is what D17 reads of one delivery: its recipient (a `user` channel's person; "" for
// a `number` channel, which has no quiet hours, §6.4), its kind, and the facts the rules need — the
// incident it carries (a service alert's, an escalation step's; for a monitor's DOWN not read, D32),
// the monitor of a DOWN, the paging state of a service alert.
// serviceID is a service alert's service: when the event names no incident (the outbox's link is best
// effort), the service's open auto-incident is the one judged. log takes the warning about a zone the
// database cannot load (nil: none).
type phoneQuietFacts struct {
	userID, alertKind, incidentID, monitorID, serviceID, serviceState string
	log                                                               *slog.Logger
}

// phoneQuietFactsOf is in's facts.
func phoneQuietFactsOf(in domain.PhoneReserveInput, log *slog.Logger) phoneQuietFacts {
	return phoneQuietFacts{userID: in.UserID, alertKind: in.AlertKind, incidentID: in.IncidentID,
		monitorID: in.MonitorID, serviceID: in.ServiceID, serviceState: in.ServiceState, log: log}
}

// phoneQuietVerdict is D17's answer for one delivery. The zero verdict lets it through without a
// word: no recipient with quiet hours in force. deferred: in force, and no rule lets it through — the
// row is `quiet_hours_deferred`. rule: in force, and the rule that lets it through (named on the row).
type phoneQuietVerdict struct {
	deferred bool
	rule     string
}

// note is the note a delivery carries for the verdict (§4.5, §6.4): a delivery that rang through — a
// call or an SMS (revision 15, which overrules L4's "a call only") — names the rule that let it, so an
// operator can tell why a phone rang or buzzed at night; "" otherwise. It is one more entry of the
// row's notes, beside whatever its text already gave it (no_incident_ref, link_omitted).
func (v phoneQuietVerdict) note() string {
	if v.rule == "" {
		return ""
	}
	return domain.PhoneNoteQuietHoursBroken(v.rule)
}

// phoneQuietHoursTx decides D17 for one delivery in the caller's transaction (§6.4): it is judged after
// the telephony and provider checks and BEFORE the storm guard (§6.3 "Which obstacle is named"), so a
// deferred alert holds no slot and no quota. It takes no lock: it reads the person's window and — only
// when the window is in force — the rows the rules name, none of which the decision has to hold still
// (each alert is judged by the facts at its own reservation, as the storm count is).
func phoneQuietHoursTx(ctx context.Context, tx pgx.Tx, f phoneQuietFacts) (phoneQuietVerdict, error) {
	if f.userID == "" {
		return phoneQuietVerdict{}, nil // a `number` channel: a shared phone belongs to whoever is on shift
	}
	var (
		has    bool
		active *bool
	)
	err := tx.QueryRow(ctx, `SELECT quiet_hours IS NOT NULL, `+quietHoursActiveSQL("quiet_hours", quietHoursAtSQL("$2"))+`
		  FROM user_phones WHERE user_id = $1`, f.userID, quietHoursAt()).Scan(&has, &active)
	if noRows(err) {
		return phoneQuietVerdict{}, nil
	}
	if err != nil {
		return phoneQuietVerdict{}, fmt.Errorf("store: phone delivery quiet hours: %w", err)
	}
	if has && active == nil && f.log != nil {
		// Fail open: the window's zone is one the database cannot load any more (quietHoursActiveSQL).
		f.log.Warn("phone delivery: the recipient's quiet hours name a time zone the database cannot load; treated as not in force",
			"user_id", f.userID)
	}
	if active == nil || !*active {
		return phoneQuietVerdict{}, nil
	}
	rule, err := phoneQuietRuleTx(ctx, tx, f)
	if err != nil {
		return phoneQuietVerdict{}, err
	}
	return phoneQuietVerdict{deferred: rule == "", rule: rule}, nil
}

// phoneQuietRuleTx is the first rule of D17 that lets the alert through, in D17's order, or "":
//
//  1. `critical` — the alert belongs to an OPEN incident whose impact is critical. For a monitor's
//     DOWN that is the project's default_incident_impact when the monitor has auto_incident on, read
//     directly and never from the incident row, which may not exist yet (D32, P21 c); a monitor
//     without auto_incident has no incident and never breaks quiet hours. For a service alert or an
//     escalation step it is the incident the alert carries — for a service alert whose event names
//     none (the outbox links it best effort), the service's open auto-incident, read here;
//  2. `escalation_step` — an escalation step, any step, whatever the impact;
//  3. `unknown_critical` (D23) — a service alert for `unknown` whose open incident's frozen mapping
//     (impact_basis.mapping.down, source service_mapping) grades down as critical; an incident without
//     impact_basis grades it as not critical (§6.4).
//
// Never: a recovery and a burn alert (D24).
func phoneQuietRuleTx(ctx context.Context, tx pgx.Tx, f phoneQuietFacts) (string, error) {
	switch f.alertKind {
	case domain.PhoneAlertMonitorDown:
		if f.monitorID == "" {
			return "", nil
		}
		var critical bool
		err := tx.QueryRow(ctx, `SELECT m.auto_incident AND p.default_incident_impact = 'critical'
			  FROM monitors m JOIN projects p ON p.id = m.project_id WHERE m.id = $1`, f.monitorID).Scan(&critical)
		if noRows(err) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("store: quiet hours: monitor impact: %w", err)
		}
		if critical {
			return domain.QuietHoursRuleCritical, nil
		}
		return "", nil
	case domain.PhoneAlertServiceHealth, domain.PhoneAlertEscalationStep:
	default: // recoveries and burn alerts never break quiet hours (D17, D24)
		return "", nil
	}
	if f.incidentID == "" && f.alertKind == domain.PhoneAlertServiceHealth && f.serviceID != "" {
		err := tx.QueryRow(ctx, `SELECT id::text FROM incidents
			 WHERE service_id = $1 AND source = 'auto' AND status <> 'resolved'
			 ORDER BY started_at DESC LIMIT 1`, f.serviceID).Scan(&f.incidentID)
		if err != nil && !noRows(err) {
			return "", fmt.Errorf("store: quiet hours: the service's open incident: %w", err)
		}
	}
	var critical, downCritical bool
	if f.incidentID != "" {
		err := tx.QueryRow(ctx, `SELECT status <> 'resolved' AND impact = 'critical',
		       status <> 'resolved' AND COALESCE(impact_basis ->> 'source' = 'service_mapping'
		                                         AND impact_basis -> 'mapping' ->> 'down' = 'critical', false)
		  FROM incidents WHERE id = $1`, f.incidentID).Scan(&critical, &downCritical)
		if err != nil && !noRows(err) {
			return "", fmt.Errorf("store: quiet hours: incident impact: %w", err)
		}
	}
	switch {
	case critical:
		return domain.QuietHoursRuleCritical, nil
	case f.alertKind == domain.PhoneAlertEscalationStep:
		return domain.QuietHoursRuleEscalationStep, nil
	case f.serviceState == string(domain.ServiceAlertUnknown) && downCritical:
		return domain.QuietHoursRuleUnknownCritical, nil
	}
	return "", nil
}
