import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useWorkspace } from "@/stores/workspace";
import ServicesView from "@/views/ServicesView.vue";

// iter-0223: the Services list across an organization or project switch. What is pinned: the list,
// the create dialog and its draft belong to ONE project — on a switch they are dropped at once, and no
// answer, error or `finally` of a request sent for the previous project (the list read, a create)
// changes the current screen, the loading flag, the route, or the shared per-project service count.
// The answers are promises the test resolves by hand, in reverse order.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerPush = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({
  useRouter: () => ({ push: routerPush }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const SERVICES = "/api/v1/projects/{projectID}/services";
const PROJECTS = "/api/v1/organizations/{orgID}/projects";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.orgID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  if (i < 0) throw new Error(`no pending ${method} ${path} ${key}; have ${pending.map((p) => `${p.method} ${p.path} ${p.key}`).join(", ")}`);
  return pending.splice(i, 1)[0];
}
function has(method: string, path: string, key: string) {
  return pending.some((p) => p.method === method && p.path === path && p.key === key);
}

function svc(id: string, name: string) {
  return { service: { id, slug: id, name }, revision: 0, sli_members: 0, context_members: 0 };
}

let wrapper: VueWrapper | null = null;

function seed(opts: { projects?: Array<{ id: string; name: string }>; projectId?: string } = {}) {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  const projects = opts.projects ?? [
    { id: "pA1", name: "alpha" },
    { id: "pA2", name: "beta" },
  ];
  ws.$patch({
    orgs: [
      { id: "oA", name: "Acme" },
      { id: "oB", name: "Bravo" },
    ],
    orgId: "oA",
    projects,
    projectId: opts.projectId ?? projects[0]?.id ?? "",
    projectState: projects.length ? "ready" : "empty",
    loaded: true,
  });
  return { pinia, ws };
}

async function mountView(pinia: ReturnType<typeof createPinia>) {
  wrapper = mount(ServicesView, {
    global: { plugins: [pinia], stubs: { RouterLink: { template: "<a><slot /></a>" } } },
  });
  await flushPromises();
  return wrapper;
}

function names(w: VueWrapper) {
  return w.findAll('[data-testid="service-row"]').map((r) => r.attributes("data-slug"));
}

async function switchOrgToB(ws: ReturnType<typeof useWorkspace>) {
  const switching = ws.selectOrg("oB");
  await flushPromises();
  take("GET", PROJECTS, "oB").resolve({ data: [{ id: "pB1", name: "bravo-one" }] });
  expect(await switching).toBe(true);
  await flushPromises();
}

beforeEach(() => {
  pending = [];
  localStorage.clear();
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  routerPush.mockReset();
  routerPush.mockResolvedValue(undefined);
});

afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("ServicesView across a tenant switch", () => {
  it("drops the previous project's list answer that arrives after the new project's (reverse order)", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take("GET", SERVICES, "pA2").resolve({ data: [svc("beta-svc", "Beta")] });
    await flushPromises();
    take("GET", SERVICES, "pA1").resolve({ data: [svc("alpha-1", "A1"), svc("alpha-2", "A2")] });
    await flushPromises();

    expect(names(w)).toEqual(["beta-svc"]);
    expect(ws.serviceCounts).toEqual({ pA2: 1 });
  });

  it("drops the previous organization's list answer after an organization switch", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    await switchOrgToB(ws);

    take("GET", SERVICES, "pB1").resolve({ data: [svc("bravo-svc", "Bravo")] });
    await flushPromises();
    take("GET", SERVICES, "pA1").resolve({ data: [svc("alpha-1", "A1")] });
    await flushPromises();

    expect(names(w)).toEqual(["bravo-svc"]);
    expect(ws.serviceCounts).toEqual({ pB1: 1 });
  });

  it("clears the previous project's rows at once, before the new project's answer", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [svc("alpha-1", "A1")] });
    await flushPromises();
    expect(names(w)).toEqual(["alpha-1"]);

    ws.selectProject("pA2");
    await flushPromises();
    expect(names(w)).toEqual([]);
    expect(w.text()).toContain("Loading…");
  });

  it("does not show the error of a request sent for the previous project", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take("GET", SERVICES, "pA1").reject(new Error("network"));
    await flushPromises();
    expect(w.text()).not.toContain("Could not load services.");

    take("GET", SERVICES, "pA2").resolve({ data: [svc("beta-svc", "Beta")] });
    await flushPromises();
    expect(w.text()).not.toContain("Could not load services.");
    expect(names(w)).toEqual(["beta-svc"]);
  });

  it("keeps the loading flag on while the current project's read is in flight, whatever the stale one does", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    ws.selectProject("pA2");
    await flushPromises();

    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    expect(w.text()).toContain("Loading…");
    expect(w.text()).not.toContain("No services yet.");

    take("GET", SERVICES, "pA2").resolve({ data: [] });
    await flushPromises();
    expect(w.text()).not.toContain("Loading…");
    expect(w.text()).toContain("No services yet.");
  });

  it("closes the create dialog and drops its draft on a project switch", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-name"]').setValue("Checkout");
    await w.get('[data-testid="service-create-slug"]').setValue("checkout");

    ws.selectProject("pA2");
    await flushPromises();
    expect(w.find('[data-testid="service-create-name"]').exists()).toBe(false);

    await w.get('[data-testid="service-create-open"]').trigger("click");
    expect((w.get('[data-testid="service-create-name"]').element as HTMLInputElement).value).toBe("");
    expect((w.get('[data-testid="service-create-slug"]').element as HTMLInputElement).value).toBe("");
  });

  it("does not navigate to a service created for the previous project after an organization switch", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-slug"]').setValue("checkout");
    await w.get("form").trigger("submit");
    await flushPromises();
    expect(has("POST", SERVICES, "pA1")).toBe(true);

    await switchOrgToB(ws);
    take("GET", SERVICES, "pB1").resolve({ data: [] });
    await flushPromises();

    take("POST", SERVICES, "pA1").resolve({ data: { id: "svc-created-in-a" } });
    await flushPromises();
    expect(routerPush).not.toHaveBeenCalled();
    expect(w.find('[data-testid="service-create-name"]').exists()).toBe(false);
  });

  it("does not show the error of a create sent for the previous project in a dialog opened for the new one", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-slug"]').setValue("checkout");
    await w.get("form").trigger("submit");
    await flushPromises();

    ws.selectProject("pA2");
    await flushPromises();
    take("GET", SERVICES, "pA2").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-slug"]').setValue("orders");
    await w.get("form").trigger("submit");
    await flushPromises();
    expect(w.get('[data-testid="service-create-submit"]').text()).toBe("Creating…");

    take("POST", SERVICES, "pA1").resolve({ error: { error: "slug already exists" } });
    await flushPromises();
    expect(w.text()).not.toContain("slug already exists");
    // The current create owns the busy flag: the stale answer does not release it.
    expect(w.get('[data-testid="service-create-submit"]').text()).toBe("Creating…");

    take("POST", SERVICES, "pA2").resolve({ data: { id: "svc-b" } });
    await flushPromises();
    expect(routerPush).toHaveBeenCalledTimes(1);
    expect(routerPush).toHaveBeenCalledWith({ name: "service", params: { id: "svc-b" } });
  });

  it("does not navigate to a service created for the previous project after the view was left", async () => {
    const { pinia, ws } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-slug"]').setValue("checkout");
    await w.get("form").trigger("submit");
    await flushPromises();

    // AppShell's switcher selects the project and routes to the dashboard: the view unmounts.
    ws.selectProject("pA2");
    w.unmount();
    wrapper = null;
    take("POST", SERVICES, "pA1").resolve({ data: { id: "svc-created-in-a" } });
    await flushPromises();
    expect(routerPush).not.toHaveBeenCalled();
  });

  it("releases the create's busy flag when the request throws", async () => {
    const { pinia } = seed();
    const w = await mountView(pinia);
    take("GET", SERVICES, "pA1").resolve({ data: [] });
    await flushPromises();
    await w.get('[data-testid="service-create-open"]').trigger("click");
    await w.get('[data-testid="service-create-slug"]').setValue("checkout");
    await w.get("form").trigger("submit");
    await flushPromises();

    take("POST", SERVICES, "pA1").reject(new TypeError("Failed to fetch"));
    await flushPromises();
    expect(w.get('[data-testid="service-create-submit"]').text()).toBe("Create service");
    expect(w.text()).toContain("Could not create the service.");
  });

  it("sends no request and shows the empty state when no project is selected", async () => {
    const { pinia } = seed({ projects: [] });
    const w = await mountView(pinia);
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("Loading…");
    expect(w.text()).toContain("No services yet.");
  });
});
