import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import MonitorDetailView from "@/views/MonitorDetailView.vue";

// iter-0223: a monitor's page across a workspace switch. The page is keyed by the monitor, but some
// of what it holds is keyed by the WORKSPACE: the successor picker lists the selected project's
// services, the convert dialog its monitors, and a deletion navigates to its monitor list. A switch
// can reach the mounted page (the switcher publishes the new organization before the shell navigates
// away, and a search hit for the same monitor keeps it mounted), and the answer of a request sent
// before it can arrive after. What is pinned: no answer, error or `finally` of a request sent for the
// previous organization or project changes the screen, and the switch closes what was open.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const push = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "mon1" }, query: {} }),
  useRouter: () => ({ push, replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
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

// ── Hand-resolved answers ───────────────────────────────────────────────────────────────────────
interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
// The paths answered by hand; every other request answers at once from `answer`.
let held = new Set<string>();
const MONITOR = "/api/v1/monitors/{monitorID}";
const SERVICES = "/api/v1/projects/{projectID}/services";
const POLICIES = "/api/v1/projects/{projectID}/escalation-policies";
const PROJECT_MONITORS = "/api/v1/projects/{projectID}/monitors";
const RETIRE = "/api/v1/monitors/{monitorID}/retire";

const ok = (data: unknown) => ({ data, error: undefined });
const fail = (error: unknown) => ({ data: undefined, error });

let monitorFixture: Obj = {};
function answer(path: string, p: Record<string, string>): unknown {
  if (path === MONITOR) return ok({ ...monitorFixture });
  if (path === "/api/v1/monitors/{monitorID}/sla") return ok({ windows: [] });
  if (path === SERVICES) return ok([]);
  if (path === POLICIES) return ok([]);
  if (path === PROJECT_MONITORS) return ok([]);
  void p;
  return ok([]);
}
function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    if (!held.has(`${method} ${path}`)) return Promise.resolve(answer(path, p));
    return new Promise((resolve) => {
      pending.push({ method, path, key: p.projectID ?? p.monitorID ?? "", resolve });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}

async function mountView() {
  const wrapper = mount(MonitorDetailView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return wrapper;
}

/** The switcher's publication: one patch that names the new organization and its project. */
async function switchTo(org: string, project: string) {
  Object.assign(ws(), { orgId: org, projectId: project, orgName: org, projectName: project, projects: [{ id: project, name: project }] });
  await nextTick();
}

/** The Recent checks table says "none recorded" only once a load has finished: it reads `loading`. */
const loadedEmpty = (w: ReturnType<typeof mount>) =>
  w.findAll('td[colspan="5"]').some((td) => td.text() === "No checks recorded yet.");

const svc = (id: string, name: string) => ({ service: { id, project_id: "p", slug: id, name } });

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  push.mockReset();
  pending = [];
  held = new Set();
  wsHolder.value = null;
  monitorFixture = {
    id: "mon1",
    project_id: "pA",
    name: "checkout-group",
    type: "composite",
    status: "up",
    enabled: true,
    interval_seconds: 60,
    config: { children: "c1,c2" },
    management: { source: "ui" },
  };
  apiMock.GET.mockImplementation(call("GET"));
  apiMock.POST.mockImplementation(call("POST"));
  apiMock.PUT.mockImplementation(call("PUT"));
  apiMock.PATCH.mockImplementation(call("PATCH"));
  apiMock.DELETE.mockImplementation(call("DELETE"));
});

describe("a monitor's page across a workspace switch", () => {
  it("does not navigate to the new organization's monitor list when a deletion answers after the switch", async () => {
    held.add(`DELETE ${MONITOR}`);
    const w = await mountView();
    const del = w.findAll("button").find((b) => b.text() === "Delete")!;
    await del.trigger("click");
    const confirm = w.findAll("button").find((b) => b.text() === "Confirm")!;
    await confirm.trigger("click");

    await switchTo("oB", "pB");
    await flushPromises();
    take("DELETE", MONITOR, "mon1").resolve(ok({}));
    await flushPromises();

    expect(push).not.toHaveBeenCalled();
  });

  it("keeps the new project's services in the successor picker when the previous project's answer arrives last", async () => {
    held.add(`GET ${SERVICES}`);
    const w = await mountView();
    const servicesA = take("GET", SERVICES, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    take("GET", SERVICES, "pB").resolve(ok([svc("sB", "beta-checkout")]));
    await flushPromises();
    servicesA.resolve(ok([svc("sA", "alpha-checkout")]));
    await flushPromises();

    const options = w.find('[data-testid="successor-select"]').findAll("option").map((o) => o.text());
    expect(options).toContain("beta-checkout");
    expect(options).not.toContain("alpha-checkout");
  });

  it("keeps the reloaded escalation policy name when the load from before the switch answers last", async () => {
    // The monitor's own project is read, not the workspace's: both loads ask project pA, and the
    // policy was renamed between them. The older answer must not overwrite the newer one.
    monitorFixture.escalation_policy_id = "pol1";
    held.add(`GET ${POLICIES}`);
    const w = await mountView();
    const before = take("GET", POLICIES, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    take("GET", POLICIES, "pA").resolve(ok([{ id: "pol1", name: "current-ladder" }]));
    await flushPromises();
    before.resolve(ok([{ id: "pol1", name: "stale-ladder" }]));
    await flushPromises();

    expect(w.text()).toContain("current-ladder");
    expect(w.text()).not.toContain("stale-ladder");
  });

  it("does not end the current load's loading state when the previous project's load finishes", async () => {
    monitorFixture.escalation_policy_id = "pol1";
    held.add(`GET ${POLICIES}`);
    const w = await mountView();
    const policiesA = take("GET", POLICIES, "pA");

    // The reload for the new project is held at its first read: the page is loading.
    held.add(`GET ${MONITOR}`);
    await switchTo("oB", "pB");
    await flushPromises();
    expect(loadedEmpty(w)).toBe(false);

    policiesA.resolve(ok([{ id: "pol1", name: "stale-ladder" }]));
    await flushPromises();
    expect(loadedEmpty(w), "the previous load must not end this one's loading").toBe(false);
    expect(w.text()).not.toContain("stale-ladder");
  });

  it("does not open the convert dialog asked for before the switch", async () => {
    held.add(`GET ${PROJECT_MONITORS}`);
    const w = await mountView();
    // The load's own read of the project's monitors answers first.
    take("GET", PROJECT_MONITORS, "pA").resolve(ok([]));
    await flushPromises();
    await w.find('[data-testid="convert-to-service"]').trigger("click");
    const childrenA = take("GET", PROJECT_MONITORS, "pA");

    await switchTo("oB", "pB");
    await flushPromises();
    for (const p of pending.filter((x) => x.path === PROJECT_MONITORS && x.key === "pB")) p.resolve(ok([]));
    pending = pending.filter((x) => !(x.path === PROJECT_MONITORS && x.key === "pB"));
    childrenA.resolve(ok([{ id: "c1", name: "alpha-child" }]));
    await flushPromises();

    expect(w.find('[data-testid="convert-dialog"]').exists()).toBe(false);
    expect(w.text()).not.toContain("alpha-child");
  });

  it("closes the delete and retire confirmations, the convert dialog and the lifecycle note at the switch", async () => {
    held.add(`POST ${RETIRE}`);
    const w = await mountView();
    await w.find('[data-testid="convert-to-service"]').trigger("click");
    await flushPromises();
    expect(w.find('[data-testid="convert-dialog"]').exists()).toBe(true);
    await w.find('[data-testid="retire-monitor"]').trigger("click");
    await w.find('[data-testid="retire-confirm-yes"]').trigger("click");
    take("POST", RETIRE, "mon1").resolve(fail({ error: "retire refused" }));
    await flushPromises();
    expect(w.find('[data-testid="lifecycle-error"]').exists()).toBe(true);
    const del = w.findAll("button").find((b) => b.text() === "Delete")!;
    await del.trigger("click");
    expect(w.text()).toContain("Delete this monitor?");

    await switchTo("oB", "pB");
    expect(w.find('[data-testid="convert-dialog"]').exists()).toBe(false);
    expect(w.find('[data-testid="retire-confirm"]').exists()).toBe(false);
    expect(w.find('[data-testid="lifecycle-error"]').exists()).toBe(false);
    expect(w.text()).not.toContain("Delete this monitor?");
  });

  it("shows no error and leaves no busy button when a retirement is refused after the switch", async () => {
    held.add(`POST ${RETIRE}`);
    const w = await mountView();
    await w.find('[data-testid="retire-monitor"]').trigger("click");
    await w.find('[data-testid="retire-confirm-yes"]').trigger("click");
    const retireA = take("POST", RETIRE, "mon1");

    await switchTo("oB", "pB");
    await flushPromises();
    retireA.resolve(fail({ error: "retire refused" }));
    await flushPromises();

    expect(w.find('[data-testid="lifecycle-error"]').exists()).toBe(false);
    expect(w.find('[data-testid="retire-monitor"]').attributes("disabled")).toBeUndefined();
  });

  it("does not bring the monitor back when a pause answers while the organization is switching", async () => {
    held.add(`PATCH ${MONITOR}`);
    const w = await mountView();
    const pause = w.findAll("button").find((b) => b.text().includes("Pause"))!;
    await pause.trigger("click");
    const patchA = pending.find((p) => p.method === "PATCH")!;

    // The switch has begun: the store holds no project while the new organization's projects load.
    Object.assign(ws(), { projectId: "", transitionPending: true });
    await nextTick();
    await flushPromises();
    expect(w.text()).not.toContain("checkout-group");

    patchA.resolve(ok({ ...monitorFixture, enabled: false }));
    await flushPromises();
    expect(w.text()).not.toContain("checkout-group");
  });
});
