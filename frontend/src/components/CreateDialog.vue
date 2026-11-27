<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import OverlaySurface from "@/components/OverlaySurface.vue";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";
import { NAME_MAX, SLUG_MAX, checkBound } from "@/lib/textBounds";

const ui = useUi();
const ws = useWorkspace();
const router = useRouter();

const isOrg = computed(() => ui.createKind === "org");
const form = reactive({ name: "", slug: "" });
const slugTouched = ref(false);
const busy = ref(false);
const error = ref("");

const slugify = (v: string) =>
  v.toLowerCase().trim().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");

// iter-0223 review 1: the dialog has sessions. Opening it (again — it can be closed by Escape or a
// click outside while a create is in flight) or changing its kind starts a new dialog session; a
// settled change of organization or project starts a new tenant session. Either clears the busy flag
// and the error at once, and the answer of an ended session changes nothing (see submit).
let dialogSession = 0;
let tenantSession = 0;

// Reset the form each time the dialog opens.
watch(
  () => ui.createKind,
  (k) => {
    if (k) {
      dialogSession++;
      form.name = "";
      form.slug = "";
      slugTouched.value = false;
      busy.value = false;
      error.value = "";
    }
  },
);
// The organization and project as they stand once settled: a switch in flight (or a forced
// re-read) clears the project until it publishes, and a switch that fails restores the old pair —
// neither is a change. Only a settled pair that differs from the last one is.
let settledTenant = `${ws.orgId}/${ws.projectId}`;
watch(
  () => (ws.transitionPending ? null : `${ws.orgId}/${ws.projectId}`),
  (tenant) => {
    if (tenant === null || tenant === settledTenant) return;
    settledTenant = tenant;
    tenantSession++;
    busy.value = false;
    error.value = "";
  },
);
// Auto-derive the slug from the name until the user edits it directly.
watch(
  () => form.name,
  (n) => {
    if (!slugTouched.value) form.slug = slugify(n);
  },
);
function onSlug(e: Event) {
  slugTouched.value = true;
  form.slug = (e.target as HTMLInputElement).value.toLowerCase().replace(/[^a-z0-9-]/g, "");
}

// FR-044 D1: the name as it is sent (trimmed), in code points. Neither has a door that renames it,
// so there is no stored value to keep (D3).
const nameBound = computed(() => checkBound("name", NAME_MAX, form.name.trim()));
// FR-046 D1: the slug as it is sent (trimmed), in code points — typed, or derived from the name.
const slugBound = computed(() => checkBound("slug", SLUG_MAX, form.slug.trim()));
const canCreate = computed(
  () => !!form.name.trim() && !!form.slug.trim() && nameBound.value.state !== "blocked" && slugBound.value.state !== "blocked" && !busy.value,
);

// iter-0223: the dialog can be closed while its create is in flight, and the operator can then move to
// another organization or project. The store does not select what such a create made; here its answer
// — an error, closing the dialog (which may since have been opened again), the navigation — is not
// shown on the screen the operator moved to. A create that went through moves the workspace itself
// and answers "", so only an answer with an error is checked against where the workspace stands.
// Review 1: the answer of an ended dialog session changes nothing at all; the busy flag is the
// current sessions' own (a new tenant session cleared it and may have set it for a new create).
async function submit() {
  if (!canCreate.value) return;
  const kind = isOrg.value ? "org" : "project";
  const orgAtStart = ws.orgId;
  const projectAtStart = ws.projectId;
  const dialogAtStart = dialogSession;
  const tenantAtStart = tenantSession;
  busy.value = true;
  error.value = "";
  let err: string;
  try {
    err = kind === "org"
      ? await ws.createOrg(form.name.trim(), form.slug.trim())
      : await ws.createProject(form.name.trim(), form.slug.trim());
  } catch {
    err = kind === "org" ? "Could not create the organization." : "Could not create the project.";
  } finally {
    if (dialogSession === dialogAtStart && tenantSession === tenantAtStart) busy.value = false;
  }
  if (dialogSession !== dialogAtStart) return;
  if (err) {
    if (tenantSession !== tenantAtStart || ws.orgId !== orgAtStart || ws.projectId !== projectAtStart) return;
    error.value = err;
    return;
  }
  ui.closeCreate();
  router.push({ name: "dashboard" });
}
</script>

<template>
  <OverlaySurface
    :open="!!ui.createKind"
    role="dialog"
    :modal="true"
    :close-on-outside="true"
    labelledby="create-dialog-title"
    describedby="create-dialog-description"
    initial-focus="#create-dialog-name"
    class="fixed inset-0 z-50 grid place-items-center bg-[rgba(10,10,20,0.42)] p-5"
    @close="ui.closeCreate()"
  >
    <div class="w-full max-w-[460px] rounded border border-border-strong bg-surface shadow-lg">
      <div class="px-5 pb-1 pt-[18px]">
        <h3 id="create-dialog-title" class="text-[16px] font-semibold tracking-tight">{{ isOrg ? "New organization" : "New project" }}</h3>
        <p id="create-dialog-description" class="mt-1 text-[12.5px] text-ink-2">
          {{ isOrg
            ? "The top-level tenant. You become its first admin."
            : `A team or app inside ${ws.orgName || "the organization"} — holds its own monitors, channels and members.` }}
        </p>
      </div>

      <div class="flex flex-col gap-[14px] px-5 pb-1 pt-[14px]">
        <div v-if="!isOrg" class="flex flex-col gap-[6px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2">Organization</span>
          <input :value="ws.orgName" disabled class="rounded-sm border border-border bg-surface-2 px-3 py-[9px] text-[13.5px] text-ink-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent" />
        </div>
        <label class="flex flex-col gap-[6px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2">Name</span>
          <input
            id="create-dialog-name"
            v-model="form.name"
            :placeholder="isOrg ? 'Acme' : 'API'"
            autocomplete="off"
            class="rounded-sm border border-border bg-surface-2 px-3 py-[9px] text-[13.5px] outline-none focus:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
            @keydown.enter="submit"
          />
        </label>
        <label class="flex flex-col gap-[6px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2">
            Slug <span class="font-normal normal-case tracking-normal text-ink-2">— used in URLs, lowercase</span>
          </span>
          <input
            :value="form.slug"
            :placeholder="isOrg ? 'acme' : 'api'"
            autocomplete="off"
            class="rounded-sm border border-border bg-surface-2 px-3 py-[9px] font-mono text-[12.5px] outline-none focus:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
            @input="onSlug"
            @keydown.enter="submit"
          />
        </label>
        <div v-if="nameBound.error" class="text-[12.5px] text-down" data-testid="create-dialog-name-bound-error">{{ nameBound.error }}</div>
        <div v-if="slugBound.error" class="text-[12.5px] text-down" data-testid="create-dialog-slug-bound-error">{{ slugBound.error }}</div>
        <div v-if="error" class="text-[12.5px] text-down">{{ error }}</div>
      </div>

      <div class="flex items-center gap-2 px-5 pb-[18px] pt-4">
        <span class="flex-1"></span>
        <button type="button" class="h-9 rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent" @click="ui.closeCreate()">Cancel</button>
        <button
          type="button"
          :disabled="!canCreate"
          class="h-9 rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent disabled:opacity-50"
          @click="submit"
        >
          {{ busy ? "Creating…" : isOrg ? "Create organization" : "Create project" }}
        </button>
      </div>
    </div>
  </OverlaySurface>
</template>
