<script setup lang="ts">
import {
  computed,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  watch,
} from "vue";
import { useRoute, useRouter } from "vue-router";
import { api } from "@/api/client";
import { refused, sayOf, unread, UserFacingError } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import Kpi from "@/components/Kpi.vue";
import MonitorCard from "@/components/MonitorCard.vue";
import OnboardingGuide from "@/components/OnboardingGuide.vue";
import { useLive } from "@/stores/live";
import { useSession } from "@/stores/session";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";
import { isoInstant, utcDayBefore, utcDayKey } from "@/lib/datekeys";
import {
  dismissOnboarding,
  isOnboardingDismissed,
  onboardingDismissalKey,
  resolveOnboarding,
  type MonitorEvidence,
  type OnboardingSnapshot,
} from "@/lib/onboarding";
import { utcDayLabel } from "@/lib/wallclock";

type Monitor = components["schemas"]["Monitor"];
type Heartbeat = components["schemas"]["Heartbeat"];
type WindowSLA = components["schemas"]["WindowSLA"];
type Seg = "up" | "degraded" | "down" | "maint" | "none";

interface Card {
  monitor: Monitor;
  uptime: string;
  latency: string;
  segments: Seg[];
  spark: number[];
  budgetLeft: number | null;
  budgetMet: boolean;
}

type DailyAvailability = components["schemas"]["DailyAvailability"];
type DashboardRenderState = "loading" | "loaded" | "empty" | "error";

const ws = useWorkspace();
const session = useSession();
const ui = useUi();
const live = useLive();
const route = useRoute();
const router = useRouter();
const loading = ref(true);
const renderState = ref<DashboardRenderState>("loading");
const cards = ref<Card[]>([]);
const monitors = ref<Monitor[]>([]);
const evidence = ref<MonitorEvidence[]>([]);
const onboardingReadError = ref("");
const onboardingRegionLive = ref<boolean | undefined>();
const onboardingCandidateId = ref(
  typeof route.query.monitor === "string" ? route.query.monitor : "",
);
const onboardingJourneyActive = ref(route.query.onboarding === "1");
const guideOpen = ref(false);
const guide = ref<{ focusHeading: () => Promise<void> } | null>(null);
const entryButton = ref<HTMLButtonElement | null>(null);
const onboarding = ref<OnboardingSnapshot>(
  resolveOnboarding({
    loading: true,
    orgCount: 0,
    orgId: "",
    projectId: "",
    canCreateOrg: false,
    canCreateProject: false,
    canCreateMonitor: false,
    evidence: [],
  }),
);
let pollTimer: ReturnType<typeof setTimeout> | undefined;
let pollAttempt = 0;
let loadGeneration = 0;
type Trend = { dir: "pos" | "neg" | "flat"; label: string };
const kpis = ref({
  availability: "—",
  availSub: "",
  availTrend: undefined as Trend | undefined,
  up: "0",
  total: "0",
  downSub: "",
  budget: "—",
  budgetSub: "",
  budgetMet: true,
  p95: "—",
  p95Sub: "",
  p95Trend: undefined as Trend | undefined,
});
const timeline = ref<{ pct: number | null; label: string }[]>([]);
const empty = ref("");
const emptyKind = ref<"" | "org" | "project" | "monitor" | "error">("");
const canManageOrg = computed(() => !!ws.orgId && session.isOrgAdmin(ws.orgId));
const dismissalKey = computed(() =>
  onboardingDismissalKey(session.user?.id ?? "", ws.orgId, ws.projectId),
);
const onboardingIncomplete = computed(
  () =>
    onboarding.value.kind !== "complete_existing" &&
    !onboarding.value.kind.startsWith("first_result_"),
);
const emptyTitle = computed(() => {
  switch (emptyKind.value) {
    case "org":
      return "Welcome to cerbix";
    case "project":
      return `No projects in ${ws.orgName || "this organization"} yet`;
    case "monitor":
      return "No monitors yet";
    default:
      return "Something went wrong";
  }
});

// Map a day's uptime to a strip-segment color token.
function dayFill(p: number | null): string {
  if (p === null) return "var(--inset)";
  if (p >= 99.5) return "var(--up)";
  if (p >= 95) return "var(--degraded)";
  return "var(--down)";
}

function pct(n?: number) {
  return n === undefined ? "—" : `${n.toFixed(2)}%`;
}

function hasSlaEvidence(window?: WindowSLA): boolean {
  return (window?.total ?? 0) > 0;
}

// Aggregate 90-day uptime shown in the timeline header (mean of days with data).
const timelineUptime = computed(() => {
  const vals = timeline.value
    .filter((d) => d.pct !== null)
    .map((d) => d.pct as number);
  if (!vals.length) return "—";
  return `${(vals.reduce((a, b) => a + b, 0) / vals.length).toFixed(2)}% uptime`;
});

// The body of a read, or undefined when the read was refused: a rejection (null), any non-2xx —
// openapi-fetch gives `error: undefined` for a refusal without a body — or a 2xx without a body.
// A JSON `null` is a body: the server encodes an empty Go slice that way (a new project's
// availability), so a list read answers it as an empty list (iter-0232 round 2).
function bodyOf<D>(
  r: { data?: D | null; error?: unknown; response?: { ok?: boolean } } | null,
): D | null | undefined {
  if (r === null || unread(r)) return undefined;
  return r.data;
}

function errorMessage(error: unknown, fallback: string): string {
  if (
    error &&
    typeof error === "object" &&
    "error" in error &&
    typeof error.error === "string" &&
    error.error !== ""
  )
    return error.error;
  return fallback;
}

// iter-0232 round 3, item 22: each read is judged — a refusal with or without a body, a 2xx without a
// body, a rejected request (`null`) — and a refused read is never taken for an empty one: no heartbeat
// read is "no result yet" (which opened the new-project guide over a live project), no SLA read is
// "no SLO" (which said "no SLO set" of monitors with targets), and a rejection never rejects the
// whole Dashboard read with the browser's words.
async function loadMonitorExtras(m: Monitor): Promise<{
  card: Card;
  heartbeat: Heartbeat | null;
  heartbeatError: string;
  sloConfigured: boolean;
  slaUnread: boolean;
}> {
  const [slaRes, hbRes] = await Promise.all([
    // The card reads the 30d window only; computing the other three cost the pilot ~70% of this
    // request (iter-0204).
    api
      .GET("/api/v1/monitors/{monitorID}/sla", {
        params: { path: { monitorID: m.id! }, query: { window: ["30d"] } },
      })
      .catch(() => null),
    api
      .GET("/api/v1/monitors/{monitorID}/heartbeats", {
        params: { path: { monitorID: m.id! }, query: { limit: 48 } },
      })
      .catch(() => null),
  ]);
  const slaBody = bodyOf(slaRes);
  const hbBody = bodyOf(hbRes);
  const hbUnread = hbBody === undefined;
  const w30 = slaBody?.windows?.find((w: WindowSLA) => w.window === "30d");
  const newestHeartbeat = hbBody?.[0] ?? null;
  const hbs = (hbBody ?? []).slice().reverse();
  const segments: Seg[] = hbs.map((h) => (h.up ? "up" : "down"));
  const spark = hbs.map((h) => h.latency_ms ?? 0).filter((v) => v > 0);
  const hasEvidence = hasSlaEvidence(w30);
  const eb = hasEvidence ? w30?.error_budget : undefined;
  return {
    card: {
      monitor: m,
      uptime:
        m.type === "push" || !hasEvidence
          ? "—"
          : pct(w30?.uptime_percent),
      latency:
        hasEvidence && w30?.avg_latency_ms
          ? `${Math.round(w30.avg_latency_ms)} ms`
          : "—",
      segments,
      spark,
      budgetLeft: eb ? Math.max(0, 100 - (eb.burned_percent ?? 0)) : null,
      budgetMet: eb?.met ?? true,
    },
    heartbeat: newestHeartbeat,
    heartbeatError: hbUnread
      ? errorMessage(hbRes?.error, "Could not load recent heartbeats.")
      : "",
    sloConfigured:
      w30?.error_budget !== undefined ||
      (w30?.objective !== undefined && w30.objective !== null),
    slaUnread: slaBody === undefined || slaBody === null,
  };
}

async function readRegion(
  candidate: Monitor | null,
): Promise<boolean | undefined> {
  if (!candidate || candidate.type === "push" || candidate.type === "composite")
    return undefined;
  // A refused or rejected read says nothing of the region: undefined, never "no worker".
  const res = await api.GET("/api/v1/regions").catch(() => null);
  if (res === null || refused(res) || !res.data?.regions) return undefined;
  const region = candidate.region || "core";
  return res.data.regions.find((item) => item.name === region)?.live;
}

function recomputeOnboarding(allowAutoOpen = true) {
  onboarding.value = resolveOnboarding({
    readError: onboardingReadError.value,
    orgCount: ws.orgs.length,
    orgId: ws.orgId,
    projectId: ws.projectId,
    canCreateOrg: session.isGlobalAdmin,
    canCreateProject: !!ws.orgId && session.isOrgAdmin(ws.orgId),
    canCreateMonitor:
      !!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId),
    evidence: evidence.value,
    candidateId: onboardingCandidateId.value,
    journeyActive: onboardingJourneyActive.value,
    regionLive: onboardingRegionLive.value,
  });
  const automatic =
    onboardingIncomplete.value && !isOnboardingDismissed(dismissalKey.value);
  if (onboardingJourneyActive.value || (allowAutoOpen && automatic))
    guideOpen.value = true;
}

async function load(forceWorkspace = false, allowAutoOpen = true) {
  const generation = ++loadGeneration;
  const current = () => generation === loadGeneration;
  loading.value = true;
  renderState.value = "loading";
  empty.value = "";
  emptyKind.value = "";
  cards.value = [];
  monitors.value = [];
  evidence.value = [];
  onboardingReadError.value = "";
  onboarding.value = resolveOnboarding({
    loading: true,
    orgCount: ws.orgs.length,
    orgId: ws.orgId,
    projectId: ws.projectId,
    canCreateOrg: session.isGlobalAdmin,
    canCreateProject: !!ws.orgId && session.isOrgAdmin(ws.orgId),
    canCreateMonitor:
      !!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId),
    evidence: [],
  });
  try {
    if (ws.transitionError && !forceWorkspace) {
      onboardingReadError.value = ws.transitionError;
      empty.value = ws.transitionError;
      emptyKind.value = "error";
      renderState.value = "error";
      recomputeOnboarding(allowAutoOpen);
      return;
    }
    if (ws.transitionPending) return;
    await ws.init(forceWorkspace);
    if (!current() || ws.transitionPending) return;
    if (!ws.orgs.length) {
      empty.value =
        "Organizations are the top-level tenant — a product or team, isolated from the others. Create your first one to start adding projects and monitors.";
      emptyKind.value = "org";
      renderState.value = "empty";
      recomputeOnboarding(allowAutoOpen);
      return;
    }
    const projectID = ws.projectId;
    if (!projectID) {
      empty.value =
        "Projects are the teams and apps inside an organization — each holds its own monitors, channels and members. Add the first one.";
      emptyKind.value = "project";
      renderState.value = "empty";
      recomputeOnboarding(allowAutoOpen);
      return;
    }

    // iter-0232 round 2 (defect 1): a refused read — any non-2xx, with or without a body, a 2xx
    // without the body the Dashboard needs, a rejected request — is a read error, never an empty
    // project. A rejection becomes `null`, so the read it belongs to names itself.
    const [monitorRes, projectSla, avail] = await Promise.all([
      api
        .GET("/api/v1/projects/{projectID}/monitors", {
          params: { path: { projectID } },
        })
        .catch(() => null),
      api
        .GET("/api/v1/projects/{projectID}/sla", {
          params: { path: { projectID }, query: { window: ["30d"] } },
        })
        .catch(() => null),
      api
        .GET("/api/v1/projects/{projectID}/availability", {
          params: { path: { projectID }, query: { days: 90 } },
        })
        .catch(() => null),
    ]);
    if (!current()) return;
    const list = bodyOf(monitorRes);
    if (list === undefined)
      throw new UserFacingError(
        errorMessage(monitorRes?.error, "Could not load monitors."),
      );
    const slaBody = bodyOf(projectSla);
    if (slaBody === undefined || slaBody === null)
      throw new UserFacingError(
        errorMessage(projectSla?.error, "Could not load project SLA."),
      );
    const availBody = bodyOf(avail);
    if (availBody === undefined)
      throw new UserFacingError(
        errorMessage(avail?.error, "Could not load project availability."),
      );
    timeline.value = buildTimeline(availBody ?? []);
    const monitorList = (list ?? []) as Monitor[];
    const w30 = slaBody.windows?.find(
      (w: WindowSLA) => w.window === "30d",
    );
    const projectHasEvidence = hasSlaEvidence(w30);

    if (!monitorList.length) {
      empty.value =
        "No monitors in this project yet. Add one to begin checking.";
      emptyKind.value = "monitor";
      renderState.value = "empty";
      recomputeOnboarding(allowAutoOpen);
      return;
    }
    monitors.value = monitorList;
    const loaded = await Promise.all(monitorList.map(loadMonitorExtras));
    if (!current()) return;
    cards.value = loaded.map((item) => item.card);
    evidence.value = loaded.map((item) => ({
      monitor: item.card.monitor,
      heartbeat: item.heartbeat,
    }));
    onboardingReadError.value =
      loaded.find((item) => item.heartbeatError)?.heartbeatError ?? "";
    // A refused heartbeats read says the guide could not verify — when it is opened — but never opens
    // it by itself: the project may well be live.
    const heartbeatsUnread = onboardingReadError.value !== "";
    const candidate =
      evidence.value.find(
        (item) => item.monitor.id === onboardingCandidateId.value,
      )?.monitor ??
      evidence.value.find((item) => !item.heartbeat)?.monitor ??
      evidence.value[0]?.monitor ??
      null;
    const regionLive = await readRegion(candidate);
    if (!current()) return;
    onboardingRegionLive.value = regionLive;
    recomputeOnboarding(allowAutoOpen && !heartbeatsUnread);

    // Project error budget = mean of the monitors that have an SLO target.
    const configuredSloCount = loaded.filter((item) => item.sloConfigured).length;
    const slaUnread = loaded.some((item) => item.slaUnread);
    const budgets = cards.value.filter((c) => c.budgetLeft !== null);
    const meanBudget = budgets.length
      ? budgets.reduce((a, c) => a + (c.budgetLeft as number), 0) /
        budgets.length
      : null;
    const downCount = monitorList.filter((m) => m.status === "down").length;

    // Availability trend: mean uptime of the last 30 days vs the 30 before, taken
    // from the 90-day daily strip (oldest→newest). Only shown when both periods
    // have data.
    const meanPct = (slots: { pct: number | null }[]): number | null => {
      const v = slots.map((s) => s.pct).filter((p): p is number => p !== null);
      return v.length ? v.reduce((a, b) => a + b, 0) / v.length : null;
    };
    const cur30 = meanPct(timeline.value.slice(60));
    const prev30 = meanPct(timeline.value.slice(30, 60));
    let availTrend: Trend | undefined;
    let availSub = "rolling 30-day window";
    if (cur30 !== null && prev30 !== null) {
      const d = cur30 - prev30;
      availTrend = {
        dir: d >= 0.005 ? "pos" : d <= -0.005 ? "neg" : "flat",
        label: `${d >= 0 ? "+" : ""}${d.toFixed(2)}%`,
      };
      availSub = "vs prev 30d";
    }

    // p95 latency trend: "stable" when p95 is close to the average (tight spread),
    // else "variable"; sub reports how many checks the window covers.
    const checks = w30?.total ?? 0;
    const checksSub = checks
      ? `across ${checks} check${checks === 1 ? "" : "s"}`
      : "";
    let p95Trend: Trend | undefined;
    if (
      projectHasEvidence &&
      w30?.p95_latency_ms &&
      w30?.avg_latency_ms
    ) {
      const stable = w30.p95_latency_ms <= w30.avg_latency_ms * 1.6;
      p95Trend = {
        dir: stable ? "pos" : "flat",
        label: stable ? "stable" : "variable",
      };
    }

    kpis.value = {
      availability: projectHasEvidence ? pct(w30?.uptime_percent) : "—",
      availSub,
      availTrend,
      up: String(monitorList.filter((m) => m.status === "up").length),
      total: String(monitorList.length),
      downSub: downCount ? `${downCount} down` : "all operational",
      budget: meanBudget !== null ? `${Math.round(meanBudget)}%` : "—",
      budgetSub: budgets.length
        ? `across ${budgets.length} SLO${budgets.length > 1 ? "s" : ""}`
        : slaUnread
          ? "SLO data could not be read"
          : configuredSloCount
            ? "no measured SLO evidence"
            : "no SLO set",
      budgetMet: budgets.every((c) => c.budgetMet),
      p95:
        projectHasEvidence && w30?.p95_latency_ms
          ? `${Math.round(w30.p95_latency_ms)} ms`
          : "—",
      p95Sub: projectHasEvidence ? checksSub : "",
      p95Trend,
    };
    renderState.value = "loaded";
  } catch (error) {
    if (!current()) return;
    // iter-0232 round 4, item 13: a sentence this page or the workspace store wrote, never the
    // browser's words of a rejected request (a failed `ws.init()` threw them before).
    onboardingReadError.value = sayOf(error, "Could not verify the selected workspace.");
    recomputeOnboarding(false);
    empty.value = onboardingReadError.value;
    emptyKind.value = "error";
    renderState.value = "error";
  } finally {
    if (current()) loading.value = ws.transitionPending;
  }
}

function clearInvocation() {
  onboardingJourneyActive.value = false;
  onboardingCandidateId.value = "";
  if (route.query.onboarding || route.query.monitor) {
    const query = { ...route.query };
    delete query.onboarding;
    delete query.monitor;
    router.replace({ name: "dashboard", query });
  }
}

function closeGuide() {
  guideOpen.value = false;
  clearInvocation();
  nextTick(() => entryButton.value?.focus());
}

function dismissGuide() {
  dismissOnboarding(dismissalKey.value);
  closeGuide();
}

async function openGuide() {
  guideOpen.value = true;
  await load(true, false);
  await guide.value?.focusHeading();
}

async function chooseCandidate(id: string) {
  const generation = loadGeneration;
  onboardingCandidateId.value = id;
  onboardingJourneyActive.value = true;
  const regionLive = await readRegion(
    monitors.value.find((item) => item.id === id) ?? null,
  );
  if (generation !== loadGeneration) return;
  onboardingRegionLive.value = regionLive;
  recomputeOnboarding(false);
}

async function pollOnboarding() {
  const generation = loadGeneration;
  const candidate = onboarding.value.candidate;
  if (!guideOpen.value || !candidate?.id) return;
  // iter-0232 round 3, item 22: a refusal without a body, a 2xx without one and a rejected poll are
  // failed reads too — said in the guide, never "still waiting", never an unhandled rejection.
  const res = await api
    .GET("/api/v1/monitors/{monitorID}/heartbeats", {
      params: { path: { monitorID: candidate.id }, query: { limit: 1 } },
    })
    .catch(() => null);
  if (generation !== loadGeneration) return;
  const polled = bodyOf(res);
  if (polled === undefined) {
    onboardingReadError.value = errorMessage(
      res?.error,
      "Could not load recent heartbeats.",
    );
    recomputeOnboarding(false);
    return;
  }
  const item = evidence.value.find(
    (entry) => entry.monitor.id === candidate.id,
  );
  if (item) item.heartbeat = polled?.[0] ?? null;
  if (item?.heartbeat) {
    onboardingJourneyActive.value = true;
    await load(false, false);
    return;
  }
  const regionLive = await readRegion(candidate);
  if (generation !== loadGeneration) return;
  onboardingRegionLive.value = regionLive;
  recomputeOnboarding(false);
  schedulePolling();
}

function schedulePolling() {
  if (pollTimer) clearTimeout(pollTimer);
  if (
    !guideOpen.value ||
    !["waiting_for_result", "scheduler_unknown", "worker_unavailable"].includes(
      onboarding.value.kind,
    )
  )
    return;
  const delays = [2000, 4000, 8000, 15000];
  const delay = delays[Math.min(pollAttempt, delays.length - 1)];
  pollAttempt++;
  pollTimer = setTimeout(pollOnboarding, delay);
}

// Fill a 90-slot strip (oldest→newest) from the sparse per-day availability list.
function buildTimeline(
  days: DailyAvailability[],
): { pct: number | null; label: string }[] {
  const byDay = new Map<string, DailyAvailability>();
  for (const d of days) {
    if (d.day) byDay.set(d.day.slice(0, 10), d);
  }
  const out: { pct: number | null; label: string }[] = [];
  const today = new Date();
  for (let i = 89; i >= 0; i--) {
    const dt = utcDayBefore(today, i);
    const key = utcDayKey(dt);
    const d = byDay.get(key);
    // The key is a lookup; the label is read by a human in a tooltip, so it names its zone.
    out.push({
      pct: d && d.total ? (d.uptime_percent ?? 0) : null,
      label: utcDayLabel(isoInstant(dt)),
    });
  }
  return out;
}

onMounted(() => {
  load();
  live.connect();
});
onBeforeUnmount(() => {
  loadGeneration++;
  if (pollTimer) clearTimeout(pollTimer);
});
// The onboarding state of one workspace (iter-0223): the first-monitor journey, its candidate monitor
// (taken once from the `?onboarding=1&monitor=` link of THAT workspace), the region answer read for
// it, the poll and an open guide. The Dashboard stays mounted across a switch, so they are dropped
// at once when the organization or project changes; the guide then opens again only when the new
// workspace's own onboarding asks for it (recomputeOnboarding). The first read of a cold workspace
// (nothing was selected before) is not a switch: the journey of the link survives it.
function resetWorkspaceOnboarding() {
  guideOpen.value = false;
  onboardingJourneyActive.value = false;
  onboardingCandidateId.value = "";
  onboardingRegionLive.value = undefined;
  pollAttempt = 0;
  if (pollTimer) clearTimeout(pollTimer);
  pollTimer = undefined;
}
// The onboarding state belongs to the last SETTLED workspace. A forced re-read (`ws.init(true)`, which
// the guide's entry button runs) clears the project while it is pending and then publishes the same
// organization and project again: comparing with that pending in-between value would close the guide
// the user has just opened. So only a workspace that has settled — no transition pending — and differs
// from the previous settled one is a switch.
// Review 1: no organization at all (the last one deleted) is a settled workspace too, so leaving A
// for it drops A's state. A Dashboard mounted while a switch is in flight from a loaded workspace
// knows the organization it is leaving (the store keeps it committed until the switch publishes),
// but not its project (cleared while pending): `null` compares the organization only, so a failed
// switch that restores A keeps A's journey and a switch to B drops it.
let settledOrg = ws.transitionPending ? (ws.loaded ? ws.orgId : "") : ws.orgId;
let settledProject: string | null = ws.transitionPending ? null : ws.projectId;
watch(
  () => [ws.orgId, ws.projectId, ws.transitionPending] as const,
  ([org, project, pending]) => {
    if (!pending) {
      if (
        settledOrg &&
        (org !== settledOrg || (settledProject !== null && project !== settledProject))
      )
        resetWorkspaceOnboarding();
      settledOrg = org;
      settledProject = project;
    }
    load();
  },
);
watch(
  () => [
    guideOpen.value,
    onboarding.value.kind,
    onboarding.value.candidate?.id,
  ],
  () => {
    pollAttempt = 0;
    schedulePolling();
  },
);

// Patch cards live as SSE status events arrive.
watch(
  () => live.statuses,
  (map) => {
    let up = 0;
    for (const c of cards.value) {
      const s = map[c.monitor.id ?? ""];
      if (s) {
        c.monitor = { ...c.monitor, status: s.status as Monitor["status"] };
        if (s.latency_ms && c.monitor.type !== "push")
          c.latency = `${Math.round(s.latency_ms)} ms`;
      }
      if (c.monitor.status === "up") up++;
    }
    if (cards.value.length) kpis.value.up = String(up);
  },
  { deep: true },
);
</script>

<template>
  <AppShell
    active="dashboard"
    :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Dashboard' }]"
  >
    <template #actions>
      <button
        v-if="!guideOpen"
        ref="entryButton"
        type="button"
        class="flex h-[34px] items-center rounded-sm border border-border bg-surface px-[13px] text-[13px] font-medium text-ink-2 hover:border-border-strong hover:text-ink"
        data-testid="onboarding-entry"
        @click="openGuide"
      >
        Get started
      </button>
      <RouterLink
        v-if="!!ws.projectId && session.canProjectWrite(ws.orgId, ws.projectId)"
        :to="{ name: 'monitor-new' }"
        class="flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
      >
        <svg
          viewBox="0 0 24 24"
          class="h-[15px] w-[15px]"
          fill="none"
          stroke="currentColor"
          stroke-width="2.2"
        >
          <path d="M12 5v14M5 12h14" />
        </svg>
        New monitor
      </RouterLink>
    </template>

    <div class="mx-auto max-w-[1180px] px-[22px] pb-16 pt-[26px]">
      <div class="mb-[22px]">
        <h1 class="text-[21px] font-semibold tracking-tight">
          {{ ws.projectName || "Dashboard" }}
        </h1>
        <p class="mt-[3px] text-[13px] text-ink-2">
          <span v-if="loading">Loading…</span>
          <span v-else>{{ cards.length }} monitors · {{ ws.orgName }}</span>
        </p>
      </div>

      <OnboardingGuide
        v-if="guideOpen"
        ref="guide"
        :snapshot="onboarding"
        :monitors="monitors"
        :org-name="ws.orgName"
        :project-name="ws.projectName"
        @close="closeGuide"
        @dismiss="dismissGuide"
        @retry="load(true, false)"
        @create-org="ui.openCreate('org')"
        @create-project="ui.openCreate('project')"
        @choose-monitor="chooseCandidate"
      />

      <div
        v-if="renderState === 'loading' && !guideOpen"
        data-testid="dashboard-loading"
        role="status"
        aria-label="Loading dashboard"
        class="space-y-4 py-8"
      >
        <div class="rounded border border-border bg-surface p-5 shadow-card">
          <p class="text-[13px] font-medium text-ink-2">Loading…</p>
          <div class="mt-4 grid grid-cols-4 gap-3 max-[900px]:grid-cols-2">
            <div
              v-for="label in ['Availability · 30d', 'Monitors up', 'Error budget · 30d', 'P95 latency · 30d']"
              :key="label"
              class="rounded border border-border bg-inset p-4"
            >
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2">{{ label }}</span>
              <span class="mt-3 block font-mono text-[26px] leading-none text-ink-2">—</span>
            </div>
          </div>
        </div>
        <div
          data-testid="availability-loading"
          role="img"
          aria-label="Loading 90-day project availability"
          class="rounded border border-border bg-surface px-[18px] py-[17px] shadow-card"
        >
          <div class="h-[38px] animate-pulse rounded bg-inset"></div>
          <p class="mt-3 text-[12px] text-ink-2">Loading availability…</p>
        </div>
      </div>

      <div
        v-if="(renderState === 'error' || renderState === 'empty') && !guideOpen"
        :data-testid="renderState === 'error' ? 'dashboard-error' : 'dashboard-empty'"
        :role="renderState === 'error' ? 'alert' : undefined"
        class="grid place-items-center py-16"
      >
        <div class="max-w-[480px] text-center">
          <div
            class="mx-auto mb-[18px] grid h-14 w-14 place-items-center rounded-[14px] bg-accent-weak text-accent"
          >
            <svg
              v-if="emptyKind === 'org'"
              viewBox="0 0 24 24"
              class="h-[26px] w-[26px]"
              fill="none"
              stroke="currentColor"
              stroke-width="1.8"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <path d="M3 21h18" />
              <path d="M5 21V7l7-4 7 4v14" />
              <path d="M9 21v-6h6v6" />
              <path d="M9 9h.01M15 9h.01M9 12h.01M15 12h.01" />
            </svg>
            <svg
              v-else-if="emptyKind === 'project'"
              viewBox="0 0 24 24"
              class="h-[26px] w-[26px]"
              fill="none"
              stroke="currentColor"
              stroke-width="1.8"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <path
                d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"
              />
            </svg>
            <svg
              v-else-if="emptyKind === 'monitor'"
              viewBox="0 0 24 24"
              class="h-[26px] w-[26px]"
              fill="none"
              stroke="currentColor"
              stroke-width="1.8"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <path d="M3 12h4l2 6 4-14 2 8h6" />
            </svg>
            <svg
              v-else
              viewBox="0 0 24 24"
              class="h-[26px] w-[26px]"
              fill="none"
              stroke="currentColor"
              stroke-width="1.8"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <circle cx="12" cy="12" r="9" />
              <path d="M12 8v4M12 16h.01" />
            </svg>
          </div>
          <h2 class="mb-[6px] text-[19px] font-semibold tracking-tight">
            {{ renderState === "error" ? "Dashboard data unavailable" : emptyTitle }}
          </h2>
          <p class="mb-5 text-[13.5px] text-ink-2">{{ empty }}</p>

          <button
            v-if="renderState === 'error'"
            type="button"
            data-testid="dashboard-retry"
            class="inline-flex h-[34px] items-center rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
            @click="load(true, false)"
          >
            Retry
          </button>
          <button
            v-else-if="emptyKind === 'org' && session.isGlobalAdmin"
            type="button"
            class="inline-flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
            @click="ui.openCreate('org')"
          >
            <svg
              viewBox="0 0 24 24"
              class="h-[15px] w-[15px]"
              fill="none"
              stroke="currentColor"
              stroke-width="2.2"
            >
              <path d="M12 5v14M5 12h14" />
            </svg>
            New organization
          </button>
          <button
            v-else-if="emptyKind === 'project' && canManageOrg"
            type="button"
            class="inline-flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
            @click="ui.openCreate('project')"
          >
            <svg
              viewBox="0 0 24 24"
              class="h-[15px] w-[15px]"
              fill="none"
              stroke="currentColor"
              stroke-width="2.2"
            >
              <path d="M12 5v14M5 12h14" />
            </svg>
            New project
          </button>
          <RouterLink
            v-else-if="
              emptyKind === 'monitor' &&
              session.canProjectWrite(ws.orgId, ws.projectId)
            "
            :to="{ name: 'monitor-new' }"
            class="inline-flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2"
          >
            <svg
              viewBox="0 0 24 24"
              class="h-[15px] w-[15px]"
              fill="none"
              stroke="currentColor"
              stroke-width="2.2"
            >
              <path d="M12 5v14M5 12h14" />
            </svg>
            New monitor
          </RouterLink>
          <p v-else-if="emptyKind === 'org'" class="text-[12.5px] text-ink-2">
            Ask a global admin to create an organization.
          </p>
          <p
            v-else-if="emptyKind === 'project'"
            class="text-[12.5px] text-ink-2"
          >
            Ask an org admin to create a project in {{ ws.orgName }}.
          </p>
          <p
            v-else-if="emptyKind === 'monitor'"
            class="text-[12.5px] text-ink-2"
          >
            Ask an editor or admin to create the first monitor.
          </p>
        </div>
      </div>

      <template v-else-if="renderState === 'loaded'">
        <!-- hero: KPIs as individual rounded cards + a 90-day availability card -->
        <div class="mb-6 flex flex-col gap-3">
          <div class="grid grid-cols-4 gap-3 max-[900px]:grid-cols-2">
            <Kpi
              label="Availability · 30d"
              :value="kpis.availability"
              :sub="kpis.availSub"
              :trend="kpis.availTrend"
            />
            <Kpi
              label="Monitors up"
              :value="kpis.up"
              :unit="' / ' + kpis.total"
              :sub="kpis.downSub"
            />
            <Kpi
              label="Error budget · 30d"
              :value="kpis.budget"
              :sub="kpis.budgetSub"
            />
            <Kpi
              label="P95 latency · 30d"
              :value="kpis.p95"
              :sub="kpis.p95Sub"
              :trend="kpis.p95Trend"
            />
          </div>
          <div
            class="rounded border border-border bg-surface px-[18px] pb-[17px] pt-[15px] shadow-card"
          >
            <div class="mb-[10px] flex items-baseline gap-[10px]">
              <span
                class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2"
                >Project availability · 90 days</span
              >
              <span
                data-testid="timeline-uptime"
                class="ml-auto font-mono text-[12px] text-ink-2"
                >{{ timelineUptime }}</span
              >
            </div>
            <svg
              data-testid="availability-strip"
              :viewBox="`0 0 ${timeline.length} 10`"
              preserveAspectRatio="none"
              :style="{ height: '38px', width: '100%', display: 'block' }"
              role="img"
              aria-label="90-day project availability; No data / UNKNOWN buckets are neutral and not measured"
            >
              <rect
                v-for="(d, i) in timeline"
                :key="i"
                :x="i + 0.13"
                y="0"
                :width="0.74"
                height="10"
                rx="0.2"
                ry="0.7"
                :data-state="d.pct === null ? 'no-data' : undefined"
                :style="{ fill: dayFill(d.pct) }"
              >
                <title>
                  {{
                    d.pct === null
                      ? d.label + " · no data"
                      : d.label + " · " + d.pct.toFixed(2) + "%"
                  }}
                </title>
              </rect>
            </svg>
            <div class="mt-[10px] flex gap-4 text-[12px] text-ink-2">
              <span class="inline-flex items-center gap-[6px]"
                ><i class="inline-block h-2 w-2 rounded-[2px] bg-up"></i>
                Operational</span
              >
              <span class="inline-flex items-center gap-[6px]"
                ><i class="inline-block h-2 w-2 rounded-[2px] bg-degraded"></i>
                Degraded</span
              >
              <span class="inline-flex items-center gap-[6px]"
                ><i class="inline-block h-2 w-2 rounded-[2px] bg-down"></i>
                Down</span
              >
              <span
                data-testid="availability-no-data-legend"
                class="inline-flex items-center gap-[6px]"
              >
                <i class="inline-block h-2 w-2 rounded-[2px] bg-inset"></i>
                No data / UNKNOWN
              </span>
              <span class="ml-auto font-mono text-[11px]"
                >90 days ago → today</span
              >
            </div>
          </div>
        </div>

        <div class="grid grid-cols-[repeat(auto-fill,minmax(320px,1fr))] gap-3">
          <MonitorCard
            v-for="c in cards"
            :key="c.monitor.id"
            :monitor="c.monitor"
            :uptime="c.uptime"
            :latency="c.latency"
            :segments="c.segments"
            :spark="c.spark"
            :budget-left="c.budgetLeft"
            :budget-met="c.budgetMet"
          />
        </div>
      </template>
    </div>
  </AppShell>
</template>
