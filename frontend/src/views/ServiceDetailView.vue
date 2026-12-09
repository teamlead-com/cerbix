<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";

import { api } from "@/api/client";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import ServiceReliability from "@/components/ServiceReliability.vue";
import ServiceAlerting from "@/components/ServiceAlerting.vue";
import ServiceDependencies from "@/components/ServiceDependencies.vue";
import ServiceGate from "@/components/ServiceGate.vue";
import ServiceChanges from "@/components/ServiceChanges.vue";
import { refusalText, refused, unread } from "@/lib/apiResult";
import type { StripMark } from "@/lib/changes";
import { humanDuration, lagExact, sealedLabel } from "@/lib/services";

type Detail = components["schemas"]["ServiceDetail"];
type Monitor = components["schemas"]["Monitor"];

const ws = useWorkspace();
const session = useSession();
const route = useRoute();
const router = useRouter();

const loading = ref(true);
const error = ref("");
const detail = ref<Detail | null>(null);
const monitors = ref<Monitor[]>([]);
// The service's OPEN incident, if it has one (FR-022; mock panel 3). A LINK, never an embedded
// timeline: the incident detail owns that, and two renderings of one timeline drift.
const openIncident = ref<{ id?: string; title?: string } | null>(null);
// iter-0232 round 3, item 21: the open-incident read was refused — said, never taken for "none".
const openIncidentUnread = ref(false);

const serviceId = computed(() => String(route.params.id || ""));
const managed = computed(() => detail.value?.service.managed_by ?? "");
// iter-0223 review round 2: the session predicates answer TRUE for an organization admin or editor
// with an EMPTY project id (an org membership carries no project_id), so a selected project is asked
// for explicitly — and a loaded service, as MonitorDetailView and IncidentDetailView key theirs on the
// loaded object: while loading, after a failed read or after a switch there is nothing to edit or delete.
const canWrite = computed(
  () => !!ws.projectId && !!detail.value && session.canProjectWrite(ws.orgId, ws.projectId) && !managed.value,
);
// FR-024 D13 / D-0207 item 3: the release gate is UI/API-owned even for a file-managed service,
// so it does NOT take `canWrite` (which excludes managed services). Two flags, from the two
// central session predicates: `gate:policy:write` is editor+, `gate:override` is project_admin+.
const canPolicyWrite = computed(() => !!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId));
const canOverride = computed(() => !!ws.projectId && session.canProjectAdmin(ws.orgId, ws.projectId));

// FR-025 D14 / D-0210 item 1: the change marks on the facts strip. The `Changes` card below
// reads the timeline and EMITS one mark per terminal phase; the view hands them UP to the
// reliability card, whose strip already owns the time geometry — one strip, one series fetch,
// the marks placed by `occurred_at` over the facts they happened on.
const changeMarks = ref<StripMark[]>([]);

// P1 [90] (iter-0163 §1.13 review): the parent's reads carry the same discipline as the cards
// below them — one generation and one AbortController. Navigating A→B while A's GET is still in
// flight must never let A's answer land on B's screen: `ServiceGate` takes `slaTargets`,
// `serviceSlug` and `managedBy` from `detail`, so a stale `detail` would offer A's windows for B.
// Every write to `detail`/`monitors`/`openIncident` checks the generation first; a response that
// arrives after a route/workspace change or unmount is dropped silently (its abort included).
let generation = 0;
let inflight: AbortController | undefined;
function begin(): { controller: AbortController; mine: number } {
  inflight?.abort();
  const controller = new AbortController();
  inflight = controller;
  return { controller, mine: ++generation };
}
const stale = (mine: number) => mine !== generation;
const isAbort = (e: unknown) => (e as { name?: string } | null)?.name === "AbortError";
onBeforeUnmount(() => {
  generation++;
  inflight?.abort();
});

async function load() {
  const { controller, mine } = begin();
  loading.value = true;
  error.value = "";
  try {
    await ws.init();
    if (stale(mine)) return;
    if (!ws.projectId || !serviceId.value) return;
    // Captured once: the pair this load is FOR, whatever the route says by the time it answers.
    const projectID = ws.projectId;
    const serviceID = serviceId.value;
    const [svc, mons] = await Promise.all([
      api.GET("/api/v1/projects/{projectID}/services/{serviceID}", {
        params: { path: { projectID, serviceID } },
        signal: controller.signal,
      }),
      // A rejected monitors read is that read's failure, not the service's; an abort stays an abort.
      api
        .GET("/api/v1/projects/{projectID}/monitors", {
          params: { path: { projectID } },
          signal: controller.signal,
        })
        .catch((e: unknown) => {
          if (isAbort(e)) throw e;
          return null;
        }),
    ]);
    if (stale(mine)) return;
    if (refused(svc) || !svc.data) {
      // iter-0232 item 12: "cannot see it" answers a 404 (also the server's answer for another
      // tenant's service) or a 403; any other refusal could not read the service.
      const status = svc.response?.status;
      error.value = status === 404 || status === 403 ? "This service does not exist, or you cannot see it." : "Could not load the service.";
      return;
    }
    if (mons === null || unread(mons)) {
      // iter-0232 round 2 (defect 2): a refused monitors read is not an empty project — every member
      // would read "no longer exists".
      error.value = "Could not load the project's monitors.";
      return;
    }
    detail.value = svc.data;
    monitors.value = mons.data ?? [];
    loadOpenIncident(mine, projectID, serviceID, controller.signal).catch(() => {});
  } catch (e) {
    if (stale(mine) || isAbort(e)) return;
    error.value = "Could not load the service.";
  } finally {
    if (!stale(mine)) loading.value = false;
  }
}

// Best-effort, and it fails CLOSED into showing no link: a link that cannot be resolved is worse
// than no link, and the service page's own job — what this service IS and how it is doing — must
// not depend on the incident query. Under the same generation as the load that started it.
// iter-0232 round 3, item 21: a refused read — any refusal, a 2xx without a body, a rejected request —
// is said in a line of its own; it was taken for "no open incident".
async function loadOpenIncident(mine: number, projectID: string, serviceID: string, signal: AbortSignal) {
  openIncident.value = null;
  openIncidentUnread.value = false;
  let res;
  try {
    res = await api.GET("/api/v1/projects/{projectID}/incidents", {
      params: { path: { projectID } },
      signal,
    });
  } catch (e) {
    if (!stale(mine) && !isAbort(e)) openIncidentUnread.value = true;
    return;
  }
  if (stale(mine)) return;
  if (unread(res)) {
    openIncidentUnread.value = true;
    return;
  }
  const open = (res.data ?? []).find((i) => i.service_id === serviceID && i.status !== "resolved");
  openIncident.value = open ? { id: open.id, title: open.title } : null;
}

// The declaration stores monitor ids; a reader needs the slug, which is what a bundle would
// name. A member whose monitor is gone still renders — the revision snapshotted the name so
// history stays legible.
const byId = computed(() => new Map(monitors.value.map((m) => [m.id!, m])));
function label(id: string): string {
  return byId.value.get(id)?.slug || byId.value.get(id)?.name || id;
}
function detailOf(id: string): string {
  const m = byId.value.get(id);
  if (!m) return "no longer exists";
  const bits = [m.type ?? "", m.region || "core"];
  if (m.type !== "push") bits.push(`${m.interval_seconds}s`);
  return bits.filter(Boolean).join(" · ");
}

const sli = computed(() => new Set(detail.value?.declaration?.sli ?? []));
const contextOnly = computed(() =>
  (detail.value?.declaration?.monitors ?? []).filter((id) => !sli.value.has(id)),
);

const policies = computed(() => detail.value?.declaration?.policies);

const deleting = ref(false);
const deleteError = ref("");

// iter-0223: what this page holds is ONE project's. A delete captures the organization, the project
// and this epoch when it is sent; a switch moves the epoch on, so its answer, its error, its `finally`
// and its navigation change nothing on the next tenant's screen — the view usually unmounts after a
// switch (the shell goes to the dashboard), but this continuation still runs.
let tenantEpoch = 0;
interface TenantScope {
  org: string;
  pid: string;
  epoch: number;
}
const tenantScope = (): TenantScope => ({ org: ws.orgId, pid: ws.projectId, epoch: tenantEpoch });
const isCurrentTenant = (s: TenantScope) => s.epoch === tenantEpoch && s.org === ws.orgId && s.pid === ws.projectId;
/** Everything held for the previous project goes at once, before the next project's answer. */
function tenantChanged() {
  tenantEpoch += 1;
  detail.value = null;
  monitors.value = [];
  openIncident.value = null;
  openIncidentUnread.value = false;
  changeMarks.value = [];
  deleting.value = false;
  deleteError.value = "";
}

async function remove() {
  if (!ws.projectId) return;
  if (!confirm("Delete this service and everything derived from it? Facts, ranges and the declaration history go with it.")) return;
  const scope = tenantScope();
  deleting.value = true;
  deleteError.value = "";
  try {
    const res = await api.DELETE("/api/v1/projects/{projectID}/services/{serviceID}", {
      params: { path: { projectID: scope.pid, serviceID: serviceId.value } },
    });
    if (!isCurrentTenant(scope)) return;
    deleting.value = false;
    // iter-0232 round 3, item 8: an empty 502 or 503 is a refusal too, not a deleted service.
    if (refused(res)) {
      deleteError.value = refusalText(res, "Could not delete the service.");
      return;
    }
    await router.push({ name: "services" });
  } catch {
    if (!isCurrentTenant(scope)) return;
    deleteError.value = "Could not delete the service.";
  } finally {
    if (isCurrentTenant(scope)) deleting.value = false;
  }
}

onMounted(load);
// A switch of project — and of organization, which the workspace publishes as `projectId: ""`
// first and then the new org with its project in one patch, so this sees every org switch too —
// clears the page before it reads again; another service of the same project reads in place.
watch(
  () => [route.params.id, ws.projectId],
  (now, before) => {
    if (now[1] !== before[1]) tenantChanged();
    void load();
  },
);
</script>

<template>
  <AppShell active="services" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Services', to: { name: 'services' } }, { label: detail?.service.name || '…' }]">
    <template #actions>
      <RouterLink
        v-if="canWrite"
        :to="{ name: 'service-declaration', params: { id: serviceId } }"
        class="flex h-[34px] items-center rounded-sm border border-border px-[13px] text-[13px] text-ink-2 hover:border-border-strong hover:text-ink"
        data-testid="service-edit-declaration"
      >
        Edit declaration
      </RouterLink>
      <button
        v-if="canWrite"
        type="button"
        :disabled="deleting"
        class="flex h-[34px] items-center rounded-sm border border-border px-[13px] text-[13px] text-down hover:border-down/50 disabled:opacity-60"
        @click="remove"
      >
        Delete
      </button>
    </template>

    <div class="mx-auto max-w-[1180px] px-[22px] pb-16 pt-[26px]">
      <div v-if="error" class="rounded border border-down/40 bg-down-weak p-4 text-[13px] text-down">{{ error }}</div>
      <p v-else-if="loading" class="text-[13px] text-ink-3">Loading…</p>
      <p v-else-if="!ws.projectId" class="text-[13px] text-ink-3" data-testid="service-no-project">No project is selected.</p>

      <template v-else-if="detail">
        <div class="mb-[22px]">
          <div class="flex flex-wrap items-center gap-[9px]">
            <h1 class="text-[21px] font-semibold tracking-tight">{{ detail.service.name }}</h1>
            <span v-if="detail.declaration" class="rounded-xs border border-border px-[7px] py-px font-mono text-[11px] text-ink-3">rev {{ detail.declaration.revision }}</span>
            <span v-if="detail.epoch" class="rounded-xs border border-border px-[7px] py-px font-mono text-[11px] text-ink-3">epoch {{ detail.epoch.seq }}</span>
            <span v-if="managed" class="inline-flex items-center gap-[4px] rounded-full bg-inset px-[8px] py-[2px] font-mono text-[10.5px] text-ink-2">
              <svg viewBox="0 0 24 24" class="h-[11px] w-[11px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/></svg>
              {{ managed }}
            </span>
          </div>
          <p class="mt-[3px] font-mono text-[12.5px] text-ink-3">{{ detail.service.slug }}</p>
          <RouterLink
            v-if="openIncident?.id"
            :to="{ name: 'incident', params: { id: openIncident.id } }"
            class="mt-[7px] inline-flex items-center gap-[6px] rounded-full border border-down/40 bg-down-weak px-[10px] py-[3px] text-[12.5px] text-down hover:border-down/60"
            data-testid="service-open-incident"
          >
            open incident → <span class="font-medium">{{ openIncident.title }}</span>
          </RouterLink>
          <p v-else-if="openIncidentUnread" class="mt-[7px] text-[12.5px] text-down" data-testid="service-open-incident-unread">
            Could not load this service's open incidents.
          </p>
          <p v-if="detail.service.description" class="mt-[6px] text-[13px] text-ink-2">{{ detail.service.description }}</p>
        </div>

        <p v-if="deleteError" class="mb-3 rounded border border-down/40 bg-down-weak p-3 text-[13px] text-down">{{ deleteError }}</p>

        <p v-if="managed" class="mb-4 rounded border border-border bg-surface-2 p-3 text-[12.5px] text-ink-2">
          Owned by the file provider <span class="font-mono">{{ managed }}</span>. Its declaration is edited in the
          source file — a change made here would be restated by the very next reconcile.
        </p>

        <!-- Phase 2 (iter-0144): the reporting surface — live health, the window report
             with every honesty state, the timeline, segments, the objective editor. -->
        <ServiceReliability
          :project-id="ws.projectId"
          :service-id="serviceId"
          :can-write="canWrite"
          :has-sli="sli.size > 0"
          :marks="changeMarks"
        />

        <!-- Phase 5 (§16.6a): the paging declaration, and — separately — what it is actually
             producing. The two are different answers: the switch is what an operator asked for,
             the badge is whether members' alerts are being replaced right now. -->
        <ServiceAlerting
          :project-id="ws.projectId"
          :service-id="serviceId"
          :can-write="canWrite"
          :alerting="detail.alerting ?? null"
          :state="detail.alerting_state ?? null"
          :managed-by="managed"
          :escalation-policy-id="detail.service.escalation_policy_id ?? ''"
          @saved="(value) => detail && (detail.alerting = value)"
          @policy-saved="(id) => detail && (detail.service.escalation_policy_id = id)"
        />

        <!-- FR-024 (iter-0163, D-0207): the release gate — facts → who is woken → who may deploy.
             Owned by the UI/API even for a managed service (D13), so it derives its own flags. -->
        <ServiceGate
          :project-id="ws.projectId"
          :service-id="serviceId"
          :service-slug="detail.service.slug"
          :sla-targets="detail.sla_targets"
          :managed-by="managed"
          :can-policy-write="canPolicyWrite"
          :can-override="canOverride"
        />

        <!-- FR-025 (iter-0165, D-0210 item 1): what a pipeline said it changed, beside the facts.
             A record, not a control — every read is project:read, so no flag is passed. Its marks
             travel UP to the reliability strip above (see changeMarks). -->
        <ServiceChanges
          :project-id="ws.projectId"
          :service-id="serviceId"
          :service-slug="detail.service.slug"
          @marks="(m) => (changeMarks = m)"
        />

        <!-- Phase 3 (iter-0148): the impact graph — both edge directions with the two-layer
             neighbour health, and the replace-set editor over the edge set's own token. -->
        <ServiceDependencies
          :project-id="ws.projectId"
          :service-id="serviceId"
          :can-write="canWrite"
          :managed-by="managed"
        />

        <!-- Phase 4 (§15.5): the OTHER end of the composite link, from the same single column the
             monitor side reads. A converted composite appears at full strength — still probing,
             still alerting — because a monitor absent from where it is described while it can still
             page someone is the defect this block exists to avoid. -->
        <section v-if="detail.supersedes?.length" class="mb-4 overflow-hidden rounded border border-border bg-surface shadow-card" data-testid="service-supersedes">
          <header class="flex items-center gap-2 border-b border-border px-4 py-[10px]">
            <h2 class="text-[13.5px] font-semibold">Converted from</h2>
            <span class="font-mono text-[11.5px] text-ink-3">{{ detail.supersedes.length }} composite{{ detail.supersedes.length === 1 ? "" : "s" }}</span>
          </header>
          <ul>
            <li v-for="m in detail.supersedes" :key="m.id" class="flex items-center gap-3 border-b border-border px-4 py-[10px] last:border-b-0">
              <RouterLink :to="{ name: 'monitor', params: { id: m.id } }" class="text-[13px] text-accent hover:underline">{{ m.name }}</RouterLink>
              <span class="rounded-xs border border-border px-[6px] py-px font-mono text-[10.5px] uppercase tracking-[0.04em] text-ink-3">{{ m.type }}</span>
              <span v-if="m.retired_at" class="rounded-full border border-border px-[8px] py-px text-[11.5px] text-ink-3">retired</span>
              <span v-else-if="!m.enabled" class="rounded-full bg-pending-weak px-[8px] py-px text-[11.5px] text-ink-3">paused</span>
              <span v-else class="rounded-full bg-up-weak px-[8px] py-px text-[11.5px] text-up" data-testid="supersede-active">still probing</span>
            </li>
          </ul>
          <p class="border-t border-border px-4 py-[9px] text-[12px] text-ink-3">
            A composite listed here keeps its own history and alerts until someone retires it. Retiring is done on the monitor.
          </p>
        </section>

        <!-- Declaration: two lists, side by side, separated by the rule that is the whole
             point of the model. Adding a monitor on the left never adds it on the right. -->
        <section class="mb-4 overflow-hidden rounded border border-border bg-surface shadow-card">
          <header class="flex items-center gap-2 border-b border-border px-4 py-[10px]">
            <h2 class="text-[13.5px] font-semibold">Declaration</h2>
            <div class="flex-1"></div>
            <span v-if="detail.declaration" class="font-mono text-[11.5px] text-ink-3">
              effective {{ sealedLabel(detail.declaration.effective_at) }}
              <template v-if="detail.declaration.created_by"> · by {{ detail.declaration.created_by }}</template>
            </span>
          </header>

          <div v-if="!detail.declaration" class="px-4 py-8 text-center text-[13px] text-ink-3" data-testid="service-no-declaration">
            Nothing declared yet. This service reports <b>no availability</b> — not 100%.
            <RouterLink v-if="canWrite" :to="{ name: 'service-declaration', params: { id: serviceId } }" class="text-accent hover:underline">
              Declare its reliability inputs.
            </RouterLink>
          </div>

          <div v-else class="grid grid-cols-2 gap-0 max-[760px]:grid-cols-1">
            <div class="border-r border-border p-4 max-[760px]:border-b max-[760px]:border-r-0">
              <div class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">
                Operational context
                <span class="font-normal normal-case tracking-normal text-ink-3"> — what is shown on the service</span>
              </div>
              <ul class="mt-3 flex flex-col gap-[6px]">
                <li v-for="id in detail.declaration.monitors" :key="id" class="flex items-center gap-2 text-[13px]">
                  <span class="font-mono">{{ label(id) }}</span>
                  <span class="ml-auto text-[11.5px] text-ink-3">{{ detailOf(id) }}</span>
                </li>
                <li v-if="!detail.declaration.monitors.length" class="text-[12.5px] text-ink-3">No monitors.</li>
              </ul>
            </div>

            <div class="p-4">
              <div class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">
                Reliability inputs
                <span class="font-normal normal-case tracking-normal text-ink-3"> — what counts toward availability</span>
              </div>
              <ul class="mt-3 flex flex-col gap-[6px]">
                <li v-for="id in detail.declaration.sli" :key="id" class="flex items-center gap-2 text-[13px]" data-testid="service-sli-member">
                  <span class="font-mono">{{ label(id) }}</span>
                  <span class="ml-auto rounded-full bg-accent-weak px-[8px] py-px text-[11px] font-medium text-accent">counts</span>
                </li>
                <li v-for="id in contextOnly" :key="'d-' + id" class="flex items-center gap-2 text-[13px] opacity-55" data-testid="service-diagnostic-member">
                  <span class="font-mono">{{ label(id) }}</span>
                  <span class="ml-auto text-[11.5px] text-ink-3">diagnostic only</span>
                </li>
                <li v-if="!detail.declaration.sli.length" class="text-[12.5px] text-ink-3">
                  No reliability inputs. Operational context, no SLO — availability is unavailable, never 100%.
                </li>
              </ul>
            </div>
          </div>
        </section>

        <!-- Policies -->
        <section v-if="policies" class="mb-4 overflow-hidden rounded border border-border bg-surface shadow-card">
          <header class="border-b border-border px-4 py-[10px]"><h2 class="text-[13.5px] font-semibold">Evaluation policy</h2></header>
          <dl class="grid grid-cols-2 gap-x-6 gap-y-3 p-4 text-[13px] max-[760px]:grid-cols-1">
            <div>
              <dt class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Aggregation</dt>
              <dd class="mt-[3px] font-mono text-[12.5px]">
                {{ policies.aggregation?.mode }}
                <template v-if="policies.aggregation?.mode === 'quorum'">
                  · degraded_min {{ policies.aggregation?.degraded_min }} · healthy_min {{ policies.aggregation?.healthy_min }}
                </template>
              </dd>
            </div>
            <div>
              <dt class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Region</dt>
              <dd class="mt-[3px] font-mono text-[12.5px]">
                {{ policies.region?.mode }} · degraded_min_regions {{ policies.region?.degraded_min_regions }} ·
                healthy_min_regions {{ policies.region?.healthy_min_regions }}
              </dd>
            </div>
            <div>
              <dt class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Missing data</dt>
              <dd class="mt-[3px] font-mono text-[12.5px]">{{ policies.missing_data }}</dd>
              <p class="mt-[3px] text-[11.5px] text-ink-3">
                What an unknown member contributes. Under <span class="font-mono">unknown</span> the bucket may become
                undecidable and leaves the window entirely — never counted as good.
              </p>
            </div>
            <div>
              <dt class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Maintenance · freshness</dt>
              <dd class="mt-[3px] font-mono text-[12.5px]">
                {{ policies.maintenance }} · ×{{ policies.freshness?.active_multiplier }} floor
                {{ policies.freshness?.active_floor }}
              </dd>
            </div>
          </dl>
        </section>

        <!-- Evaluation epoch: what was actually being measured. -->
        <section v-if="detail.epoch" class="mb-4 overflow-hidden rounded border border-border bg-surface shadow-card">
          <header class="flex items-center gap-2 border-b border-border px-4 py-[10px]">
            <h2 class="text-[13.5px] font-semibold">Evaluation epoch</h2>
            <div class="flex-1"></div>
            <span class="font-mono text-[11.5px] text-ink-3">{{ detail.epoch.members }} members snapshotted</span>
          </header>
          <div class="p-4 text-[13px]">
            <p class="text-ink-2">
              A fact references the epoch, not the revision — so a monitor edit that changes how a member is evaluated
              opens a new epoch, while one that cannot (a rename) leaves the hash untouched and opens none.
            </p>
            <dl class="mt-3 flex flex-wrap gap-x-8 gap-y-2 font-mono text-[12.5px]">
              <div><dt class="inline text-ink-3">seq </dt><dd class="inline">{{ detail.epoch.seq }}</dd></div>
              <div><dt class="inline text-ink-3">effective_at </dt><dd class="inline">{{ sealedLabel(detail.epoch.effective_at) }}</dd></div>
              <div><dt class="inline text-ink-3">snapshot_hash </dt><dd class="inline">{{ detail.epoch.snapshot_hash.slice(0, 12) }}…</dd></div>
            </dl>
          </div>
        </section>

        <!-- Materialization: the honesty surface. -->
        <section class="overflow-hidden rounded border border-border bg-surface shadow-card">
          <header class="border-b border-border px-4 py-[10px]"><h2 class="text-[13.5px] font-semibold">Materialization</h2></header>
          <div class="p-4 text-[13px]">
            <template v-if="detail.materialization.sealed_through">
              <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
                <span class="text-[11px] font-semibold uppercase tracking-[0.06em] text-ink-3">Sealed through</span>
                <span class="font-mono text-[14px]">{{ sealedLabel(detail.materialization.sealed_through) }}</span>
                <span class="font-mono text-[12px] text-ink-3">{{ lagExact(detail.materialization.sealed_through) }} behind now</span>
              </div>
              <p class="mt-2 text-[12.5px] text-ink-3">
                Contiguity-defined: a hole holds this back rather than being jumped over, so a service that stopped
                materializing reads as a lagging timestamp instead of a plausible number. Everything after it is
                provisional and belongs in no window.
              </p>
            </template>
            <template v-else>
              <p class="text-[12.5px] text-ink-3">Nothing sealed yet — no window can be computed, and none is shown.</p>
            </template>

            <div v-if="detail.materialization.materialization_start" class="mt-3 font-mono text-[12.5px] text-ink-3">
              start {{ sealedLabel(detail.materialization.materialization_start) }}
            </div>
            <div v-if="detail.materialization.retracted_at" class="mt-1 font-mono text-[12.5px] text-degraded">
              retracted {{ sealedLabel(detail.materialization.retracted_at) }}
              <template v-if="detail.materialization.retracted_to">→ {{ sealedLabel(detail.materialization.retracted_to) }}</template>
            </div>

            <div v-if="detail.materialization.repairing.length" class="mt-4">
              <div class="text-[11px] font-semibold uppercase tracking-[0.06em] text-degraded">Repairing</div>
              <p class="mt-1 text-[12.5px] text-ink-3">
                These ranges are being recomputed. They are work in progress, not missing data, and not data.
              </p>
              <table class="mt-2 w-full text-[12.5px]">
                <thead>
                  <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                    <th class="border-b border-border py-[7px] text-left">Range</th>
                    <th class="border-b border-border py-[7px] text-left">Reason</th>
                    <th class="border-b border-border py-[7px] text-left">State</th>
                    <th class="border-b border-border py-[7px] text-left">Progress</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(rr, i) in detail.materialization.repairing" :key="i">
                    <td class="border-b border-border py-[7px] font-mono">{{ sealedLabel(rr.from) }} → {{ sealedLabel(rr.to) }}</td>
                    <td class="border-b border-border py-[7px] font-mono text-ink-2">{{ rr.reason }}</td>
                    <td class="border-b border-border py-[7px] font-mono" :class="rr.state === 'error' ? 'text-down' : 'text-ink-2'">
                      {{ rr.state }}<template v-if="rr.attempts"> · {{ rr.attempts }} attempts</template>
                    </td>
                    <td class="border-b border-border py-[7px] font-mono text-ink-3">
                      <template v-if="rr.cursor">{{ sealedLabel(rr.cursor) }}</template>
                      <template v-else>not started</template>
                      <div v-if="rr.last_error" class="text-[11.5px] text-down">{{ rr.last_error }}</div>
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
        </section>

        <p class="mt-3 text-[12px] text-ink-3">
          Availability over a window, the error budget and the burn rate read from SEALED facts only, which is why
          the watermark above is shown before any of them. Until the first buckets seal they stay absent with a
          reason rather than showing a zero; the budget and the burn rate additionally need an objective declared
          on the window.
          <span v-if="detail.materialization.sealed_through">
            The seal cadence itself is normal at around {{ humanDuration(3 * 60 * 1000) }}.
          </span>
        </p>
      </template>
    </div>
  </AppShell>
</template>
