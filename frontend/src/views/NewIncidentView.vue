<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import { useSession } from "@/stores/session";
import { useWorkspace, workspaceFailure } from "@/stores/workspace";
import { IMPACT_ORDER, STATUS_ORDER, impactBadge, statusBadge } from "@/lib/incident";
import { BODY_MAX, TITLE_MAX, checkBound } from "@/lib/textBounds";

type CreateIncident = components["schemas"]["CreateIncident"];
type Monitor = components["schemas"]["Monitor"];

const ws = useWorkspace();
const router = useRouter();

const form = reactive({
  projectId: "",
  title: "",
  impact: "minor" as CreateIncident["impact"],
  status: "investigating" as CreateIncident["status"],
  monitorId: "",
  body: "",
});

const monitors = ref<Monitor[]>([]);
const submitting = ref(false);
const error = ref("");
const session = useSession();
const writeAllowed = computed(() => !!form.projectId && session.canProjectWrite(ws.orgId, form.projectId));
// FR-044 D1: the title as sent (trimmed) and the opening body as sent, in code points. An incident has
// no door that edits either, so there is no stored value to keep (D3).
const titleBound = computed(() => checkBound("title", TITLE_MAX, form.title.trim()));
const bodyBound = computed(() => checkBound("body", BODY_MAX, form.body));
const boundsBlocked = computed(() => titleBound.value.state === "blocked" || bodyBound.value.state === "blocked");
const canSubmit = computed(() => writeAllowed.value && !!form.title.trim() && !boundsBlocked.value && !submitting.value);

// ── The workspace a request belongs to (iter-0223) ──────────────────────────────────────────────
// The form is opened in one organization and project. A request captures the workspace it was sent
// in and a generation; a switch moves the generation on, and an answer, an error or a `finally` of an
// older request changes nothing. The comparison reads the LIVE workspace too, because the person is
// usually taken to the new dashboard first: the page is gone, its watcher with it, and a create that
// answers then must not open the previous organization's incident on the new one's screen.
let generation = 0;
interface WorkspaceScope {
  org: string;
  project: string;
  wsGen: number;
  gen: number;
}
const workspaceGeneration = () => ws.transition?.generation ?? 0;
const workspaceScope = (): WorkspaceScope => ({ org: ws.orgId, project: ws.projectId, wsGen: workspaceGeneration(), gen: generation });
const isCurrent = (s: WorkspaceScope) =>
  s.gen === generation && s.org === ws.orgId && s.project === ws.projectId && s.wsGen === workspaceGeneration() && !ws.transitionPending;

/** Everything the form holds of one workspace, dropped at once on a switch; it follows the new project. */
function workspaceChanged(next: string[], prev: string[]) {
  // The first read of the workspace (nothing was selected yet) is not a switch: onMounted fills the form.
  if (!prev[0]) return;
  if (next[0] === prev[0] && next[1] === prev[1]) return;
  generation += 1;
  form.title = "";
  form.body = "";
  form.impact = "minor";
  form.status = "investigating";
  form.monitorId = "";
  monitors.value = [];
  error.value = "";
  submitting.value = false;
  form.projectId = ws.projectId;
}

// The affected monitor list follows the chosen project. Only the newest choice's answer lands.
let monitorsSeq = 0;
async function loadMonitors() {
  const seq = ++monitorsSeq;
  form.monitorId = "";
  monitors.value = [];
  if (!form.projectId) return;
  // iter-0232 round 3 (rule 3): a refused read — with or without a body, a 2xx without one, a rejection
  // — is said in the form's error line, never an empty choice; a JSON null list is an empty list.
  const res = await api.GET("/api/v1/projects/{projectID}/monitors", { params: { path: { projectID: form.projectId } } }).catch(() => null);
  if (seq !== monitorsSeq) return;
  if (res === null || unread(res)) {
    error.value = MONITORS_UNREAD;
    return;
  }
  if (error.value === MONITORS_UNREAD) error.value = "";
  monitors.value = res.data ?? [];
}
const MONITORS_UNREAD = "Could not load the project's monitors.";

async function submit() {
  if (!canSubmit.value) return;
  const scope = workspaceScope();
  submitting.value = true;
  error.value = "";
  try {
    const body: CreateIncident = { title: form.title.trim(), impact: form.impact, status: form.status, body: form.body };
    if (form.monitorId) body.monitor_id = form.monitorId;
    const res = await api.POST("/api/v1/projects/{projectID}/incidents", {
      params: { path: { projectID: form.projectId } },
      body,
    });
    if (!isCurrent(scope)) return;
    if (refused(res) || !res.data) {
      error.value = (res.error as { error?: string })?.error || "Could not open the incident.";
      return;
    }
    router.push({ name: "incident", params: { id: res.data.id } });
  } catch {
    if (isCurrent(scope)) error.value = "Could not open the incident.";
  } finally {
    if (isCurrent(scope)) submitting.value = false;
  }
}

onMounted(async () => {
  // iter-0232 round 4, item 13: a failed workspace read is said in the form's error line — it was an
  // unhandled rejection, and the form offered no project as if there were none.
  try {
    await ws.init();
  } catch (e) {
    error.value = workspaceFailure(e);
    return;
  }
  form.projectId = ws.projectId || ws.projects[0]?.id || "";
  await loadMonitors();
});
watch(() => form.projectId, loadMonitors);
watch(() => [ws.orgId, ws.projectId], workspaceChanged);
</script>

<template>
  <AppShell active="incidents" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: 'New incident' }]">
    <div class="mx-auto max-w-[760px] px-[22px] pb-16 pt-[26px]">
      <div class="mb-[22px]">
        <h1 class="text-[21px] font-semibold tracking-tight">Open an incident</h1>
        <p class="mt-[3px] text-[13px] text-ink-3">Attach it to an existing project (and optionally the affected monitor).</p>
      </div>

      <form class="flex flex-col gap-4 rounded border border-border bg-surface p-4 shadow-card" @submit.prevent="submit">
        <div class="grid grid-cols-2 gap-3 max-[560px]:grid-cols-1">
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Project</span>
            <select v-model="form.projectId" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
              <option v-if="!ws.projects.length" value="">No projects</option>
              <option v-for="p in ws.projects" :key="p.id" :value="p.id">{{ p.name }}</option>
            </select>
          </label>
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Affected monitor <span class="text-ink-3/70">· optional</span></span>
            <select v-model="form.monitorId" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
              <option value="">— none —</option>
              <option v-for="m in monitors" :key="m.id" :value="m.id">{{ m.name }}</option>
            </select>
          </label>
        </div>

        <label class="flex flex-col gap-[6px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Title</span>
          <input v-model="form.title" type="text" placeholder="Elevated API latency" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13.5px] outline-none focus:border-accent" />
        </label>

        <div class="grid grid-cols-2 gap-3 max-[560px]:grid-cols-1">
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Impact</span>
            <select v-model="form.impact" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
              <option v-for="i in IMPACT_ORDER" :key="i" :value="i">{{ impactBadge(i).label }}</option>
            </select>
          </label>
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Initial status</span>
            <select v-model="form.status" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
              <option v-for="s in STATUS_ORDER" :key="s" :value="s">{{ statusBadge(s).label }}</option>
            </select>
          </label>
        </div>

        <label class="flex flex-col gap-[6px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Opening update</span>
          <textarea v-model="form.body" rows="4" placeholder="What's happening and what you're doing about it (markdown)." class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13.5px] outline-none focus:border-accent"></textarea>
        </label>

        <div v-if="form.projectId && !writeAllowed" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] text-ink-3">You don't have permission to write in this project.</div>
        <div v-if="titleBound.error" class="rounded-sm border border-down/40 bg-down-weak px-3 py-2 text-[13px] text-down" data-testid="incident-title-bound-error">{{ titleBound.error }}</div>
        <div v-if="bodyBound.error" class="rounded-sm border border-down/40 bg-down-weak px-3 py-2 text-[13px] text-down" data-testid="incident-body-bound-error">{{ bodyBound.error }}</div>
        <div v-if="error" class="rounded-sm border border-down/40 bg-down-weak px-3 py-2 text-[13px] text-down">{{ error }}</div>

        <div class="flex items-center gap-2">
          <button type="submit" :disabled="!canSubmit" class="h-[36px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50">
            {{ submitting ? "Opening…" : "Open incident" }}
          </button>
          <RouterLink :to="{ name: 'incidents' }" class="h-[36px] rounded-sm border border-border px-4 text-[13px] leading-[36px] text-ink-2 hover:border-border-strong">Cancel</RouterLink>
        </div>
      </form>
    </div>
  </AppShell>
</template>
