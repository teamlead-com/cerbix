<script setup lang="ts">
// FR-041a §4.5 and §5.5, mock §4 (4a–4g): the incident page's Phone panel — every phone delivery
// made for this incident, with its reason. The view reads `GET /incidents/{id}/phone-activity` and
// hands the answer here; this component decides whether there is a panel and draws it.
//
// - WHEN (revision 6, §5.5): a panel when the incident has a delivery, or when phone alerts are on
//   (`/me` `telephony_enabled`). Off and no delivery → nothing at all (4g-1), so an instance that does
//   not use phones sees nothing new. The rule reads the list first: a trace is never hidden because
//   the switch is off now (4g-2, P7). A FAILED read is 4d whatever the switch says, because the
//   deliveries are unknown. While the list is being read, nothing is drawn.
// - ORDER: the API's — oldest first, as the Timeline above it (P3-2). Never re-sorted.
// - A ROW is PhoneDeliveryRow, shared with a channel's Deliveries list: the reason chip, then the
//   channel, the mask (never a number), SMS / Call and the alert. The alert drops the subject's name,
//   which the page's header already shows ("Service alert · down").
// - Nothing here is posted as an update, and no public view shows it (D22, P19): hence the chip
//   "not on the status page".
//
// Part (b) (§5.5, mock phone-alerts-b 4h–4o):
// - The same read carries the ACTIONS made from a phone and the `snooze`. Deliveries and actions are
//   ONE list, oldest first, merged by time (`incidentActivityEntries`); an action is PhoneActionRow.
//   A retry stays where its time puts it (4i) and is drawn joined, "retry of the HH:MM:SS call".
// - WHEN gains the actions: a panel when there is a delivery OR an action, or telephony is on.
// - The snooze strip (PhoneSnoozeStrip) heads the list while the incident is open and unacknowledged;
//   `settled` (acknowledged or resolved) takes it away and leaves the snooze rows (4m). `now` is the
//   page's clock, so the window's "left" counts down and a snooze that ends on the page turns into
//   4l. Every number of the 4 h limit comes from the answer alone (`granted_seconds`, §5.5 revision
//   14) — the page's clock never feeds one.
// - The reply code's state is printed on a delivery here, never the code (§4.5).
//
// Part (c) (§6.1, §6.3, §6.4, mock phone-alerts-c 4q–4z): nothing new on the panel itself. The shared
// row draws the reasons `quota_exceeded` / `quiet_hours_deferred`, the square fallback chip and its why
// (lib/phoneFallback.ts), and "Rang through quiet hours: …" on a call or an SMS.
import { computed } from "vue";
import PhoneActionRow from "@/components/PhoneActionRow.vue";
import PhoneDeliveryRow from "@/components/PhoneDeliveryRow.vue";
import PhoneSnoozeStrip from "@/components/PhoneSnoozeStrip.vue";
import {
  type IncidentSnooze,
  type PhoneAction,
  type PhoneDelivery,
  alertSummary,
  incidentActivityEntries,
  kindLabel,
  retryOutcome,
  snoozeStrip,
} from "@/lib/phone";

const props = withDefaults(
  defineProps<{
    state: "loading" | "ready" | "failed";
    deliveries: PhoneDelivery[];
    telephonyEnabled: boolean;
    actions?: PhoneAction[];
    snooze?: IncidentSnooze | null;
    settled?: boolean;
    now?: number;
  }>(),
  { actions: () => [], snooze: null, settled: false, now: undefined },
);

const hasActivity = computed(() => props.deliveries.length > 0 || props.actions.length > 0);
const shown = computed(() => props.state === "failed" || (props.state === "ready" && (hasActivity.value || props.telephonyEnabled)));
const count = computed(() => {
  const n = props.deliveries.length;
  const a = props.actions.length;
  const parts: string[] = [];
  if (n) parts.push(n === 1 ? "1 delivery" : `${n} deliveries`);
  if (a) parts.push(a === 1 ? "1 action" : `${a} actions`);
  return parts.join(" · ");
});
const clockNow = computed(() => props.now ?? Date.now());
const entries = computed(() => incidentActivityEntries(props.deliveries, props.actions, props.snooze));
const strip = computed(() =>
  props.state === "ready"
    ? snoozeStrip(props.snooze, props.actions, { now: clockNow.value, settled: props.settled })
    : null,
);
const PILL = "inline-flex items-center whitespace-nowrap rounded-full border border-border px-2 py-px text-[11px] text-ink-3";
</script>

<template>
  <section v-if="shown" class="mb-5 rounded border border-border bg-surface shadow-card" data-testid="incident-phone-panel">
    <header class="flex flex-wrap items-center gap-[10px] border-b border-border px-4 py-[13px]">
      <h2 class="text-[13px] font-semibold" data-testid="incident-phone-title">Phone</h2>
      <span v-if="state === 'ready' && hasActivity" :class="PILL" data-testid="incident-phone-count">{{ count }}</span>
      <span :class="[PILL, 'ml-auto']" data-testid="incident-phone-public">not on the status page</span>
    </header>

    <span
      v-if="state === 'failed'"
      class="mx-4 my-3 inline-flex items-center gap-[6px] rounded-[6px] border border-dashed border-border-strong px-[9px] py-1 text-[12.5px] text-ink-3"
      data-testid="incident-phone-unavailable"
    >Phone activity could not be read — this is not “nothing was sent”.</span>
    <PhoneSnoozeStrip v-if="strip" :strip="strip" />
    <p v-if="state === 'ready' && !hasActivity" class="px-4 py-[22px] text-center text-[13px] text-ink-3" data-testid="incident-phone-empty">No phone alert was sent for this incident.</p>
    <div v-else-if="state === 'ready'">
      <template v-for="e in entries" :key="e.type === 'delivery' ? `d-${e.entry.delivery.id}` : `a-${e.action.action.id}`">
        <PhoneActionRow v-if="e.type === 'action'" :entry="e.action" />
        <PhoneDeliveryRow
          v-else
          :delivery="e.entry.delivery"
          when="ago"
          :child="e.entry.child"
          :retry-of-clock="e.entry.retryOfClock"
          :retry-at-clock="e.entry.retryAtClock"
          show-ack
        >
          <span class="font-medium" data-testid="delivery-channel">{{ e.entry.delivery.channel_name }}</span>
          <!-- A retry closed without a call shows no number (mock 3h, 4i): nothing was dialled. -->
          <span
            v-if="e.entry.delivery.number_masked && !(e.entry.child && retryOutcome(e.entry.delivery.reason) === 'Not called again')"
            class="font-mono text-[12px] text-ink-2"
            data-testid="delivery-mask"
          >{{ e.entry.delivery.number_masked }}</span>
          <span class="inline-flex items-center gap-[5px] whitespace-nowrap text-[12px] text-ink-2" data-testid="delivery-kind">
            <svg v-if="e.entry.delivery.kind === 'voice'" viewBox="0 0 24 24" class="h-[13px] w-[13px] flex-none" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M5 4h4l2 5-3 2a11 11 0 0 0 5 5l2-3 5 2v4a2 2 0 0 1-2 2A16 16 0 0 1 3 6a2 2 0 0 1 2-2" /></svg>
            <svg v-else viewBox="0 0 24 24" class="h-[13px] w-[13px] flex-none" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M4 5h16v11H8l-4 4z" /></svg>
            {{ kindLabel(e.entry.delivery.kind) }}
          </span>
          <!-- A retry says whether it called again in place of the alert, which its call above names. -->
          <span class="text-ink-3" data-testid="delivery-alert">{{
            e.entry.child ? retryOutcome(e.entry.delivery.reason) : alertSummary(e.entry.delivery, { withSubject: false })
          }}</span>
        </PhoneDeliveryRow>
      </template>
    </div>
  </section>
</template>
