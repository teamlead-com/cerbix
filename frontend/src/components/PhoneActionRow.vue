<script setup lang="ts">
// FR-041b §5.5, mock phone-alerts-b 4h, 4i, 4k: ONE acknowledgement or snooze made from a phone, as a
// row of the incident's Phone panel, between the deliveries by time. It has the delivery rows' time
// column (the viewer's clock, the age, the offset of the instant — NFR-025) and a light accent ground;
// its chip leads ("Acknowledged" in the accent, "Snoozed 30 min" in the pause hue the app uses for
// maintenance), then the person and how they did it ("SMS reply", "key 1 on a call", "key 2 on a
// call"); the second line names the message or call it answered and, for a snooze, until when the
// escalation is paused — or that the 4 h limit is now reached. Every word is lib/phone.ts's
// (`incidentActivityEntries`). A person whose name is gone is not drawn; nothing is guessed.
import { computed } from "vue";
import { CHIP_ACC, CHIP_BASE } from "@/lib/gate";
import { relTime } from "@/lib/incident";
import type { PhoneActionEntry } from "@/lib/phone";
import { instantClockDayLabel } from "@/lib/wallclock";

const props = defineProps<{ entry: PhoneActionEntry }>();

const at = computed(() => instantClockDayLabel(props.entry.action.created_at));
// The reason chips' shape (PhoneDeliveryRow), in the accent or the pause hue.
const chipClass = computed(() => [
  CHIP_BASE,
  "rounded-full font-medium",
  props.entry.tone === "act" ? CHIP_ACC : "border-maint bg-maint-weak text-maint",
]);
</script>

<template>
  <div
    class="grid grid-cols-[96px_1fr] gap-x-[14px] gap-y-1 border-b border-border bg-accent/[0.055] px-4 py-3 last:border-b-0 max-[560px]:grid-cols-1"
    :data-id="entry.action.id"
    data-testid="action-row"
  >
    <div class="pt-[2px] font-mono text-[11.5px] text-ink-3">
      <b class="block font-medium text-ink-2" data-testid="action-clock">{{ at.clock }}</b>
      <span class="block" data-testid="action-ago">{{ relTime(entry.action.created_at) }}</span>
      <span class="block text-[10.5px]" data-testid="action-offset">{{ at.offset }}</span>
    </div>
    <div class="min-w-0">
      <div class="flex flex-wrap items-center gap-x-[10px] gap-y-[6px] text-[13px]">
        <span :class="chipClass" data-testid="action-chip"><i class="h-[7px] w-[7px] flex-none rounded-full bg-current" aria-hidden="true"></i>{{ entry.chip }}</span>
        <span v-if="entry.who" class="font-medium" data-testid="action-who">{{ entry.who }}</span>
        <span class="inline-flex items-center gap-[5px] whitespace-nowrap text-[12px] text-ink-2" data-testid="action-via">
          <svg v-if="entry.viaKind === 'voice'" viewBox="0 0 24 24" class="h-[13px] w-[13px] flex-none" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M5 4h4l2 5-3 2a11 11 0 0 0 5 5l2-3 5 2v4a2 2 0 0 1-2 2A16 16 0 0 1 3 6a2 2 0 0 1 2-2" /></svg>
          <svg v-else viewBox="0 0 24 24" class="h-[13px] w-[13px] flex-none" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M4 5h16v11H8l-4 4z" /></svg>
          {{ entry.via }}
        </span>
      </div>
      <div
        v-if="entry.answered || entry.after"
        class="mt-[5px] flex flex-wrap items-center gap-x-[10px] gap-y-[6px] text-[12px] text-ink-3"
        data-testid="action-detail"
      >
        <span v-if="entry.answered">{{ entry.answered }}</span>
        <span v-if="entry.after">{{ entry.after }}</span>
      </div>
    </div>
  </div>
</template>
