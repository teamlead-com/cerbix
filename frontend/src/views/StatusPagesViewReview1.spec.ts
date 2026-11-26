import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0223 review round 1, findings 3 and 1 (StatusPagesView part).
// 3: a project switch inside the organization drops the sources' load error, the component form's
//    error and its busy flag at once; the component form has its own generation, so an add that
//    answers after a project switch or after another page was selected only lands the created
//    component in the list of the page it was added to (when that page's components are shown) and
//    leaves the form, its error and its busy flag to whatever the screen holds now.
// 1: the component form and the conversion dialog offer the project's monitors and services; with
//    no project selected a monitor or service source cannot be sent (a manual one can, and a page
//    itself, being the organization's, can always be created).

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ isOrgAdmin: () => true }) }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsHolder.value }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const PAGES = "/api/v1/organizations/{orgID}/status-pages";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SERVICES = "/api/v1/projects/{projectID}/services";
const COMPONENTS = "/api/v1/status-pages/{pageID}/components";
const SUBSCRIBERS = "/api/v1/status-pages/{pageID}/subscribers";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.orgID ?? p.projectID ?? p.pageID ?? p.componentID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const page = (id: string, slug: string, title: string) => ({ id, slug, title, visibility: "public" });
const PAGE_A = page("sp-a", "alpha-status", "Alpha status");
const PAGE_A2 = page("sp-a2", "second-status", "Second status");
const monitor = (id: string, name: string) => ({ id, name });
const service = (id: string, name: string) => ({ service: { id, slug: id, name }, revision: 1, context_members: [], sli_members: [], epoch_seq: 1, repairing_count: 0 });
const component = (id: string, name: string, over: Obj = {}) => ({ id, name, source: "manual", manual_status: "operational", revision: 1, ...over });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const componentNames = (w: VueWrapper) => (vm(w).componentsList as Obj[]).map((c) => c.name);
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text)!;

const SOURCES_ERROR = "Could not load this project's monitors and services.";

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = reactive({
    init: () => Promise.resolve(),
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
  });
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.PATCH.mockImplementation(deferredCall("PATCH"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
  w = mount(StatusPagesView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
async function loadA(v: VueWrapper, pid = "pA") {
  take("GET", PAGES, "oA").resolve(ok([PAGE_A, PAGE_A2]));
  if (pid) {
    take("GET", MONITORS, pid).resolve(ok([monitor("m-a", "alpha-http")]));
    take("GET", SERVICES, pid).resolve(ok([service("sv-a", "alpha-service")]));
  }
  await flushPromises();
  expect(v.findAll('[data-testid="page-row"]')).toHaveLength(2);
}
async function selectPage(v: VueWrapper, slug: string, id: string, comps: unknown[]) {
  await v.get(`[data-testid="page-row"][data-slug="${slug}"]`).trigger("click");
  await flushPromises();
  take("GET", COMPONENTS, id).resolve(ok(comps));
  await flushPromises();
  take("GET", SUBSCRIBERS, id).resolve(ok([]));
  await flushPromises();
}
async function switchProject(pid: string) {
  ws().projectId = pid;
  await flushPromises();
}
async function addManual(v: VueWrapper, name: string) {
  vm(v).compForm.source = "manual";
  vm(v).compForm.name = name;
  await flushPromises();
  await button(v, "Add").trigger("click");
  await flushPromises();
}

describe("StatusPagesView · review 1 finding 3: a project switch and the component form", () => {
  it("a project switch drops the previous project's sources error at once", async () => {
    const v = await mountView();
    await loadA(v);
    await switchProject("pA2");
    take("GET", MONITORS, "pA2").reject(new Error("network"));
    take("GET", SERVICES, "pA2").resolve(ok([]));
    await flushPromises();
    expect(v.text()).toContain(SOURCES_ERROR);

    await switchProject("pA3");
    // Before pA3 answers: pA2's failure does not speak for pA3.
    expect(v.text()).not.toContain(SOURCES_ERROR);
  });

  it("a project switch drops the component form's error and busy flag at once", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", [component("c-a", "alpha-api")]);
    await addManual(v, "first");
    take("POST", COMPONENTS, "sp-a").resolve(fail(400, { error: "refused in pA" }));
    await flushPromises();
    expect(v.text()).toContain("refused in pA");
    await switchProject("pA2");
    expect(vm(v).compError).toBe("");
    expect(v.text()).not.toContain("refused in pA");

    await addManual(v, "second");
    expect(vm(v).addingComp).toBe(true);
    await switchProject("pA3");
    expect(vm(v).addingComp, "busy is the previous project's add").toBe(false);
  });

  it("an add that answers after a project switch lands in the page's list and leaves the form, its error and its busy flag alone", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", [component("c-a", "alpha-api")]);
    await addManual(v, "alpha-db");
    const first = take("POST", COMPONENTS, "sp-a");

    await switchProject("pA2");
    // The operator goes on in the new project: a second add is in flight, and a new name is typed.
    await addManual(v, "beta-db");
    const second = take("POST", COMPONENTS, "sp-a");
    vm(v).compForm.name = "typed-after";
    await flushPromises();

    first.resolve(ok(component("c-db", "alpha-db")));
    await flushPromises();
    // The component exists on this page: its row shows.
    expect(componentNames(v)).toEqual(["alpha-api", "alpha-db"]);
    // The form is the current one's: not cleared, not unblocked by the older answer.
    expect(vm(v).compForm.name).toBe("typed-after");
    expect(vm(v).compForm.source).toBe("manual");
    expect(vm(v).addingComp).toBe(true);

    second.resolve(ok(component("c-db2", "beta-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["alpha-api", "alpha-db", "beta-db"]);
    expect(vm(v).addingComp).toBe(false);
    expect(vm(v).compForm.name).toBe("");
  });

  it("a refused add that answers after a project switch shows no error", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", []);
    await addManual(v, "alpha-db");
    const first = take("POST", COMPONENTS, "sp-a");

    await switchProject("pA2");
    first.resolve(fail(400, { error: "refused in pA" }));
    await flushPromises();
    expect(vm(v).compError).toBe("");
    expect(v.text()).not.toContain("refused in pA");
    expect(vm(v).compForm.name).toBe("alpha-db");
  });

  it("an add that answers after another page was selected touches neither that page's list nor the form", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", [component("c-a", "alpha-api")]);
    await addManual(v, "alpha-db");
    const first = take("POST", COMPONENTS, "sp-a");

    await selectPage(v, "second-status", "sp-a2", [component("c-s", "second-api")]);
    expect(vm(v).addingComp, "the selection ends the previous page's add on screen").toBe(false);
    await addManual(v, "second-db");
    const second = take("POST", COMPONENTS, "sp-a2");
    vm(v).compForm.name = "typed-after";

    first.resolve(ok(component("c-db", "alpha-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["second-api"]);
    expect(vm(v).compForm.name).toBe("typed-after");
    expect(vm(v).addingComp).toBe(true);

    second.resolve(ok(component("c-db2", "second-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["second-api", "second-db"]);
    expect(vm(v).addingComp).toBe(false);
  });

  it("without any switch an add still lands, clears the form and ends the busy flag", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", []);
    await addManual(v, "alpha-db");
    take("POST", COMPONENTS, "sp-a").resolve(ok(component("c-db", "alpha-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["alpha-db"]);
    expect(vm(v).compForm.name).toBe("");
    expect(vm(v).addingComp).toBe(false);
  });
});

describe("StatusPagesView · review 1 finding 1: a monitor or service source needs a selected project", () => {
  it("with no project, Add is refused for a monitor or service source and offered for a manual one", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await selectPage(v, "alpha-status", "sp-a", []);
    vm(v).compForm.name = "api";
    vm(v).compForm.source = "monitor";
    await flushPromises();
    expect(button(v, "Add").attributes("disabled")).toBeDefined();
    expect(v.text()).toContain("No project is selected.");

    vm(v).compForm.source = "service";
    await flushPromises();
    expect(button(v, "Add").attributes("disabled")).toBeDefined();

    vm(v).compForm.source = "manual";
    await flushPromises();
    expect(button(v, "Add").attributes("disabled")).toBeUndefined();
  });

  it("with a project, Add is offered for a monitor source as before", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", []);
    vm(v).compForm.name = "api";
    vm(v).compForm.source = "monitor";
    await flushPromises();
    expect(button(v, "Add").attributes("disabled")).toBeUndefined();
    expect(v.text()).not.toContain("No project is selected.");
  });

  it("with no project, a conversion to a monitor or service it does not already hold cannot be previewed", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await selectPage(v, "alpha-status", "sp-a", [component("c-a", "alpha-api")]);
    await v.get('[data-testid="convert-component"]').trigger("click");
    await flushPromises();
    // A manual component opens on the service target, with nothing to choose from.
    expect(vm(v).convertTarget.source).toBe("service");
    expect(v.get('[data-testid="conversion-preview"]').attributes("disabled")).toBeDefined();

    vm(v).convertTarget.source = "manual";
    await flushPromises();
    expect(v.get('[data-testid="conversion-preview"]').attributes("disabled")).toBeUndefined();
  });

  it("with no project, a revert to the dormant binding the component already holds can still be previewed", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await selectPage(v, "alpha-status", "sp-a", [component("c-a", "alpha-api", { service_id: "sv-old" })]);
    await v.get('[data-testid="convert-component"]').trigger("click");
    await flushPromises();
    expect(vm(v).convertTarget.source).toBe("service");
    expect(v.get('[data-testid="conversion-preview"]').attributes("disabled")).toBeUndefined();
  });

  it("with no project, a page can still be created (pages are the organization's)", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    vm(v).showCreate = true;
    vm(v).pageForm.slug = "new-status";
    vm(v).pageForm.title = "New status";
    await flushPromises();
    expect(button(v, "Create").attributes("disabled")).toBeUndefined();
  });
});
