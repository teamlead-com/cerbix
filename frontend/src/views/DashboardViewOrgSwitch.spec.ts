import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

import DashboardView from "@/views/DashboardView.vue";

// iter-0223: the Dashboard stays MOUNTED across a switch — it is where AppShell navigates after one,
// and a switch made on the Dashboard keeps the same route. Its reads were already generation-guarded
// (DashboardOnboarding.spec.ts pins a delayed project A load); what is pinned here is the onboarding
// state held for the previous workspace: the first-monitor journey (its candidate monitor, taken from
// A's `?onboarding=1&monitor=` link) and an open guide are A's, and they are dropped on a switch, so
// B's Dashboard is not covered by a "first result" panel about B's monitors or by A's open guide.

const apiMock = vi.hoisted(() => ({ GET: vi.fn() }));
const routerMock = vi.hoisted(() => ({ replace: vi.fn(), push: vi.fn() }));
const routeMock = vi.hoisted(() => ({ query: {} as Record<string, string> }));
const workspaceMock = vi.hoisted(() => ({
  orgs: [] as { id: string; name: string }[],
  projects: [] as { id: string; name: string }[],
  orgId: "",
  projectId: "",
  orgName: "",
  projectName: "",
  transitionPending: false,
  transitionError: "",
  init: vi.fn(() => Promise.resolve()),
}));
const ws = reactive(workspaceMock);

vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => routeMock,
  useRouter: () => routerMock,
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => ws }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ user: { id: "u1" }, isGlobalAdmin: true, isOrgAdmin: () => true, canProjectWrite: () => true }),
}));
vi.mock("@/stores/ui", () => ({ useUi: () => ({ openCreate: vi.fn() }) }));
vi.mock("@/stores/live", () => ({ useLive: () => ({ connect: vi.fn(), statuses: {} }) }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { template: '<main><div data-testid="shell-actions"><slot name="actions" /></div><slot /></main>' },
}));
vi.mock("@/components/Kpi.vue", () => ({ default: { props: ["label", "value"], template: '<div data-testid="kpi">{{ value }}</div>' } }));
vi.mock("@/components/MonitorCard.vue", () => ({
  default: { props: ["monitor"], template: '<div data-testid="monitor-card">{{ monitor.name }}</div>' },
}));

const monitor = (id: string, project: string, name: string) => ({
  id,
  project_id: project,
  name,
  type: "http",
  region: "core",
  status: "up",
  enabled: true,
  interval_seconds: 60,
  timeout_seconds: 10,
  created_at: new Date().toISOString(),
});
// Project pA: one monitor that has not produced its first result yet. Project pB: one monitor with
// a result, i.e. a complete, ordinary Dashboard.
function answer(path: string, opts?: { params?: { path?: Record<string, string> } }) {
  const p = opts?.params?.path ?? {};
  if (path === "/api/v1/projects/{projectID}/monitors") {
    return { data: p.projectID === "pA" ? [monitor("mA", "pA", "alpha-api")] : [monitor("mB", "pB", "bravo-api")] };
  }
  if (path === "/api/v1/projects/{projectID}/availability") return { data: [] };
  if (path === "/api/v1/projects/{projectID}/sla") return { data: { windows: [] } };
  if (path === "/api/v1/monitors/{monitorID}/heartbeats") {
    return { data: p.monitorID === "mB" ? [{ monitor_id: "mB", ts: new Date().toISOString(), up: true, latency_ms: 90 }] : [] };
  }
  if (path === "/api/v1/monitors/{monitorID}/sla") return { data: { windows: [] } };
  if (path === "/api/v1/regions") return { data: { regions: [{ name: "core", live: true }] } };
  return { data: [] };
}

function setA() {
  Object.assign(ws, {
    orgs: [{ id: "oA", name: "Acme" }, { id: "oB", name: "Bravo" }],
    projects: [{ id: "pA", name: "alpha" }],
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
    transitionPending: false,
    transitionError: "",
  });
}
/** ws.selectOrg: the project is cleared while B's projects are read, then B is published in one patch. */
async function switchOrg() {
  Object.assign(ws, { projectId: "", projects: [], transitionPending: true });
  await flushPromises();
  Object.assign(ws, { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", projects: [{ id: "pB", name: "beta" }], transitionPending: false });
  await flushPromises();
}
const mountView = async () => {
  const w = mount(DashboardView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
};

beforeEach(() => {
  localStorage.clear();
  apiMock.GET.mockReset().mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => Promise.resolve(answer(path, opts)));
  routerMock.replace.mockReset();
  routerMock.push.mockReset();
  routeMock.query = {};
  setA();
  workspaceMock.init.mockReset().mockResolvedValue(undefined);
});

describe("DashboardView onboarding state across an organization switch (iter-0223)", () => {
  it("A's first-monitor journey does not cover B's Dashboard with a first-result panel", async () => {
    routeMock.query = { onboarding: "1", monitor: "mA" };
    const w = await mountView();
    expect(w.find('[data-testid="onboarding-guide"]').exists(), "A's journey waits for mA").toBe(true);
    expect(w.text()).toContain("alpha-api");

    routeMock.query = {}; // AppShell navigates to the bare dashboard
    await switchOrg();
    expect(w.find('[data-testid="onboarding-guide"]').exists(), "no journey of A on B").toBe(false);
    expect(w.findAll('[data-testid="monitor-card"]').map((c) => c.text())).toEqual(["bravo-api"]);
    expect(w.text()).not.toContain("alpha-api");
  });

  it("a guide opened on A is closed by the switch when B's Dashboard does not need it", async () => {
    // A is complete too here: its monitor has a result.
    apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => {
      if (path === "/api/v1/monitors/{monitorID}/heartbeats")
        return Promise.resolve({ data: [{ monitor_id: opts?.params?.path?.monitorID, ts: new Date().toISOString(), up: true, latency_ms: 80 }] });
      return Promise.resolve(answer(path, opts));
    });
    const w = await mountView();
    expect(w.find('[data-testid="onboarding-guide"]').exists()).toBe(false);
    await w.get('[data-testid="onboarding-entry"]').trigger("click");
    await flushPromises();
    expect(w.find('[data-testid="onboarding-guide"]').exists()).toBe(true);

    await switchOrg();
    expect(w.find('[data-testid="onboarding-guide"]').exists(), "A's open guide is dropped").toBe(false);
    expect(w.findAll('[data-testid="monitor-card"]').map((c) => c.text())).toEqual(["bravo-api"]);
  });

  it("a forced re-read of the SAME workspace is not a switch: the guide opened by the entry button stays open", async () => {
    // The entry button calls ws.init(true), which clears the project while it re-reads, then
    // publishes the same organization and project again (stores/workspace.ts init(force)).
    apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => {
      if (path === "/api/v1/monitors/{monitorID}/heartbeats")
        return Promise.resolve({ data: [{ monitor_id: opts?.params?.path?.monitorID, ts: new Date().toISOString(), up: true, latency_ms: 80 }] });
      return Promise.resolve(answer(path, opts));
    });
    const w = await mountView();
    workspaceMock.init.mockImplementation(async (force?: boolean) => {
      if (!force) return;
      Object.assign(ws, { projectId: "", projects: [], transitionPending: true });
      await flushPromises();
      setA();
    });
    await w.get('[data-testid="onboarding-entry"]').trigger("click");
    await flushPromises();
    expect(w.find('[data-testid="onboarding-guide"]').exists(), "the guide the user opened stays open").toBe(true);
    expect(w.get('[data-testid="onboarding-guide"]').attributes("data-state")).toBe("complete_existing");
  });

  it("a cold first read of the workspace is not a switch: the journey of the link is kept", async () => {
    Object.assign(ws, { orgId: "", projectId: "", orgName: "", projectName: "", orgs: [], projects: [] });
    workspaceMock.init.mockImplementation(async () => {
      setA();
    });
    routeMock.query = { onboarding: "1", monitor: "mA" };
    const w = await mountView();
    expect(w.find('[data-testid="onboarding-guide"]').exists()).toBe(true);
    expect(w.text()).toContain("alpha-api");
  });
});
