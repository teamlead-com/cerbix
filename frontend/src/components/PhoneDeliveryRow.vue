<script setup lang="ts">
// FR-041a §4.5, mock 3g and 4a/4b: ONE phone delivery as a row, shared by the two lists that show
// deliveries — a channel's last 50 (Settings, ChannelDeliveriesPanel) and the incident's Phone panel
// (IncidentPhonePanel) — so a delivery reads the same in both.
//
// The row draws what both lists have in common: the time column, the reason chip that leads the
// first line, the second line and the why sentence. The rest of the first line differs per list
// (a channel's list names the alert and the incident; the incident's names the channel and the
// kind), so the parent puts it in the default slot, after the chip.
//
// Every word comes from lib/phone.ts:
// - the reason chip and its hue (`deliveryReasonLabel`, `deliveryReasonTone`);
// - `deliveryDetail`: HTTP status, provider code, attempts — never "timeout" or "retrying"; a storm
//   limit named from `notes`, never its value; the recipient's name for a not_deliverable cause;
// - `deliveryNotes`: the link notes with their words; an unknown note as its raw chip alone (P7).
// The time is the viewer's local clock with the offset in force at the instant (NFR-025, D-0235);
// its second line is the calendar day (`when: "day"`, mock 3g) or the age (`when: "ago"`, mock 4a,
// as the incident's Timeline above it prints its times).
//
// Part (b) (mock phone-alerts-b 3h, 3i, 4h–4o; spec §4.5, §5.4):
// - the provider's final report (`callbackChip`) is the OUTLINED chip right after the reason chip:
//   two chips, two facts — "Sent" is the provider's acceptance and a later report never rewrites it;
// - a retry (`child`) is drawn with the joining rule on its content column, and its second line
//   starts "retry of the HH:MM:SS call" (`retryOfClock`; nothing when that call is not in the list);
// - a call whose retry is due and not yet written ends its second line with "calling again at …"
//   (`retryAtClock`, the row's `retry_at`);
// - `showAck` (the incident's panel only — a channel's list draws no code state, mock 3i) prints the
//   reply code's state, "reply code · open|closed"; never the code itself, which no read returns. On
//   a SENT SMS to a fixed number, which never carries one, it says why instead: "no reply code: a
//   fixed number names nobody" (`deliveryAck`, mock 4h, owner ruling 2026-11-20).
//
// Part (c) (mock phone-alerts-c 3o, 4s–4v; spec §6.3, §4.5), words from lib/phoneFallback.ts:
// - the fallback outcome is the SQUARE chip after the reason chip and the provider's report, before
//   the slot: "Fallback · delivered · oncall-slack". Drawn iff the row carries a `fallback_status`
//   (null on a phoned row, on a reason not handed over and on a handed row not judged yet) — never
//   inferred from the reason;
// - its why sentence follows the row's own why (`deliveryWhy`); an `outcome_unknown` whose fallback
//   delivered says so instead of "not counted as delivered" (4u-2); a retry row's failed fallback is
//   final (4v-2).
import { computed } from "vue";
import { CHIP_BASE } from "@/lib/gate";
import { relTime } from "@/lib/incident";
import {
  type PhoneDelivery,
  CALLBACK_TONE_CLASS,
  DELIVERY_TONE_CLASS,
  callbackChip,
  deliveryAck,
  deliveryDetail,
  deliveryNotes,
  deliveryReasonLabel,
  deliveryReasonTone,
} from "@/lib/phone";
import { FALLBACK_CHIP_CLASS, FALLBACK_WORD_CLASS, deliveryWhy, fallbackMark } from "@/lib/phoneFallback";
import { instantClockDayLabel } from "@/lib/wallclock";

const props = withDefaults(
  defineProps<{
    delivery: PhoneDelivery;
    when?: "day" | "ago";
    child?: boolean;
    retryOfClock?: string | null;
    retryAtClock?: string | null;
    showAck?: boolean;
  }>(),
  { when: "day", child: false, retryOfClock: null, retryAtClock: null, showAck: false },
);

const at = computed(() => instantClockDayLabel(props.delivery.created_at));
const detail = computed(() => deliveryDetail(props.delivery));
const notes = computed(() => deliveryNotes(props.delivery));
const fallback = computed(() => fallbackMark(props.delivery));
const why = computed(() => deliveryWhy(props.delivery, detail.value.why));
const chipClass = computed(() => [
  CHIP_BASE,
  "rounded-full font-medium",
  DELIVERY_TONE_CLASS[deliveryReasonTone(props.delivery.reason)],
]);
const callback = computed(() => callbackChip(props.delivery));
const callbackClass = computed(() =>
  callback.value
    ? [
        "inline-flex items-center gap-[5px] whitespace-nowrap rounded-full border px-2 py-px text-[11.5px] font-medium",
        CALLBACK_TONE_CLASS[callback.value.tone],
      ]
    : [],
);
/** The reply code: its state when one was issued, why there is none on a fixed number's SMS, else nothing. */
const ack = computed(() => (props.showAck ? deliveryAck(props.delivery) : null));
const NOTE_CHIP = "inline-flex items-center whitespace-nowrap rounded-[4px] border border-border px-[6px] font-mono text-[10.5px] text-ink-3";
</script>

<template>
  <div
    class="grid grid-cols-[96px_1fr] gap-x-[14px] gap-y-1 border-b border-border px-4 py-3 last:border-b-0 max-[560px]:grid-cols-1"
    :data-id="delivery.id"
    :data-child="child ? 'true' : undefined"
    data-testid="delivery-row"
  >
    <div class="pt-[2px] font-mono text-[11.5px] text-ink-3">
      <b class="block font-medium text-ink-2" data-testid="delivery-clock">{{ at.clock }}</b>
      <span v-if="when === 'ago'" class="block" data-testid="delivery-ago">{{ relTime(delivery.created_at) }}</span>
      <span v-else class="block" data-testid="delivery-day">{{ at.day }}</span>
      <span class="block text-[10.5px]" data-testid="delivery-offset">{{ at.offset }}</span>
    </div>
    <div class="min-w-0" :class="child ? 'border-l-2 border-border-strong pl-3' : ''" data-testid="delivery-body">
      <div class="flex flex-wrap items-center gap-x-[10px] gap-y-[6px] text-[13px]">
        <span :class="chipClass" data-testid="delivery-reason"><i class="h-[7px] w-[7px] flex-none rounded-full bg-current" aria-hidden="true"></i>{{ deliveryReasonLabel(delivery.reason) }}</span>
        <span v-if="callback" :class="callbackClass" data-testid="delivery-callback">{{ callback.text }} <span v-if="callback.duration" class="font-mono font-normal" data-testid="delivery-callback-duration">{{ callback.duration }}</span></span>
        <span v-if="fallback" :class="FALLBACK_CHIP_CLASS" :data-status="fallback.status" data-testid="delivery-fallback"
          >Fallback · <b class="font-semibold" :class="FALLBACK_WORD_CLASS[fallback.tone]" data-testid="delivery-fallback-word">{{ fallback.word }}</b
          ><template v-if="fallback.channel"> · <span data-testid="delivery-fallback-channel">{{ fallback.channel }}</span></template></span
        >
        <slot />
      </div>
      <div class="mt-[5px] flex flex-wrap items-center gap-x-[10px] gap-y-[6px] text-[12px] text-ink-3" data-testid="delivery-detail">
        <span v-if="child && retryOfClock" data-testid="delivery-retry-of">retry of the {{ retryOfClock }} call</span>
        <template v-for="(p, i) in detail.parts" :key="`p${i}`">
          <span v-if="p.style === 'note'" :class="NOTE_CHIP" data-testid="delivery-note">{{ p.text }}</span>
          <span v-else :class="p.style === 'mono' ? 'font-mono text-[11.5px] text-ink-2' : ''">{{ p.text }}</span>
        </template>
        <template v-for="(n, i) in notes" :key="`n${i}`">
          <span :class="NOTE_CHIP" data-testid="delivery-note">{{ n.code }}</span>
          <span v-if="n.label" data-testid="delivery-note-label">{{ n.label }}</span>
        </template>
        <template v-if="ack?.kind === 'state'">
          <span :class="NOTE_CHIP" data-testid="delivery-ack">reply code</span>
          <span data-testid="delivery-ack-state">{{ ack.state }}</span>
        </template>
        <span v-else-if="ack?.kind === 'fixed'" data-testid="delivery-no-code">{{ ack.text }}</span>
        <span v-if="retryAtClock" class="inline-flex items-center gap-[6px] text-ink-2" data-testid="delivery-retry-at"
          ><span class="h-[11px] w-[11px] flex-none rounded-full border-2 border-border-strong border-t-accent" aria-hidden="true"></span>calling again at {{ retryAtClock }}</span
        >
      </div>
      <p v-if="why" class="mt-1 text-[12px] leading-[1.5] text-ink-3" data-testid="delivery-why">{{ why }}</p>
    </div>
  </div>
</template>
