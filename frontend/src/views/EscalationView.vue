<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from "vue";
import { api } from "@/api/client";
import { refusalText, refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import { instantRangeLabel, localInputRangeZoneHint, localInputValue, localInputZoneHint } from "@/lib/wallclock";
import { isoInstant } from "@/lib/datekeys";
import { NAME_MAX, checkBound } from "@/lib/textBounds";

type Channel = components["schemas"]["NotificationChannel"];
type Policy = components["schemas"]["EscalationPolicy"];
type Schedule = components["schemas"]["OnCallSchedule"];
type Target = components["schemas"]["EscalationTarget"];

const ws = useWorkspace();
const session = useSession();
const loading = ref(true);
const error = ref("");

const channels = ref<Channel[]>([]);
const policies = ref<Policy[]>([]);
const schedules = ref<Schedule[]>([]);

// Policies, schedules and covers live IN a project: with none selected (an organization without
// projects) no composer, edit or cover control is offered, whatever the role — `canProjectWrite` grants
// an organization admin or editor any project id, the empty one included.
const canWrite = computed(() => !!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId));
const channelName = (id: string) => channels.value.find((c) => c.id === id)?.name ?? id;
const scheduleName = (id: string) => schedules.value.find((s) => s.id === id)?.name ?? id;
const targetLabel = (t: Target) =>
  t.type === "schedule" ? `on-call: ${scheduleName(t.id)}` : channelName(t.id);

// ── The project a request belongs to (iter-0223) ────────────────────────────────────────────────
// Policies, schedules, their overrides, the channels they target and the monitors that use them all
// belong to ONE project. A request captures the project and this epoch when it is sent; a switch of
// project (or of organization, which always changes the project) moves the epoch on, so an answer, an
// error or a `finally` of the previous project changes nothing on the current one. On a switch the
// previous project's state is dropped at once (the model is SettingsView.vue's projectScope).
let projectEpoch = 0;
interface ProjectScope {
  pid: string;
  epoch: number;
}
const LOAD_FAILED = "Could not load escalation policies and on-call schedules.";
const projectScope = (): ProjectScope => ({ pid: ws.projectId, epoch: projectEpoch });
const isCurrentProject = (s: ProjectScope) => s.epoch === projectEpoch && s.pid === ws.projectId;
// Only the newest read writes the lists and owns the loading flag: a mutation's re-read and a
// switch's read may overlap, and an older one's answer or `finally` must not land after a newer one's.
let loadSeq = 0;

async function loadAll() {
  const seq = ++loadSeq;
  const scope = projectScope();
  const current = () => seq === loadSeq && isCurrentProject(scope);
  loading.value = true;
  error.value = "";
  try {
    if (!scope.pid) {
      // No project: nothing to read, and the empty lists say so.
      channels.value = [];
      policies.value = [];
      schedules.value = [];
      projectMonitors.value = [];
      overrides.value = {};
      onCallNow.value = {};
      return;
    }
    const [ch, pol, sch, mons] = await Promise.all([
      api.GET("/api/v1/projects/{projectID}/notification-channels", { params: { path: { projectID: scope.pid } } }),
      api.GET("/api/v1/projects/{projectID}/escalation-policies", { params: { path: { projectID: scope.pid } } }),
      api.GET("/api/v1/projects/{projectID}/oncall-schedules", { params: { path: { projectID: scope.pid } } }),
      api.GET("/api/v1/projects/{projectID}/monitors", { params: { path: { projectID: scope.pid } } }),
    ]);
    if (!current()) return;
    // iter-0232 round 3 (rule 3): a refused read — with or without a body, a 2xx without one — is the
    // page's read error, never an empty list ("No policies yet."); a JSON null list is an empty list.
    if (unread(ch) || unread(pol) || unread(sch) || unread(mons)) {
      error.value = LOAD_FAILED;
      return;
    }
    channels.value = ch.data ?? [];
    policies.value = pol.data ?? [];
    schedules.value = sch.data ?? [];
    projectMonitors.value = mons.data ?? [];
    if (!(await loadScheduleExtras(current)) && current()) error.value = LOAD_FAILED;
  } catch {
    if (current()) error.value = LOAD_FAILED;
  } finally {
    // An older read never ends the current one's loading.
    if (seq === loadSeq) loading.value = false;
  }
}

// Overrides + current on-call per schedule (vacation cover).
type Override = components["schemas"]["OnCallOverride"];
const overrides = ref<Record<string, Override[]>>({});
const onCallNow = ref<Record<string, string>>({});
const ovForm = reactive<Record<string, { channel_id: string; starts_at: string; ends_at: string }>>({});
function ovDraft(id: string) {
  if (!ovForm[id]) ovForm[id] = { channel_id: "", starts_at: "", ends_at: "" };
  return ovForm[id];
}
/** Covers and who is on call, per schedule. Answers false when one of the reads was refused. */
async function loadScheduleExtras(current: () => boolean): Promise<boolean> {
  const ov: Record<string, Override[]> = {};
  const cur: Record<string, string> = {};
  let read = true;
  await Promise.all(
    schedules.value.map(async (s) => {
      const id = s.id ?? "";
      if (!id) return;
      const [o, c] = await Promise.all([
        api.GET("/api/v1/oncall-schedules/{scheduleID}/overrides", { params: { path: { scheduleID: id } } }),
        api.GET("/api/v1/oncall-schedules/{scheduleID}/current", { params: { path: { scheduleID: id } } }),
      ]);
      if (unread(o) || unread(c)) {
        read = false;
        return;
      }
      ov[id] = o.data ?? [];
      cur[id] = c.data?.channel_id ?? "";
    }),
  );
  if (!current()) return true;
  overrides.value = ov;
  onCallNow.value = cur;
  return read;
}
// iter-0232 round 3, item 8: adding or deleting a cover, and deleting a policy or a schedule, threw
// their answers away — a refusal (with or without a body) cleared the form or the confirmation as if
// it had been done, and a rejected request was an unhandled rejection. Each now says its failure in
// the error line of its section (the schedule form's, the policy form's) and keeps what it showed.
async function addOverride(id: string) {
  const f = ovDraft(id);
  if (!f.channel_id || !f.starts_at || !f.ends_at) return;
  const scope = projectScope();
  if (!scope.pid) return;
  scheduleError.value = "";
  try {
    const res = await api.POST("/api/v1/oncall-schedules/{scheduleID}/overrides", {
      params: { path: { scheduleID: id } },
      body: { channel_id: f.channel_id, starts_at: isoInstant(new Date(f.starts_at)), ends_at: isoInstant(new Date(f.ends_at)) },
    });
    if (!isCurrentProject(scope)) return;
    if (refused(res)) {
      scheduleError.value = refusalText(res, "Could not add the vacation cover.");
      return;
    }
  } catch {
    if (isCurrentProject(scope)) scheduleError.value = "Could not add the vacation cover.";
    return;
  }
  ovForm[id] = { channel_id: "", starts_at: "", ends_at: "" };
  await loadAll();
}
async function deleteOverride(oid: string) {
  const scope = projectScope();
  scheduleError.value = "";
  try {
    const res = await api.DELETE("/api/v1/oncall-overrides/{overrideID}", { params: { path: { overrideID: oid } } });
    if (!isCurrentProject(scope)) return;
    if (refused(res)) {
      scheduleError.value = refusalText(res, "Could not delete the vacation cover.");
      return;
    }
  } catch {
    if (isCurrentProject(scope)) scheduleError.value = "Could not delete the vacation cover.";
    return;
  }
  await loadAll();
}
// NFR-025b: an override window is two INSTANTS an operator chose, and both used to render with no
// zone at all. `instantRangeLabel` names the offset once when the ends share it and twice when the
// window crosses a DST change, because then it genuinely has two.
const fmtRange = (a?: string, b?: string) => instantRangeLabel(a, b);

// --- Policy composer ---
type DraftStep = { after_seconds: number; targets: Target[] };
const policyForm = reactive<{ name: string; repeat_last: boolean; steps: DraftStep[] }>({
  name: "",
  repeat_last: false,
  steps: [{ after_seconds: 0, targets: [] }],
});
const savingPolicy = ref(false);
const policyError = ref("");
// FR-044 D1/D3: the name as sent (trimmed), in code points; on edit, `editingPolicyName` (the stored
// name the composer was filled from) decides whether an over-long one is kept or refused.
const policyNameBound = computed(() =>
  checkBound("name", NAME_MAX, policyForm.name.trim(), editingPolicyId.value ? editingPolicyName.value : null),
);

function addStep() {
  const last = policyForm.steps[policyForm.steps.length - 1];
  policyForm.steps.push({ after_seconds: (last?.after_seconds ?? 0) + 600, targets: [] });
}
function removeStep(i: number) {
  policyForm.steps.splice(i, 1);
  if (policyForm.steps.length === 0) policyForm.steps.push({ after_seconds: 0, targets: [] });
}
function addTarget(step: DraftStep) {
  // Default to the first available channel, else the first schedule, else unselected.
  if (channels.value[0]?.id) step.targets.push({ type: "channel", id: channels.value[0].id });
  else if (schedules.value[0]?.id) step.targets.push({ type: "schedule", id: schedules.value[0].id });
  else step.targets.push({ type: "channel", id: "" });
}
function removeTarget(step: DraftStep, i: number) {
  step.targets.splice(i, 1);
}
// A target is edited as "channel:<id>" / "schedule:<id>" so one <select> covers both.
// An unselected target maps to "" so the disabled placeholder option shows.
function targetValue(t: Target) {
  return t.id ? `${t.type}:${t.id}` : "";
}
function setTargetValue(t: Target, v: string) {
  const [type, id] = v.split(/:(.*)/s);
  t.type = type as Target["type"];
  t.id = id;
}

const projectMonitors = ref<components["schemas"]["Monitor"][]>([]);
const monitorsUsingPolicy = (id?: string) => projectMonitors.value.filter((m) => m.escalation_policy_id === id).length;

// Edit mode: the same composer, prefilled; save switches POST → PUT.
const editingPolicyId = ref("");
const editingPolicyName = ref("");
function startEditPolicy(p: Policy) {
  editingPolicyId.value = p.id ?? "";
  editingPolicyName.value = p.name ?? "";
  policyForm.name = p.name ?? "";
  policyForm.repeat_last = !!p.repeat_last;
  policyForm.steps = (p.steps ?? []).map((st) => ({
    after_seconds: st.after_seconds ?? 0,
    targets: (st.targets ?? []).map((t) => ({ type: t.type as Target["type"], id: t.id ?? "" })),
  }));
  if (!policyForm.steps.length) policyForm.steps = [{ after_seconds: 0, targets: [] }];
  policyError.value = "";
}
function resetPolicyForm() {
  editingPolicyId.value = "";
  editingPolicyName.value = "";
  policyForm.name = "";
  policyForm.repeat_last = false;
  policyForm.steps = [{ after_seconds: 0, targets: [] }];
  policyError.value = "";
}

async function createPolicy() {
  policyError.value = "";
  if (!policyForm.name.trim()) {
    policyError.value = "Name is required.";
    return;
  }
  if (policyNameBound.value.state === "blocked") return;
  if (policyForm.steps.some((s) => s.targets.length === 0 || s.targets.some((t) => !t.id))) {
    policyError.value = "Every step needs at least one target.";
    return;
  }
  const scope = projectScope();
  // No project, no request: `POST /projects//escalation-policies` is not a save anyone asked for.
  if (!scope.pid) return;
  savingPolicy.value = true;
  const body = { name: policyForm.name.trim(), repeat_last: policyForm.repeat_last, steps: policyForm.steps };
  let res;
  try {
    res = editingPolicyId.value
      ? await api.PUT("/api/v1/escalation-policies/{policyID}", { params: { path: { policyID: editingPolicyId.value } }, body })
      : await api.POST("/api/v1/projects/{projectID}/escalation-policies", { params: { path: { projectID: scope.pid } }, body });
  } catch {
    res = { error: {} };
  }
  // Saved for the previous project: its result, error and Saving… are not this project's.
  if (!isCurrentProject(scope)) return;
  savingPolicy.value = false;
  if (refused(res)) {
    policyError.value = refusalText(res, "Could not save the policy.");
    return;
  }
  resetPolicyForm();
  await loadAll();
}

const confirmDeletePolicyId = ref("");
async function deletePolicy(id: string) {
  const scope = projectScope();
  policyError.value = "";
  try {
    const res = await api.DELETE("/api/v1/escalation-policies/{policyID}", { params: { path: { policyID: id } } });
    if (!isCurrentProject(scope)) return;
    if (refused(res)) {
      policyError.value = refusalText(res, "Could not delete the policy.");
      return;
    }
  } catch {
    if (isCurrentProject(scope)) policyError.value = "Could not delete the policy.";
    return;
  }
  confirmDeletePolicyId.value = "";
  if (editingPolicyId.value === id) resetPolicyForm();
  await loadAll();
}

// --- Schedule composer ---
const shiftPresets = [
  { label: "Daily", seconds: 86400 },
  { label: "Weekly", seconds: 604800 },
  { label: "Bi-weekly", seconds: 1209600 },
];
const scheduleForm = reactive<{ name: string; shift_seconds: number; anchor_at: string; participants: string[] }>({
  name: "",
  shift_seconds: 604800,
  anchor_at: "",
  participants: [],
});
const savingSchedule = ref(false);
const scheduleError = ref("");
// FR-044 D1/D3, as for a policy: `editingScheduleName` is the stored name the composer was filled from.
const scheduleNameBound = computed(() =>
  checkBound("name", NAME_MAX, scheduleForm.name.trim(), editingScheduleId.value ? editingScheduleName.value : null),
);
function toggleParticipant(id: string) {
  const i = scheduleForm.participants.indexOf(id);
  if (i >= 0) scheduleForm.participants.splice(i, 1);
  else scheduleForm.participants.push(id);
}
const editingScheduleId = ref("");
const editingScheduleName = ref("");
function startEditSchedule(sc: Schedule) {
  editingScheduleId.value = sc.id ?? "";
  editingScheduleName.value = sc.name ?? "";
  scheduleForm.name = sc.name ?? "";
  scheduleForm.shift_seconds = sc.shift_seconds ?? 604800;
  // E1: the instant RENDERED in the viewer's zone, never a slice of the RFC-3339 string. A
  // `datetime-local` control is read as local, and the save path below parses it as local — so a
  // sliced UTC instant moved the rotation anchor by the viewer's offset on every save, and editing
  // a schedule's NAME silently re-ordered who gets paged.
  scheduleForm.anchor_at = localInputValue(sc.anchor_at);
  scheduleForm.participants = [...(sc.participants ?? [])];
  scheduleError.value = "";
}
function resetScheduleForm() {
  editingScheduleId.value = "";
  editingScheduleName.value = "";
  scheduleForm.name = "";
  scheduleForm.participants = [];
  scheduleForm.anchor_at = "";
  scheduleError.value = "";
}

async function createSchedule() {
  scheduleError.value = "";
  if (!scheduleForm.name.trim() || scheduleForm.participants.length === 0) {
    scheduleError.value = "Name and at least one participant are required.";
    return;
  }
  if (scheduleNameBound.value.state === "blocked") return;
  const anchor = scheduleForm.anchor_at ? isoInstant(new Date(scheduleForm.anchor_at)) : isoInstant(new Date());
  const scope = projectScope();
  if (!scope.pid) return;
  savingSchedule.value = true;
  const body = {
    name: scheduleForm.name.trim(),
    shift_seconds: scheduleForm.shift_seconds,
    anchor_at: anchor,
    participants: scheduleForm.participants,
  };
  let res;
  try {
    res = editingScheduleId.value
      ? await api.PUT("/api/v1/oncall-schedules/{scheduleID}", { params: { path: { scheduleID: editingScheduleId.value } }, body })
      : await api.POST("/api/v1/projects/{projectID}/oncall-schedules", { params: { path: { projectID: scope.pid } }, body });
  } catch {
    res = { error: {} };
  }
  if (!isCurrentProject(scope)) return;
  savingSchedule.value = false;
  if (refused(res)) {
    scheduleError.value = refusalText(res, "Could not save the schedule.");
    return;
  }
  resetScheduleForm();
  await loadAll();
}
const confirmDeleteScheduleId = ref("");
async function deleteSchedule(id: string) {
  const scope = projectScope();
  scheduleError.value = "";
  try {
    const res = await api.DELETE("/api/v1/oncall-schedules/{scheduleID}", { params: { path: { scheduleID: id } } });
    if (!isCurrentProject(scope)) return;
    if (refused(res)) {
      scheduleError.value = refusalText(res, "Could not delete the schedule.");
      return;
    }
  } catch {
    if (isCurrentProject(scope)) scheduleError.value = "Could not delete the schedule.";
    return;
  }
  confirmDeleteScheduleId.value = "";
  if (editingScheduleId.value === id) resetScheduleForm();
  await loadAll();
}

const shiftLabel = (s: number) => shiftPresets.find((p) => p.seconds === s)?.label ?? `${Math.round(s / 86400)}d`;
const fmtOffset = (s: number) => (s === 0 ? "immediately" : s % 3600 === 0 ? `${s / 3600}h` : `${Math.round(s / 60)}m`);

/** Everything the view holds of one project goes at once, before the new project answers. */
function projectChanged() {
  projectEpoch += 1;
  error.value = "";
  channels.value = [];
  policies.value = [];
  schedules.value = [];
  projectMonitors.value = [];
  overrides.value = {};
  onCallNow.value = {};
  for (const k of Object.keys(ovForm)) delete ovForm[k];
  resetPolicyForm();
  savingPolicy.value = false;
  confirmDeletePolicyId.value = "";
  resetScheduleForm();
  scheduleForm.shift_seconds = 604800;
  savingSchedule.value = false;
  confirmDeleteScheduleId.value = "";
  void loadAll();
}

onMounted(async () => {
  const epoch = projectEpoch;
  const seq = loadSeq;
  // The workspace read belongs to this mount only while no switch and no newer read came after it:
  // a switch started its own read, which owns the loading flag and the error from then on.
  const mine = () => epoch === projectEpoch && seq === loadSeq;
  let ready = false;
  try {
    await ws.init();
    ready = true;
  } catch {
    if (mine()) error.value = "Could not load escalation policies and on-call schedules.";
  } finally {
    // A rejected read ends "Loading…" with its error; a stale one leaves the current flag alone.
    if (!ready && mine()) loading.value = false;
  }
  if (!ready || !mine()) return;
  await loadAll();
});
// An organization switch always changes the project too; both are watched so neither is missed.
watch(() => [ws.orgId, ws.projectId] as const, projectChanged);

const inputCls =
  "h-[36px] w-full rounded-sm border border-border bg-surface-2 px-[11px] text-[13.5px] text-ink outline-none focus:border-accent focus:bg-surface";
const selectCls =
  "h-[34px] rounded-sm border border-border bg-surface-2 px-2 text-[13px] text-ink outline-none focus:border-accent";
</script>

<template>
  <AppShell active="escalation" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Escalation' }]">
    <div class="mx-auto max-w-[980px] px-[22px] pb-16 pt-6">
      <div class="mb-5">
        <h1 class="text-[22px] font-semibold tracking-tight">On-call &amp; escalation</h1>
        <p class="mt-[3px] text-[13px] text-ink-3">
          Route a monitor's down alerts through an ordered ladder instead of notifying every channel at once. Acknowledge an incident to stop escalation.
        </p>
      </div>

      <div v-if="loading" class="text-[13px] text-ink-3">Loading…</div>
      <div v-else-if="!error" class="grid gap-5 lg:grid-cols-2">
        <!-- Escalation policies -->
        <section class="rounded border border-border bg-surface shadow-card">
          <div class="border-b border-border px-4 py-[13px] text-[13px] font-semibold">Escalation policies</div>
          <div class="flex flex-col divide-y divide-border">
            <div v-for="p in policies" :key="p.id" class="px-4 py-3">
              <div class="flex items-center gap-2">
                <b class="text-[13.5px]">{{ p.name }}</b>
                <span v-if="p.repeat_last" class="rounded-xs border border-border px-[6px] py-px text-[10.5px] text-ink-3">repeats last</span>
                <template v-if="canWrite">
                  <button class="ml-auto text-[12px] text-ink-3 hover:text-accent" @click="startEditPolicy(p)">Edit</button>
                  <button class="text-[12px] text-ink-3 hover:text-down" @click="confirmDeletePolicyId = p.id ?? ''">Delete</button>
                </template>
              </div>
              <div v-if="confirmDeletePolicyId === p.id" class="mt-2 rounded-sm bg-down-weak px-3 py-2 text-[12.5px] text-down">
                Delete "{{ p.name }}"?
                <template v-if="monitorsUsingPolicy(p.id)"><b>{{ monitorsUsingPolicy(p.id) }} monitor(s)</b> use this policy — they will silently fall back to flat notifications.</template>
                <template v-else>No monitors currently use it.</template>
                <button type="button" class="ml-2 h-[24px] rounded-sm bg-down px-[8px] text-[11.5px] font-medium text-white hover:opacity-90" @click="deletePolicy(p.id ?? '')">Confirm delete</button>
                <button type="button" class="ml-1 h-[24px] rounded-sm border border-border px-[8px] text-[11.5px] text-ink-2" @click="confirmDeletePolicyId = ''">Cancel</button>
              </div>
              <ol class="mt-1 flex flex-col gap-[3px] text-[12.5px] text-ink-2">
                <li v-for="(s, i) in p.steps" :key="i" class="flex gap-2">
                  <span class="font-mono text-ink-3">{{ fmtOffset(s.after_seconds ?? 0) }}</span>
                  <span>→ {{ (s.targets ?? []).map(targetLabel).join(", ") }}</span>
                </li>
              </ol>
            </div>
            <p v-if="!policies.length" class="px-4 py-3 text-[12.5px] text-ink-3">No policies yet.</p>
          </div>

          <!-- create policy -->
          <form v-if="canWrite" class="flex flex-col gap-3 border-t border-border bg-surface-2/40 p-4" @submit.prevent="createPolicy">
            <div class="flex items-center gap-2 text-[12px] font-semibold uppercase tracking-[0.05em] text-ink-3">
              {{ editingPolicyId ? "Edit policy: " + editingPolicyName : "New policy" }}
              <span v-if="editingPolicyId" class="rounded-full bg-accent-weak px-[8px] py-px text-[10px] font-bold text-accent">editing</span>
            </div>
            <div v-if="!channels.length && !schedules.length" class="rounded-sm border border-degraded/40 bg-degraded-weak px-3 py-2 text-[12.5px] text-ink-2">
              No notification channels yet — a step's target is a channel or an on-call schedule, and schedules are built from channels too. Add channels in
              <RouterLink :to="{ name: 'settings' }" class="text-accent hover:underline">Settings</RouterLink> first.
            </div>
            <input v-model="policyForm.name" :class="inputCls" placeholder="Policy name (e.g. payments on-call)" />
            <p v-if="policyNameBound.hint" class="-mt-1 text-[11.5px] text-ink-3" data-testid="policy-name-bound-hint">{{ policyNameBound.hint }}</p>
            <div v-for="(step, si) in policyForm.steps" :key="si" class="rounded-sm border border-border bg-surface p-[10px]">
              <div class="flex items-center gap-2 text-[12px]">
                <span class="text-ink-3">After</span>
                <input v-model.number="step.after_seconds" type="number" min="0" class="h-[30px] w-[90px] rounded-sm border border-border bg-surface-2 px-2 text-[13px]" />
                <span class="text-ink-3">seconds</span>
                <button type="button" class="ml-auto text-[11.5px] text-ink-3 hover:text-down" @click="removeStep(si)">remove step</button>
              </div>
              <div class="mt-2 flex flex-col gap-[6px]">
                <div v-for="(t, ti) in step.targets" :key="ti" class="flex items-center gap-2">
                  <select :value="targetValue(t)" :class="selectCls" class="flex-1" @change="setTargetValue(t, ($event.target as HTMLSelectElement).value)">
                    <option value="" disabled>Select a channel or schedule…</option>
                    <optgroup v-if="channels.length" label="Channels">
                      <option v-for="c in channels" :key="c.id" :value="`channel:${c.id}`">{{ c.name }}</option>
                    </optgroup>
                    <optgroup v-if="schedules.length" label="On-call schedules">
                      <option v-for="s in schedules" :key="s.id" :value="`schedule:${s.id}`">on-call: {{ s.name }}</option>
                    </optgroup>
                  </select>
                  <button type="button" class="text-[11.5px] text-ink-3 hover:text-down" @click="removeTarget(step, ti)">×</button>
                </div>
                <button type="button" class="self-start text-[12px] text-accent hover:underline" @click="addTarget(step)">+ target</button>
              </div>
            </div>
            <div class="flex items-center gap-3">
              <button type="button" class="text-[12.5px] text-accent hover:underline" @click="addStep">+ step</button>
              <label class="ml-auto flex items-center gap-2 text-[12.5px] text-ink-2">
                <input v-model="policyForm.repeat_last" type="checkbox" /> repeat last step (renotify)
              </label>
            </div>
            <!--
              The repeat runs on the MONITOR's renotify interval. A service has no such interval and
              deliberately gains none (spec D8), so on a service incident the ladder runs to its last
              step and stops. Saying so beside the control is the fix: the toggle used to look like it
              applied to both, and a policy shared by monitors and services behaves differently on
              each — which is a thing the operator has to be told, not a thing to hide.
            -->
            <div class="flex items-center gap-3">
              <p class="ml-auto text-[11.5px] text-ink-3">
                Repeat uses each monitor's renotify interval. Service incidents have none: their
                ladder ends at the last step.
              </p>
            </div>
            <p v-if="policyNameBound.error" class="text-[12.5px] text-down" data-testid="policy-name-bound-error">{{ policyNameBound.error }}</p>
            <p v-if="policyError" class="text-[12.5px] text-down">{{ policyError }}</p>
            <div class="flex items-center gap-2">
              <button type="submit" :disabled="savingPolicy || policyNameBound.state === 'blocked'" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50">
                {{ savingPolicy ? "Saving…" : editingPolicyId ? "Save changes" : "Create policy" }}
              </button>
              <button v-if="editingPolicyId" type="button" class="h-[34px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="resetPolicyForm">Cancel</button>
            </div>
          </form>
        </section>

        <!-- On-call schedules -->
        <section class="rounded border border-border bg-surface shadow-card">
          <div class="border-b border-border px-4 py-[13px] text-[13px] font-semibold">On-call schedules</div>
          <div class="flex flex-col divide-y divide-border">
            <div v-for="s in schedules" :key="s.id" class="px-4 py-3">
              <div class="flex items-center gap-2">
                <b class="text-[13.5px]">{{ s.name }}</b>
                <span class="rounded-xs border border-border px-[6px] py-px text-[10.5px] text-ink-3">{{ shiftLabel(s.shift_seconds ?? 0) }} rotation</span>
                <template v-if="canWrite">
                  <button class="ml-auto text-[12px] text-ink-3 hover:text-accent" @click="startEditSchedule(s)">Edit</button>
                  <button class="text-[12px] text-ink-3 hover:text-down" @click="confirmDeleteScheduleId = s.id ?? ''">Delete</button>
                </template>
              </div>
              <div v-if="confirmDeleteScheduleId === s.id" class="mt-2 rounded-sm bg-down-weak px-3 py-2 text-[12.5px] text-down">
                Delete "{{ s.name }}"?
                <template v-if="(overrides[s.id ?? ''] ?? []).length"><b>{{ (overrides[s.id ?? ''] ?? []).length }} override(s)</b> (vacation cover) will be deleted with it.</template>
                Policies targeting it will skip this step.
                <button type="button" class="ml-2 h-[24px] rounded-sm bg-down px-[8px] text-[11.5px] font-medium text-white hover:opacity-90" @click="deleteSchedule(s.id ?? '')">Confirm delete</button>
                <button type="button" class="ml-1 h-[24px] rounded-sm border border-border px-[8px] text-[11.5px] text-ink-2" @click="confirmDeleteScheduleId = ''">Cancel</button>
              </div>
              <div class="mt-1 text-[12.5px] text-ink-2">{{ (s.participants ?? []).map(channelName).join(" → ") }}</div>
              <div v-if="onCallNow[s.id ?? '']" class="mt-[6px] text-[12px]">
                <span class="text-ink-3">On call now:</span>
                <span class="ml-1 rounded-xs bg-up-weak px-[6px] py-px font-medium text-up">{{ channelName(onCallNow[s.id ?? '']) }}</span>
              </div>
              <!-- overrides (vacation cover) -->
              <div v-if="(overrides[s.id ?? ''] ?? []).length" class="mt-2 flex flex-col gap-1">
                <div v-for="o in overrides[s.id ?? '']" :key="o.id" class="flex items-center gap-2 text-[12px] text-ink-2">
                  <span class="rounded-xs border border-degraded/40 bg-degraded-weak px-[6px] py-px text-degraded">cover</span>
                  <b>{{ channelName(o.channel_id ?? '') }}</b>
                  <span class="text-ink-3">{{ fmtRange(o.starts_at, o.ends_at) }}</span>
                  <button v-if="canWrite" class="ml-auto text-[11.5px] text-ink-3 hover:text-down" @click="deleteOverride(o.id ?? '')">×</button>
                </div>
              </div>
              <details v-if="canWrite && channels.length" class="mt-2 text-[12px]">
                <summary class="cursor-pointer text-accent hover:underline">+ add vacation cover</summary>
                <div class="mt-2 flex flex-wrap items-center gap-2">
                  <select v-model="ovDraft(s.id ?? '').channel_id" :class="selectCls">
                    <option value="" disabled>cover channel…</option>
                    <option v-for="c in channels" :key="c.id" :value="c.id">{{ c.name }}</option>
                  </select>
                  <input v-model="ovDraft(s.id ?? '').starts_at" type="datetime-local" class="h-[32px] rounded-sm border border-border bg-surface-2 px-2 text-[12.5px]" />
                  <span class="text-ink-3">→</span>
                  <input v-model="ovDraft(s.id ?? '').ends_at" type="datetime-local" class="h-[32px] rounded-sm border border-border bg-surface-2 px-2 text-[12.5px]" />
                  <span class="text-[12px] text-ink-3" data-testid="vacation-zone">{{ localInputRangeZoneHint(ovDraft(s.id ?? '').starts_at, ovDraft(s.id ?? '').ends_at) }}</span>
                  <button type="button" class="h-[32px] rounded-sm bg-accent px-3 text-[12.5px] font-medium text-accent-ink hover:bg-accent-2" @click="addOverride(s.id ?? '')">Add</button>
                </div>
              </details>
            </div>
            <p v-if="!schedules.length" class="px-4 py-3 text-[12.5px] text-ink-3">No schedules yet.</p>
          </div>

          <!-- create schedule -->
          <form v-if="canWrite" class="flex flex-col gap-3 border-t border-border bg-surface-2/40 p-4" @submit.prevent="createSchedule">
            <div class="flex items-center gap-2 text-[12px] font-semibold uppercase tracking-[0.05em] text-ink-3">
              {{ editingScheduleId ? "Edit schedule: " + editingScheduleName : "New schedule" }}
              <span v-if="editingScheduleId" class="rounded-full bg-accent-weak px-[8px] py-px text-[10px] font-bold text-accent">editing</span>
            </div>
            <input v-model="scheduleForm.name" :class="inputCls" placeholder="Schedule name (e.g. primary rotation)" />
            <p v-if="scheduleNameBound.hint" class="-mt-1 text-[11.5px] text-ink-3" data-testid="schedule-name-bound-hint">{{ scheduleNameBound.hint }}</p>
            <div class="flex items-center gap-2 text-[12.5px]">
              <span class="text-ink-3">Rotate</span>
              <select v-model.number="scheduleForm.shift_seconds" :class="selectCls">
                <option v-for="p in shiftPresets" :key="p.seconds" :value="p.seconds">{{ p.label }}</option>
              </select>
              <span class="text-ink-3">from</span>
              <input v-model="scheduleForm.anchor_at" type="datetime-local" class="h-[34px] rounded-sm border border-border bg-surface-2 px-2 text-[13px]" />
              <span class="text-[12px] text-ink-3" data-testid="anchor-zone">{{ localInputZoneHint(scheduleForm.anchor_at) }}</span>
            </div>
            <div>
              <div class="mb-1 text-[12px] text-ink-3">Rotation order (checked channels rotate in listed order):</div>
              <div class="flex flex-col gap-1">
                <label v-for="c in channels" :key="c.id" class="flex items-center gap-2 text-[13px] text-ink-2">
                  <input type="checkbox" :checked="scheduleForm.participants.includes(c.id ?? '')" @change="toggleParticipant(c.id ?? '')" />
                  {{ c.name }}
                  <span v-if="scheduleForm.participants.includes(c.id ?? '')" class="text-[11px] text-ink-3">#{{ scheduleForm.participants.indexOf(c.id ?? '') + 1 }}</span>
                </label>
                <p v-if="!channels.length" class="text-[12.5px] text-ink-3">
                  No channels in this project yet — add them in
                  <RouterLink :to="{ name: 'settings' }" class="text-accent hover:underline">Settings</RouterLink>.
                </p>
              </div>
            </div>
            <p v-if="scheduleNameBound.error" class="text-[12.5px] text-down" data-testid="schedule-name-bound-error">{{ scheduleNameBound.error }}</p>
            <p v-if="scheduleError" class="text-[12.5px] text-down">{{ scheduleError }}</p>
            <div class="flex items-center gap-2">
              <button type="submit" :disabled="savingSchedule || scheduleNameBound.state === 'blocked'" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50">
                {{ savingSchedule ? "Saving…" : editingScheduleId ? "Save changes" : "Create schedule" }}
              </button>
              <button v-if="editingScheduleId" type="button" class="h-[34px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="resetScheduleForm">Cancel</button>
            </div>
          </form>
        </section>
      </div>
      <p v-if="error" class="mt-4 text-[13px] text-down">{{ error }}</p>
    </div>
  </AppShell>
</template>
