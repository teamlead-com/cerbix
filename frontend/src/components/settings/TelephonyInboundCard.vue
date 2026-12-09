<script setup lang="ts">
// FR-041b §5.1 — the "Replies and keypresses" block of Settings → Administration → Telephony (mock
// §1: 1j–1n, 1k-1/2/3). It draws `inbound` as the server returns it on the settings read: a pill per
// state, the three addresses when they are not null (route key highlighted, Copy copies the whole
// address), and the explicit "Regenerate URLs" with its inline confirmation in the grammar of the
// card's 1f warning. Regenerate works on the SAVED configuration; it never saves the form, and its
// answer replaces `inbound` through `update:inbound`. A refusal reads the server's own phrase (1k-3).
//
// FR-041c §6.5 (mock §10: 10d, 10d-2/3/4, 10d-5): a project's own block draws the same block for its
// own route key. With `projectId` the card regenerates through the project's route and its words
// speak of "this project"; without it, everything is the instance's, exactly as before.
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { api } from "@/api/client";
import { refused } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import { phoneErrorMessage } from "@/lib/phone";

type Inbound = components["schemas"]["TelephonyInbound"];
type RowKey = "sms" | "gather" | "status";

const props = defineProps<{
  inbound: Inbound;
  /** The card's form differs from what was saved (1k-3, "Unsaved changes on the card"). */
  dirty: boolean;
  /** A Public base URL is typed on the card and not saved yet (1l, "typed, not saved"). */
  publicUrlTyped: boolean;
  /** A project's own block (10d): its route key, its regenerate route and its words. */
  projectId?: string;
}>();
// A project's card names the project the answer belongs to, so its panel can drop a stale one.
const emit = defineEmits<{ (e: "update:inbound", v: Inbound, projectId?: string): void }>();

// ── The pill and the state's words (mock 1j–1n and the note under them) ─────────────────────────
const PILL: Record<Inbound["state"], string> = {
  active: "Active",
  no_public_url: "Off · no public URL",
  unsupported_by_provider: "Not available",
  telephony_disabled: "Off",
};
const pillText = computed(() => PILL[props.inbound.state] ?? props.inbound.state);
const isActive = computed(() => props.inbound.state === "active");
const isProject = computed(() => !!props.projectId);
// Regenerate is drawn where there are addresses to replace (1j, 1n); 1l and 1m have neither.
const canRegenerate = computed(() => props.inbound.state === "active" || props.inbound.state === "telephony_disabled");

interface Row {
  key: RowKey;
  label: string;
  desc: string;
  url: string;
  aux: boolean;
}
const rows = computed<Row[]>(() => {
  const i = props.inbound;
  const out: Row[] = [];
  const smsDesc = isProject.value ? "the only one to paste into this project's Twilio account" : "the only one to paste into Twilio";
  if (i.sms_url) out.push({ key: "sms", label: "Incoming SMS", desc: smsDesc, url: i.sms_url, aux: false });
  if (i.gather_url) out.push({ key: "gather", label: "Keypresses", desc: "sent by cerbix with each call · no entry anywhere", url: i.gather_url, aux: true });
  if (i.status_url) out.push({ key: "status", label: "Call and SMS status", desc: "sent by cerbix with each call and SMS · no entry anywhere", url: i.status_url, aux: true });
  return out;
});

/** The address cut around its route key, so the key alone is highlighted; a URL that does not have
 *  the telephony path shape is drawn whole. */
function splitKey(url: string): { before: string; key: string; after: string } | null {
  const m = /^(.*\/api\/v1\/telephony\/)([^/]+)(\/.*)$/.exec(url);
  return m ? { before: m[1], key: m[2], after: m[3] } : null;
}

// ── Copy ────────────────────────────────────────────────────────────────────────────────────────
const copied = ref<RowKey | "">("");
let copyTimer: ReturnType<typeof setTimeout> | undefined;
async function copy(r: Row) {
  try {
    await navigator.clipboard.writeText(r.url);
    copied.value = r.key;
    clearTimeout(copyTimer);
    copyTimer = setTimeout(() => (copied.value = ""), 1500);
  } catch {
    /* clipboard blocked; the address is shown for manual copy */
  }
}
// An answer that comes back after the card is gone (a project switch, a reload) is dropped.
let alive = true;
onBeforeUnmount(() => {
  alive = false;
  regenSeq += 1;
  clearTimeout(copyTimer);
});

// ── Regenerate URLs (1k) ────────────────────────────────────────────────────────────────────────
const confirming = ref(false);
const regenerating = ref(false);
// 1k-2: the SMS row stays marked until the page is left, i.e. for this component's life.
const regenerated = ref(false);
const refusal = ref<string | null>(null);

function ask() {
  refusal.value = null;
  confirming.value = true;
}
function cancel() {
  confirming.value = false;
}

/** "Not regenerated: <the server's phrase>." — the phrase as it comes (1k-3). */
function refusalText(err: unknown): string {
  const phrase = phoneErrorMessage(err, "").trim();
  if (!phrase) return "Not regenerated.";
  return `Not regenerated: ${phrase}${/[.!?]$/.test(phrase) ? "" : "."}`;
}

// Review P2-2: a regenerate belongs to the project it was sent for. Its answer, its refusal and the
// end of its "Regenerating…" are dropped once the card is gone or shows another project; a project
// change resets the card's own state at once.
let regenSeq = 0;
watch(
  () => props.projectId,
  () => {
    regenSeq += 1;
    confirming.value = false;
    regenerating.value = false;
    regenerated.value = false;
    refusal.value = null;
  },
);

async function regenerate() {
  if (regenerating.value) return;
  const pid = props.projectId;
  const seq = ++regenSeq;
  const current = () => alive && seq === regenSeq && pid === props.projectId;
  regenerating.value = true;
  refusal.value = null;
  try {
    const res = pid
      ? await api.POST("/api/v1/projects/{projectID}/telephony/regenerate-routes", { params: { path: { projectID: pid } } })
      : await api.POST("/api/v1/settings/telephony/regenerate-routes");
    if (!current()) return;
    if (!refused(res) && res.data) {
      regenerated.value = true;
      if (pid) emit("update:inbound", res.data, pid);
      else emit("update:inbound", res.data);
    } else {
      refusal.value = refusalText(res.error);
    }
  } catch {
    if (current()) refusal.value = refusalText(null);
  } finally {
    if (current()) {
      regenerating.value = false;
      confirming.value = false;
    }
  }
}

// ── Classes (the card's) ────────────────────────────────────────────────────────────────────────
const QUIET = "rounded border border-border bg-surface-2 px-3 py-[9px] text-[12.5px] leading-[1.55] text-ink-2";
const BTN_XS = "h-[28px] rounded-sm px-[10px] text-[12.5px] disabled:opacity-50";
</script>

<template>
  <div class="flex min-w-0 flex-col gap-4" data-testid="telephony-inbound">
    <div class="flex flex-wrap items-center gap-x-[10px] gap-y-2">
      <span
        class="whitespace-nowrap rounded-full px-[10px] py-[3px] text-[11.5px] font-medium"
        :class="isActive ? 'bg-up-weak text-up' : 'bg-inset text-ink-3'"
        data-testid="telephony-inbound-pill"
      >{{ pillText }}</span>
      <span v-if="isActive && isProject" class="text-[12.5px] text-ink-3" data-testid="telephony-inbound-lead">People can reply <span class="font-mono">ACK</span> or <span class="font-mono">SNOOZE</span> to this project's alert SMS and press 1 or 2 during its alert calls.</span>
      <span v-else-if="isActive" class="text-[12.5px] text-ink-3" data-testid="telephony-inbound-lead">People can reply <span class="font-mono">ACK</span> or <span class="font-mono">SNOOZE</span> to an alert SMS and press 1 or 2 during an alert call.</span>
    </div>

    <!-- 10d-2: a project's block uses the instance's Public base URL, which its admin cannot set -->
    <div v-if="inbound.state === 'no_public_url' && isProject" :class="QUIET" data-testid="telephony-inbound-note">Replies and keypresses need the instance's Public base URL, and it is not set. A global admin sets it under Administration → Telephony. Until then this project's alerts carry no reply code, calls offer no keys, and every call counts one minute.</div>

    <!-- 1l -->
    <template v-else-if="inbound.state === 'no_public_url'">
      <div :class="QUIET" data-testid="telephony-inbound-note">Replies and keypresses need a Public base URL on this card: the provider signs the exact address it calls, and cerbix checks that signature against this field. Links in messages keep using Email's URL. Until this is set, alerts carry no reply code and calls offer no keys.</div>
      <div v-if="publicUrlTyped" :class="QUIET" data-testid="telephony-inbound-typed">Save to turn replies on. The addresses appear after the save.</div>
    </template>

    <!-- 1m -->
    <div v-else-if="inbound.state === 'unsupported_by_provider'" :class="QUIET" data-testid="telephony-inbound-note">A generic HTTP gateway only sends: it cannot receive replies or report what happened to a message. {{ isProject ? "This project's alerts carry no reply code." : "Alerts carry no reply code." }}</div>

    <!-- 1j -->
    <p v-if="isActive" class="max-w-[76ch] text-[12.5px] leading-[1.55] text-ink-3" data-testid="telephony-inbound-fixed">Only alerts sent to a person's own verified number carry a reply code. A fixed number, such as a shared duty phone, gets the alert without one, because a reply from it would name nobody.</p>

    <!-- 1k-2 -->
    <p v-if="regenerated && rows.length" class="text-[12.5px] text-up" data-testid="telephony-inbound-regenerated">✓ New URLs generated. Paste the new SMS address into {{ isProject ? "this project's Twilio console" : "the Twilio console" }} now.</p>

    <!-- 1j, 1k-2, 1n: the addresses -->
    <div v-if="rows.length" class="flex flex-col overflow-hidden rounded border border-border" data-testid="telephony-inbound-urls">
      <div
        v-for="r in rows"
        :key="r.key"
        class="grid grid-cols-[150px_minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 border-b border-border px-3 py-[10px] last:border-b-0 max-[620px]:grid-cols-[minmax(0,1fr)_auto]"
        :class="r.aux ? 'bg-surface-2' : 'bg-surface'"
        :data-testid="`telephony-inbound-row-${r.key}`"
      >
        <span class="text-[12.5px] font-medium max-[620px]:col-span-full">{{ r.label }}<span class="block text-[11.5px] font-normal text-ink-3">{{ r.desc }}</span></span>
        <span
          class="min-w-0 font-mono text-[12px] [overflow-wrap:anywhere]"
          :class="!isActive || (regenerated && r.aux) ? 'text-ink-3' : 'text-ink'"
          :data-testid="`telephony-inbound-url-${r.key}`"
        ><template v-if="splitKey(r.url)">{{ splitKey(r.url)!.before }}<span class="rounded-[3px] bg-accent-weak px-[2px] text-accent" data-testid="telephony-inbound-key">{{ splitKey(r.url)!.key }}</span>{{ splitKey(r.url)!.after }}</template><template v-else>{{ r.url }}</template></span>
        <button
          type="button"
          :class="[BTN_XS, regenerated && r.key === 'sms' ? 'bg-accent text-accent-ink hover:bg-accent-2' : 'border border-border text-ink-2 hover:border-border-strong']"
          :data-testid="`telephony-inbound-copy-${r.key}`"
          @click="copy(r)"
        >{{ copied === r.key ? "Copied ✓" : "Copy" }}</button>
      </div>
    </div>

    <!-- 10d: the project's own account -->
    <ul v-if="isActive && isProject" class="m-0 flex flex-col gap-[7px] pl-[18px] text-[13px] text-ink-2" data-testid="telephony-inbound-guide">
      <li><b class="font-semibold text-ink">Where the SMS address goes:</b> this project's Twilio console → Phone numbers → its From number → Messaging → “A message comes in”, method <span class="font-mono">HTTP POST</span>. The instance's address does not work for this number: a request is accepted only with a signature of the account its key belongs to.</li>
      <li><b class="font-semibold text-ink">Changing the credentials keeps the addresses.</b></li>
      <li><b class="font-semibold text-ink">“Regenerate URLs” gives this project a new route key</b>; the instance's addresses are not touched.</li>
    </ul>

    <!-- 1j -->
    <ul v-else-if="isActive" class="m-0 flex flex-col gap-[7px] pl-[18px] text-[13px] text-ink-2" data-testid="telephony-inbound-guide">
      <li><b class="font-semibold text-ink">Where the SMS address goes:</b> Twilio console → Phone numbers → your From number → Messaging → “A message comes in”, method <span class="font-mono">HTTP POST</span>. With a Messaging Service as From, paste it in the service's Integration settings instead.</li>
      <li><b class="font-semibold text-ink">The other two need nothing from you.</b> They are listed so you can allow them through a proxy or a firewall. Without the status address cerbix cannot learn that a call went unanswered, and no call is placed again.</li>
      <li><b class="font-semibold text-ink">The address alone opens nothing.</b> A request is accepted only with a valid Twilio signature for this account; anything else gets the same refusal.</li>
    </ul>

    <!-- 1n -->
    <div v-if="inbound.state === 'telephony_disabled' && isProject" :class="QUIET" data-testid="telephony-inbound-note">While this project's phone alerts are off, its addresses refuse every request. The SMS address can be pasted into the console now.</div>
    <div v-else-if="inbound.state === 'telephony_disabled'" :class="QUIET" data-testid="telephony-inbound-note">While phone alerts are off, these addresses refuse every request. The SMS address can be pasted into the console now: it stays the same when phone alerts are turned on.</div>

    <!-- 1k: Regenerate URLs -->
    <template v-if="canRegenerate">
      <!-- 1k-1: inline, the 1f grammar -->
      <template v-if="confirming">
        <div class="rounded bg-degraded-weak px-[13px] py-3 text-[12.5px] leading-[1.55] text-ink-2" data-testid="telephony-inbound-confirm">
          <template v-if="isProject"><b class="font-semibold text-degraded">Regenerate this project's inbound URLs?</b> Its current addresses stop working as soon as you confirm. Until the new SMS address is in this project's Twilio console, replies to its messages are refused.</template>
          <template v-else><b class="font-semibold text-degraded">Regenerate the inbound URLs?</b> The current addresses stop working as soon as you confirm. Until the new SMS address is in the Twilio console, replies are refused.</template>
          <ul class="m-0 mt-2 flex flex-col gap-[7px] pl-[18px]">
            <li>Calls placed before now still report to the old addresses: a keypress or a “no answer” from them is refused, so such a call is not placed again.</li>
            <li>Reply codes already sent keep working once the new SMS address is pasted.</li>
            <li v-if="isProject">The instance's addresses, and those of other projects, are not touched.</li>
          </ul>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button type="button" :disabled="regenerating" class="h-[34px] rounded-sm bg-down px-[14px] text-[13px] font-medium text-white hover:opacity-90 disabled:opacity-50" data-testid="telephony-inbound-confirm-go" @click="regenerate">Regenerate URLs</button>
          <button type="button" :disabled="regenerating" class="h-[34px] rounded-sm border border-border px-[14px] text-[13px] text-ink-2 hover:border-border-strong disabled:opacity-50" data-testid="telephony-inbound-confirm-cancel" @click="cancel">Cancel</button>
        </div>
      </template>
      <div v-else class="flex flex-wrap items-center gap-x-[10px] gap-y-2" data-testid="telephony-inbound-regenerate-row">
        <button type="button" :class="[BTN_XS, 'border border-border text-down hover:border-down/50']" data-testid="telephony-inbound-regenerate" @click="ask">Regenerate URLs</button>
        <span class="text-[12.5px] text-ink-3">{{ isProject ? "Makes new addresses for this project." : "Makes new addresses." }} The current ones stop working when you confirm.</span>
      </div>
      <!-- 1k-3 -->
      <p v-if="refusal" class="text-[12.5px] leading-[1.5] text-down" data-testid="telephony-inbound-regenerate-error">{{ refusal }}</p>
      <div v-if="dirty && isProject" :class="QUIET" data-testid="telephony-inbound-unsaved">Regenerate works on the saved configuration and does not save the form.</div>
      <div v-else-if="dirty" :class="QUIET" data-testid="telephony-inbound-unsaved">Regenerate works on the saved configuration and does not save the form. The addresses are built from the <b class="font-medium text-ink-2">saved</b> Public base URL.</div>
    </template>
  </div>
</template>
