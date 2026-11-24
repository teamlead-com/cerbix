package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// D31 rule 1 — "deliverable by configuration" — as SQL fragments. A phone channel is phoned only when
// every clause below holds; the first clause that fails is the reason it is not (R11). The fragments
// read typed columns only (D36) — the channel's, the instance's typed telephony columns and the
// project's own block's (project_telephony, FR-041c §6.5) — so every predicate that embeds them stays
// SQL. A voice channel's clause reads can_place_calls, D3's one condition "the provider can place
// calls" (not generic_http, not twilio with a Messaging Service SID as `from`), generated beside the
// provider in both tables (migrations 00120, 00122): the project's block's when it has one, else the
// instance's.
//
// "Telephony in effect" is the instance's switch AND the block's when the project has one: the
// instance's switch is the master switch (§6.5, owner 2026-11-23).
//
// A channel that fails ONLY that clause — telephony not in effect, or voice under a provider that
// cannot call — is still a route when it names a live fallback (FR-041c §6.3): a channel of its
// project that exists, is enabled and is not a phone channel. Its reason is still the telephony
// clause's (the DTO shows it beside `via: "fallback"`, the send path records it on the row), but it
// is a route in every predicate. So the reason and the route are two fragments:
//
//   - phoneRouteReasonSQL: the displayed reason, R11's order unchanged;
//   - phoneRouteSQL: TRUE for a route — no reason, or a reason of the telephony clause alone with a
//     live fallback; phoneRouteViaFallbackSQL is the second half alone.
//
// The channel DTO's `deliverable` (scanChannel) and PhoneTargets read the reason and the via-fallback
// flag; the voice retry's verdict reads the reason alone (a retry of a channel kept a route by its
// fallback closes with the telephony reason, and the fallback takes it from there); the route
// predicates — routablePredicate, resolveServiceRecipientsTx, step resolution — embed phoneRouteSQL
// (FR-041a Task 9). One text for all of them, so the DTO never
// says "route" about a channel a predicate refuses, or the other way round.
//
// For the four other channel types the reason is NULL and phoneRouteSQL is TRUE: they are judged
// exactly as today wherever the fragment is added (P14) — a disabled Slack channel on an escalation
// step is still what it was.

// phoneRouteEarlyTemplate is the clauses of rule 1 a person fixes first, in R11's order: who is phoned
// and whether the channel is on. NULL when they all hold.
const phoneRouteEarlyTemplate = `(CASE
	WHEN {c}.recipient = 'user' AND {c}.recipient_user_id IS NULL THEN 'recipient_deleted'
	WHEN {c}.recipient = 'number' AND {c}.number_verified_at IS NULL THEN 'number_unverified'
	WHEN NOT {c}.enabled THEN 'disabled'
END)`

// phoneRouteTelephonyTemplate is the telephony clause: whether telephony is in effect for the
// channel's project, and for a voice channel whether the effective provider can place calls. NULL when
// it holds. With no instance row telephony was never saved: off.
const phoneRouteTelephonyTemplate = `(CASE
	WHEN NOT (COALESCE((SELECT {c}_ts.telephony_enabled FROM instance_settings {c}_ts WHERE {c}_ts.id), false)
	      AND COALESCE((SELECT {c}_pt.enabled FROM project_telephony {c}_pt WHERE {c}_pt.project_id = {c}.project_id), true))
		THEN 'telephony_disabled'
	WHEN {c}.type = 'voice'
	 AND NOT COALESCE((SELECT {c}_pt.can_place_calls FROM project_telephony {c}_pt WHERE {c}_pt.project_id = {c}.project_id),
	                  (SELECT {c}_ts.telephony_can_place_calls FROM instance_settings {c}_ts WHERE {c}_ts.id), true)
		THEN 'voice_unsupported_by_provider'
END)`

// phoneRouteLateTemplate is the clauses that follow the telephony clause: whether the person can still
// be phoned. NULL when they hold (a `number` channel has none here).
const phoneRouteLateTemplate = `(CASE
	WHEN {c}.recipient = 'user' AND NOT ` + phoneRecipientEligibleTemplate + ` THEN 'recipient_not_eligible'
	WHEN {c}.recipient = 'user' AND NOT EXISTS (
		SELECT 1 FROM user_phones {c}_up
		 WHERE {c}_up.user_id = {c}.recipient_user_id AND {c}_up.verified_at IS NOT NULL)
		THEN 'no_verified_number'
END)`

// phoneFallbackLiveTemplate is §6.3's live fallback of the channel {c}: the channel it names exists in
// its project (the composite key keeps it there), is enabled and is not a phone channel. FALSE when it
// names none.
const phoneFallbackLiveTemplate = `EXISTS (
		SELECT 1 FROM notification_channels {c}_fb
		 WHERE {c}_fb.id = {c}.fallback_channel_id AND {c}_fb.project_id = {c}.project_id
		   AND {c}_fb.enabled AND {c}_fb.type NOT IN ('sms', 'voice'))`

// phoneRouteReasonTemplate is the displayed reason over a channel row aliased {c}, in R11's order: the
// early clauses, then the telephony clause, then the late ones. COALESCE stops at the first that fails.
const phoneRouteReasonTemplate = `(CASE
	WHEN {c}.type NOT IN ('sms', 'voice') THEN NULL
	ELSE COALESCE(` + phoneRouteEarlyTemplate + `, ` + phoneRouteTelephonyTemplate + `, ` + phoneRouteLateTemplate + `)
END)`

// phoneRouteViaFallbackTemplate is TRUE for a phone channel that is a route only through its fallback:
// every clause but the telephony one holds, that one fails, and the fallback is live.
const phoneRouteViaFallbackTemplate = `(CASE
	WHEN {c}.type NOT IN ('sms', 'voice') THEN false
	WHEN ` + phoneRouteEarlyTemplate + ` IS NOT NULL THEN false
	WHEN ` + phoneRouteTelephonyTemplate + ` IS NULL THEN false
	WHEN ` + phoneRouteLateTemplate + ` IS NOT NULL THEN false
	ELSE ` + phoneFallbackLiveTemplate + `
END)`

// phoneRouteTemplate is TRUE for a route: every non-phone channel; a phone channel whose clauses all
// hold; and one that fails only the telephony clause and names a live fallback.
//
// A failing telephony clause without a live fallback is decided before the late clauses — the cheap
// reads before the eligibility join (same answer either way: such a channel is no route).
const phoneRouteTemplate = `(CASE
	WHEN {c}.type NOT IN ('sms', 'voice') THEN true
	WHEN ` + phoneRouteEarlyTemplate + ` IS NOT NULL THEN false
	WHEN ` + phoneRouteTelephonyTemplate + ` IS NOT NULL AND NOT ` + phoneFallbackLiveTemplate + ` THEN false
	WHEN ` + phoneRouteLateTemplate + ` IS NOT NULL THEN false
	WHEN ` + phoneRouteTelephonyTemplate + ` IS NULL THEN true
	ELSE ` + phoneFallbackLiveTemplate + `
END)`

// phoneRecipientEligibleTemplate is §4.3's eligible recipient of the channel {c}'s project, for the
// user {u}: a human who reaches the project through a project membership, an organization-level
// membership of its organization, or global admin. Any role counts — access, not permission, makes
// a person reachable.
const phoneRecipientEligibleTemplate = `EXISTS (
		SELECT 1 FROM users {c}_u JOIN projects {c}_p ON {c}_p.id = {c}.project_id
		 WHERE {c}_u.id = {u} AND {c}_u.kind = 'human'
		   AND ({c}_u.is_global_admin OR EXISTS (
		        SELECT 1 FROM memberships {c}_m
		         WHERE {c}_m.user_id = {c}_u.id AND {c}_m.org_id = {c}_p.org_id
		           AND ({c}_m.project_id IS NULL OR {c}_m.project_id = {c}_p.id))))`

// phoneRouteFragment instantiates a template for a channel row aliased alias (a plain SQL
// identifier), the eligibility clause's user being the channel's recipient.
func phoneRouteFragment(template, alias string) string {
	return strings.ReplaceAll(strings.ReplaceAll(template, "{u}", "{c}.recipient_user_id"), "{c}", alias)
}

// phoneRouteReasonSQL is the reason a channel row aliased alias is not phoned, NULL when it is phoned
// or is not a phone channel. On a channel that is a route only through its fallback it is the
// telephony clause's reason (phoneRouteViaFallbackSQL tells the two apart).
func phoneRouteReasonSQL(alias string) string {
	return phoneRouteFragment(phoneRouteReasonTemplate, alias)
}

// phoneRouteViaFallbackSQL is TRUE when a channel row aliased alias is a route only through its live
// fallback (FR-041c §6.3).
func phoneRouteViaFallbackSQL(alias string) string {
	return phoneRouteFragment(phoneRouteViaFallbackTemplate, alias)
}

// phoneFallbackLiveSQL is TRUE when a channel row aliased alias names a live fallback.
func phoneFallbackLiveSQL(alias string) string {
	return phoneRouteFragment(phoneFallbackLiveTemplate, alias)
}

// phoneRouteSQL is TRUE when a channel row aliased alias is a route as far as D31 rule 1 goes: every
// non-phone channel, a phone channel with no reason against it, and one kept a route by its live
// fallback.
func phoneRouteSQL(alias string) string {
	return phoneRouteFragment(phoneRouteTemplate, alias)
}

// phoneRecipientEligibleSQL is the eligibility clause of a `user` channel row aliased alias for the
// user id bound at userParam (a placeholder such as "$2"): the check of a create or a retarget, made
// against the row before it names the user.
func phoneRecipientEligibleSQL(alias, userParam string) string {
	return strings.ReplaceAll(strings.ReplaceAll(phoneRecipientEligibleTemplate, "{u}", userParam), "{c}", alias)
}

// PhoneChannelsOnlyRouteFor answers §4.3's `only_route_for` for each sms and voice channel among ids:
// the paging services (owns_paging) of the channel's project that are routable now and would not be
// routable without the channel — routablePredicate and routablePredicateWithout, the route predicate
// of D31 itself, so the warning and the routing cannot disagree. At most maxServicesWithoutRoute per
// channel, ordered by project name then slug like the 409 of a telephony save (R10) — in byte order,
// COLLATE "C", as that 409 sorts in Go, whatever the database's collation — with the total.
// Every phone channel among ids has an entry, an empty one when it is nobody's only route (a channel
// that is not a route itself is never one); the four other types and unknown ids have none.
func (s *Store) PhoneChannelsOnlyRouteFor(ctx context.Context, ids []string) (map[string]domain.OnlyRouteFor, error) {
	out := map[string]domain.OnlyRouteFor{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT c.id::text FROM notification_channels c
		 WHERE c.id = ANY($1::uuid[]) AND c.type IN ('sms', 'voice')`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: phone channels for only_route_for: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan phone channel for only_route_for: %w", err)
		}
		out[id] = domain.OnlyRouteFor{Services: []domain.ServiceWithoutRoute{}}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: phone channels for only_route_for: %w", err)
	}
	if len(out) == 0 {
		return out, nil
	}
	rows, err = s.pool.Query(ctx, `
		SELECT channel_id, project, service, slug, total FROM (
		    SELECT c.id::text AS channel_id, p.name AS project, s.name AS service, s.slug AS slug,
		           count(*) OVER (PARTITION BY c.id) AS total,
		           row_number() OVER (PARTITION BY c.id ORDER BY p.name COLLATE "C", s.slug COLLATE "C", s.id) AS n
		      FROM notification_channels c
		      JOIN services s ON s.project_id = c.project_id
		      JOIN projects p ON p.id = s.project_id
		     WHERE c.id = ANY($1::uuid[]) AND c.type IN ('sms', 'voice')
		       AND s.owns_paging
		       AND `+routablePredicate+`
		       AND NOT `+routablePredicateWithout("c.id")+`
		) x
		 WHERE n <= $2
		 ORDER BY channel_id, n`, ids, maxServicesWithoutRoute)
	if err != nil {
		return nil, fmt.Errorf("store: only_route_for: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var svc domain.ServiceWithoutRoute
		var total int
		if err := rows.Scan(&id, &svc.Project, &svc.Service, &svc.Slug, &total); err != nil {
			return nil, fmt.Errorf("store: scan only_route_for: %w", err)
		}
		o := out[id]
		o.Services, o.Total = append(o.Services, svc), total
		out[id] = o
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: only_route_for: %w", err)
	}
	return out, nil
}
