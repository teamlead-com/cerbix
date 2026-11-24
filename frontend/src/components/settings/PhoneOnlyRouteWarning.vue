<script setup lang="ts">
// FR-041a §4.3 / D31, mock 3e″: a phone channel that is the ONLY route of some paging services.
// Read from the channel's own `only_route_for` / `only_route_for_total` (§14 SPA point 5) — computed
// by the server's route predicate, never recomputed here. Shown at the top of the channel's edit
// form (Task 4) and under its row in the list (Task 5).
// FR-041c (mock c 3n): the callers show it only while the channel's `fallback_live` is false — a live
// fallback catches what is not phoned (§6.3, G43) — and the sentence names part (c)'s reasons and the
// fallback as the first remedy; "the person's quiet hours" is left out for a fixed number (§6.4).
import { computed } from "vue";
import type { components } from "@/api/schema";
import { onlyRouteSentence } from "@/lib/phoneFallbackPicker";

const props = defineProps<{
  services: components["schemas"]["ServiceWithoutRoute"][];
  total?: number;
  /** The channel's recipient mode: a fixed number has no quiet hours. */
  mode?: "user" | "number";
}>();

/** Services past the server's bound of 50, which it counts but does not list. */
const more = computed(() => Math.max(0, (props.total ?? props.services.length) - props.services.length));
const sentence = computed(() => onlyRouteSentence(props.mode ?? "user", props.total ?? props.services.length));
</script>

<template>
  <div class="rounded border border-degraded/40 bg-degraded-weak px-3 py-[9px] text-[12.5px] leading-[1.55] text-ink-2" data-testid="phone-only-route">
    <div class="flex flex-wrap items-center gap-[6px]">
      <b class="font-semibold text-degraded">Only route for</b>
      <span
        v-for="(s, i) in services"
        :key="`${i}/${s.slug}`"
        class="inline-flex items-center gap-[5px] whitespace-nowrap rounded-full border border-border bg-surface px-2 py-px text-[11.5px] text-ink"
        :title="s.service"
        data-testid="phone-only-route-service"
      ><span class="text-[10px] font-semibold uppercase tracking-[0.05em] text-ink-3">service</span> <span>{{ s.slug }}</span></span>
      <span v-if="more > 0" class="font-medium text-ink-2" data-testid="phone-only-route-more">… and {{ more }} more.</span>
    </div>
    <p class="mt-[6px]" data-testid="phone-only-route-text">{{ sentence }}</p>
  </div>
</template>
