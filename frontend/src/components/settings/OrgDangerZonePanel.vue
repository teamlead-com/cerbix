<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { sayOf } from "@/lib/apiResult";
import { useWorkspace } from "@/stores/workspace";

const ws = useWorkspace();
const router = useRouter();

const org = computed(() => ws.currentOrg);
const open = ref(false);
const confirmText = ref("");
const busy = ref(false);
const error = ref("");

// iter-0220 review: the organization the dialog was opened for, frozen when it opens. The dialog
// names it, the typed slug is compared with it, and the deletion is sent for it — never for whatever
// `currentOrg` has become by the time the user confirms or the answer arrives.
interface Target {
  id: string;
  name: string;
  slug: string;
}
const target = ref<Target | null>(null);
// Set while a deletion is in flight once the user has moved to another organization (the target
// still listed, so it is the user's move and not the deletion's own switch, which drops the target
// from the list first). A deletion that then succeeds leaves the user where they went.
let movedAway = false;

// Unlocks only when the typed value matches the org slug (irreversible, GitHub-style;
// spec func-org-deletion §4).
const canDelete = computed(
  () => !!target.value && confirmText.value.trim() === target.value.slug && !busy.value,
);

function start() {
  const o = org.value;
  if (!o?.id) return;
  target.value = { id: o.id, name: o.name ?? "", slug: o.slug ?? "" };
  confirmText.value = "";
  error.value = "";
  open.value = true;
}
function close() {
  if (!busy.value) open.value = false;
}
// iter-0220: the dialog, its typed slug and its refusal belong to ONE organization. A switch drops
// them at once — unless a deletion is in flight: a deletion that succeeds switches the organization
// itself, and its own answer decides. A refusal of A's deletion that lands after the user moved to
// another organization (A still exists and is no longer the current one) is dropped with the dialog,
// never shown under B's name.
function resetDialog() {
  open.value = false;
  confirmText.value = "";
  error.value = "";
  target.value = null;
}
function switchedAwayFrom(id: string): boolean {
  return ws.orgId !== id && ws.orgs.some((o) => o.id === id);
}
watch(
  () => ws.orgId,
  () => {
    if (!busy.value) return resetDialog();
    const t = target.value;
    if (t && ws.orgs.some((o) => o.id === t.id)) movedAway = ws.orgId !== t.id;
  },
);

async function confirmDelete() {
  const t = target.value;
  if (!canDelete.value || !t) return;
  busy.value = true;
  movedAway = false;
  error.value = "";
  try {
    const err = await ws.deleteOrg(t.id);
    if (err) {
      if (switchedAwayFrom(t.id)) return resetDialog();
      error.value = err; // 409 managed-by-file message, or 403/other
      return;
    }
    // Deleted. The user who already moved to another organization stays where they went.
    if (movedAway) return resetDialog();
    open.value = false;
    router.push({ name: "dashboard" });
  } catch (cause) {
    if (switchedAwayFrom(t.id)) return resetDialog();
    // iter-0232 round 4, item 13: the store's sentence or ours, never an error's own text (the browser's words).
    error.value = sayOf(cause, "Could not delete the organization.");
  } finally {
    busy.value = false;
    movedAway = false;
  }
}
</script>

<template>
  <div>
    <div v-if="!org" class="text-[13px] text-ink-3">Select an organization to manage its danger-zone actions.</div>

    <div v-else class="overflow-hidden rounded border bg-surface shadow-card" style="border-color: color-mix(in srgb, var(--down) 40%, var(--border))">
      <h3 class="flex items-center gap-2 border-b px-4 py-[13px] text-[14px] font-semibold text-down" style="border-color: color-mix(in srgb, var(--down) 22%, var(--border))">
        <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M10.3 3.9L1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0z" /><path d="M12 9v4M12 17h.01" /></svg>
        Danger zone · organization
      </h3>
      <div class="flex items-center justify-between gap-5 px-4 py-4">
        <div>
          <div class="mb-[2px] text-[13.5px] font-semibold text-ink">Delete this organization</div>
          <div class="text-[12.5px] text-ink-3">
            Permanently removes <b class="font-mono text-ink-2">{{ org.slug }}</b> and <b>all of its projects</b> — every
            monitor &amp; history, incident, member, channel and token. Cannot be undone.
          </div>
        </div>
        <button
          type="button"
          class="h-9 flex-none rounded-sm border px-4 text-[13px] font-semibold text-down hover:bg-down-weak"
          style="border-color: color-mix(in srgb, var(--down) 55%, var(--border))"
          @click="start"
        >
          Delete organization…
        </button>
      </div>
    </div>

    <!-- confirm modal: outside the `!org` branch, so the dialog of the frozen target and its error stay
         on screen when that organization leaves the store (deleted, its replacement failing to load). -->
    <div
      v-if="open && target"
      class="fixed inset-0 z-50 grid place-items-center bg-[rgba(10,10,20,0.5)] p-5"
      @click.self="close"
      @keydown.esc="close"
    >
      <div class="w-full max-w-[480px] overflow-hidden rounded border border-border-strong bg-surface shadow-lg" role="dialog" aria-modal="true">
        <div class="flex gap-3 px-[18px] pb-1 pt-[18px]">
          <span class="grid h-[34px] w-[34px] flex-none place-items-center rounded-sm bg-down-weak text-down">
            <svg viewBox="0 0 24 24" class="h-[19px] w-[19px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M3 6h18M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6" /></svg>
          </span>
          <div>
            <h3 class="text-[15.5px] font-semibold tracking-tight">Delete organization “{{ target.name || target.slug }}”?</h3>
            <p class="mt-[3px] text-[12.5px] text-ink-3">This permanently deletes the organization and everything under it. This can’t be undone.</p>
          </div>
        </div>

        <div class="px-[18px] pb-1 pt-2">
          <ul class="my-3 list-none rounded-sm border border-border bg-inset px-[14px] py-3 text-[12.5px]">
            <li v-for="item in ['All projects and every monitor & check history', 'Incidents, SLA, escalation & on-call across the org', 'All memberships (members lose access) & org-level status pages', 'Notification channels & org/project tokens']" :key="item" class="flex items-center gap-2 py-[2px] text-ink-2">
              <span class="h-[5px] w-[5px] flex-none rounded-full bg-down"></span>{{ item }}
            </li>
          </ul>

          <label class="mt-[10px] block">
            <div class="mb-[6px] text-[12px] text-ink-2">Type <span class="rounded-[4px] border border-border bg-surface-2 px-[6px] py-[1px] font-mono text-ink">{{ target.slug }}</span> to confirm</div>
            <input
              v-model="confirmText"
              :placeholder="target.slug"
              autocomplete="off"
              spellcheck="false"
              class="h-[38px] w-full rounded-sm border bg-surface-2 px-[11px] font-mono text-[13px] text-ink outline-none focus:border-accent focus:bg-surface"
              :class="canDelete ? 'border-up' : 'border-border'"
              @keydown.enter="confirmDelete"
            />
          </label>

          <p v-if="error" class="mt-[10px] text-[12.5px] text-down">{{ error }}</p>
        </div>

        <div class="flex items-center gap-2 px-[18px] pb-[18px] pt-[14px]">
          <span class="flex-1"></span>
          <button type="button" class="h-9 rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" :disabled="busy" @click="close">Cancel</button>
          <button
            type="button"
            :disabled="!canDelete"
            class="h-9 rounded-sm bg-down px-4 text-[13px] font-semibold text-white hover:brightness-110 disabled:cursor-not-allowed disabled:opacity-45"
            @click="confirmDelete"
          >
            {{ busy ? "Deleting…" : "Delete organization" }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>
