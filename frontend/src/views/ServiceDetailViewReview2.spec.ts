import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDetailView from "@/views/ServiceDetailView.vue";

// iter-0223 review round 2, finding 5: `session.canProjectWrite` / `canProjectAdmin` answer TRUE for
// an organization admin or editor with an EMPTY project id (an org membership has no project_id). So
// the page's write permission needs a selected project AND a loaded service (as MonitorDetailView and
// IncidentDetailView key theirs on the loaded object), and the gate's policy and override permissions
// need a selected project. Without them "Edit declaration" and "Delete" are not offered.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerMock = vi.hoisted(() => ({ push: vi.fn() }));
const routeMock = vi.hoisted(() => ({ route: { params: { id: "svc1" } } as { params: { id: string } } }));
vi.mock("vue-router", () => ({
  useRoute: () => routeMock.route,
  useRouter: () => routerMock,
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
// The real predicates' answer for an organization admin: true for any project id, the empty one too.
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true, canProjectAdmin: () => true }),
}));
type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

type Res = { data?: unknown; error?: unknown };
function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}
const detailOf = () => ({
  data: {
    service: { id: "svc1", slug: "checkout", name: "Checkout", created_at: "", updated_at: "" },
    declaration: null,
    epoch: null,
    materialization: { repairing: [] },
    reliability: null,
    supersedes: [],
    sla_targets: [],
  },
});

let reads: ReturnType<typeof deferred<Res>>[] = [];
beforeEach(() => {
  reads = [];
  apiMock.GET.mockReset();
  apiMock.DELETE.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/services/{serviceID}")) {
      const d = deferred<Res>();
      reads.push(d);
      return d.promise;
    }
    return Promise.resolve({ data: [] });
  });
});

const GateProbe = { props: ["canPolicyWrite", "canOverride"], template: '<div data-testid="gate" :data-policy="String(canPolicyWrite)" :data-override="String(canOverride)" />' };
const Probe = { template: "<div />" };
let w: ReturnType<typeof mount> | null = null;
afterEach(() => {
  w?.unmount();
  w = null;
});
function mountView(projectId: string) {
  routeMock.route = reactive({ params: { id: "svc1" } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId, orgName: "A", projectName: "A" });
  w = mount(ServiceDetailView, {
    global: {
      stubs: {
        RouterLink: { template: '<a data-testid="link"><slot /></a>' },
        ServiceReliability: Probe,
        ServiceAlerting: Probe,
        ServiceGate: GateProbe,
        ServiceDependencies: Probe,
        ServiceChanges: Probe,
      },
    },
  });
  return w;
}
async function settle() {
  await flushPromises();
  await flushPromises();
}
type W = ReturnType<typeof mountView>;
const offered = (w: W) => ({
  edit: w.find('[data-testid="service-edit-declaration"]').exists() || w.text().includes("Edit declaration"),
  del: w.findAll("button").some((b) => b.text() === "Delete"),
});
// eslint-disable-next-line @typescript-eslint/no-explicit-any
const vm = (w: W) => w.vm as any;

describe("ServiceDetailView · review 2 finding 5: write controls need a project and a loaded service", () => {
  it("an organization admin with no project selected is offered neither Edit declaration nor Delete", async () => {
    const w = mountView("");
    await settle();
    expect(w.find('[data-testid="service-no-project"]').exists()).toBe(true);
    expect(offered(w)).toEqual({ edit: false, del: false });
    expect(vm(w).canWrite).toBe(false);
    expect(vm(w).canPolicyWrite, "the gate's policy permission needs a project").toBe(false);
    expect(vm(w).canOverride, "the gate's override permission needs a project").toBe(false);
  });

  it("while the service is still loading, neither control is offered", async () => {
    const w = mountView("pA");
    await settle();
    expect(w.text()).toContain("Loading…");
    expect(offered(w)).toEqual({ edit: false, del: false });
  });

  it("when the service could not be read, neither control is offered", async () => {
    const w = mountView("pA");
    await settle();
    reads[0].resolve({ error: { error: "not_found" }, response: { ok: false, status: 404 } });
    await settle();
    expect(w.text()).toContain("This service does not exist");
    expect(offered(w)).toEqual({ edit: false, del: false });
  });

  it("an organization switch (project emptied) takes the controls of the loaded service away", async () => {
    const w = mountView("pA");
    await settle();
    reads[0].resolve(detailOf());
    await settle();
    expect(offered(w)).toEqual({ edit: true, del: true });
    wsMock.ws.projectId = "";
    await settle();
    expect(offered(w)).toEqual({ edit: false, del: false });
  });

  it("ordinary use: a loaded service of the selected project offers both controls and the gate gets both permissions", async () => {
    const w = mountView("pA");
    await settle();
    reads[0].resolve(detailOf());
    await settle();
    expect(offered(w)).toEqual({ edit: true, del: true });
    const gate = w.get('[data-testid="gate"]');
    expect(gate.attributes("data-policy")).toBe("true");
    expect(gate.attributes("data-override")).toBe("true");
  });
});
