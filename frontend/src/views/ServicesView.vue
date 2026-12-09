<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";

import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import { lagLabel, sealedLabel } from "@/lib/services";
import { NAME_MAX, checkBound } from "@/lib/textBounds";

type Summary = components["schemas"]["ServiceSummary"];

const ws = useWorkspace();
const session = useSession();
const router = useRouter();

const loading = ref(true);
const rows = ref<Summary[]>([]);
const error = ref("");

// A service is created IN a project: with none selected (an organization without projects) there is
// nothing to write to, even for an organization admin or editor, whose role `canProjectWrite` grants
// for any project id, the empty one included.
const canWrite = computed(() => !!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId));

// iter-0223: everything on this page belongs to ONE project. Every request captures the organization,
// the project and a generation when it is sent; a switch moves the generation on and clears the page,
// and an answer, an error or a `finally` of an older request changes nothing — not this page, not the
// route, and not the per-project service count the sidebar reads (the view may already be unmounted
// when it answers, so the captured project is checked against the store, not only the generation).
type RequestScope = { org: string; project: string; gen: number };
let generation = 0;
function beginRequest(): RequestScope {
  return { org: ws.orgId, project: ws.projectId, gen: generation };
}
function isCurrent(r: RequestScope): boolean {
  return r.gen === generation && r.org === ws.orgId && r.project === ws.projectId;
}

async function load() {
  const gen = generation;
  loading.value = true;
  error.value = "";
  try {
    await ws.init();
    if (gen !== generation) return;
    const req = beginRequest();
    if (!req.project) {
      rows.value = [];
      return;
    }
    const res = await api.GET("/api/v1/projects/{projectID}/services", {
      params: { path: { projectID: req.project } },
    });
    if (!isCurrent(req)) return;
    // iter-0232 round 3 (rule 3): a refusal with or without a body, or a 2xx without one, is no list —
    // never "No services yet."; a JSON null list is an empty list.
    if (unread(res)) {
      rows.value = [];
      error.value = "Could not load services.";
      return;
    }
    rows.value = res.data ?? [];
    // Recorded under the project the read was SENT for, and only from an answer that has a list.
    ws.noteServiceCount(req.project, rows.value.length);
  } catch {
    if (gen === generation) error.value = "Could not load services.";
  } finally {
    if (gen === generation) loading.value = false;
  }
}

// Create is a slug + name, nothing else: a service with no declaration is a complete state,
// so there is no wizard to walk through before the row exists.
const creating = ref(false);
const newSlug = ref("");
const newName = ref("");
const createError = ref("");
const saving = ref(false);

function openCreate() {
  newSlug.value = "";
  newName.value = "";
  createError.value = "";
  creating.value = true;
}

// FR-044 D1: the name as it is sent (trimmed), in code points; a service is not renamed here (D3).
const nameBound = computed(() => checkBound("name", NAME_MAX, newName.value.trim()));

async function create() {
  if (saving.value || nameBound.value.state === "blocked") return;
  const req = beginRequest();
  // No project, no request: `POST /projects//services` is not a create anyone asked for.
  if (!req.project) return;
  saving.value = true;
  createError.value = "";
  try {
    const res = await api.POST("/api/v1/projects/{projectID}/services", {
      params: { path: { projectID: req.project } },
      body: { slug: newSlug.value.trim(), name: newName.value.trim() || undefined },
    });
    if (!isCurrent(req)) return;
    if (refused(res) || !res.data) {
      createError.value = (res.error as { error?: string })?.error || "Could not create the service.";
      return;
    }
    creating.value = false;
    saving.value = false;
    await router.push({ name: "service", params: { id: res.data.id! } });
  } catch {
    if (isCurrent(req)) createError.value = "Could not create the service.";
  } finally {
    if (isCurrent(req)) saving.value = false;
  }
}

// A switch drops everything held for the previous project at once — the list, its error, the open
// create dialog and its draft — and reads the new project's list.
function resetTenantState() {
  generation += 1;
  rows.value = [];
  error.value = "";
  creating.value = false;
  newSlug.value = "";
  newName.value = "";
  createError.value = "";
  saving.value = false;
}
function tenantChanged() {
  resetTenantState();
  void load();
}

onMounted(load);
watch(() => [ws.orgId, ws.projectId], tenantChanged);
</script>

<template>
  <AppShell active="services" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Services' }]">
    <template #actions>
      <button
        v-if="canWrite"
        type="button"
        class="flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
        data-testid="service-create-open"
        @click="openCreate"
      >
        <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2.2"><path d="M12 5v14M5 12h14" /></svg>
        New service
      </button>
    </template>

    <div class="mx-auto max-w-[1180px] px-[22px] pb-16 pt-[26px]">
      <div class="mb-[22px]">
        <h1 class="text-[21px] font-semibold tracking-tight">Services</h1>
        <p class="mt-[3px] text-[13px] text-ink-3">
          <span v-if="loading">Loading…</span>
          <span v-else>
            {{ rows.length }} {{ rows.length === 1 ? "service" : "services" }} · {{ ws.projectName }} — a service
            is where it is declared what reliability <i>means</i> for one operational unit.
          </span>
        </p>
      </div>

      <div v-if="error" class="rounded border border-down/40 bg-down-weak p-4 text-[13px] text-down">{{ error }}</div>

      <section v-if="!error" class="overflow-hidden rounded border border-border bg-surface shadow-card">
        <div class="overflow-x-auto">
          <table class="w-full text-[13px]">
            <thead>
              <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                <th class="border-b border-border px-4 py-[10px] text-left" style="width: 34%">Service</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Declaration</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Reliability inputs</th>
                <th class="border-b border-border px-4 py-[10px] text-left" style="width: 24%">Sealed through</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in rows" :key="r.service.id" class="group hover:bg-surface-2" data-testid="service-row" :data-slug="r.service.slug">
                <td class="border-b border-border px-4 py-[11px]">
                  <RouterLink :to="{ name: 'service', params: { id: r.service.id } }" class="font-medium text-ink hover:text-accent">
                    {{ r.service.name }}
                  </RouterLink>
                  <span
                    v-if="r.service.managed_by"
                    class="ml-[6px] inline-flex items-center gap-[4px] rounded-full bg-inset px-[7px] py-px font-mono text-[10.5px] text-ink-2"
                    :title="'Managed by file provider ' + r.service.managed_by + ' — read-only in the UI'"
                  >
                    <svg viewBox="0 0 24 24" class="h-[11px] w-[11px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/></svg>
                    file
                  </span>
                  <div class="mt-[2px] font-mono text-[11.5px] text-ink-3">{{ r.service.slug }}</div>
                </td>

                <td class="border-b border-border px-4 py-[11px]">
                  <template v-if="r.revision">
                    <span class="font-mono text-[12.5px] text-ink-2">rev {{ r.revision }}</span>
                    <span v-if="r.epoch_seq" class="ml-[6px] rounded-xs border border-border px-[6px] py-px font-mono text-[10.5px] text-ink-3">epoch {{ r.epoch_seq }}</span>
                  </template>
                  <span v-else class="text-[12.5px] text-ink-3">not declared</span>
                </td>

                <!-- Two INDEPENDENT counts. Equal counts are legitimate; what matters is that
                     the reader can see they were declared separately. -->
                <td class="border-b border-border px-4 py-[11px]">
                  <template v-if="r.revision">
                    <span class="font-mono text-[12.5px]" data-testid="service-sli-count">{{ r.sli_members }}</span>
                    <span class="text-ink-3"> SLI of </span>
                    <span class="font-mono text-[12.5px]" data-testid="service-context-count">{{ r.context_members }}</span>
                    <span class="text-ink-3"> monitors</span>
                    <div v-if="!r.sli_members" class="mt-[2px] text-[11.5px] text-ink-3">
                      operational context only — reports no availability
                    </div>
                  </template>
                  <span v-else class="text-[12.5px] text-ink-3">—</span>
                </td>

                <!-- The watermark, not a timeline. It is contiguity-defined, so a service that
                     fell behind shows a lagging timestamp instead of a plausible picture. -->
                <td class="border-b border-border px-4 py-[11px]">
                  <template v-if="r.sealed_through">
                    <div class="font-mono text-[12.5px]" data-testid="service-sealed">{{ sealedLabel(r.sealed_through) }}</div>
                    <div v-if="lagLabel(r.sealed_through)" class="mt-[2px] text-[11.5px] text-degraded">
                      {{ lagLabel(r.sealed_through) }} behind
                    </div>
                  </template>
                  <span v-else class="text-[12.5px] text-ink-3" data-testid="service-unsealed">not materialized yet</span>
                  <div v-if="r.repairing_count" class="mt-[3px] text-[11.5px] text-degraded">
                    {{ r.repairing_count }} range{{ r.repairing_count === 1 ? "" : "s" }} repairing
                  </div>
                </td>
              </tr>

              <tr v-if="!rows.length && !loading && !error">
                <td colspan="4" class="px-4 py-10 text-center text-[13px] text-ink-3">
                  No services yet.
                  <button v-if="canWrite" type="button" class="text-accent hover:underline" @click="openCreate">Declare the first one.</button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- This line is the LIST's whole claim about the numbers, so it has to stay true as
           phases land. Phase 2 shipped availability, error budget and burn rate; the honest
           statement is now about WHERE they live and WHEN they appear, not that they are
           still coming. The list itself deliberately shows the watermark rather than a
           percentage: `sealed_through` is the one number that cannot flatter a stalled
           service (mock rule, docs/design/notes.md). -->
      <p class="mt-3 text-[12px] text-ink-3" data-testid="services-numbers-note">
        Availability, error budget and burn rate live on each service's own page, and they appear as its buckets
        seal — this list shows how far materialization has got, because a watermark cannot flatter a service that
        stopped materializing. No number is shown that nothing has computed.
      </p>
    </div>

    <!-- create dialog -->
    <div v-if="creating && canWrite" class="fixed inset-0 z-40 grid place-items-center bg-black/40 p-4" @click.self="creating = false">
      <div class="w-full max-w-[420px] rounded border border-border-strong bg-surface p-5 shadow-lg">
        <h2 class="text-[15px] font-semibold">New service</h2>
        <p class="mt-1 text-[12.5px] text-ink-3">
          Declaring what it measures comes next — a service with no reliability inputs is a valid state.
        </p>
        <form class="mt-4 flex flex-col gap-3" @submit.prevent="create">
          <!-- Name first: it is what the operator already has in mind. The slug follows,
               because it is the consequence of the name, not the thing being named. -->
          <label class="flex flex-col gap-[5px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Name</span>
            <input
              v-model="newName"
              class="h-[34px] rounded-sm border border-border bg-surface-2 px-[10px] text-[13px] outline-none focus:border-accent"
              placeholder="Checkout"
              data-testid="service-create-name"
              autofocus
            />
          </label>
          <label class="flex flex-col gap-[5px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Slug</span>
            <input
              v-model="newSlug"
              class="h-[34px] rounded-sm border border-border bg-surface-2 px-[10px] font-mono text-[13px] outline-none focus:border-accent"
              placeholder="checkout"
              data-testid="service-create-slug"
              pattern="[a-z][a-z0-9-]{0,62}"
              required
            />
            <span class="text-[11.5px] text-ink-3">
              Project-unique and immutable — it is what a bundle and a dashboard both reference.
            </span>
          </label>
          <p v-if="nameBound.error" class="text-[12.5px] text-down" data-testid="service-create-name-bound-error">{{ nameBound.error }}</p>
          <p v-if="createError" class="text-[12.5px] text-down">{{ createError }}</p>
          <div class="mt-1 flex justify-end gap-2">
            <button type="button" class="h-[32px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="creating = false">Cancel</button>
            <button type="submit" :disabled="saving || nameBound.state === 'blocked'" data-testid="service-create-submit" class="h-[32px] rounded-sm bg-accent px-3 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-60">
              {{ saving ? "Creating…" : "Create service" }}
            </button>
          </div>
        </form>
      </div>
    </div>
  </AppShell>
</template>
