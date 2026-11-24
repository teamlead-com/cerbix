package metrics

import (
	"maps"
	"sort"
)

// The FR-041a and FR-041b phone families (docs/specs/func-phone-alerts.md §9). Every label has a CLOSED
// set and none follows its input — no project, channel, user or number, ever (P3) — so a value outside
// its set is dropped, never recorded under the offending value. The recorders are the delivery path's
// (notify) and the inbound routes' (api), and return nothing, like the outbox-facing change recorders.

var (
	phoneKinds     = map[string]bool{"sms": true, "voice": true}
	phoneProviders = map[string]bool{"twilio": true, "generic_http": true, "none": true}
	// phoneDeliveryReasons are the FINAL reasons of parts (a), (b) and (c) (§4.5): a finished row.
	// `sending` is not one.
	phoneDeliveryReasons = map[string]bool{
		"sent": true, "provider_unreachable": true, "provider_rejected": true, "outcome_unknown": true,
		"not_deliverable": true, "voice_unsupported_by_provider": true, "telephony_disabled": true,
		"storm_limited": true, "incident_settled": true, "quota_exceeded": true, "quiet_hours_deferred": true,
	}
	// phoneInboundKinds are the three inbound routes (§5.1): a reply SMS, a keypress, a status callback.
	phoneInboundKinds = map[string]bool{"sms": true, "gather": true, "status": true}
	// phoneInboundResults is R30's closed set: what an inbound request came to.
	phoneInboundResults = map[string]bool{
		"acknowledged": true, "already_acknowledged": true, "already_resolved": true, "no_incident": true,
		"several_open": true, "wrong_code": true, "no_open_code": true, "permission_gone": true,
		"snoozed": true, "snooze_shortened": true, "snooze_limit": true, "snooze_no_ladder": true,
		"minutes_invalid": true, "help": true, "help_suppressed": true, "stranger": true,
		"guessing_locked": true, "guess_limit_reached": true, "number_not_current": true, "goodbye": true,
		"recorded": true, "forbidden": true, "rate_limited": true,
	}
	phoneQuotaScopes = map[string]bool{"instance": true, "project": true, "storm": true}
	phoneQuotaEvents = map[string]bool{"warn_80": true, "exceeded": true}
	// phoneVoiceRetryResults is what came of a voice retry, beyond the child row the deliveries family
	// counts (§5.4): `abandoned`, a retry not placed 10 minutes after its retry_at, which writes no row.
	phoneVoiceRetryResults = map[string]bool{"abandoned": true}
)

type phoneDeliveryKey struct{ kind, provider, reason string }

type phoneQuotaKey struct{ scope, kind, event string }

type phoneInboundKey struct{ kind, result string }

// phoneMetrics is the phone surface as held inside Registry, guarded by Registry.mu.
type phoneMetrics struct {
	deliveries map[phoneDeliveryKey]uint64
	inbound    map[phoneInboundKey]uint64
	quota      map[phoneQuotaKey]uint64
	retries    map[string]uint64 // by result
	// instanceQuota is the leader's gauge of the instance's counters (sms segments, call minutes); nil
	// until published and after leadership is lost (phone_quota.go).
	instanceQuota *[2]int64
}

// RecordPhoneDelivery counts one finished phone delivery row:
// cerbix_phone_deliveries_total{kind,provider,reason}.
func (r *Registry) RecordPhoneDelivery(kind, provider, reason string) {
	if !phoneKinds[kind] || !phoneProviders[provider] || !phoneDeliveryReasons[reason] {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phone.deliveries == nil {
		r.phone.deliveries = map[phoneDeliveryKey]uint64{}
	}
	r.phone.deliveries[phoneDeliveryKey{kind, provider, reason}]++
}

// RecordPhoneInbound counts one inbound telephony request by route and result:
// cerbix_phone_inbound_total{kind,result} (R30). Neither label ever carries a number, a code or a
// route key: both are closed sets, and a value outside them is dropped.
func (r *Registry) RecordPhoneInbound(kind, result string) {
	if !phoneInboundKinds[kind] || !phoneInboundResults[result] {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phone.inbound == nil {
		r.phone.inbound = map[phoneInboundKey]uint64{}
	}
	r.phone.inbound[phoneInboundKey{kind, result}]++
}

// RecordPhoneQuotaEvent counts one quota or storm-guard event:
// cerbix_phone_quota_events_total{scope,kind,event}. Part (a) records the storm guard's `exceeded`.
func (r *Registry) RecordPhoneQuotaEvent(scope, kind, event string) {
	if !phoneQuotaScopes[scope] || !phoneKinds[kind] || !phoneQuotaEvents[event] {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phone.quota == nil {
		r.phone.quota = map[phoneQuotaKey]uint64{}
	}
	r.phone.quota[phoneQuotaKey{scope, kind, event}]++
}

// RecordPhoneVoiceRetry counts one voice retry by what came of it:
// cerbix_phone_voice_retries_total{result} (§5.4 "Not later than 10 minutes"). The scheduler leader
// records it; the label is a closed set, never a delivery id.
func (r *Registry) RecordPhoneVoiceRetry(result string) {
	if !phoneVoiceRetryResults[result] {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phone.retries == nil {
		r.phone.retries = map[string]uint64{}
	}
	r.phone.retries[result]++
}

func (p phoneMetrics) snapshot() phoneMetrics {
	cp := phoneMetrics{deliveries: maps.Clone(p.deliveries), inbound: maps.Clone(p.inbound), quota: maps.Clone(p.quota),
		retries: maps.Clone(p.retries)}
	if p.instanceQuota != nil {
		q := *p.instanceQuota
		cp.instanceQuota = &q
	}
	return cp
}

func (p phoneMetrics) write(w *prometheusWriter) {
	if len(p.deliveries) > 0 {
		w.println("# HELP cerbix_phone_deliveries_total Finished phone deliveries by channel kind, provider and reason.")
		w.println("# TYPE cerbix_phone_deliveries_total counter")
		for _, k := range sortedKeysBy(p.deliveries, func(k phoneDeliveryKey) string { return k.kind + "\x00" + k.provider + "\x00" + k.reason }) {
			w.printf("cerbix_phone_deliveries_total{kind=%q,provider=%q,reason=%q} %d\n", k.kind, k.provider, k.reason, p.deliveries[k])
		}
	}
	if len(p.inbound) > 0 {
		w.println("# HELP cerbix_phone_inbound_total Inbound telephony requests by route and result.")
		w.println("# TYPE cerbix_phone_inbound_total counter")
		for _, k := range sortedKeysBy(p.inbound, func(k phoneInboundKey) string { return k.kind + "\x00" + k.result }) {
			w.printf("cerbix_phone_inbound_total{kind=%q,result=%q} %d\n", k.kind, k.result, p.inbound[k])
		}
	}
	if len(p.quota) > 0 {
		w.println("# HELP cerbix_phone_quota_events_total Phone quota and storm-guard events by scope, channel kind and event.")
		w.println("# TYPE cerbix_phone_quota_events_total counter")
		for _, k := range sortedKeysBy(p.quota, func(k phoneQuotaKey) string { return k.scope + "\x00" + k.kind + "\x00" + k.event }) {
			w.printf("cerbix_phone_quota_events_total{scope=%q,kind=%q,event=%q} %d\n", k.scope, k.kind, k.event, p.quota[k])
		}
	}
	p.writeInstanceQuota(w)
	if len(p.retries) > 0 {
		w.println("# HELP cerbix_phone_voice_retries_total Voice retries by what came of them; abandoned: not placed 10 minutes after their retry time.")
		w.println("# TYPE cerbix_phone_voice_retries_total counter")
		for _, k := range sortedKeysBy(p.retries, func(k string) string { return k }) {
			w.printf("cerbix_phone_voice_retries_total{result=%q} %d\n", k, p.retries[k])
		}
	}
}

// sortedKeysBy returns m's keys ordered by their sort text (deterministic /metrics output).
func sortedKeysBy[K comparable, V any](m map[K]V, text func(K) string) []K {
	ks := make([]K, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return text(ks[i]) < text(ks[j]) })
	return ks
}
