<script setup lang="ts">
// FR-041b §5.3, §5.5, mock phone-alerts-b 4h, 4j–4m: the snooze as a strip at the top of the incident's
// Phone panel, in the pause hue the app uses for maintenance. Its state and every word come from
// lib/phone.ts's `snoozeStrip`:
// - running (4j, 4k): "Escalation snoozed", until when (the viewer's clock and the offset of the
//   instant), the minutes left on the page's clock, by whom and how; the 4 h limit as a bar — the
//   settled part, then the running snooze lighter — and what of it was granted and is left;
// - ended (4l): "Snooze ended", when, and what of the limit was used and is left; the only state
//   with no ground, so it reads as past;
// - limit (4m): "Snooze limit used" — nothing is left, and replies asking for more are refused.
// The next step's time is not shown: it depends on predicates checked only when it fires (§5.5).
import { computed } from "vue";
import { CHIP_BASE } from "@/lib/gate";
import { DELIVERY_TONE_CLASS, type SnoozeStrip } from "@/lib/phone";

const props = defineProps<{ strip: SnoozeStrip }>();

/** The words between the two lengths of the cap line: " of the 4 h limit granted (35 ended, 30
 *  running) · " — one string, so no space depends on how the template's whitespace is condensed. */
const capMiddle = computed(() => {
  const s = props.strip;
  if (s.state === "limit") return "";
  const verb = s.state === "running" ? "granted" : "used";
  return ` of the ${s.cap.cap} limit ${verb}${s.cap.detail ? ` ${s.cap.detail}` : ""} · `;
});

// The reason chips' shape (PhoneDeliveryRow): the pause hue while running, the grey of a
// configuration reason once over.
const SNZ = [CHIP_BASE, "rounded-full font-medium", "border-maint bg-maint-weak text-maint"];
const CFG = [CHIP_BASE, "rounded-full font-medium", DELIVERY_TONE_CLASS.config];
</script>

<template>
  <div
    class="flex flex-col gap-2 border-b border-border px-4 py-3"
    :class="strip.state === 'ended' ? 'bg-transparent' : 'bg-surface-2'"
    :data-state="strip.state"
    data-testid="incident-snooze-strip"
  >
    <div class="flex flex-wrap items-center gap-x-[10px] gap-y-[6px] text-[13px]">
      <template v-if="strip.state === 'running'">
        <span :class="SNZ" data-testid="snooze-chip"><i class="h-[7px] w-[7px] flex-none rounded-full bg-current" aria-hidden="true"></i>Escalation snoozed</span>
        <span data-testid="snooze-text"
          >until <b class="font-mono font-semibold">{{ strip.until.clock }}</b> <span class="text-[12.5px] text-ink-3">({{ strip.until.offset }})</span> ·
          <b class="font-semibold">{{ strip.leftMin }} min</b> left</span
        >
        <span v-if="strip.by" class="text-[12.5px] text-ink-3" data-testid="snooze-by">{{ strip.by }}</span>
      </template>
      <template v-else-if="strip.state === 'ended'">
        <span :class="CFG" data-testid="snooze-chip"><i class="h-[7px] w-[7px] flex-none rounded-full bg-current" aria-hidden="true"></i>Snooze ended</span>
        <span data-testid="snooze-text"
          >at <b class="font-mono font-semibold">{{ strip.until.clock }}</b> <span class="text-[12.5px] text-ink-3">({{ strip.until.offset }})</span> · escalation
          resumed with its steps shifted by the pause</span
        >
      </template>
      <template v-else>
        <span :class="CFG" data-testid="snooze-chip"><i class="h-[7px] w-[7px] flex-none rounded-full bg-current" aria-hidden="true"></i>Snooze limit used</span>
        <span data-testid="snooze-text"><span class="font-mono">{{ strip.granted }}</span> of {{ strip.cap }} · replies asking for more are refused</span>
      </template>
    </div>
    <div v-if="strip.state !== 'limit'" class="flex flex-wrap items-center gap-[10px] text-[12px] text-ink-3" data-testid="snooze-capbar">
      <span class="flex h-[6px] max-w-[280px] flex-[1_1_160px] overflow-hidden rounded-full bg-inset" aria-hidden="true">
        <i class="block h-full bg-maint" :style="{ width: `${strip.cap.endedPct}%` }" data-testid="snooze-bar-ended"></i>
        <i v-if="strip.state === 'running'" class="block h-full bg-maint/55" :style="{ width: `${strip.cap.runningPct}%` }" data-testid="snooze-bar-running"></i>
      </span>
      <span data-testid="snooze-cap-text"
        ><span class="font-mono text-ink-2">{{ strip.cap.granted }}</span>{{ capMiddle
        }}<template v-if="strip.cap.left"><span class="font-mono text-ink-2">{{ strip.cap.left }}</span>{{ " left" }}</template
        ><b v-else class="font-semibold text-ink-2">none left</b></span
      >
    </div>
  </div>
</template>
