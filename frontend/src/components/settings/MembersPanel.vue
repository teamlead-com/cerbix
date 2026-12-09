<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from "vue";
import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import AuditRows from "@/components/settings/AuditRows.vue";
import { AUDIT_ACTION_LABELS, DESTRUCTIVE_AUDIT_ACTIONS } from "@/lib/auditActions";
import { relTime } from "@/lib/incident";
import { utcDayLabel } from "@/lib/wallclock";

type Member = components["schemas"]["Member"];
type Role = components["schemas"]["Role"];
type AuditEntry = components["schemas"]["AuditEntry"];

const ws = useWorkspace();
const session = useSession();

const loading = ref(true);
const members = ref<Member[]>([]);
const error = ref("");
const actionError = ref("");
const query = ref("");
const confirmRemoveId = ref("");

const canManage = computed(() => session.isOrgAdmin(ws.orgId));

const roles: { key: Role; label: string }[] = [
  { key: "org_admin", label: "Org Admin" },
  { key: "project_admin", label: "Project Admin" },
  { key: "editor", label: "Editor" },
  { key: "viewer", label: "Viewer" },
];
const roleLabel = (r?: Role) => roles.find((x) => x.key === r)?.label ?? r ?? "—";

// Role ramp — cool admin tiers, distinct from status colors (mirrors the design system).
const roleColor: Record<string, string> = {
  org_admin: "#7c5cff",
  project_admin: "#3a7de5",
  editor: "#8a8a9d",
  viewer: "#8a8a9d",
};
const isAdminRole = (r?: Role) => r === "org_admin" || r === "project_admin";

// Static capability reference — mirrors the internal/authz matrix.
const permCols = ["Viewer", "Editor", "Project Admin", "Org Admin", "Global Admin"];
const permColColor = ["#8a8a9d", "#55556a", "#3a7de5", "#7c5cff", "#5854f2"];
const caps: { label: string; grants: boolean[] }[] = [
  { label: "View monitors, SLA & incidents", grants: [true, true, true, true, true] },
  { label: "Create, edit & delete monitors", grants: [false, true, true, true, true] },
  { label: "Manage maintenance & notifications", grants: [false, true, true, true, true] },
  { label: "Manage project members & settings", grants: [false, false, true, true, true] },
  { label: "Create/delete projects, manage org members", grants: [false, false, false, true, true] },
  { label: "Manage organizations & global admin", grants: [false, false, false, false, true] },
];

const avatarPalette = ["#5854f2", "#e0399f", "#0d9aa8", "#b97800", "#7c5cff", "#12a05c"];
function avatarColor(id?: string): string {
  if (!id) return avatarPalette[0];
  let h = 0;
  for (const ch of id) h = (h + ch.charCodeAt(0)) % avatarPalette.length;
  return avatarPalette[h];
}
function initials(m: Member): string {
  const n = (m.display_name || m.email || "").trim();
  if (!n) return "?";
  const parts = n.split(/\s+/).filter(Boolean);
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
  return n.slice(0, 2).toUpperCase();
}
const memberName = (m: Member) => m.display_name || m.email || m.user_id || "unknown";
const lastActive = (ts?: string | null) => (ts ? relTime(ts) : "never");

// A membership may only hold roles valid for its scope (org vs project).
function roleOptions(m: Member): { key: Role; label: string }[] {
  return m.project_id
    ? roles.filter((r) => r.key !== "org_admin")
    : roles.filter((r) => r.key !== "project_admin");
}

// ── The organization a request belongs to ───────────────────────────────────────────────────────
// An organization is a tenant boundary: an answer for organization A must never be drawn as B's.
// Every request captures the organization and a generation when it is sent; an organization switch
// moves the generation on, and an answer, an error or a `finally` of an older one changes nothing.
// On a switch the previous organization's state is dropped at once, before the new answer arrives:
// its members, audit rows, notes, confirmation and invite draft (the model is
// ProjectTelephonyPanel.vue's project scope).
let generation = 0;
interface RequestScope {
  org: string;
  gen: number;
}
function beginRequest(): RequestScope {
  return { org: ws.orgId, gen: generation };
}
function isCurrent(r: RequestScope): boolean {
  return r.gen === generation && r.org === ws.orgId;
}
/** Everything the panel holds of one organization, dropped at once on a switch. */
function resetOrgState() {
  generation += 1;
  members.value = [];
  error.value = "";
  actionError.value = "";
  confirmRemoveId.value = "";
  audit.value = [];
  auditError.value = "";
  auditLimit.value = AUDIT_STEPS[0];
  showInvite.value = false;
  invite.email = "";
  invite.project_id = "";
  invite.role = "editor";
  inviting.value = false;
  inviteError.value = "";
}
function orgChanged() {
  resetOrgState();
  void load();
}

// iter-0232 (D-0297) item 9: a role change or a removal is refused by any error answer — one with an
// empty body included, which the client answers with no `error` — and a rejected request is said in the
// action line too. `load()` never clears that line, so the re-read after a failed role change keeps it.

async function changeRole(m: Member, role: Role) {
  if (role === m.role) return;
  actionError.value = "";
  const req = beginRequest();
  try {
    const res = await api.PATCH("/api/v1/organizations/{orgID}/members/{membershipID}", {
      params: { path: { orgID: req.org, membershipID: m.id! } },
      body: { role },
    });
    if (!isCurrent(req)) return;
    if (refused(res) || !res.data) {
      actionError.value = (res.error as { error?: string } | undefined)?.error || "Could not change the role.";
    } else {
      const idx = members.value.findIndex((x) => x.id === m.id);
      if (idx >= 0) members.value[idx].role = res.data.role;
      return;
    }
  } catch {
    if (!isCurrent(req)) return;
    actionError.value = "Could not change the role.";
  }
  await load(); // revert the <select> to server truth
}

async function removeMember(m: Member) {
  actionError.value = "";
  const req = beginRequest();
  try {
    const res = await api.DELETE("/api/v1/organizations/{orgID}/members/{membershipID}", {
      params: { path: { orgID: req.org, membershipID: m.id! } },
    });
    if (!isCurrent(req)) return;
    if (refused(res)) {
      actionError.value = (res.error as { error?: string } | undefined)?.error || "Could not remove the member.";
    } else {
      members.value = members.value.filter((x) => x.id !== m.id);
    }
  } catch {
    if (!isCurrent(req)) return;
    actionError.value = "Could not remove the member.";
  }
  confirmRemoveId.value = "";
}
function projectScope(m: Member): { label: string; sub: string; dashed: boolean } {
  if (!m.project_id) return { label: ws.orgName || "Organization", sub: "org-wide", dashed: false };
  const p = ws.projects.find((x) => x.id === m.project_id);
  return { label: p?.name || p?.slug || "project", sub: roleLabel(m.role), dashed: !p };
}
function fmtDate(ts?: string): string {
  return utcDayLabel(ts);
}

const filtered = computed(() => {
  const q = query.value.trim().toLowerCase();
  if (!q) return members.value;
  return members.value.filter(
    (m) => memberName(m).toLowerCase().includes(q) || (m.email ?? "").toLowerCase().includes(q) || roleLabel(m.role).toLowerCase().includes(q),
  );
});

async function load() {
  const gen = generation;
  loading.value = true;
  error.value = "";
  try {
    await ws.init();
    // The workspace may have moved to another organization meanwhile: that switch loads it.
    if (gen !== generation) return;
    const req = beginRequest();
    if (!req.org) {
      members.value = [];
      return;
    }
    const res = await api.GET("/api/v1/organizations/{orgID}/members", {
      params: { path: { orgID: req.org } },
    });
    if (!isCurrent(req)) return;
    // iter-0230 (D-0295) E: a refusal is any error answer, one with an empty body included; only a 403
    // is about rights — any other is said as a rejected read is. Round 2 (P2-3): so is a 2xx answer
    // without a body, which is no list.
    if (unread(res)) {
      error.value = res.response?.status === 403 ? "You need org-admin rights to view members." : "Could not load members.";
      members.value = [];
      return;
    }
    // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
    members.value = res.data ?? [];
    if (canManage.value) {
      await loadAudit();
    } else {
      auditSeq += 1; // an audit read still in flight is no longer this panel's
      audit.value = [];
    }
  } catch {
    if (gen === generation) error.value = "Could not load members.";
  } finally {
    // A previous organization's load never ends the current one's loading.
    if (gen === generation) loading.value = false;
  }
}

// Audit trail (org admin): every recorded change in the organization, labelled by @/lib/auditActions.
// The window widens on demand (30 → 100 → 500, the backend cap) instead of a silent 30-row cut.
const audit = ref<AuditEntry[]>([]);
const auditLimit = ref(30);
const AUDIT_STEPS = [30, 100, 500];
// iter-0230 (D-0295) E: a failed audit read — rejected, or refused by the server — is said in the audit
// block, where its empty state would be ("No recorded changes yet." is never said of a log that could not
// be read). The rows of a narrower window are not kept under it: they are not the window asked for. It
// never reaches the members' error line, which hides the members it does not concern.
// Round 2 (P3-3): only the newest audit read is applied — as InstanceAuditPanel's `readSeq` — so an
// older "Show more" answering after a newer one, refused or not, changes nothing. A 2xx answer without
// a body (P2-3) is no log either.
const AUDIT_FAILED = "Could not load the audit log.";
const auditError = ref("");
let auditSeq = 0;
async function loadAudit() {
  const seq = ++auditSeq;
  const req = beginRequest();
  const current = () => seq === auditSeq && isCurrent(req);
  if (!req.org) return;
  auditError.value = "";
  const failed = () => {
    audit.value = [];
    auditError.value = AUDIT_FAILED;
  };
  try {
    const a = await api.GET("/api/v1/organizations/{orgID}/audit", { params: { path: { orgID: req.org }, query: { limit: auditLimit.value } } });
    if (!current()) return;
    if (unread(a)) {
      failed();
      return;
    }
    // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
    audit.value = a.data ?? [];
  } catch {
    if (current()) failed();
  }
}
// More rows may exist when the response filled the whole window.
const auditHasMore = computed(() => audit.value.length >= auditLimit.value && auditLimit.value < 500);
async function moreAudit() {
  auditLimit.value = AUDIT_STEPS[Math.min(AUDIT_STEPS.indexOf(auditLimit.value) + 1, AUDIT_STEPS.length - 1)];
  await loadAudit();
}
// Invite by email — the user must have signed in at least once so it resolves to a real account.
const showInvite = ref(false);
const invite = reactive<{ email: string; project_id: string; role: Role }>({
  email: "",
  project_id: "",
  role: "editor",
});
const inviting = ref(false);
const inviteError = ref("");
const canInvite = computed(() => !!invite.email.trim() && !inviting.value);

async function sendInvite() {
  if (!canInvite.value || !ws.orgId) return;
  const req = beginRequest();
  inviting.value = true;
  inviteError.value = "";
  const body: components["schemas"]["AddMember"] = { email: invite.email.trim(), role: invite.role };
  if (invite.project_id) body.project_id = invite.project_id;
  try {
    const res = await api.POST("/api/v1/organizations/{orgID}/members", {
      params: { path: { orgID: req.org } },
      body,
    });
    if (!isCurrent(req)) return;
    if (refused(res) || !res.data) {
      inviteError.value = (res.error as { error?: string })?.error || "Could not add the member.";
      return;
    }
    invite.email = "";
    invite.project_id = "";
    invite.role = "editor";
    showInvite.value = false;
    await load(); // refresh with the enriched member row (identity + last active)
  } catch {
    if (isCurrent(req)) inviteError.value = "Could not add the member.";
  } finally {
    if (isCurrent(req)) inviting.value = false;
  }
}

onMounted(load);
watch(() => ws.orgId, orgChanged);
</script>

<template>
  <div>
    <!-- panel head -->
    <div class="mb-4 flex flex-wrap items-start gap-[14px]">
      <div>
        <h2 class="text-[15px] font-semibold tracking-tight">Members</h2>
        <p class="mt-[3px] text-[13px] text-ink-3">People with access to <b class="font-semibold text-ink-2">{{ ws.orgName || "this organization" }}</b> and its projects.</p>
      </div>
      <button
        v-if="canManage"
        type="button"
        class="ml-auto inline-flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
        @click="showInvite = !showInvite"
      >
        <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2.2"><path d="M12 5v14M5 12h14" /></svg>
        Invite member
      </button>
    </div>

    <!-- invite panel -->
    <section v-if="showInvite && canManage" class="mb-4 rounded border border-border bg-surface shadow-card">
      <div class="grid grid-cols-[2fr_1fr_1fr_auto] items-end gap-3 p-4 max-[900px]:grid-cols-1">
        <label class="flex flex-col gap-[6px]">
          <span class="text-[11.5px] font-semibold text-ink-2">Email</span>
          <input v-model="invite.email" type="email" placeholder="teammate@example.com" class="h-[38px] rounded-sm border border-border bg-surface-2 px-[11px] font-mono text-[13px] outline-none focus:border-accent focus:bg-surface" />
        </label>
        <label class="flex flex-col gap-[6px]">
          <span class="text-[11.5px] font-semibold text-ink-2">Scope</span>
          <select v-model="invite.project_id" class="h-[38px] rounded-sm border border-border bg-surface-2 px-[11px] text-[13px] outline-none focus:border-accent focus:bg-surface">
            <option value="">Organization</option>
            <option v-for="p in ws.projects" :key="p.id" :value="p.id">{{ p.name || p.slug }}</option>
          </select>
        </label>
        <label class="flex flex-col gap-[6px]">
          <span class="text-[11.5px] font-semibold text-ink-2">Role</span>
          <select v-model="invite.role" class="h-[38px] rounded-sm border border-border bg-surface-2 px-[11px] text-[13px] outline-none focus:border-accent focus:bg-surface">
            <option v-for="r in roles" :key="r.key" :value="r.key">{{ r.label }}</option>
          </select>
        </label>
        <button type="button" :disabled="!canInvite" class="inline-flex h-[38px] items-center gap-[7px] rounded-sm bg-accent px-[15px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="sendInvite">
          <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 4l16 8-16 8 4-8-4-8z" /></svg>
          {{ inviting ? "Sending…" : "Send invite" }}
        </button>
      </div>
      <div v-if="inviteError" class="border-t border-border px-4 py-2 text-[12.5px] text-down">{{ inviteError }}</div>
    </section>

    <div v-if="error" class="mb-4 rounded border border-border bg-surface p-4 text-[13px] text-ink-3 shadow-card">{{ error }}</div>
    <div v-if="actionError" class="mb-4 rounded-sm border border-down/40 bg-down-weak px-4 py-2 text-[13px] text-down">{{ actionError }}</div>

    <!-- members table -->
    <section v-if="!error" class="rounded border border-border bg-surface shadow-card">
      <div class="flex items-center gap-[10px] px-4 pb-3 pt-[14px]">
        <h3 class="text-[13px] font-semibold">Members</h3>
        <span class="font-mono text-[12px] text-ink-3">{{ members.length }}</span>
        <div class="relative ml-auto">
          <svg viewBox="0 0 24 24" class="pointer-events-none absolute left-[9px] top-1/2 h-[15px] w-[15px] -translate-y-1/2 text-ink-3" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="7" /><path d="M21 21l-4-4" /></svg>
          <input v-model="query" type="text" placeholder="Search members" class="h-[32px] w-[200px] rounded-sm border border-border bg-surface pl-[30px] pr-[10px] text-[13px] outline-none focus:border-accent max-[640px]:w-[130px]" />
        </div>
      </div>
      <div class="overflow-x-auto">
        <table class="w-full text-[13px]">
          <thead>
            <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
              <th class="border-b border-border px-4 py-[10px] text-left">Member</th>
              <th class="border-b border-border px-4 py-[10px] text-left">Role</th>
              <th class="border-b border-border px-4 py-[10px] text-left">Project access</th>
              <th class="border-b border-border px-4 py-[10px] text-left">Last active</th>
              <th v-if="canManage" class="border-b border-border px-4 py-[10px] text-right">Actions</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="m in filtered" :key="m.id" class="hover:bg-surface-2">
              <td class="border-b border-border px-4 py-[11px]">
                <div class="flex items-center gap-[11px]">
                  <span class="grid h-8 w-8 flex-none place-items-center rounded-full text-[11.5px] font-semibold text-white" :style="{ background: avatarColor(m.user_id) }">{{ initials(m) }}</span>
                  <span class="flex flex-col leading-tight">
                    <b class="flex items-center gap-[6px] text-[13px]">{{ memberName(m) }}<span v-if="m.kind === 'machine'" data-testid="kind-badge" class="rounded-full border border-border-strong bg-inset px-[8px] py-px text-[10.5px] font-semibold tracking-[0.02em] text-ink-2">machine</span><span v-if="m.user_id === session.user?.id" class="rounded-full bg-accent-weak px-[6px] py-px text-[10px] font-bold uppercase tracking-[0.04em] text-accent">you</span></b>
                    <span class="font-mono text-[11px] text-ink-3">{{ m.email || m.user_id }}</span>
                  </span>
                </div>
              </td>
              <td class="border-b border-border px-4 py-[11px]">
                <select
                  v-if="canManage"
                  class="h-[30px] rounded-sm border border-border bg-surface px-[9px] text-[12.5px] outline-none focus:border-accent"
                  :value="m.role"
                  @change="changeRole(m, ($event.target as HTMLSelectElement).value as Role)"
                >
                  <option v-for="r in roleOptions(m)" :key="r.key" :value="r.key">{{ r.label }}</option>
                </select>
                <span v-else class="inline-flex h-[26px] items-center gap-[7px] rounded-full border border-border px-[10px] text-[12.5px] font-medium" :style="isAdminRole(m.role) ? { color: roleColor[m.role ?? ''], borderColor: roleColor[m.role ?? ''] + '4d' } : {}">
                  <span class="h-2 w-2 rounded-[2px]" :style="{ background: roleColor[m.role ?? ''] || '#8a8a9d' }"></span>
                  {{ roleLabel(m.role) }}
                </span>
              </td>
              <td class="border-b border-border px-4 py-[11px]">
                <span class="inline-block rounded-xs border border-border bg-inset px-[7px] py-[2px] font-mono text-[11px] text-ink-2" :class="projectScope(m).dashed ? 'border-dashed' : ''">
                  <b class="font-semibold text-ink">{{ projectScope(m).label }}</b> · {{ projectScope(m).sub }}
                </span>
              </td>
              <td class="border-b border-border px-4 py-[11px] font-mono text-[12.5px] text-ink-3" :title="'added ' + fmtDate(m.created_at)">{{ lastActive(m.last_active_at) }}</td>
              <td v-if="canManage" class="border-b border-border px-4 py-[11px] text-right">
                <template v-if="confirmRemoveId === m.id">
                  <span class="mr-2 text-[12px] text-ink-3">Remove from {{ ws.orgName || "this org" }}? The account is kept.</span>
                  <button type="button" class="mr-1 h-[26px] rounded-sm bg-down px-[9px] text-[12px] font-medium text-white hover:opacity-90" @click="removeMember(m)">Confirm</button>
                  <button type="button" class="h-[26px] rounded-sm border border-border px-[9px] text-[12px] text-ink-2 hover:border-border-strong" @click="confirmRemoveId = ''">Cancel</button>
                </template>
                <button
                  v-else
                  type="button"
                  class="text-ink-3 hover:text-down"
                  aria-label="Remove from the organization"
                  :title="`Remove from ${ws.orgName || 'the organization'} — only the membership is revoked, the user account is kept`"
                  @click="confirmRemoveId = m.id ?? ''"
                >
                  <svg viewBox="0 0 24 24" class="h-[16px] w-[16px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 7h16M9 7V5a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2M6 7l1 13a1 1 0 0 0 1 1h8a1 1 0 0 0 1-1l1-13" /></svg>
                </button>
              </td>
            </tr>
            <tr v-if="!filtered.length && !loading">
              <td :colspan="canManage ? 5 : 4" class="px-4 py-10 text-center text-[13px] text-ink-3">{{ members.length ? "No members match your search." : "No members yet." }}</td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <!-- role permissions matrix -->
    <div class="mt-7">
      <div class="mb-3 flex items-center gap-[10px]">
        <h3 class="text-[13px] font-semibold">Role permissions</h3>
        <span class="font-mono text-[12px] text-ink-3">reference</span>
      </div>
      <section class="overflow-x-auto rounded border border-border bg-surface shadow-card">
        <table class="w-full text-[13px]">
          <thead>
            <tr>
              <th class="border-b border-border px-3 py-[11px] text-left text-[10.5px] font-semibold uppercase tracking-[0.06em] text-ink-3">Capability</th>
              <th v-for="(c, i) in permCols" :key="c" class="border-b border-border px-3 py-[11px] text-center text-[11.5px] font-semibold">
                <span class="inline-flex items-center gap-[6px]"><i class="h-2 w-2 rounded-[2px]" :style="{ background: permColColor[i] }"></i>{{ c }}</span>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in caps" :key="row.label" class="hover:bg-surface-2">
              <td class="border-b border-border px-3 py-[10px] text-ink-2">{{ row.label }}</td>
              <td v-for="(g, i) in row.grants" :key="i" class="border-b border-border px-3 py-[10px] text-center">
                <svg v-if="g" class="mx-auto h-[15px] w-[15px] text-up" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6"><path d="M5 12l5 5L20 7" /></svg>
                <span v-else class="text-border-strong">–</span>
              </td>
            </tr>
          </tbody>
        </table>
      </section>
      <p class="mt-3 text-[12px] leading-relaxed text-ink-3">Roles can be granted at the <b class="text-ink-2">organization</b> scope (all projects) or on a <b class="text-ink-2">single project</b>. <span class="font-mono">Global Admin</span> is a user-level flag with full access everywhere.</p>
    </div>

    <!-- audit trail (org admin) -->
    <div v-if="canManage" class="mt-7">
      <div class="mb-3 flex items-center gap-[10px]">
        <h3 class="text-[13px] font-semibold">Audit log</h3>
        <span class="font-mono text-[12px] text-ink-3">every recorded change in this organization</span>
      </div>
      <AuditRows
        :entries="audit"
        :labels="AUDIT_ACTION_LABELS"
        :destructive="DESTRUCTIVE_AUDIT_ACTIONS"
        :has-more="auditHasMore"
        :empty-text="auditError || undefined"
        @more="moreAudit"
      />
    </div>
  </div>
</template>
