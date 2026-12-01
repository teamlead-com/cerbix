<script setup lang="ts">
/**
 * The instance's own audit trail — what belongs to no organization: a GLOBAL admin's own acts (users,
 * organization deletions, agent tokens, dead-outbox replays, the instance's telephony) and a person's
 * own account (turning from a machine account into a person, their phone number), which is no single
 * organization's.
 *
 * These entries are stored with no organization (`org_id IS NULL`) and, until iter-0155, appeared in
 * no listing at all: the members panel's trail is org-scoped by construction, so the installation
 * recorded its own history and could not read it. The API keeps the split that this panel depends on —
 * `GET /api/v1/admin/audit` is a distinct read, not the org listing with a wider filter, so no authz
 * slip can widen one into the other.
 *
 * Deliberately absent: org-scoped rows. Mixing them in would make this the "everything" view and
 * answer, in one glance, a question this panel is not allowed to answer — who did what inside a
 * tenant. Also absent: any way to delete a row. An audit trail with a delete button is not one.
 */
import { computed, onMounted, ref } from "vue";

import AuditRows from "@/components/settings/AuditRows.vue";
import { AUDIT_ACTION_LABELS, DESTRUCTIVE_AUDIT_ACTIONS } from "@/lib/auditActions";
import { api } from "@/api/client";
import type { components } from "@/api/schema";

type AuditEntry = components["schemas"]["AuditEntry"];

const entries = ref<AuditEntry[]>([]);
const error = ref("");
const loading = ref(true);
// The window widens on demand (30 → 100 → 500, the server's cap) rather than a silent cut.
const limit = ref(30);
const STEPS = [30, 100, 500];

// iter-0230 (D-0295) E: a read fails when it is rejected (fetch threw) or refused — an `error` answer, or
// a response that is not ok, whose empty body gives no `error`. Every failure is said in the error line,
// and the rows of a window that could not be read are not kept. Only the newest read is applied, so an
// older "Show more" failing after a newer one answered changes nothing.
const FAILED = "Could not load the instance audit trail.";
let readSeq = 0;
async function load() {
  const seq = ++readSeq;
  const failed = () => {
    // A failed read is stated, never rendered as "nothing happened here".
    entries.value = [];
    error.value = FAILED;
  };
  try {
    const r = await api.GET("/api/v1/admin/audit", { params: { query: { limit: limit.value } } });
    if (seq !== readSeq) return;
    // Round 2 (P2-3): a 2xx answer without a body is no trail either.
    if (r.error !== undefined || r.response?.ok === false || r.data === undefined) {
      failed();
      return;
    }
    error.value = "";
    // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
    entries.value = r.data ?? [];
  } catch {
    if (seq === readSeq) failed();
  }
}

onMounted(async () => {
  try {
    await load();
  } finally {
    loading.value = false;
  }
});

const hasMore = computed(() => entries.value.length >= limit.value && limit.value < 500);
async function more() {
  limit.value = STEPS[Math.min(STEPS.indexOf(limit.value) + 1, STEPS.length - 1)];
  await load();
}
</script>

<template>
  <div>
    <div class="mb-3 flex items-center gap-[10px]">
      <h3 class="text-[13px] font-semibold">Instance audit</h3>
      <span class="font-mono text-[12px] text-ink-3">global-admin actions and people's own accounts · no organization</span>
      <span
        class="ml-auto rounded-full border border-dashed border-border-strong px-[9px] py-[2px] text-[11.5px] text-ink-2"
        data-testid="instance-chip"
        >instance</span
      >
    </div>
    <p v-if="error" class="mb-3 text-[13px] text-down" data-testid="instance-audit-error">{{ error }}</p>
    <p v-else-if="loading" class="text-[13px] text-ink-3">Loading…</p>
    <AuditRows
      v-else
      :entries="entries"
      :labels="AUDIT_ACTION_LABELS"
      :destructive="DESTRUCTIVE_AUDIT_ACTIONS"
      :has-more="hasMore"
      empty-text="No instance-level actions recorded yet."
      @more="more"
    />
  </div>
</template>
