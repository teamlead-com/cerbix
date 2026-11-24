<script setup lang="ts">
// FR-041c §6.1 — "Usage this month": one scope's two monthly counters as bars, the month and its
// reset in UTC, the warnings mailed, and the refuse box while a kind is spent (mock 1o–1s, 1u for
// the instance; 10a, 10b, 10j-1…4 for a project). Read only: the numbers are the server's usage
// read, printed as they come and never capped (§6.1), and nothing here looks at the clock.
//
// The owner of the read is the parent: it passes the answer (`usage`), or that the read is still
// on its way (`loading`), or that it failed (`failed` — "this is not zero", the 4d grammar), and
// gets `retry` back from "Try again".
import { computed } from "vue";
import {
  type PhoneQuotaCounter,
  type PhoneQuotaUsage,
  type QuotaKind,
  type QuotaScope,
  QUOTA_KINDS,
  QUOTA_KIND_LABEL,
  quotaBarPercent,
  quotaCountParts,
  quotaLimitLine,
  quotaMonthLabel,
  quotaRefusal,
  quotaResetLabel,
  quotaTone,
  quotaWarnings,
} from "@/lib/phoneQuota";

const props = withDefaults(
  defineProps<{
    /** The usage read (an instance read fits too: its extra `own_provider_projects` is ignored). */
    usage: PhoneQuotaUsage | null;
    /** A read is on its way: Try again is disabled, and with no earlier answer "Reading usage…"
     *  shows; an earlier answer stays drawn until the new one replaces it. */
    loading?: boolean;
    /** The read failed: no bars, "Usage could not be read — this is not zero." and Try again. */
    failed?: boolean;
    /** Whose quota: picks the refuse box's words. */
    scope?: QuotaScope;
    /** First part of each row's grey line: "this instance", "this project", or "" for none. */
    scopeLabel?: string;
    /** After "limit N" only: "set for each project by the instance's administrator" (10a). */
    limitNote?: string;
    /** After the warnings value: ", to this project's admins" (10j-1). */
    warningsSuffix?: string;
    /** The footer's warnings part; off for a reader who gets no mail (10b). */
    showWarnings?: boolean;
    /** The refuse box while a kind is at or over its limit (1q, 10j-2). */
    showRefusal?: boolean;
    /** Prefix of every data-testid, so two read-outs on one page stay apart. */
    testid?: string;
  }>(),
  {
    loading: false,
    failed: false,
    scope: "instance",
    scopeLabel: "",
    limitNote: "",
    warningsSuffix: "",
    showWarnings: true,
    showRefusal: true,
    testid: "quota-usage",
  },
);
const emit = defineEmits<{ (e: "retry"): void }>();

interface Row {
  kind: QuotaKind;
  label: string;
  line: string;
  tone: ReturnType<typeof quotaTone>;
  width: number | null;
  used: string;
  rest: string;
}

const rows = computed<Row[]>(() => {
  const u = props.usage;
  if (!u) return [];
  return QUOTA_KINDS.map((kind) => {
    const c: PhoneQuotaCounter = u[kind];
    const parts = quotaCountParts(c);
    return {
      kind,
      label: QUOTA_KIND_LABEL[kind],
      line: quotaLimitLine(c, props.scopeLabel, props.limitNote),
      tone: quotaTone(c),
      width: quotaBarPercent(c),
      used: parts.used,
      rest: parts.rest,
    };
  });
});

const month = computed(() => (props.usage ? quotaMonthLabel(props.usage.month) : ""));
const resets = computed(() => (props.usage ? quotaResetLabel(props.usage.resets_at) : ""));
const warnings = computed(() => (props.usage ? quotaWarnings(props.usage) : null));
const refusal = computed(() => (props.usage && props.showRefusal ? quotaRefusal(props.usage, props.scope) : null));

const FILL: Record<Row["tone"], string> = { none: "", ok: "bg-accent", warn: "bg-degraded", spent: "bg-down" };
const NUM: Record<Row["tone"], string> = { none: "text-ink", ok: "text-ink", warn: "text-degraded", spent: "text-down" };
</script>

<template>
  <div class="flex min-w-0 flex-col gap-3" :data-testid="testid">
    <div v-if="failed" class="inline-flex w-fit flex-wrap items-center gap-[6px] rounded-[6px] border border-dashed border-border-strong px-[9px] py-1 text-[12.5px] text-ink-3" :data-testid="`${testid}-failed`">
      Usage could not be read — this is not zero.
      <button type="button" class="h-[24px] rounded-sm border border-border px-[9px] text-[12px] text-ink-2 hover:border-border-strong disabled:opacity-50" :disabled="loading" :data-testid="`${testid}-retry`" @click="emit('retry')">{{ loading ? "Reading…" : "Try again" }}</button>
    </div>
    <div v-else-if="!usage" class="text-[12.5px] text-ink-3" :data-testid="`${testid}-loading`">Reading usage…</div>
    <template v-else>
      <div class="flex min-w-0 flex-col overflow-hidden rounded-[6px] border border-border">
        <div
          v-for="r in rows"
          :key="r.kind"
          class="grid grid-cols-[170px_minmax(60px,1fr)_auto] items-center gap-x-3 gap-y-1 border-b border-border bg-surface px-3 py-[9px] max-[620px]:grid-cols-[minmax(0,1fr)_auto]"
          :data-testid="`${testid}-${r.kind}`"
          :data-tone="r.tone"
        >
          <span class="text-[12.5px] font-medium max-[620px]:col-span-2">{{ r.label }}<span class="block text-[11.5px] font-normal text-ink-3" :data-testid="`${testid}-${r.kind}-line`">{{ r.line }}</span></span>
          <span
            v-if="r.width === null"
            aria-hidden="true"
            class="block h-[7px] min-w-0 rounded-full border border-dashed border-border-strong"
            :data-testid="`${testid}-${r.kind}-bar`"
            data-bar="nolimit"
          />
          <span v-else aria-hidden="true" class="flex h-[6px] min-w-0 overflow-hidden rounded-full bg-inset" :data-testid="`${testid}-${r.kind}-bar`" data-bar="fill">
            <i class="block h-full" :class="FILL[r.tone]" :style="{ width: `${r.width}%` }" :data-testid="`${testid}-${r.kind}-fill`" />
          </span>
          <span class="whitespace-nowrap text-right font-mono text-[12px] text-ink-2" :data-testid="`${testid}-${r.kind}-count`"><b class="font-semibold" :class="NUM[r.tone]">{{ r.used }}</b>{{ r.rest }}</span>
        </div>
        <div class="flex flex-wrap gap-x-[14px] gap-y-1 bg-surface-2 px-3 py-2 text-[12px] text-ink-3" :data-testid="`${testid}-footer`">
          <span :data-testid="`${testid}-month`">{{ month }} · <b class="font-medium text-ink-2">UTC</b></span>
          <span :data-testid="`${testid}-resets`">resets <b class="font-medium text-ink-2">{{ resets }}</b></span>
          <span v-if="showWarnings && warnings" :data-testid="`${testid}-warnings`">{{ warnings.label }}: <b class="font-medium text-ink-2">{{ warnings.value }}</b>{{ warningsSuffix }}</span>
        </div>
      </div>
      <div v-if="refusal" class="rounded border border-down/40 bg-down-weak px-3 py-[10px] text-[12.5px] leading-[1.55] text-ink-2" :data-testid="`${testid}-refused`">
        <b class="font-semibold text-down">{{ refusal.lead }}</b> {{ refusal.rest }}
      </div>
    </template>
  </div>
</template>
