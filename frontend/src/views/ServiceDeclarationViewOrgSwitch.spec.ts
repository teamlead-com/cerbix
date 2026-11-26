import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

import ServiceDeclarationView from "@/views/ServiceDeclarationView.vue";

// iter-0223: the declaration editor edits a service of ONE project. An org switch (the workspace first
// publishes `projectId: ""`, then the new org and its project in one patch) or a project switch takes
// the previous project's service, its monitors and the half-edited form away AT ONCE; nothing read for
// the previous project may land afterwards, and a save sent there neither shows its refusal on the
// next tenant's screen nor navigates it — also after the view unmounted (the shell goes to the
// dashboard after a switch, but the save's continuation still runs).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), PUT: vi.fn() }));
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
type Ws = { init: () => Promise<void>; orgId: string; projectId: string; orgName: string; projectName: string };
const wsMock = vi.hoisted(() => ({ ws: null as unknown as Ws }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsMock.ws }));

type Res = { data?: unknown; error?: unknown };
function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const detailOf = (name: string, monitor: string) => ({
  data: {
    service: { id: "svc1", slug: name.toLowerCase(), name, created_at: "", updated_at: "" },
    declaration: { revision: 2, monitors: [monitor], sli: [monitor], policies: {}, effective_at: "2026-08-30T14:05:00Z", created_by: "" },
    epoch: null,
    materialization: { repairing: [] },
    supersedes: [],
    sla_targets: [],
  },
});
const monitorsOf = (id: string, slug: string) => ({ data: [{ id, slug, name: slug, type: "http", region: "", interval_seconds: 60 }] });

// Every read is answered by hand, keyed by its path and project.
type Pending = { path: string; project: string; d: ReturnType<typeof deferred<Res>> };
let pending: Pending[] = [];
function serveByHand() {
  pending = [];
  apiMock.GET.mockImplementation((path: string, opts: { params: { path: { projectID: string } } }) => {
    const d = deferred<Res>();
    pending.push({ path, project: opts.params.path.projectID, d });
    return d.promise;
  });
}
const take = (suffix: string, project: string) => {
  const p = pending.find((x) => x.path.endsWith(suffix) && x.project === project);
  if (!p) throw new Error(`no pending ${suffix} for ${project}`);
  pending = pending.filter((x) => x !== p);
  return p.d;
};
const svc = (project: string) => take("/services/{serviceID}", project);
const mons = (project: string) => take("/monitors", project);

function mountView() {
  routeMock.route = reactive({ params: { id: "svc1" } });
  wsMock.ws = reactive({ init: () => Promise.resolve(), orgId: "orgA", projectId: "pA", orgName: "A", projectName: "A" });
  return mount(ServiceDeclarationView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
}
async function settle() {
  await flushPromises();
  await flushPromises();
}
type W = ReturnType<typeof mountView>;
const t = (w: W, id: string) => w.find(`[data-testid="${id}"]`);
const saveButton = (w: W) => t(w, "service-declaration-save");

async function answerA(w: W) {
  svc("pA").resolve(detailOf("Checkout", "mon-a"));
  mons("pA").resolve(monitorsOf("mon-a", "api-a"));
  await settle();
  expect(w.find("h1").text()).toBe("Edit Checkout");
}
async function answerB(w: W) {
  svc("pB").resolve(detailOf("Payments", "mon-b"));
  mons("pB").resolve(monitorsOf("mon-b", "api-b"));
  await settle();
  expect(w.find("h1").text()).toBe("Edit Payments");
}
async function switchOrg() {
  wsMock.ws.projectId = "";
  await settle();
  Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
  await settle();
}

beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.PUT.mockReset();
  routerMock.push.mockReset();
  serveByHand();
});
afterEach(() => {
  for (const p of pending) p.d.resolve({ data: [] });
});

describe("ServiceDeclarationView — organization and project switch (iter-0223)", () => {
  it("an org switch takes the previous project's form away at once, and asks nothing without a project", async () => {
    const w = mountView();
    await settle();
    await answerA(w);
    await t(w, "service-context-api-a").setValue(false); // a half-edited form
    wsMock.ws.projectId = "";
    await settle();
    expect(w.text(), "A's service is gone while the new org's project is read").not.toContain("Checkout");
    expect(t(w, "service-context-api-a").exists(), "A's monitors and the edited form are gone").toBe(false);
    expect(w.text()).not.toContain("Loading…");
    expect(t(w, "service-no-project").exists(), "an empty state, not a blank").toBe(true);
    expect(pending, "no project: nothing is asked").toHaveLength(0);

    Object.assign(wsMock.ws, { orgId: "orgB", projectId: "pB" });
    await settle();
    await answerB(w);
    expect((t(w, "service-context-api-b").element as HTMLInputElement).checked, "B's form is B's declaration").toBe(true);
  });

  it("A's answers that land after B's, in reverse order, change nothing", async () => {
    const w = mountView();
    await settle();
    await switchOrg();
    await answerB(w);
    svc("pA").resolve(detailOf("Checkout", "mon-a"));
    mons("pA").resolve(monitorsOf("mon-a", "api-a"));
    await settle();
    expect(w.find("h1").text()).toBe("Edit Payments");
    expect(t(w, "service-context-api-a").exists()).toBe(false);
    expect(t(w, "service-context-api-b").exists()).toBe(true);
  });

  it("an error of A's read that lands after a project switch is not shown, and the loading flag stays B's", async () => {
    const w = mountView();
    await settle();
    wsMock.ws.projectId = "pB";
    await settle();
    expect(w.text()).toContain("Loading…");
    svc("pA").reject(new TypeError("Failed to fetch"));
    mons("pA").resolve({ data: [] });
    await settle();
    expect(w.text()).not.toContain("Could not load the service.");
    expect(w.text(), "A's failure does not end B's load").toContain("Loading…");
    await answerB(w);
  });

  it("a save started on A that is refused after a switch while mounted shows nothing and does not hold B's button", async () => {
    const w = mountView();
    await settle();
    await answerA(w);
    const put = deferred<Res>();
    apiMock.PUT.mockReturnValue(put.promise);
    await saveButton(w).trigger("click");
    expect(apiMock.PUT.mock.calls[0][1].params.path).toEqual({ projectID: "pA", serviceID: "svc1" });

    await switchOrg();
    await answerB(w);
    put.resolve({ error: { error: "revision_conflict" } });
    await settle();
    expect(t(w, "service-save-error").exists(), "A's refusal is not shown on B").toBe(false);
    expect(saveButton(w).attributes("disabled")).toBeUndefined();
    expect(routerMock.push).not.toHaveBeenCalled();
  });

  it("a save started on A that succeeds after the switch and the unmount does not navigate B's screen", async () => {
    const w = mountView();
    await settle();
    await answerA(w);
    const put = deferred<Res>();
    apiMock.PUT.mockReturnValue(put.promise);
    await saveButton(w).trigger("click");
    await switchOrg();
    w.unmount(); // the shell went to B's dashboard
    put.resolve({ data: {} });
    await settle();
    expect(routerMock.push, "no navigation to A's service over B's dashboard").not.toHaveBeenCalled();
  });

  it("a save that fails in transport releases the button and says so (no switch)", async () => {
    const w = mountView();
    await settle();
    await answerA(w);
    apiMock.PUT.mockRejectedValue(new TypeError("Failed to fetch"));
    await saveButton(w).trigger("click");
    await settle();
    expect(saveButton(w).attributes("disabled")).toBeUndefined();
    expect(t(w, "service-save-error").text()).toBe("Could not save the declaration.");
  });

  it("without a switch a save still opens the service", async () => {
    const w = mountView();
    await settle();
    await answerA(w);
    apiMock.PUT.mockResolvedValue({ data: {} });
    await saveButton(w).trigger("click");
    await settle();
    expect(routerMock.push).toHaveBeenCalledWith({ name: "service", params: { id: "svc1" } });
  });
});
