import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import MonitorDetailView from "@/views/MonitorDetailView.vue";

// iter-0223 review 2, finding 2: a failed primary read (the monitor, its SLA, its checks) left the page
// with no error surface. Round 1 ended the loading, so the cards then rendered their EMPTY states as if
// they were data: "No checks recorded yet.", "timeout s", an empty 90-day strip. A failed primary read
// now shows an explicit error block and no metric or checks card; the error belongs to the load that
// set it and goes away with a new load, another monitor id or another workspace.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
// A REACTIVE route, so a navigation to another monitor can be expressed.
const routeHolder = vi.hoisted(() => ({ value: null as null | { params: { id: string }; query: Record<string, string> } }));
vi.mock("vue-router", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useRoute: () => {
      if (!routeHolder.value) routeHolder.value = reactive({ params: { id: "mon1" }, query: {} });
      return routeHolder.value;
    },
    useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
    RouterLink: { props: ["to"], template: "<a><slot /></a>" },
  };
});
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, canOrgWrite: () => true }),
}));
vi.mock("@/stores/live", () => ({
  useLive: () => ({ connect: () => {}, statuses: {} as Record<string, string> }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => Promise.resolve(),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
          transitionPending: false,
          transitionError: "",
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
const ws = () => wsHolder.value as Obj;

const MONITOR = "/api/v1/monitors/{monitorID}";
const SLA = "/api/v1/monitors/{monitorID}/sla";
const HEARTBEATS = "/api/v1/monitors/{monitorID}/heartbeats";
const ok = (data: unknown) => ({ data, error: undefined });
const monitorFixture = (id: string) => ({
  id,
  project_id: "pA",
  name: `monitor-${id}`,
  type: "http",
  target: "https://example.test/",
  status: "up",
  enabled: true,
  interval_seconds: 60,
  timeout_seconds: 10,
  retries: 0,
  management: { source: "ui" },
});

// How each primary read answers, per monitor id: "ok", a transport rejection, an error answer, or held.
type Mode = "ok" | "reject" | "404" | "500" | "hold";
let modes: Record<string, Mode> = {};
let held: Array<{ path: string; id: string; resolve: (v: unknown) => void; reject: (e: unknown) => void }> = [];

function respond(path: string, id: string): Promise<unknown> {
  const mode = modes[`${path} ${id}`] ?? "ok";
  if (mode === "reject") return Promise.reject(new TypeError("Failed to fetch"));
  if (mode === "404") return Promise.resolve({ data: undefined, error: { error: "not found" }, response: { status: 404 } });
  if (mode === "500") return Promise.resolve({ data: undefined, error: { error: "internal" }, response: { status: 500 } });
  if (mode === "hold") return new Promise((resolve, reject) => held.push({ path, id, resolve, reject }));
  if (path === MONITOR) return Promise.resolve(ok(monitorFixture(id)));
  if (path === SLA) return Promise.resolve(ok({ windows: [{ window: "24h", total: 10, up: 10, uptime_percent: 100 }] }));
  if (path === HEARTBEATS) return Promise.resolve(ok([]));
  return Promise.resolve(ok([]));
}

async function mountView() {
  const wrapper = mount(MonitorDetailView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}

const errorBlock = (w: ReturnType<typeof mount>) => w.find('[data-testid="monitor-load-error"]');
/** Every card that shows a measured number or the checks, by its heading. */
function dataCards(w: ReturnType<typeof mount>) {
  const t = w.text();
  return {
    sla: w.findAll(".tnum").length > 0,
    responseTime: t.includes("Response time"),
    availability: t.includes("Availability · 90 days"),
    recentChecks: t.includes("Recent checks"),
  };
}
const noDataCards = { sla: false, responseTime: false, availability: false, recentChecks: false };
const allDataCards = { sla: true, responseTime: true, availability: true, recentChecks: true };
function expectNoPlaceholders(w: ReturnType<typeof mount>) {
  expect(w.text()).not.toContain("No checks recorded yet.");
  expect(w.text()).not.toMatch(/timeout\s+s/);
}

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  wsHolder.value = null;
  routeHolder.value = null;
  modes = {};
  held = [];
  apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) =>
    respond(path, opts?.params?.path?.monitorID ?? opts?.params?.path?.projectID ?? ""),
  );
});

describe("a monitor page whose primary read fails (review 2, finding 2)", () => {
  it("a transport error on the monitor read shows the error block and no metric or checks card", async () => {
    modes[`${MONITOR} mon1`] = "reject";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);
    expect(errorBlock(w).text()).toBe("Could not load the monitor.");
    // Round 1's guarantee, in the form this finding allows: the failed read ends the loading.
    expect(w.find('[data-testid="monitor-loading"]').exists(), "a failed read must end the loading").toBe(false);
    expect(dataCards(w)).toEqual(noDataCards);
    expectNoPlaceholders(w);
  });

  it("a monitor that does not answer (404) says so, and shows no metric or checks card", async () => {
    modes[`${MONITOR} mon1`] = "404";
    const w = await mountView();
    expect(errorBlock(w).text()).toBe("This monitor does not exist, or you cannot see it.");
    expect(dataCards(w)).toEqual(noDataCards);
    expectNoPlaceholders(w);
  });

  it("a server error on the monitor read shows the error block", async () => {
    modes[`${MONITOR} mon1`] = "500";
    const w = await mountView();
    expect(errorBlock(w).text()).toBe("Could not load the monitor.");
    expect(dataCards(w)).toEqual(noDataCards);
    expectNoPlaceholders(w);
  });

  it("a failed SLA read keeps the monitor's header and shows the error instead of the measured cards", async () => {
    modes[`${SLA} mon1`] = "500";
    const w = await mountView();
    expect(w.text()).toContain("monitor-mon1");
    expect(errorBlock(w).text()).toBe("Could not load this monitor's SLA.");
    expect(dataCards(w)).toEqual(noDataCards);
    expect(w.text()).not.toContain("No checks recorded yet.");
  });

  it("a failed checks read (a transport error) keeps the header and shows the error instead of the measured cards", async () => {
    modes[`${HEARTBEATS} mon1`] = "reject";
    const w = await mountView();
    expect(w.text()).toContain("monitor-mon1");
    expect(errorBlock(w).text()).toBe("Could not load this monitor's recent checks.");
    expect(dataCards(w)).toEqual(noDataCards);
    expect(w.text()).not.toContain("No checks recorded yet.");
  });

  it("an SLA and a checks read that both fail are named together", async () => {
    modes[`${SLA} mon1`] = "reject";
    modes[`${HEARTBEATS} mon1`] = "500";
    const w = await mountView();
    expect(errorBlock(w).text()).toBe("Could not load this monitor's SLA and recent checks.");
    expect(dataCards(w)).toEqual(noDataCards);
  });

  it("a successful load shows every card and no error block", async () => {
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(false);
    expect(dataCards(w)).toEqual(allDataCards);
    expect(w.text()).toContain("No checks recorded yet.");
  });

  it("no metric or checks card is shown while the monitor has not loaded yet", async () => {
    modes[`${MONITOR} mon1`] = "hold";
    const w = await mountView();
    expect(held).toHaveLength(1);
    expect(dataCards(w)).toEqual(noDataCards);
    expectNoPlaceholders(w);
    held[0].resolve(ok(monitorFixture("mon1")));
    await flushPromises();
    expect(dataCards(w)).toEqual(allDataCards);
  });
});

describe("the error goes away with the load it belongs to", () => {
  it("a successful reload clears the error and shows the cards", async () => {
    modes[`${MONITOR} mon1`] = "reject";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);

    // The workspace answers a transition error and recovers: the page reloads the same monitor.
    delete modes[`${MONITOR} mon1`];
    ws().transitionError = "the switch failed";
    await nextTick();
    await flushPromises();
    expect(errorBlock(w).exists()).toBe(false);
    expect(dataCards(w)).toEqual(allDataCards);
  });

  it("a new load clears the error before it answers", async () => {
    modes[`${SLA} mon1`] = "500";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);

    modes[`${MONITOR} mon1`] = "hold";
    ws().transitionError = "again";
    await nextTick();
    await flushPromises();
    expect(held).toHaveLength(1);
    expect(errorBlock(w).exists(), "a load in flight must not show the previous load's error").toBe(false);
  });

  it("a route change to another monitor clears the error", async () => {
    modes[`${MONITOR} mon1`] = "reject";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);

    modes[`${MONITOR} mon2`] = "hold";
    routeHolder.value!.params.id = "mon2";
    await nextTick();
    await flushPromises();
    expect(errorBlock(w).exists(), "another monitor must not show mon1's error").toBe(false);
    expect(dataCards(w)).toEqual(noDataCards);

    held[0].resolve(ok(monitorFixture("mon2")));
    await flushPromises();
    expect(w.text()).toContain("monitor-mon2");
    expect(errorBlock(w).exists()).toBe(false);
    expect(dataCards(w)).toEqual(allDataCards);
  });

  it("a tenant change clears the error", async () => {
    modes[`${HEARTBEATS} mon1`] = "500";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);

    modes[`${MONITOR} mon1`] = "hold";
    Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Beta", projectName: "beta", projects: [{ id: "pB", name: "beta" }] });
    await nextTick();
    expect(errorBlock(w).exists(), "the previous workspace's error must go at the switch").toBe(false);
    await flushPromises();
    expect(errorBlock(w).exists()).toBe(false);
  });

  it("a switch that begins clears the error", async () => {
    modes[`${MONITOR} mon1`] = "reject";
    const w = await mountView();
    expect(errorBlock(w).exists()).toBe(true);

    ws().transitionPending = true;
    await nextTick();
    await flushPromises();
    expect(errorBlock(w).exists()).toBe(false);
  });

  it("an older load that fails after a newer one started sets no error", async () => {
    modes[`${MONITOR} mon1`] = "hold";
    const w = await mountView();
    modes[`${MONITOR} mon2`] = "hold";
    routeHolder.value!.params.id = "mon2";
    await nextTick();
    await flushPromises();
    expect(held).toHaveLength(2);
    const [older, newer] = held;

    older.reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(errorBlock(w).exists(), "the older load's failure belongs to no screen").toBe(false);

    newer.resolve(ok(monitorFixture("mon2")));
    await flushPromises();
    expect(errorBlock(w).exists()).toBe(false);
    expect(dataCards(w)).toEqual(allDataCards);
  });
});
