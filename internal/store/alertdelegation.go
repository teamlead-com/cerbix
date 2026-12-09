package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-021 §16.1 — the delegation lookup, which is the only thing that can silence a monitor.
//
// Two design rounds shaped this function, and every clause below exists because its absence loses a
// page:
//
//   - `owns_paging` alone silences NOTHING. Coverage must be ARMED per SIGNAL: a policy that can page,
//     a QUOTABLE last verdict, the CURRENT generations and effective revision, a FRESH DB-clock lease,
//     and a resolvable recipient.
//   - a HOLD is a SUCCESSFUL evaluation that cannot fire, so it dis-arms burn: a rule sitting at CLEAR
//     with a held window is not a replacement for a member's burn alert.
//   - ROUTABILITY is checked HERE rather than cached, because schedule membership and channel
//     enablement change without touching any column on the service.
//   - membership is the CURRENT EFFECTIVE definition revision, never `service_member_refs` — those are
//     rewritten when a declaration is AUTHORED, while it becomes effective on its bucket boundary, so
//     a monitor added at 12:00:30 for a 12:01 revision would otherwise be muted at 12:00:40 by a
//     service still measuring the old definition.
//
// Everything ambiguous FAILS OPEN: the caller pages. A page that was not needed is noise; a page that
// was owed and never sent is the failure this feature exists to prevent.

// DelegationSignal is which replacement a monitor's alert would be delegated to.
type DelegationSignal string

const (
	// DelegationLive covers DOWN transitions (reminders included) and escalation steps.
	DelegationLive DelegationSignal = "live"
	// DelegationBurn covers FIRING burn alerts.
	DelegationBurn DelegationSignal = "burn"
)

// DelegationOwner is one service that is ACTIVELY covering a signal for a monitor.
type DelegationOwner struct {
	ServiceID string
	Slug      string
	Name      string
}

// DelegationVerdict is the answer for one (monitor, signal).
type DelegationVerdict struct {
	// Owners is non-empty only when suppression is warranted. Ordered by slug so the note text and
	// the tests are stable.
	Owners []DelegationOwner
	// FailOpenReason is set when the lookup could not conclude that a replacement is active. It is
	// the metric label and the UI's degradation reason, and it is never empty when Owners is empty:
	// "why is this monitor still paging" must be answerable.
	FailOpenReason string
}

// Suppress reports whether the caller may withhold delivery.
func (v DelegationVerdict) Suppress() bool { return len(v.Owners) > 0 }

// ActiveDelegation resolves whether ANY service actively covers `signal` for this monitor.
//
// The query answers all of arming in one statement, because a multi-step lookup would leave windows
// in which a service is armed for one clause and not another. It is deliberately NOT cached: a stale
// "no owner" pages twice and a stale "owner" pages never.
func (s *Store) ActiveDelegation(
	ctx context.Context, monitorID, projectID string, signal DelegationSignal,
) (DelegationVerdict, error) {
	if signal != DelegationLive && signal != DelegationBurn {
		return DelegationVerdict{}, fmt.Errorf("store: unknown delegation signal %q", signal)
	}
	rows, err := s.pool.Query(ctx, candidateCoverageSQL, monitorID, projectID)
	if err != nil {
		// The caller treats an error as fail-open; returning it lets the caller name the reason and
		// count it rather than guessing here.
		return DelegationVerdict{}, fmt.Errorf("store: active delegation: %w", err)
	}
	defer rows.Close()

	var out DelegationVerdict
	best := -1
	for rows.Next() {
		var o DelegationOwner
		var clauses serviceCoverageClauses
		dest := append([]any{&o.ServiceID, &o.Slug, &o.Name}, clauses.scanInto()...)
		if err := rows.Scan(dest...); err != nil {
			return DelegationVerdict{}, fmt.Errorf("store: scan delegation candidate: %w", err)
		}
		armed, reason := clauses.liveVerdict()
		if signal == DelegationBurn {
			armed, reason = clauses.burnVerdict()
		}
		if armed {
			out.Owners = append(out.Owners, o)
			continue
		}
		// The reason reported is the FURTHEST any candidate got. Two services may both fail to cover
		// this monitor for different reasons, and "one of them is merely un-routable" is the more
		// actionable of "not owned" and "unroutable" — it names a thing somebody can fix.
		if rank := coverageReasonRank(reason); rank > best {
			best, out.FailOpenReason = rank, reason
		}
	}
	if err := rows.Err(); err != nil {
		return DelegationVerdict{}, fmt.Errorf("store: iterate delegation candidates: %w", err)
	}
	if len(out.Owners) > 0 {
		out.FailOpenReason = ""
		return out, nil
	}
	if out.FailOpenReason == "" {
		// No candidate at all: no service in this project declares this monitor an SLI of its
		// EFFECTIVE definition. Distinct from a service that exists and is dis-armed, and the two
		// send an operator to different places.
		out.FailOpenReason = AlertReasonNoOwningService
	}
	return out, nil
}

// coverageReasonRank orders the reasons by how far a candidate got through the conjunction, so the
// verdict can report the nearest MISS across several candidates rather than an arbitrary one.
//
// This list IS the normative order published in §16.6b, and the table there is written in exactly
// this sequence with the rank in a column. They drifted apart once — the spec described "the table's
// own order" while the table was grouped by readability instead — and the tests of the day happened
// to choose pairs the two lists agreed on, so nothing noticed. `TestTheRankOrderIsTheOneTheSpecPublishes`
// pins a pair where the previous spellings disagreed.
func coverageReasonRank(reason string) int {
	for i, r := range []string{
		AlertReasonNoOwningService,
		AlertReasonNotOwned,
		AlertReasonNeverEvaluated,
		AlertReasonNoEnabledTarget,
		AlertReasonPolicyPagesNothing,
		AlertReasonStateNotPageable,
		AlertReasonRuleUnevaluated,
		AlertReasonHeld,
		AlertReasonGenerationChanged,
		AlertReasonRevisionChanged,
		AlertReasonEvaluationError,
		AlertReasonStaleLease,
		AlertReasonUnroutable,
		AlertReasonOnsetPending,
		AlertReasonOnsetUndelivered,
		AlertReasonLatchInconsistent,
	} {
		if r == reason {
			return i
		}
	}
	return 0
}

// candidateCoverageSQL is every service that could cover this monitor — one that names it as an SLI of
// its EFFECTIVE definition — with each clause of both conjunctions as its own boolean. The filtering
// used to happen in SQL, which answered "is anybody covering" and nothing else: every empty result
// became `no_active_owner`, whatever had actually failed, while the badge could name the exact clause.
// One query, one decision function, two surfaces.
var candidateCoverageSQL = `
	SELECT s.id, s.slug, s.name,` + serviceCoverageClausesSQL + `
	  FROM services s
	  LEFT JOIN service_alert_state st ON st.service_id = s.id AND st.project_id = s.project_id
	 WHERE s.project_id = $2` + effectiveSLIClause + `
	 ORDER BY s.slug`

// The routable predicate, shared by both signals. Both halves are live reads: a channel disabled after
// arming must dis-arm immediately, which a generation stamped on the service cannot see.
//
// A schedule arms only if one of its participants is STILL a live channel of this project.
// `jsonb_array_length(participants) > 0` was the old test, and it counts ids that nothing prunes:
// deleting a notification channel removes its row and leaves the id in every schedule that named it,
// and disabling one changes no JSON at all. A service could therefore suppress its members' alerts on
// the strength of a rotation resolving to a deleted channel, while its own page went nowhere — both
// paths silent, which is the single outcome §16.1 exists to prevent.
//
// It is deliberately no MORE permissive than `resolveServiceRecipientsTx`: this asks for a live
// participant, and the resolver falls back to the project's enabled channels when the current
// rotation names a dead one (§16.6's "a deleted or empty target falls back"). So anything armed here
// has somewhere to land.
//
// A live channel is an enabled one that is also a route under D31 rule 1 (FR-041a §4.6): a phone
// channel that cannot deliver is not one (phoneroute.go). The rule is TRUE for the four other types,
// which are judged exactly as before (P14). It is a variable rather than a constant only because the
// rule's text is built by phoneRouteSQL.
//
// Its two halves are named so each can be asked on its own; the predicate is their disjunction.
var routablePredicate = routablePredicateWithout("")

// routablePredicateWithout is routablePredicate with one channel left out of both halves: the channel
// whose id is the SQL expression without ("" leaves none out, which is routablePredicate itself). A
// phone channel's `only_route_for` (FR-041a §4.3) is the paging services routable by the first and
// not by the second, so the warning and the routing read one text and cannot disagree.
func routablePredicateWithout(without string) string {
	return `(
		    ` + routableSchedule(without) + `
		    OR ` + routableProjectChannels(without) + `
		)`
}

// routableScheduleSQL is the schedule half: a participant of the service's schedule that is a live
// channel of this project.
var routableScheduleSQL = routableSchedule("")

func routableSchedule(without string) string {
	return `EXISTS (SELECT 1 FROM oncall_schedules os
		             JOIN notification_channels pc
		               ON pc.project_id = os.project_id AND pc.enabled AND ` + phoneRouteSQL("pc") + channelLeftOut("pc", without) + `
		              AND os.participants @> to_jsonb(pc.id::text)
		            WHERE os.id = s.oncall_schedule_id AND os.project_id = s.project_id)`
}

// routableProjectChannelsSQL is the project half: any live channel of the service's project.
var routableProjectChannelsSQL = routableProjectChannels("")

func routableProjectChannels(without string) string {
	return `EXISTS (SELECT 1 FROM notification_channels nc
		                WHERE nc.project_id = s.project_id AND nc.enabled AND ` + phoneRouteSQL("nc") + channelLeftOut("nc", without) + `)`
}

// channelLeftOut is the clause that leaves the channel without out of a half's channels aliased alias.
func channelLeftOut(alias, without string) string {
	if without == "" {
		return ""
	}
	return " AND " + alias + ".id <> " + without
}

// §16.1's live policy clause, as TWO questions, because they fail for different reasons and an
// operator needs the difference.
//
// The old spelling was `cardinality(page_on) > 0 OR page_on_unknown` — "this policy pages SOMETHING".
// §16.1 asks whether it can page the CURRENT state, and the gap between those is a lost page: a
// service observed DEGRADED with `page_on = {down}` announces nothing at all, while its member's DOWN
// alert was suppressed on the strength of a policy that does not cover what is actually happening.
//
// The second question is newer and exists because of D-0176. A withheld onset leaves the service
// pageable-in-principle and silent in fact, so restoring the route would arm delegation in the
// instant BEFORE the next evaluation announces anything — the member falls silent first and the
// service speaks second.
//
// This paragraph once argued for asking only whether an announcement was OPEN, on the grounds that
// requiring `emitted_state = observed_state` dis-arms during a pageable→pageable transition and pages
// the members a second time for an outage somebody is already handling. That trade was decided the
// OTHER way, and the canonical §16.1 had said so all along: the duplicate page is noise, and the
// alternative is silence — a delivered DEGRADED announcement covering a service that has since
// observed DOWN and is still collecting its confirm streak, which hands the service's caution to the
// members as quiet. The clause below requires equality, a real sequence, and a delivery. The argument
// is kept as a record of what was weighed rather than deleted, because the cost it names is real and
// somebody will propose the swap again.
//
// `healthy`/`excluded` cover without any of it: there is nothing service-level to announce, so there
// is nothing a member's alert would be replacing.
// The policy must page SOMETHING at all — `page_on = {}` with `page_on_unknown` off is legal and
// replaces nothing, whatever the service is doing — AND it must cover the state the service is IN.
// Both halves are needed: dropping the first would arm a page-for-nothing policy while the service
// happens to be healthy, and a member going down would then be suppressed in the window before the
// service's own verdict caught up.
const livePageableStateSQL = `(
		    (cardinality(s.page_on) > 0 OR s.page_on_unknown)
		    AND (
		        st.observed_state IN ('healthy', 'excluded')
		        OR st.observed_state = ANY(s.page_on)
		        OR (st.observed_state = 'unknown' AND s.page_on_unknown)
		    )
		)`

// The announcement has to be OF THE STATE THE SERVICE IS IN, and it has to have a sequence.
//
// `emitted_state IS NOT NULL` was not that question, and the gap is a real suppression: a DEGRADED
// announcement is delivered, the service then observes DOWN and is still collecting its confirm
// streak, and for that whole window the stale DEGRADED counted as coverage — so a member monitor's
// own DOWN was suppressed in favour of a service alert that says something else. The confirm streak
// exists precisely so a service does not announce too early; treating the previous announcement as
// cover for the new state hands that delay to the members as silence.
//
// `emitted_seq > 0` belongs here for the same reason: a state with no sequence was never announced,
// and a row carrying `emitted_state` with a zero sequence is legacy or damage, not coverage.
const liveOnsetCommittedSQL = `(
		    st.observed_state IN ('healthy', 'excluded')
		    OR (st.live_firing
		        AND st.emitted_state = st.observed_state
		        AND st.emitted_seq > 0)
		)`

// liveOnsetDeliveredSQL is the same question one step further along (D-0179): the announcement did
// not merely get enqueued, it reached somebody. An onset the worker attempted and resolved to zero
// recipients is terminal — no retry fixes a deleted channel — and the latch stays firing, so without
// this clause a restored route re-arms coverage for a page NOBODY received.
//
// No `emitted_seq = 0` escape: it used to be here and it was a hole, because a never-announced state
// is not a delivered one. The clause above now refuses a zero sequence outright, so this one only
// ever runs against a real announcement.
const liveOnsetDeliveredSQL = `(
		    st.observed_state IN ('healthy', 'excluded')
		    OR st.delivered_seq >= st.emitted_seq
		)`

// THE definition of "the revision that governs right now", written once and shared by every arming
// clause. Two spellings of this question is how a membership check and a revision stamp come to
// disagree about which declaration is in force, so there is only one. The ordering matches the epoch
// resolver (`serviceepochs.go`): the latest boundary that has passed, and the highest revision when
// two share it.
const effectiveRevisionSQL = `
		    SELECT r.id
		      FROM service_definition_revisions r
		     WHERE r.service_id = s.id AND r.state = 'effective' AND r.effective_at <= now()
		     ORDER BY r.effective_at DESC, r.revision DESC
		     LIMIT 1`

// The effective-membership clause. `service_definition_revisions` is the declaration axis; the
// EFFECTIVE one is the latest revision whose boundary has passed, and its members are the SLI of that
// revision. Anything else would suppress on an authored-but-not-yet-effective declaration.
const effectiveSLIClause = `
		AND EXISTS (
		    SELECT 1 FROM service_definition_members m
		     WHERE m.revision_id = (` + effectiveRevisionSQL + `)
		       AND m.monitor_id = $1 AND m.role = 'sli'
		)`

// The revision half of the LIVE arming conjunction (§16.1), as a clause of `serviceCoverageClauses`:
// the successful evaluation must be OF the
// declaration that governs now, not merely fresh under the current config generation. Membership
// alone is not that check — it asks whether the monitor is an SLI of the current revision, while this
// asks whether the SERVICE'S VERDICT was computed from it. Without it a service still measuring the
// PREVIOUS definition suppresses a member of the NEW one it has never looked at, which is a page
// nobody sends. `revision_id IS NULL` (a pre-stamp row, or an evaluation that found no governing
// declaration) dis-arms, because absence of evidence is not coverage.
// The predicate ONE burn rule's latch must satisfy to be a replacement: quotable (a HOLD is a
// successful evaluation that cannot fire), for the current target and config generations, error-free
// and fresh. Written once because it is asked twice below, in opposite directions.
// A CLEAR covers by itself: the rule looked and had nothing to announce. A FIRE covers only once the
// announcement it implies has been COMMITTED — `firing` set and a sequence issued. The verdict and the
// latch must AGREE: `clear` while still firing is a state no ordinary evaluation produces, so it is
// read as corruption and fails open rather than being treated as coverage.
//
// `last_verdict = 'fire'` alone was the same defect the live arm had, one signal over: D-0176
// withholds a FIRE edge nobody can receive, leaving the verdict at `fire` with `firing` still false,
// so restoring the route armed burn coverage in the instant BEFORE the next evaluation announced
// anything. The member's own burn alert would fall silent for an onset that had never been sent.
const burnRuleCoversSQL = `
		           ((bs.last_verdict = 'clear' AND NOT bs.firing)
		            OR (bs.last_verdict = 'fire' AND bs.firing AND bs.emitted_seq > 0
		                AND bs.delivered_seq >= bs.emitted_seq))
		       AND bs.config_generation = s.alert_config_generation
		       AND bs.target_generation = t.alert_generation
		       AND bs.last_error IS NULL
		       AND now() < bs.lease_until`

// BURN coverage: §16.1's "**Any HOLD dis-arms BURN coverage**", which is a claim about the SERVICE's
// coverage and not about one row of it.
//
// The two halves are deliberate. The first says a replacement EXISTS at all; the second says NOTHING
// the service owns is blind. They differ the moment a service owns more than one rule — `burn_rules`
// is an array of up to four, and 00077 keys service targets by (service_id, window_name) so one
// service may hold several enabled targets — and a single JOIN over the rows answers only the first
// question. It would arm on "some rule is quotable" while a sibling rule sits at HOLD, which is the
// P0 §16.1 was written against, one level down: the member's own burn alert is muted by a
// replacement that is only partly able to speak.
//
// An enabled target with NO latch row at all (never evaluated, or no rules) also dis-arms: absence of
// evidence is not coverage. The consequence is a monitor burn page that may be redundant; the
// alternative is a burn page that never happens, and §16.1 does not trade the second for the first.
// burnReplacementExistsSQL is the FIRST half of burn coverage as a standalone predicate over `s`:
// a replacement exists at all. Named so the badge read can ask the same question in the same words.
const burnReplacementExistsSQL = `EXISTS (
	       SELECT 1
	         FROM sla_targets t
	         JOIN service_burn_alert_state bs
	           ON bs.service_id = s.id AND bs.project_id = s.project_id AND bs.sla_target_id = t.id
	        WHERE t.service_id = s.id AND t.burn_alert_enabled
	          AND (` + burnRuleCoversSQL + `))`

// burnNothingBlindSQL is the SECOND half: nothing the service owns is unable to speak. It walks the
// rows that EXIST, and an enabled target with no row at all fails it through the LEFT JOIN.
const burnNothingBlindSQL = `NOT EXISTS (
	       SELECT 1
	         FROM sla_targets t
	         LEFT JOIN service_burn_alert_state bs
	           ON bs.service_id = s.id AND bs.project_id = s.project_id AND bs.sla_target_id = t.id
	        WHERE t.service_id = s.id AND t.burn_alert_enabled
	          AND (bs.sla_target_id IS NULL OR NOT (` + burnRuleCoversSQL + `)))`

// burnEveryRuleLatchedSQL is the THIRD: a latch for EVERY declared rule, not merely for the rules
// that happen to have one. The clause above cannot see a rule declared with no row at all — adding a
// second rule to an armed target left coverage armed while the new rule had never been evaluated,
// and deleting one of two latch rows did the same. Cardinality is the honest test because the write
// path rejects duplicate canonical keys and prunes the rows of rules that no longer exist, so a
// declared rule and its latch row are one to one. Counting is also the only spelling that does not
// re-implement the canonical key in SQL — a second owner of that format is how a latch and a page
// come to disagree about identity.
const burnEveryRuleLatchedSQL = `NOT EXISTS (
	       SELECT 1
	         FROM sla_targets t
	        WHERE t.service_id = s.id AND t.burn_alert_enabled
	          AND (SELECT count(*)
	                 FROM service_burn_alert_state bs
	                WHERE bs.service_id = s.id AND bs.project_id = s.project_id
	                  AND bs.sla_target_id = t.id) <> jsonb_array_length(t.burn_rules))`

// RecordSuppression writes the visibility half of §16.1 and annotates the monitor's open incident, in
// ONE scoped operation — the same operation that resolved the owners, so a suppression cannot be
// counted without also being explainable.
//
// The row key is `(outbox_event_id, service_id, topic)`: the outbox is at-least-once, so a redelivery
// re-runs this and the key is what keeps an audit-shaped table from growing a duplicate per retry.
// Any error here FAILS OPEN — the caller delivers — because a suppression nobody can see is worse
// than a duplicate page.
func (s *Store) RecordSuppression(
	ctx context.Context, eventID, monitorID, projectID, topic string, owners []DelegationOwner,
) error {
	if len(owners) == 0 {
		return fmt.Errorf("store: record suppression with no owners")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin record suppression: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The tenant first (iter-0220, lock_order.go): the rows key-share the monitor and the services,
	// the note the open incident — siblings under the project that a deletion of the project reaches
	// in the order of its cascade triggers' names, which an upgraded database does not keep.
	if err := keyShareTenantTx(ctx, tx, projectID); err != nil {
		return err
	}
	// Then the monitor (step 4 of "Rows of monitors") and the owners, FOR KEY SHARE in ONE pass in id
	// order (lock_order.go, "Rows of services") — the locks each row's foreign keys take at its insert.
	// At the inserts, in the owners' slug order, the services came out of id order and closed a cycle
	// with every path that takes them in id order; and a monitor or an owner deleted since the verdict
	// met the foreign key (23503). Now a monitor gone is ErrNotFound, an owner gone is left out, and
	// no owner left is ErrNotFound (iter-0232 round 7).
	if lockedMonitor, err := lockMonitorRowsTx(ctx, tx, projectID, nil, []string{monitorID}); err != nil {
		return err
	} else if len(lockedMonitor) == 0 {
		return ErrNotFound
	}
	locks := serviceLocks{}
	for _, o := range owners {
		locks.add(serviceKeyShare, o.ServiceID)
	}
	locked, err := lockServiceRowsTx(ctx, tx, projectID, locks)
	if err != nil {
		return err
	}
	live := make([]DelegationOwner, 0, len(owners))
	for _, o := range owners {
		if locked[strings.ToLower(o.ServiceID)] {
			live = append(live, o)
		}
	}
	if len(live) == 0 {
		return ErrNotFound
	}
	owners = live

	names := make([]string, 0, len(owners))
	for _, o := range owners {
		names = append(names, o.Name)
		// lock-order: the owners' services, held FOR KEY SHARE by this transaction's pass of "Rows of services"
		// (lockServiceRowsTx) before the first insert.
		if _, err := tx.Exec(ctx, `
			INSERT INTO alert_suppressions (outbox_event_id, monitor_id, project_id, service_id, topic, reason)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (outbox_event_id, service_id, topic) DO NOTHING`,
			eventID, monitorID, projectID, o.ServiceID, topic, string(domain.SuppressionServiceDelegation),
		); err != nil {
			return fmt.Errorf("store: record suppression row: %w", err)
		}
	}
	// The note is idempotent on its marker prefix plus the OWNER SET: a changed set of covering
	// services is a different statement and deserves its own line, while a redelivery of the same
	// one adds nothing.
	if _, err := appendSuppressionNoteTx(ctx, tx, monitorID, names); err != nil {
		return fmt.Errorf("store: annotate suppression: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit record suppression: %w", err)
	}
	return nil
}

// appendSuppressionNoteTx is the delegation flavour of the dependency note, inside the caller's
// transaction so the row and the explanation cannot diverge.
//
// Its idempotency key is the marker prefix PLUS the rendered owner set: a redelivery of the same
// suppression adds nothing, while a CHANGED set of covering services is a different statement about
// who is answering and earns its own line.
func appendSuppressionNoteTx(
	ctx context.Context, tx pgx.Tx, monitorID string, ownerNames []string,
) (bool, error) {
	sorted := append([]string(nil), ownerNames...)
	sort.Strings(sorted)
	body := domain.SuppressionMarker + " notification delegated to " +
		strings.Join(sorted, ", ") + ", which owns paging for this monitor."
	ct, err := tx.Exec(ctx, `
		INSERT INTO incident_updates (incident_id, status, body, author)
		SELECT i.id, i.status, $2, 'system'
		  FROM incidents i
		 WHERE i.monitor_id = $1 AND i.source = 'auto' AND i.status <> 'resolved'
		   AND NOT EXISTS (
		       SELECT 1 FROM incident_updates u
		        WHERE u.incident_id = i.id AND u.author = 'system' AND u.body = $2
		   )
		 ORDER BY i.started_at DESC
		 LIMIT 1`, monitorID, body)
	if err != nil {
		return false, fmt.Errorf("store: append delegation note: %w", err)
	}
	// No open incident is a VALID outcome, not a failure: a monitor can be suppressed while its
	// incident has already resolved, and inventing one would be worse than saying nothing.
	return ct.RowsAffected() == 1, nil
}

// ServiceAlertSequence returns the CURRENT sequence for the latch the given alert belongs to, which
// delivery compares against the sequence stamped into that payload (§16.5).
//
// It takes the WHOLE payload rather than a few of its fields on purpose. The burn latch's identity is
// the tuple (service, project, target, rule) — 00077 keys service targets by (service_id,
// window_name), so one service may hold a 7d and a 30d target whose rules share a canonical key, and
// a lookup missing the target silently reads whichever of the two rows Postgres returns first. That
// is not a wrong number in a log line: it is one target's onset being dropped as superseded by the
// other target's sequence. Passing the payload makes an under-scoped call unwritable.
//
// `ErrNotFound` means the service, its target or its rule is gone — the caller decides what that
// implies, and the answers differ: an ONSET for a vanished service has nothing to announce, while a
// CLOSE must still reach the people who heard the onset, which is exactly why the episode outlives
// the service, the target and the rule.
func (s *Store) ServiceAlertSequence(ctx context.Context, a domain.ServiceAlert) (int64, error) {
	var seq int64
	var err error
	if a.Signal == domain.ServiceSignalBurn {
		// A burn payload without its identity cannot be fenced, and delivering it unfenced would
		// hand somebody a page whose ordering nobody checked. Fail loudly instead: the outbox
		// retries and dead-letters, which is visible, unlike a silently unfenced delivery.
		if a.SLATargetID == "" || a.RuleKey == "" {
			return 0, fmt.Errorf(
				"store: burn alert sequence: payload carries no target/rule identity (service %s)",
				a.ServiceID)
		}
		err = s.pool.QueryRow(ctx,
			`SELECT emitted_seq FROM service_burn_alert_state
			  WHERE service_id = $1 AND project_id = $2 AND sla_target_id = $3 AND rule_key = $4`,
			a.ServiceID, a.ProjectID, a.SLATargetID, a.RuleKey).Scan(&seq)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT emitted_seq FROM service_alert_state WHERE service_id = $1 AND project_id = $2`,
			a.ServiceID, a.ProjectID).Scan(&seq)
	}
	if noRows(err) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("store: service alert sequence: %w", err)
	}
	return seq, nil
}

// MarkServiceAlertDelivered records that this announcement reached at least ONE recipient, which is
// what §16.1 now means by a committed onset (D-0179).
//
// It is the delivery side of `ServiceAlertSequence` and takes the whole payload for the same reason:
// a burn latch's identity is (service, project, target, rule), and a call missing the target would
// credit one target's delivery to the other's onset. Advancing is MONOTONIC and guarded by the
// sequence, so it is idempotent under the retries at-least-once delivery guarantees, and a late
// retry of a superseded onset cannot mark the current one delivered.
//
// A CLOSE never comes through here. Coverage is about an announcement that is live; an ending has no
// coverage to confer, and crediting it would arm a service whose alert is over.
func (s *Store) MarkServiceAlertDelivered(ctx context.Context, a domain.ServiceAlert) error {
	if !a.Firing {
		return nil
	}
	var tag pgconn.CommandTag
	var err error
	if a.Signal == domain.ServiceSignalBurn {
		if a.SLATargetID == "" || a.RuleKey == "" {
			return fmt.Errorf(
				"store: mark burn alert delivered: payload carries no target/rule identity (service %s)",
				a.ServiceID)
		}
		tag, err = s.pool.Exec(ctx, `
			UPDATE service_burn_alert_state SET delivered_seq = $5
			 WHERE service_id = $1 AND project_id = $2 AND sla_target_id = $3 AND rule_key = $4
			   AND emitted_seq = $5 AND delivered_seq < $5`,
			a.ServiceID, a.ProjectID, a.SLATargetID, a.RuleKey, a.Seq)
	} else {
		tag, err = s.pool.Exec(ctx, `
			UPDATE service_alert_state SET delivered_seq = $3
			 WHERE service_id = $1 AND project_id = $2
			   AND emitted_seq = $3 AND delivered_seq < $3`,
			a.ServiceID, a.ProjectID, a.Seq)
	}
	if err != nil {
		return fmt.Errorf("store: mark service alert delivered: %w", err)
	}
	// No row is not an error and not a surprise: the latch may have moved on, been superseded, or
	// gone with its service. The guard is `emitted_seq = $seq`, so a miss means this delivery no
	// longer describes the current announcement, and crediting it would be the lie.
	_ = tag
	return nil
}

// MarkServiceAlertUndeliverable records that this announcement is KNOWN dead: it was attempted and
// reached nobody, and no retry is owed (D-0187).
//
// It is a different fact from "not delivered yet", which is also true of an event still sitting in
// the outbox, and the difference is the whole reason for a second column. The evaluator re-announces
// on THIS one; re-announcing on `delivered_seq < emitted_seq` would send a second copy of an event
// that was merely slow.
//
// Guarded by the sequence and monotonic, exactly like the delivery credit, so a retry of a
// superseded announcement cannot condemn the current one.
//
// And guarded by `delivered_seq`: an announcement that ALREADY reached somebody can never be
// condemned, whatever happens to the attempt afterwards. A partial delivery credits on the first
// attempt and can still fail the event — three channels reached, a fourth timing out — and the
// retries then run out. Condemning there would say nobody heard an announcement three people
// received, and the evaluator would page them all again. The guard is in the SQL rather than at the
// call site because there are two call sites and they fail differently.
func (s *Store) MarkServiceAlertUndeliverable(ctx context.Context, a domain.ServiceAlert) error {
	if !a.Firing {
		return nil
	}
	var err error
	if a.Signal == domain.ServiceSignalBurn {
		if a.SLATargetID == "" || a.RuleKey == "" {
			return fmt.Errorf(
				"store: mark burn alert undeliverable: payload carries no target/rule identity (service %s)",
				a.ServiceID)
		}
		_, err = s.pool.Exec(ctx, `
			UPDATE service_burn_alert_state SET undelivered_seq = $5
			 WHERE service_id = $1 AND project_id = $2 AND sla_target_id = $3 AND rule_key = $4
			   AND emitted_seq = $5 AND undelivered_seq < $5
			   AND delivered_seq < $5`,
			a.ServiceID, a.ProjectID, a.SLATargetID, a.RuleKey, a.Seq)
	} else {
		_, err = s.pool.Exec(ctx, `
			UPDATE service_alert_state SET undelivered_seq = $3
			 WHERE service_id = $1 AND project_id = $2
			   AND emitted_seq = $3 AND undelivered_seq < $3
			   AND delivered_seq < $3`,
			a.ServiceID, a.ProjectID, a.Seq)
	}
	if err != nil {
		return fmt.Errorf("store: mark service alert undeliverable: %w", err)
	}
	return nil
}

// MonitorDelegation is what BOTH signals conclude for one monitor, which is what a monitor's own
// page has to show: FR-021's approved design keeps a delegated monitor at full strength — its real
// status pill, plus a chip naming who pages instead of it — and that sentence needs the owner and
// the per-signal answer, not a boolean.
type MonitorDelegation struct {
	Live DelegationVerdict
	Burn DelegationVerdict
}

// MonitorDelegation resolves both signals through the SAME lookup delivery uses.
//
// Two queries rather than one on purpose: the two conjunctions are genuinely different (a service
// can replace DOWN transitions while its budget signal is held), and merging them into one statement
// would mean a third spelling of arming — which is precisely how a page and a badge come to
// disagree.
func (s *Store) MonitorDelegation(
	ctx context.Context, monitorID, projectID string,
) (MonitorDelegation, error) {
	var out MonitorDelegation
	var err error
	if out.Live, err = s.ActiveDelegation(ctx, monitorID, projectID, DelegationLive); err != nil {
		return MonitorDelegation{}, err
	}
	if out.Burn, err = s.ActiveDelegation(ctx, monitorID, projectID, DelegationBurn); err != nil {
		return MonitorDelegation{}, err
	}
	return out, nil
}
