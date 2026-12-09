import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import DashboardView from "@/views/DashboardView.vue";

// iter-0232 round 3, item 22: the Dashboard's per-monitor reads and the onboarding guide's reads.
//
// - `loadMonitorExtras` read the heartbeats and the monitor SLA as `hbRes.data ?? []` and
//   `slaRes.data?.windows`: a refusal without a body (openapi-fetch gives no `error` for it) or a 2xx
//   without a body was "no result yet" — the new-project guide opened over a live project, saying it
//   waits for a first result — and "no SLO" — the error-budget KPI said "no SLO set" of monitors that
//   have targets. A rejected request rejected the whole Dashboard read, and the error panel showed the
//   browser's words ("Failed to fetch").
// - `pollOnboarding` judged its heartbeats read by `.error` alone, and a rejected poll was an unhandled
//   rejection. `chooseCandidate` and `readRegion` let a rejected regions read escape the same way.
//
// A refused read now says it could not be read — in the guide's own failure state when the guide is
// open — and is never taken for an empty answer; a refused read never opens the guide by itself.

const apiMock = vi.hoisted(() => ({ GET: vi.fn() }));
const ws = reactive({
  orgs: [{ id: "o1", name: "Acme" }],
  projects: [{ id: "p1", name: "Payments" }],
  orgId: "o1",
  projectId: "p1",
  orgName: "Acme",
  projectName: "Payments",
  loaded: true,
  transitionPending: false,
  transitionError: "",
  init: () => Promise.resolve(),
});
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => ws }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ user: { id: "u1" }, isGlobalAdmin: true, isOrgAdmin: () => true, canProjectWrite: () => true }),
}));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ openCreate: vi.fn() }) }));
vi.mock("@/stores/live", () => ({ useLive: () => ({ connect: vi.fn(), statuses: {} }) }));
vi.mock("@/components/AppShell.vue", () => ({ default: { template: "<main><slot name=\"actions\" /><slot /></main>" } }));
vi.mock("@/components/Kpi.vue", () => ({
  default: { props: ["label", "value", "unit", "sub"], template: '<div data-testid="kpi"><span data-testid="kpi-label">{{ label }}</span><span data-testid="kpi-sub">{{ sub }}</span></div>' },
}));
vi.mock("@/components/MonitorCard.vue", () => ({ default: { props: ["monitor"], template: '<div data-testid="monitor-card" />' } }));

const OLD = "2026-01-01T00:00:00Z";
const M1 = { id: "m1", project_id: "p1", name: "Checkout API", type: "http", region: "core", status: "up", enabled: true, created_at: OLD };
const M2 = { id: "m2", project_id: "p1", name: "Search API", type: "http", region: "core", status: "up", enabled: true, created_at: OLD };
const HEARTBEAT = { monitor_id: "m1", ts: "2026-12-01T09:01:00Z", up: true, latency_ms: 184 };
// A monitor whose SLO target is set; its window has no evidence yet, so no budget is computed.
const SLA_WITH_TARGET = { windows: [{ window: "30d", total: 0, up: 0, objective: 99.9 }] };

type Answer = () => Promise<unknown>;
const ok = (data: unknown): Answer => () => Promise.resolve({ data, response: { ok: true, status: 200 } });
const REFUSALS: [string, Answer][] = [
  ["a 500 without a body", () => Promise.resolve({ error: undefined, response: { ok: false, status: 500 } })],
  ["an empty 502", () => Promise.resolve({ error: "", response: { ok: false, status: 502 } })],
  ["a 200 without a body", () => Promise.resolve({ data: undefined, response: { ok: true, status: 200 } })],
  ["a rejected request", () => Promise.reject(new TypeError("Failed to fetch"))],
];

const HEARTBEATS = "/api/v1/monitors/{monitorID}/heartbeats";
const MON_SLA = "/api/v1/monitors/{monitorID}/sla";
const REGIONS = "/api/v1/regions";
type Routes = Record<string, Answer | ((opts: { params?: { path?: { monitorID?: string } } }) => Promise<unknown>)>;
function serve(over: Routes = {}, monitors = [M1]) {
  const base: Routes = {
    "/api/v1/projects/{projectID}/monitors": ok(monitors),
    "/api/v1/projects/{projectID}/sla": ok({ windows: [] }),
    "/api/v1/projects/{projectID}/availability": ok([]),
    [HEARTBEATS]: ok([HEARTBEAT]),
    [MON_SLA]: ok(SLA_WITH_TARGET),
    [REGIONS]: ok({ regions: [{ name: "core", live: true }] }),
  };
  const routes = { ...base, ...over };
  apiMock.GET.mockReset().mockImplementation((path: string, opts: never) => (routes[path] ?? ok([]))(opts));
}

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
let w: VueWrapper | null = null;
beforeEach(() => {
  localStorage.clear();
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
  vi.useRealTimers();
});

async function settle() {
  for (let i = 0; i < 3; i++) {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
  }
}
async function mountDashboard() {
  w = mount(DashboardView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await settle();
  return w;
}
const guide = () => w!.find('[data-testid="onboarding-guide"]');
const budgetSub = () => w!.findAll('[data-testid="kpi"]').find((k) => k.text().includes("Error budget"))?.find('[data-testid="kpi-sub"]').text();

describe("Dashboard loadMonitorExtras: a refused heartbeats read (iter-0232 round 3, item 22)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`${name}: no guide over a live project, no browser words, no unhandled rejection`, async () => {
      // m1 has its result; m2's heartbeats cannot be read.
      serve({ [HEARTBEATS]: (opts) => (opts.params?.path?.monitorID === "m2" ? answer() : ok([HEARTBEAT])()) }, [M1, M2]);
      await mountDashboard();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(guide().exists(), "the guide does not open over a live project").toBe(false);
      expect(w!.text()).not.toContain("Failed to fetch");
      expect(w!.findAll('[data-testid="monitor-card"]'), "the project is shown").toHaveLength(2);
    });

    it(`${name}, every monitor's read: the guide does not open by itself to wait for a first result`, async () => {
      serve({ [HEARTBEATS]: answer });
      await mountDashboard();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(guide().exists(), "a refused read opens no guide").toBe(false);
      expect(w!.text()).not.toContain("Failed to fetch");
      // Opened by hand, the guide says the read failed — not that it waits for a first result.
      await w!.get('[data-testid="onboarding-entry"]').trigger("click");
      await settle();
      expect(guide().text()).toContain("Could not load recent heartbeats.");
      expect(guide().text()).not.toContain("Waiting");
    });
  }
});

describe("Dashboard loadMonitorExtras: a refused monitor SLA read (iter-0232 round 3, item 22)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`${name}: never "no SLO set", no browser words, no unhandled rejection`, async () => {
      serve({ [MON_SLA]: answer });
      await mountDashboard();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).not.toContain("Failed to fetch");
      expect(budgetSub(), "not a claim that no target is set").not.toBe("no SLO set");
      expect(budgetSub()).toBe("SLO data could not be read");
    });
  }

  it("a read that answers with a target and no evidence says so, as before", async () => {
    serve();
    await mountDashboard();
    expect(budgetSub()).toBe("no measured SLO evidence");
  });

  it("a read that answers no target says no SLO set, as before", async () => {
    serve({ [MON_SLA]: ok({ windows: [{ window: "30d", total: 0, up: 0 }] }) });
    await mountDashboard();
    expect(budgetSub()).toBe("no SLO set");
  });
});

describe("Dashboard readRegion: a refused regions read (iter-0232 round 3, item 22)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`${name}: the Dashboard loads, no browser words, no unhandled rejection`, async () => {
      // A monitor without a result: the region is read for the guide's candidate.
      serve({ [HEARTBEATS]: ok([]), [REGIONS]: answer });
      await mountDashboard();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).not.toContain("Failed to fetch");
      expect(w!.find('[data-testid="dashboard-error"]').exists(), "not a failed Dashboard").toBe(false);
      expect(w!.findAll('[data-testid="monitor-card"]')).toHaveLength(1);
    });
  }
});

describe("Dashboard chooseCandidate: a refused regions read (iter-0232 round 3, item 22)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`${name}: no browser words, no unhandled rejection, never "no worker"`, async () => {
      let regionCalls = 0;
      // Monitors created just now: the guide waits for their first result and offers the choice.
      const now = new Date().toISOString();
      serve(
        { [HEARTBEATS]: ok([]), [REGIONS]: () => (++regionCalls === 1 ? ok({ regions: [{ name: "core", live: true }] })() : answer()) },
        [{ ...M1, created_at: now }, { ...M2, created_at: now }],
      );
      await mountDashboard();
      expect(guide().exists(), "a project waiting for its first result opens the guide").toBe(true);
      await guide().get("select").setValue("m2");
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).not.toContain("Failed to fetch");
      expect(guide().text()).not.toContain("No worker");
    });
  }
});

describe("Dashboard pollOnboarding: a refused heartbeats poll (iter-0232 round 3, item 22)", () => {
  for (const [name, answer] of REFUSALS) {
    it(`${name}: the guide says the read failed, no browser words, no unhandled rejection`, async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      let polls = 0;
      serve({ [HEARTBEATS]: () => (++polls === 1 ? ok([])() : answer()) });
      w = mount(DashboardView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
      await vi.advanceTimersByTimeAsync(0);
      await flushPromises();
      expect(guide().exists(), "a project waiting for its first result opens the guide").toBe(true);
      await vi.advanceTimersByTimeAsync(2_000);
      await flushPromises();
      expect(polls, "the poll read").toBe(2);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(w!.text()).not.toContain("Failed to fetch");
      expect(guide().text()).toContain("Could not load recent heartbeats.");
    });
  }
});
