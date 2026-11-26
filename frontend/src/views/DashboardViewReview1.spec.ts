import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

import DashboardView from "@/views/DashboardView.vue";

// iter-0223 review 1: the onboarding state of a workspace is dropped also when the last organization
// is deleted, and a Dashboard mounted while an organization switch is in flight knows the
// organization it is leaving; the header's "New monitor" needs a selected project.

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
  loaded: true,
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
  // An organization admin: canProjectWrite answers true for an empty project id too.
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
// pA: one monitor without a first result. pB: one monitor with a result (an ordinary Dashboard).
function answer(path: string, opts?: { params?: { path?: Record<string, string> } }, aComplete = false) {
  const p = opts?.params?.path ?? {};
  if (path === "/api/v1/projects/{projectID}/monitors") {
    return { data: p.projectID === "pA" ? [monitor("mA", "pA", "alpha-api")] : [monitor("mB", "pB", "bravo-api")] };
  }
  if (path === "/api/v1/projects/{projectID}/availability") return { data: [] };
  if (path === "/api/v1/projects/{projectID}/sla") return { data: { windows: [] } };
  if (path === "/api/v1/monitors/{monitorID}/heartbeats") {
    return {
      data:
        p.monitorID === "mB" || aComplete
          ? [{ monitor_id: p.monitorID, ts: new Date().toISOString(), up: true, latency_ms: 90 }]
          : [],
    };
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
    loaded: true,
    transitionPending: false,
    transitionError: "",
  });
}
/** A switch to B in flight (ws.selectOrg): the committed organization is still A, its project cleared. */
function pendingSwitch() {
  Object.assign(ws, { projectId: "", projectName: "", projects: [], transitionPending: true });
}
const mountView = async () => {
  const w = mount(DashboardView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
};
const guideShown = (w: Awaited<ReturnType<typeof mountView>>) => w.find('[data-testid="onboarding-guide"]').exists();

beforeEach(() => {
  localStorage.clear();
  apiMock.GET.mockReset().mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) => Promise.resolve(answer(path, opts)));
  routerMock.replace.mockReset();
  routerMock.push.mockReset();
  routeMock.query = {};
  setA();
  workspaceMock.init.mockReset().mockResolvedValue(undefined);
});

describe("DashboardView review 1", () => {
  it("a guide opened on A is closed when A, the last organization, is deleted", async () => {
    apiMock.GET.mockImplementation((path: string, opts?: { params?: { path?: Record<string, string> } }) =>
      Promise.resolve(answer(path, opts, true)),
    );
    // The user has dismissed the account-level guide (no organization) before.
    localStorage.setItem("cerbix.onboarding.dismissed.u1.account", "1");
    const w = await mountView();
    expect(guideShown(w)).toBe(false);
    await w.get('[data-testid="onboarding-entry"]').trigger("click");
    await flushPromises();
    expect(guideShown(w)).toBe(true);

    Object.assign(ws, { orgs: [], projects: [], orgId: "", projectId: "", orgName: "", projectName: "" });
    await flushPromises();
    expect(guideShown(w), "A's open guide is dropped with A").toBe(false);
  });

  it("mounted while a switch from A is in flight, it drops A's journey when B settles", async () => {
    pendingSwitch();
    routeMock.query = { onboarding: "1", monitor: "mA" };
    const w = await mountView();

    routeMock.query = {};
    Object.assign(ws, {
      orgId: "oB",
      projectId: "pB",
      orgName: "Bravo",
      projectName: "beta",
      projects: [{ id: "pB", name: "beta" }],
      transitionPending: false,
    });
    await flushPromises();
    expect(guideShown(w), "no journey of A on B").toBe(false);
    expect(w.findAll('[data-testid="monitor-card"]').map((c) => c.text())).toEqual(["bravo-api"]);
  });

  it("mounted while a switch from A is in flight, it keeps A's journey when the switch fails back to A", async () => {
    pendingSwitch();
    routeMock.query = { onboarding: "1", monitor: "mA" };
    const w = await mountView();

    setA(); // the failed switch restores A and its project
    await flushPromises();
    expect(guideShown(w)).toBe(true);
    expect(w.text()).toContain("alpha-api");
  });

  it("the header's New monitor needs a selected project", async () => {
    Object.assign(ws, { projects: [], projectId: "", projectName: "" });
    const w = await mountView();
    expect(w.get('[data-testid="shell-actions"]').text()).not.toContain("New monitor");

    setA();
    await flushPromises();
    expect(w.get('[data-testid="shell-actions"]').text()).toContain("New monitor");
  });
});
