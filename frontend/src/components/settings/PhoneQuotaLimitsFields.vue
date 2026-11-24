<script setup lang="ts">
// FR-041c §4.1, §6.1 — one pair of monthly limits: SMS segments and call minutes (mock 1o, 1o′,
// 1r, 1t-1; a project's own block reuses it, 10c). Each field holds TEXT, not a number input's
// value: a browser hands an unparseable number input back as "", and "" means no limit — "ten" or
// "2.5" must be refused, never saved as "no limit". The parent turns the text into the request with
// `parseQuotaLimit` and refuses the save while any field shows an error.
//
// The line under a limit typed below this month's use (1r) is the SPA's own, from the last usage
// read: pass `usedSms` / `usedMinutes` as `null` while the use is unknown (1u) and it is not shown,
// and `storedSms` / `storedMinutes` so a limit already in force does not say it stops on save.
import { computed } from "vue";
import { type QuotaScope, quotaBelowUseHint, quotaLimitError } from "@/lib/phoneQuota";

const sms = defineModel<string>("sms", { required: true });
const minutes = defineModel<string>("minutes", { required: true });

const props = withDefaults(
  defineProps<{
    smsLabel: string;
    minutesLabel: string;
    disabled?: boolean;
    /** The line under the call-minute limit, by the saved inbound state (1o′); "" for none. */
    minutesHint?: string;
    /** This month's use, for the 1r line; null or absent while unknown. */
    usedSms?: number | null;
    usedMinutes?: number | null;
    resetsAt?: string | null;
    /** The limits in force (the last settings read), for the 1r line: a value equal to the stored
     *  one is not "below the use as you save". Leave out to judge the typed value alone. */
    storedSms?: number | null;
    storedMinutes?: number | null;
    /** Whose limits: the 1r line says "on this instance's provider" or "for this project". */
    scope?: QuotaScope;
    /** Prefix of every data-testid: `<testid>-sms`, `<testid>-minutes`, `-sms-error`, `-sms-below`, … */
    testid?: string;
  }>(),
  {
    disabled: false,
    minutesHint: "",
    usedSms: null,
    usedMinutes: null,
    resetsAt: null,
    scope: "instance",
    testid: "quota-limits",
  },
);

const smsError = computed(() => quotaLimitError(sms.value));
const minutesError = computed(() => quotaLimitError(minutes.value));
const smsBelow = computed(() =>
  smsError.value ? "" : quotaBelowUseHint("sms_segments", sms.value, props.usedSms, props.resetsAt, props.scope, props.storedSms),
);
const minutesBelow = computed(() =>
  minutesError.value ? "" : quotaBelowUseHint("call_minutes", minutes.value, props.usedMinutes, props.resetsAt, props.scope, props.storedMinutes),
);

const LABEL = "text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3";
const INPUT =
  "rounded-sm border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-55";
const HINT = "text-[11.5px] leading-[1.45] text-ink-3";
</script>

<template>
  <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1" :data-testid="testid">
    <label class="flex flex-col gap-[6px]">
      <span :class="LABEL">{{ smsLabel }}<span class="ml-1 font-normal normal-case text-ink-3">(optional)</span></span>
      <input
        v-model="sms"
        type="text"
        inputmode="numeric"
        autocomplete="off"
        placeholder="no limit"
        :disabled="disabled"
        :aria-invalid="smsError ? 'true' : undefined"
        :class="[INPUT, smsError ? 'border-down' : 'border-border']"
        :data-testid="`${testid}-sms`"
      />
      <span v-if="smsError" class="text-[12px] text-down" :data-testid="`${testid}-sms-error`">{{ smsError }}</span>
      <span v-else-if="smsBelow" class="text-[11.5px] leading-[1.45] text-degraded" :data-testid="`${testid}-sms-below`">{{ smsBelow }}</span>
    </label>
    <label class="flex flex-col gap-[6px]">
      <span :class="LABEL">{{ minutesLabel }}<span class="ml-1 font-normal normal-case text-ink-3">(optional)</span></span>
      <input
        v-model="minutes"
        type="text"
        inputmode="numeric"
        autocomplete="off"
        placeholder="no limit"
        :disabled="disabled"
        :aria-invalid="minutesError ? 'true' : undefined"
        :class="[INPUT, minutesError ? 'border-down' : 'border-border']"
        :data-testid="`${testid}-minutes`"
      />
      <span v-if="minutesError" class="text-[12px] text-down" :data-testid="`${testid}-minutes-error`">{{ minutesError }}</span>
      <span v-else-if="minutesBelow" class="text-[11.5px] leading-[1.45] text-degraded" :data-testid="`${testid}-minutes-below`">{{ minutesBelow }}</span>
      <span v-if="minutesHint" :class="HINT" :data-testid="`${testid}-minutes-hint`">{{ minutesHint }}</span>
    </label>
  </div>
</template>
