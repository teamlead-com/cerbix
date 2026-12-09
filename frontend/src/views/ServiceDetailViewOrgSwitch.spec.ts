import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDetailView from "@/views/ServiceDetailView.vue";

// iter-0223: the service page is a service of ONE project. An org switch (the workspace first
// publishes `projectId: ""`, then the new org and its project in one patch) or a project switch takes
// the previous project's service, its cards and any delete error away AT ONCE, and nothing sent for
// the previous project may land — not its answer, not its error, and not the navigation a delete
// started there ends with. The view usually unmounts after a switch (the shell goes to the
// dashboard), but the delete's continuation still runs, so both are covered.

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
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: (_o: string, p: string) => !!p, canProjectAdmin: (_o: string, p: string) => !!p }),
}));
type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

type Res = { data?: unknown; error?: unknown; response?: Response };
function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const detailOf = (slug: string, name: string) => ({
  data: {
    service: { id: "svc1", slug, name, created_at: "", updated_at: "" },
    declaration: null,
    epoch: null,
    materialization: { repairing: [] },
    reliability: null,
    supersedes: [],
    sla_targets: [],
  },
});

// Every service read is answered by hand, keyed by its project; monitors and incidents answer at once.
type Pending = { project: string; d: ReturnType<typeof deferred<Res>> };
let reads: Pending[] = [];
const gets: string[] = [];
function serveByHand() {
  reads = [];
  gets.length = 0;
  apiMock.GET.mockImplementation((path: string, opts: { params: { path: { projectID: string } } }) => {
    gets.push(`${path}@${opts.params.path.projectID}`);
    if (path.endsWith("/services/{serviceID}")) {
      const d = deferred<Res>();
      reads.push({ project: opts.params.path.projectID, d });
      return d.promise;
    }
    return Promise.resolve({ data: [] });
  });
}
const read = (project: string) => {
  const p = reads.find((x) => x.project === project);
  if (!p) throw new Error(`no pending service read for ${project}`);
  reads = reads.filter((x) => x !== p);
  return p.d;
};

const CardProbe = { props: ["projectId"], template: '<div data-testid="card" :data-project="projectId" />' };
function mountView() {
  routeMock.route = reactive({ params: { id: "svc1" } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A" });
  return mount(ServiceDetailView, {
    global: {
      stubs: {
        RouterLink: { template: "<a><slot /></a>" },
        ServiceReliability: CardProbe,
        ServiceAlerting: CardProbe,
        ServiceGate: CardProbe,
        ServiceDependencies: CardProbe,
        ServiceChanges: CardProbe,
      },
    },
  });
}
async function settle() {
  await flushPromises();
  await flushPromises();
}
type W = ReturnType<typeof mountView>;
const deleteButton = (w: W) => w.findAll("button").find((b) => b.text() === "Delete")!;

async function loadedOnA(w: W) {
  await settle();
  read("pA").resolve(detailOf("checkout", "Checkout"));
  await settle();
  expect(w.find("h1").text()).toBe("Checkout");
}

let confirmSpy: ReturnType<typeof vi.spyOn>;
beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.DELETE.mockReset();
  routerMock.push.mockReset();
  serveByHand();
  confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
});
afterEach(() => confirmSpy.mockRestore());

describe("ServiceDetailView — organization and project switch (iter-0223)", () => {
  it("an org switch takes the previous project's service and its cards away at once; no card is handed an empty project", async () => {
    const w = mountView();
    await loadedOnA(w);
    expect(w.findAll('[data-testid="card"]').length).toBeGreaterThan(0);

    gets.length = 0;
    wsMock.ws.projectId = "";
    await settle();
    expect(w.text(), "A's service is gone while the new org's project is read").not.toContain("Checkout");
    expect(w.findAll('[data-testid="card"]'), "no card is mounted with projectId ''").toHaveLength(0);
    expect(w.text()).not.toContain("Loading…");
    expect(w.find('[data-testid="service-no-project"]').exists(), "an empty state, not a blank or a spinner").toBe(true);
    expect(gets, "no project: nothing is asked").toEqual([]);

    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    read("pB").resolve({ error: { error: "not_found" }, response: { ok: false, status: 404 } });
    await settle();
    expect(w.text()).toContain("This service does not exist");
    expect(w.text()).not.toContain("Checkout");
  });

  it("A's answer that lands after B's changes nothing", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    read("pB").resolve(detailOf("payments", "Payments"));
    await settle();
    read("pA").resolve(detailOf("checkout", "Checkout"));
    await settle();
    expect(w.find("h1").text()).toBe("Payments");
    for (const c of w.findAll('[data-testid="card"]')) expect(c.attributes("data-project")).toBe("pB");
  });

  it("an error of A's read that lands after the switch is not shown, and the loading flag stays B's", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    expect(w.text()).toContain("Loading…");
    read("pA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(w.text()).not.toContain("Could not load the service.");
    expect(w.text(), "A's failure does not end B's load").toContain("Loading…");
    read("pB").resolve(detailOf("payments", "Payments"));
    await settle();
    expect(w.find("h1").text()).toBe("Payments");
  });

  it("a delete started on A that answers after a switch while mounted neither navigates nor shows its error on B", async () => {
    const w = mountView();
    await loadedOnA(w);
    const del = deferred<Res>();
    apiMock.DELETE.mockReturnValue(del.promise);
    await deleteButton(w).trigger("click");
    expect(apiMock.DELETE.mock.calls[0][1].params.path).toEqual({ projectID: "pA", serviceID: "svc1" });

    wsMock.ws.projectId = "";
    await settle();
    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    read("pB").resolve(detailOf("payments", "Payments"));
    await settle();

    del.resolve({ error: { error: "managed_by_file" } });
    await settle();
    expect(w.text(), "A's refusal is not shown on B").not.toContain("managed_by_file");
    expect(routerMock.push).not.toHaveBeenCalled();
    expect(deleteButton(w).attributes("disabled"), "B's Delete is not held by A's request").toBeUndefined();
  });

  it("a delete started on A that succeeds after the switch and the unmount does not navigate B's screen", async () => {
    const w = mountView();
    await loadedOnA(w);
    const del = deferred<Res>();
    apiMock.DELETE.mockReturnValue(del.promise);
    await deleteButton(w).trigger("click");

    wsMock.ws.projectId = "";
    await settle();
    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    w.unmount(); // the shell went to B's dashboard
    del.resolve({});
    await settle();
    expect(routerMock.push, "no navigation to the services list over B's dashboard").not.toHaveBeenCalled();
  });

  it("a delete that fails in transport releases the button and says so (no switch)", async () => {
    const w = mountView();
    await loadedOnA(w);
    apiMock.DELETE.mockRejectedValue(new TypeError("Failed to fetch"));
    await deleteButton(w).trigger("click");
    await settle();
    expect(deleteButton(w).attributes("disabled")).toBeUndefined();
    expect(w.text()).toContain("Could not delete the service.");
    expect(routerMock.push).not.toHaveBeenCalled();
  });

  it("without a switch a delete still goes to the services list", async () => {
    const w = mountView();
    await loadedOnA(w);
    apiMock.DELETE.mockResolvedValue({});
    await deleteButton(w).trigger("click");
    await settle();
    expect(routerMock.push).toHaveBeenCalledWith({ name: "services" });
  });
});
