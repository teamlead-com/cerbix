<script setup lang="ts">
// FR-021 phase 5 (§16.6a/§16.1), against the APPROVED mock (docs/design/mock-alerting-ownership.html,
// "Paging ownership" and "What this service pages for").
//
// Two things this component must not do, both of which would make it a liar:
//
//   * it must never present the DECLARATION as coverage. `owns_paging: true` says what an operator
//     asked for; whether members' alerts are actually being replaced is a separate answer with its
//     own reason, and the server owns it. The badge renders `alerting_state`, never the switch.
//   * it must never send a field the operator did not touch. The PATCH carries exactly the edited
//     keys, because a body that restates everything would silently overwrite a change somebody else
//     made between load and save — the server merges under its own lock, and this form is what tells
//     it what to merge.
//
// Transport discipline follows ServiceDependencies.vue: every request is caught at its own boundary,
// and every async assignment is gated on a load generation captured before the first await.
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";

import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import { IMPACT_ORDER, impactBadge, impactRank } from "@/lib/incident";

type Alerting = components["schemas"]["ServiceAlerting"];
type AlertingState = components["schemas"]["ServiceAlertingState"];
type SignalState = components["schemas"]["ServiceSignalState"];
type ImpactByState = components["schemas"]["ImpactByState"];
type ImpactState = keyof ImpactByState;

const props = defineProps<{
  projectId: string;
  serviceId: string;
  canWrite: boolean;
  /** The declaration as the server holds it, from the service detail. */
  alerting?: Alerting | null;
  /** First paint only: the detail already carried it, so the panel does not blink on mount. */
  state?: AlertingState | null;
  /** The file provider owning this service, or "" when the UI owns it. */
  managedBy?: string;
  /** FR-023: the ladder's policy, from the same service detail that carries the declaration. */
  escalationPolicyId?: string;
}>();

const emit = defineEmits<{
  (e: "saved", value: Alerting): void
  /** FR-023: the policy id now stored, so the detail that owns the service row stays truthful. */
  (e: "policy-saved", value: string): void
}>();

const saving = ref(false);
const error = ref("");
const draft = ref<Alerting | null>(null);
// The CONTEXT generation: it moves only at a change of project or service and at unmount, never per
// operation. The declaration save, the policy save and the policy list are independent operations of
// one context; if each took a new generation, one would silently void another — its busy flag would
// stay on for ever and its answer would be dropped (iter-0223 review round 2).
let generation = 0;
// Policy READS get their own sequence, on the model of `editorOp` in ServiceDependencies.vue: a newer
// list supersedes an older one, and a context change (the generation) supersedes all of them.
let policyRead = 0;

// Coverage is the SERVER's answer and it expires: a lease runs out, an evaluation fails, a PATCH
// bumps the generation and dis-arms the service on the spot. A badge rendered once at page load
// would keep saying ARMED while delivery had already stopped suppressing anything — the precise
// disagreement §16 exists to prevent — so it is re-read on a cadence and immediately after every
// successful save.
const REFRESH_MS = 15_000;
const liveState = ref<AlertingState | null>(props.state ?? null);
// unavailable is its own PRESENTATION state, and it is the whole point of this block. "We could not
// ask" is neither armed nor not-armed, so the panel stops CLAIMING coverage the moment a refresh
// fails: an earlier revision kept the last answer on screen, which meant a green ARMED badge could
// outlive the coverage indefinitely on nothing but a broken refresh. The last payload is kept as a
// signature — what the server said the last time it answered — but it no longer speaks for now.
const unavailable = ref(false);
// A read that never answers is the third failure shape, and the nastiest: it neither throws nor
// resolves, so an error branch never runs and the last ARMED badge simply stays on screen forever
// while requests pile up behind it. A blackholed network is exactly that. So every read carries a
// DEADLINE shorter than the cadence — there is never more than one in flight — and the deadline is a
// race rather than only an abort, because a transport that ignores its signal must not be able to
// hold this panel hostage either.
const REFRESH_TIMEOUT_MS = 10_000;
let stateGeneration = 0;
let timer: ReturnType<typeof setInterval> | undefined;
let inflight: AbortController | undefined;

async function refreshState() {
  // Whatever is still running is already too late to be useful: the answer it would give describes
  // an instant the next read is about to replace.
  inflight?.abort();
  const controller = new AbortController();
  inflight = controller;
  const mine = ++stateGeneration;
  let deadline: ReturnType<typeof setTimeout> | undefined;
  try {
    const timeout = new Promise<never>((_, reject) => {
      deadline = setTimeout(() => {
        controller.abort();
        reject(new Error("alerting state refresh timed out"));
      }, REFRESH_TIMEOUT_MS);
    });
    const res = (await Promise.race([
      api.GET("/api/v1/projects/{projectID}/services/{serviceID}/alerting/state", {
        params: { path: { projectID: props.projectId, serviceID: props.serviceId } },
        signal: controller.signal,
      }),
      timeout,
    ])) as { data?: AlertingState; error?: unknown };
    // A stale response from a service the operator has already navigated away from must never land.
    if (mine !== stateGeneration) return;
    // Both settled failure shapes count too: a transport that threw, and a response that resolved
    // carrying an error instead of a body. Treating the second as "nothing to do" is how a 500 every
    // cadence reads as a healthy green badge.
    if (refused(res) || !res.data) {
      unavailable.value = true;
      return;
    }
    liveState.value = res.data;
    unavailable.value = false;
  } catch {
    // Thrown, aborted or timed out — all three mean the same thing to an operator: this panel
    // cannot vouch for coverage right now, and it says so instead of showing the last green badge.
    if (mine === stateGeneration) unavailable.value = true;
  } finally {
    if (deadline) clearTimeout(deadline);
    if (inflight === controller) inflight = undefined;
  }
}

onMounted(() => {
  void refreshState();
  void loadPolicies(); // FR-023: the picker's options, once per mount
  timer = setInterval(() => void refreshState(), REFRESH_MS);
});
onBeforeUnmount(() => {
  stateGeneration++;
  // A save or a policy read still in flight answers into nothing: no emit, no follow-up read.
  generation++;
  if (timer) clearInterval(timer);
  // Clearing the interval stops the NEXT read; it does nothing about the one already in flight.
  inflight?.abort();
});
watch(
  () => [props.projectId, props.serviceId] as const,
  ([pid], [prevPid]) => {
    // Every write and read sent for the previous service or project (the declaration save, which
    // arms or disarms paging, the policy save, the policy list) answers into nothing from here on:
    // it neither emits, nor fills the form, nor ends this form's busy flag, nor sends a follow-up read.
    generation++;
    saving.value = false;
    policySaving.value = false;
    policyError.value = "";
    policyDraft.value = props.escalationPolicyId ?? "";
    // The policies are the project's: another project's list is dropped at once and read again.
    if (pid !== prevPid) {
      policies.value = [];
      void loadPolicies();
    }
    // A read for the service the operator just left must not land on the one they are looking at.
    inflight?.abort();
    liveState.value = null;
    unavailable.value = false;
    void refreshState();
    // And neither may their unsaved edits: the draft below survives a prop update on purpose, but
    // only for the SAME service. Carrying one service's typed cadence into another's form would
    // offer to write it to the wrong row, so an identity change starts over from whatever the
    // parent currently holds (the new detail rebuilds it again when it lands — cleanly, as nothing
    // is touched by then).
    draft.value = props.alerting ? cloneAlerting(props.alerting) : null;
    error.value = "";
  },
);

/** The file owns these fields (§16.6a); the UI renders them and refuses to send. */
const readOnly = computed(() => !props.canWrite || !!props.managedBy);

// ── FR-023: the ladder's policy ────────────────────────────────────────────────────────────────
// Its own draft, its own save and its own error, deliberately. The declaration and the policy are two
// writes with two audit actions and two sets of consequences; one button that half-applies is worse
// than two buttons, and a shared error line could not say which half failed.
type Policy = components["schemas"]["EscalationPolicy"];
const policies = ref<Policy[]>([]);
const policyDraft = ref(props.escalationPolicyId ?? "");
const policySaving = ref(false);
const policyError = ref("");
const policyDirty = computed(() => policyDraft.value !== (props.escalationPolicyId ?? ""));

// The list is read once per mount. A failure leaves it EMPTY and says so rather than rendering a
// select with only the current value in it — a picker that silently offers one option reads as "this
// installation has one policy", which is a claim this component cannot make.
async function loadPolicies() {
  const gen = generation;
  const op = ++policyRead;
  const current = () => gen === generation && op === policyRead;
  try {
    const res = await api.GET("/api/v1/projects/{projectID}/escalation-policies", {
      params: { path: { projectID: props.projectId } },
    });
    if (!current()) return;
    // iter-0232 round 3, item 8: an empty refusal, or a 2xx without a body, is no list either.
    if (unread(res)) {
      policies.value = [];
      policyError.value = "could not load escalation policies";
      return;
    }
    policies.value = res.data ?? [];
  } catch {
    if (current()) policyError.value = "could not load escalation policies";
  }
}

async function savePolicy() {
  if (readOnly.value || !policyDirty.value || policySaving.value) return;
  const mine = generation;
  policySaving.value = true;
  policyError.value = "";
  try {
    const res = (await api.PUT("/api/v1/projects/{projectID}/services/{serviceID}/escalation-policy", {
      params: { path: { projectID: props.projectId, serviceID: props.serviceId } },
      body: { escalation_policy_id: policyDraft.value },
    })) as { data?: { escalation_policy_id?: string }; error?: { error?: string } };
    if (mine !== generation) return;
    if (refused(res) || !res.data) {
      // Each refusal renders as itself: `owner_not_in_project` and `managed_by_file` are different
      // answers and an operator can act on exactly one of them.
      policyError.value = res.error?.error ?? "could not save the escalation policy";
      return;
    }
    // The ECHO is what the database holds, which is what the parent must hold too.
    const stored = res.data.escalation_policy_id ?? "";
    policyDraft.value = stored;
    emit("policy-saved", stored);
  } catch {
    if (mine === generation) policyError.value = "could not reach the server";
  } finally {
    if (mine === generation) policySaving.value = false;
  }
}

/** A copy the operator can edit without writing through to the parent's `detail`. */
function cloneAlerting(value: Alerting): Alerting {
  return { ...value, page_on: [...value.page_on], impact_by_state: { ...value.impact_by_state } };
}

/** The mapping's identity for the diff: the three values in a fixed order, so key order never counts. */
function mappingKey(m: ImpactByState): string {
  return `${m.down},${m.degraded},${m.unknown}`;
}

/**
 * The declared fields that differ between two declarations, keyed as the wire names them. ONE
 * definition of "changed": it is what a PATCH carries (§16.6a) and it is how the watcher below
 * tells the operator's edits apart from the server's — two diffs would drift.
 */
function diffAlerting(before: Alerting, now: Alerting): Partial<Alerting> {
  const out: Partial<Alerting> = {};
  if (before.owns_paging !== now.owns_paging) out.owns_paging = now.owns_paging;
  if (before.page_on_unknown !== now.page_on_unknown) out.page_on_unknown = now.page_on_unknown;
  if (before.confirm_evaluations !== now.confirm_evaluations) out.confirm_evaluations = now.confirm_evaluations;
  if (before.renotify_seconds !== now.renotify_seconds) out.renotify_seconds = now.renotify_seconds;
  if (before.page_on.join(",") !== now.page_on.join(",")) out.page_on = now.page_on;
  // FR-042 D18: the mapping is ONE field. The server takes all three keys or none, so any selector
  // change sends the whole draft mapping, and an untouched one sends nothing — "Only the fields you
  // changed are sent" stays true. A copy, so a body can never alias the live draft.
  if (mappingKey(before.impact_by_state) !== mappingKey(now.impact_by_state)) {
    out.impact_by_state = { ...now.impact_by_state };
  }
  return out;
}

// The prop is the SERVER's declaration; the draft is the OPERATOR's. A new prop object arrives
// whenever the parent re-reads the detail, and until iter-0164 it rebuilt the draft outright —
// which threw away whatever had been typed but not yet saved, silently: the form went clean
// underneath the operator, Save disabled itself, and the edit never travelled. So a prop update
// re-initialises ONLY where the operator has not been. Fields they touched (measured against the
// declaration the draft was built from, which is exactly the previous prop) keep their value;
// every other field takes the server's new one, so a concurrent change elsewhere still shows.
// A draft with nothing touched follows the prop as it always did.
watch(
  () => props.alerting,
  (value, previous) => {
    error.value = "";
    if (!value || !previous || !draft.value) {
      draft.value = value ? cloneAlerting(value) : null;
      return;
    }
    const touched = diffAlerting(previous, draft.value);
    const next = { ...cloneAlerting(value), ...touched };
    if (touched.page_on) next.page_on = [...touched.page_on];
    // The mapping survives WHOLE or not at all, as it travels: a touched mapping keeps every one of
    // the operator's three values, an untouched one takes the server's three.
    if (touched.impact_by_state) next.impact_by_state = { ...touched.impact_by_state };
    draft.value = next;
  },
  { immediate: true },
);

/** Why coverage is not armed, in the operator's words rather than the enum's. */
const REASONS: Record<string, string> = {
  not_owned: "this service does not own paging",
  policy_pages_nothing: "the policy pages for no state",
  state_not_pageable: "the policy does not page the state this service is in",
  never_evaluated: "no evaluation yet",
  generation_changed: "the configuration changed — re-arming on the next evaluation",
  revision_changed: "the definition changed — re-arming on the next evaluation",
  evaluation_error: "the last evaluation failed",
  stale_lease: "no recent evaluation",
  no_enabled_target: "no enabled burn target",
  held: "a window cannot be quoted, so no rule can fire",
  rule_unevaluated: "a declared rule has no verdict yet",
  unroutable: "nothing to notify — no schedule and no enabled channel",
  onset_pending: "the alert has not been announced yet — covering begins when it is",
  onset_undelivered: "the alert was sent and reached nobody — fix the channel, then it re-arms",
  latch_inconsistent: "a burn rule is in a state the evaluator does not write — report this",
};

// The approved grammar: `armed` borrows the UP hue, `pending` the PENDING hue with a dashed ring
// (the phase-4 dormant grammar), `degraded` the DEGRADED hue. Alerting introduces no colour of its
// own, because who is paged is not a new state of a thing.
function badge(signal?: SignalState | null): { label: string; tone: string; detail: string } {
  if (!signal) {
    return { label: "unknown", tone: "pending", detail: "coverage could not be read just now" };
  }
  if (signal.armed) return { label: "armed", tone: "up", detail: "members' alerts are delegated" };
  // NOT armed is the safe state, not an error state: the members are paging for themselves. The two
  // labels separate "it will arm by itself" from "somebody has to do something about it".
  const transient = ["never_evaluated", "generation_changed", "revision_changed", "stale_lease", "held", "rule_unevaluated"];
  const pending = transient.includes(signal.reason ?? "");
  return {
    label: pending ? "pending" : "degraded",
    tone: pending ? "pending" : "degraded",
    detail: REASONS[signal.reason ?? ""] ?? signal.reason ?? "not armed",
  };
}

// While the answer cannot be refreshed, BOTH badges read `unknown` — never the last armed value.
const live = computed(() => (unavailable.value ? badge(null) : badge(liveState.value?.live)));
const burn = computed(() => (unavailable.value ? badge(null) : badge(liveState.value?.burn)));
const liveSignal = computed(() => liveState.value?.live ?? null);
const burnSignal = computed(() => liveState.value?.burn ?? null);

function togglePageOn(value: "down" | "degraded") {
  if (!draft.value) return;
  const set = new Set(draft.value.page_on);
  if (set.has(value)) set.delete(value);
  else set.add(value);
  draft.value.page_on = [...set].sort();
}

// ── FR-042: the incident impact per paging state (mock §1, approved 2026-11-16) ──────────────────
// The selectors follow the "Pages for" row above them — down, degraded, unknown — so each state's
// paging toggle and its impact read in the same order (D-2); the options are the badge words (D-6).
const IMPACT_STATES: ImpactState[] = ["down", "degraded", "unknown"];
const impactOptions = IMPACT_ORDER.map((value) => ({ value, label: impactBadge(value).label }));

/**
 * A state that does not page never opens or raises an incident, so its impact is INERT. It follows
 * the DRAFT, not the saved row: toggling `degraded` on lifts its strike-through before Save, because
 * the operator is deciding both at once (D-4). Inert is a presentation, never a lock — the select
 * stays enabled so a value can be prepared before paging is switched on (§4.1, D-5).
 */
function isInert(s: ImpactState): boolean {
  const d = draft.value;
  if (!d) return false;
  return s === "unknown" ? !d.page_on_unknown : !d.page_on.includes(s);
}
const inertStates = computed(() => IMPACT_STATES.filter(isInert));

/**
 * Degraded rated above down is allowed — an operator may mean it — but an incident that opens on
 * `down` would then be published as less severe than one that opens on `degraded`, so it is SAID.
 * On the draft, whether or not degraded pages, and it never blocks Save (D-7).
 */
const degradedAboveDown = computed(() => {
  const m = draft.value?.impact_by_state;
  if (!m || impactRank(m.degraded) <= impactRank(m.down)) return null;
  return { degraded: impactBadge(m.degraded).label, down: impactBadge(m.down).label };
});

function setImpact(s: ImpactState, value: string) {
  if (!draft.value) return;
  draft.value.impact_by_state = { ...draft.value.impact_by_state, [s]: value as ImpactByState[ImpactState] };
}

/** Only what actually changed travels, so a concurrent edit to another field survives. */
function changedFields(): Record<string, unknown> {
  const before = props.alerting;
  const now = draft.value;
  if (!before || !now) return {};
  return diffAlerting(before, now);
}

const dirty = computed(() => Object.keys(changedFields()).length > 0);

async function save() {
  if (!draft.value || readOnly.value || !dirty.value || saving.value) return;
  const mine = generation;
  saving.value = true;
  error.value = "";
  try {
    const res = (await api.PATCH("/api/v1/projects/{projectID}/services/{serviceID}/alerting", {
      params: { path: { projectID: props.projectId, serviceID: props.serviceId } },
      body: changedFields(),
    })) as { data?: Alerting; error?: { error?: string } };
    if (mine !== generation) return;
    if (refused(res) || !res.data) {
      // Every refusal renders as ITSELF, from the payload's own message: a file-managed service, an
      // out-of-range confirmation and an unknown state are three different answers.
      error.value = res.error?.error ?? "could not save";
      return;
    }
    // The ECHO is what the row holds now, so the draft adopts it before the parent hands it back as
    // the prop: what was just saved is no longer an unsaved edit, whatever the server canonicalised.
    draft.value = cloneAlerting(res.data);
    emit("saved", res.data);
    // A paging edit bumps the configuration generation, which dis-arms the service until the next
    // evaluation. Re-reading here is what stops the panel from showing the pre-save green badge
    // beside a declaration that has just dis-armed everything.
    await refreshState();
  } catch {
    if (mine === generation) error.value = "could not reach the server";
  } finally {
    if (mine === generation) saving.value = false;
  }
}
</script>

<template>
  <section class="mb-4 overflow-hidden rounded border border-border bg-surface shadow-card" data-testid="service-alerting">
    <header class="flex flex-wrap items-center gap-2 border-b border-border px-4 py-[10px]">
      <h2 class="text-[13.5px] font-semibold">Paging ownership</h2>
      <span
        v-for="sig in [{ key: 'live', b: live }, { key: 'burn', b: burn }]"
        :key="sig.key"
        class="rounded px-1.5 py-0.5 font-mono text-[11px]"
        :class="{
          'bg-up/10 text-up': sig.b.tone === 'up',
          'border border-dashed border-pending bg-pending/10 text-pending': sig.b.tone === 'pending',
          'bg-degraded/10 text-degraded': sig.b.tone === 'degraded',
        }"
        :data-testid="`alerting-badge-${sig.key}`"
        :title="sig.b.detail"
      >{{ sig.key }}: {{ sig.b.label }}</span>
      <span v-if="managedBy" class="ml-auto rounded bg-ink-3/10 px-1.5 py-0.5 font-mono text-[11px] text-ink-3">
        declared in {{ managedBy }}
      </span>
    </header>

    <div v-if="!alerting" class="px-4 py-3 text-[12.5px] text-ink-3" data-testid="alerting-unavailable">
      The paging declaration could not be read.
    </div>

    <div v-else class="space-y-3 px-4 py-3 text-[12.5px]" data-testid="alerting-body">
      <!-- A refresh that failed is SAID, not hidden behind the last green badge. -->
      <p
        v-if="unavailable"
        class="rounded border border-dashed border-pending bg-pending/5 px-2 py-1 text-[12px] text-pending"
        data-testid="alerting-state-unavailable"
      >
        Coverage could not be re-read just now, so this panel is not claiming any. It will say so
        again as soon as the server answers.
      </p>

      <!-- Coverage, PER SIGNAL and always with its reason. One armed signal must never hide the
           other's explanation: a green ownership toggle beside a dis-armed burn signal is the exact
           confusion these badges exist to remove. -->
      <ul class="space-y-1" data-testid="alerting-coverage">
        <li
          v-for="sig in [
            { key: 'live', b: live, s: liveSignal, what: 'Live transitions' },
            { key: 'burn', b: burn, s: burnSignal, what: 'Sealed burn' },
          ]"
          :key="sig.key"
          class="flex flex-wrap items-baseline gap-x-1.5"
          :data-testid="`alerting-signal-${sig.key}`"
        >
          <span class="text-ink-2">{{ sig.what }}:</span>
          <span
            :class="{
              'text-up': sig.b.tone === 'up',
              'text-pending': sig.b.tone === 'pending',
              'text-degraded': sig.b.tone === 'degraded',
            }"
          >{{ sig.b.label }}</span>
          <span class="text-ink-3">— {{ sig.b.detail }}</span>
          <span
            v-if="sig.s?.last_error"
            class="font-mono text-[11.5px] text-down"
            :data-testid="`alerting-error-${sig.key}`"
          >{{ sig.s.last_error }}</span>
        </li>
      </ul>
      <p
        v-if="draft?.owns_paging && burn.label !== 'armed' && burnSignal"
        class="rounded border border-dashed border-pending bg-pending/5 px-2 py-1 text-[12px] text-pending"
        data-testid="alerting-burn-warning"
      >
        This service owns paging, but its burn signal is not armed: {{ burn.detail }}. Members keep
        alerting on their own budgets until it is.
      </p>

      <label class="flex items-center gap-2">
        <input
          type="checkbox"
          :checked="draft?.owns_paging"
          :disabled="readOnly || saving"
          data-testid="alerting-owns-paging"
          @change="draft && (draft.owns_paging = ($event.target as HTMLInputElement).checked)"
        />
        <span>This service owns paging for its declared inputs</span>
      </label>

      <div class="flex flex-wrap items-center gap-2">
        <span class="text-ink-3">Pages for</span>
        <button
          v-for="s in (['down', 'degraded'] as const)"
          :key="s"
          type="button"
          class="rounded border px-1.5 py-0.5 font-mono text-[11px]"
          :class="draft?.page_on.includes(s) ? 'border-up bg-up-weak text-up' : 'border-border text-ink-3'"
          :disabled="readOnly || saving"
          :data-testid="`alerting-page-on-${s}`"
          @click="togglePageOn(s)"
        >{{ s }}</button>
        <label class="ml-2 flex items-center gap-1.5">
          <input
            type="checkbox"
            :checked="draft?.page_on_unknown"
            :disabled="readOnly || saving"
            data-testid="alerting-page-on-unknown"
            @change="draft && (draft.page_on_unknown = ($event.target as HTMLInputElement).checked)"
          />
          <span>and when it cannot be seen (<span class="font-mono">unknown</span>)</span>
        </label>
      </div>
      <p v-if="draft && draft.page_on.length === 0 && !draft.page_on_unknown" class="text-[11.5px] text-degraded" data-testid="alerting-pages-nothing">
        This declaration pages for no state at all, which leaves members alerting for themselves.
      </p>

      <!-- FR-042 mock §1: the incident impact per state, directly under "Pages for" and before
           "Confirm over". Read-only exactly when the rest of the block is. -->
      <div class="flex flex-col gap-1.5" data-testid="alerting-impact">
        <div class="flex flex-wrap items-center gap-x-[14px] gap-y-1.5">
          <span class="text-ink-3">Incident impact</span>
          <label
            v-for="s in IMPACT_STATES"
            :key="s"
            class="inline-flex items-center gap-1.5"
            :data-testid="`alerting-impact-row-${s}`"
            :data-inert="String(isInert(s))"
            :title="isInert(s) ? `${s} does not page, so it never opens or raises an incident` : undefined"
          >
            <span
              class="font-mono text-[11px]"
              :class="isInert(s) ? 'text-ink-3 line-through decoration-border-strong' : 'text-ink-2'"
            >{{ s }}</span>
            <select
              class="rounded border bg-surface px-1.5 py-0.5 text-[12px] disabled:bg-surface-2"
              :class="[
                isInert(s) ? 'border-dashed text-ink-3' : 'disabled:text-ink-2',
                s === 'degraded' && degradedAboveDown ? 'border-degraded/55' : 'border-border',
              ]"
              :value="draft?.impact_by_state[s]"
              :disabled="readOnly || saving"
              :data-testid="`alerting-impact-${s}`"
              @change="setImpact(s, ($event.target as HTMLSelectElement).value)"
            >
              <option v-for="o in impactOptions" :key="o.value" :value="o.value">{{ o.label }}</option>
            </select>
          </label>
        </div>
        <p
          v-if="degradedAboveDown"
          class="max-w-[86ch] rounded-xs border border-degraded/40 bg-degraded-weak px-2.5 py-1.5 text-[12px] leading-normal text-ink-2"
          data-testid="alerting-impact-warning"
        >
          <b class="font-semibold text-degraded">Degraded is rated above down</b> ({{ degradedAboveDown.degraded }} against {{ degradedAboveDown.down }}). That is allowed, but an incident that opens on <span class="font-mono">down</span> will be published as less severe than one that opens on <span class="font-mono">degraded</span>.
        </p>
        <!-- ONE sentence names every inert state, "a", "a and b" or "a, b and c" (D-4). -->
        <p v-if="inertStates.length" class="text-[11.5px] leading-normal text-ink-3" data-testid="alerting-impact-inert">
          <template v-for="(s, i) in inertStates" :key="s"><template v-if="i > 0">{{ i === inertStates.length - 1 ? " and " : ", " }}</template><span class="font-mono text-ink-2">{{ s }}</span></template>
          <template v-if="inertStates.length === 1"> does not page, so it never opens or raises an incident. Its value is kept, and applies once it pages.</template>
          <template v-else> do not page, so they never open or raise an incident. Their values are kept, and apply once they page.</template>
        </p>
        <p class="max-w-[86ch] text-[11.5px] leading-normal text-ink-3" data-testid="alerting-impact-hint">
          The impact this service's incident opens with, by the state that opened it. While the incident is open it rises to the value of any worse state the service reaches, and never falls. A change applies from the next incident; an open incident keeps the values it opened with.
        </p>
      </div>

      <label class="flex items-center gap-2">
        <span class="text-ink-3">Confirm over</span>
        <input
          type="number"
          min="1"
          max="10"
          class="w-16 rounded border border-border bg-surface px-1.5 py-0.5 font-mono text-[12px]"
          :value="draft?.confirm_evaluations"
          :disabled="readOnly || saving"
          data-testid="alerting-confirm"
          @input="draft && (draft.confirm_evaluations = Number(($event.target as HTMLInputElement).value))"
        />
        <span class="text-ink-3">consecutive evaluations</span>
      </label>

      <!--
        The repeat cadence for a service's own escalation ladder (D-0185). It sits here, with the
        paging declaration, and not on the policy: the policy's `repeat_last` says WHETHER the last
        step recurs and a monitor supplies the interval from its own field, so a service needed one
        of its own or the toggle did nothing at all — which is exactly what it used to do.
      -->
      <label class="flex items-center gap-2">
        <span class="text-ink-3">Repeat the last escalation step every</span>
        <input
          type="number"
          min="0"
          max="86400"
          step="60"
          class="w-20 rounded border border-border bg-surface px-1.5 py-0.5 font-mono text-[12px]"
          :value="draft?.renotify_seconds"
          :disabled="readOnly || saving"
          data-testid="alerting-renotify"
          @input="draft && (draft.renotify_seconds = Number(($event.target as HTMLInputElement).value))"
        />
        <span class="text-ink-3">seconds</span>
        <span class="text-[11.5px] text-ink-3">
          (0 = never repeat; needs a policy with “repeat last step” on)
        </span>
      </label>

      <p v-if="error" class="text-[12px] text-down" data-testid="alerting-error">{{ error }}</p>

      <div v-if="!readOnly" class="flex items-center gap-2 pt-1">
        <button
          type="button"
          class="rounded bg-accent px-2 py-1 text-[12px] text-white disabled:opacity-50"
          :disabled="!dirty || saving"
          data-testid="alerting-save"
          @click="save"
        >{{ saving ? "Saving…" : "Save" }}</button>
        <span v-if="dirty" class="text-[11.5px] text-ink-3">Only the fields you changed are sent.</span>
      </div>
      <p v-else-if="managedBy" class="text-[11.5px] text-ink-3" data-testid="alerting-read-only">
        These fields are part of the file's desired state, so they are edited there.
      </p>
    </div>
    <!-- FR-023, mock panel 1: the ladder's policy. Deliberately OUTSIDE the declaration branch above:
       it is a different write on a different route, so a declaration that could not be READ must not
       hide a control that has nothing to do with it. Its own save, its own error, for the same
       reason — one button that half-applies is worse than two, and a shared error line could not say
       which half failed. It sits outside the body's padded container, so it carries the body's
       gutter and type itself (iter-0202). -->
    <div class="flex flex-wrap items-center gap-2 border-t border-border px-4 pb-3 pt-[10px] text-[12.5px]" data-testid="alerting-escalation">
      <span class="text-ink-3">Escalation policy</span>
      <select
        class="rounded border border-border bg-surface px-1.5 py-0.5 text-[12px]"
        :value="policyDraft"
        :disabled="readOnly || policySaving"
        data-testid="alerting-escalation-select"
        @change="policyDraft = ($event.target as HTMLSelectElement).value"
      >
        <!-- The empty option CLEARS it: "this service escalates nothing" has to be sayable, not
             only reachable by never having chosen. -->
        <option value="">— none —</option>
        <option v-for="p in policies" :key="p.id" :value="p.id">
          {{ p.name }}<template v-if="p.steps"> · {{ p.steps.length }} step(s)</template>
        </option>
      </select>
      <button
        v-if="!readOnly"
        type="button"
        class="rounded border border-border px-2 py-0.5 text-[12px] text-ink-2 disabled:opacity-50"
        :disabled="!policyDirty || policySaving"
        data-testid="alerting-escalation-save"
        @click="savePolicy"
      >{{ policySaving ? "Saving…" : "Save policy" }}</button>
      <span v-if="!policies.length && !policyError" class="text-[11.5px] text-ink-3" data-testid="alerting-escalation-empty">
        This project has no escalation policy yet, so a service can only page its route directly.
      </span>
      <p v-if="policyError" class="text-[12px] text-down" data-testid="alerting-escalation-error">{{ policyError }}</p>
    </div>

  </section>
</template>
