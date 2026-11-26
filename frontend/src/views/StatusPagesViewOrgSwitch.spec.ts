import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0223: Status pages across an organization or project switch. Status pages, their components
// and subscribers belong to ONE organization; the monitors and services offered as component sources
// belong to ONE project. What is pinned: on a switch the previous tenant's lists, selection, forms,
// dialogs and messages are dropped at once, before the new answer, and no answer, error or `finally`
// of a request sent for the previous tenant (a read, a created page, an added component, a save, a
// delete, a conversion preview) changes the current one. Answers are resolved by hand, in reverse order.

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
const PAGE = "/api/v1/status-pages/{pageID}";
const PREVIEW = "/api/v1/components/{componentID}/conversion/preview";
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
const has = (method: string, path: string, key: string) => pending.some((p) => p.method === method && p.path === path && p.key === key);
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const page = (id: string, slug: string, title: string) => ({ id, slug, title, visibility: "public" });
const PAGE_A = page("sp-a", "alpha-status", "Alpha status");
const PAGE_B = page("sp-b", "bravo-status", "Bravo status");
const monitor = (id: string, name: string) => ({ id, name });
const service = (id: string, name: string) => ({ service: { id, slug: id, name }, revision: 1, context_members: [], sli_members: [], epoch_seq: 1, repairing_count: 0 });
const component = (id: string, name: string) => ({ id, name, source: "manual", manual_status: "operational", revision: 1 });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const pageSlugs = (w: VueWrapper) => w.findAll('[data-testid="page-row"]').map((r) => r.attributes("data-slug"));
const componentNames = (w: VueWrapper) => (vm(w).componentsList as Obj[]).map((c) => c.name);
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text)!;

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
/** Answers the first load of organization A / project pA. */
async function loadA(v: VueWrapper) {
  take("GET", PAGES, "oA").resolve(ok([PAGE_A]));
  take("GET", MONITORS, "pA").resolve(ok([monitor("m-a", "alpha-http")]));
  take("GET", SERVICES, "pA").resolve(ok([service("sv-a", "alpha-service")]));
  await flushPromises();
  expect(pageSlugs(v)).toEqual(["alpha-status"]);
}
async function selectA(v: VueWrapper) {
  await v.get('[data-testid="page-row"][data-slug="alpha-status"]').trigger("click");
  await flushPromises();
  take("GET", COMPONENTS, "sp-a").resolve(ok([component("c-a", "alpha-api")]));
  await flushPromises();
  take("GET", SUBSCRIBERS, "sp-a").resolve(ok([{ id: "sub-a", email: "a@example.com" }]));
  await flushPromises();
}
/** The workspace commits organization B with its own project, as `selectOrg` does: project first
 * emptied, then the organization and its project published in one patch. */
async function switchToB() {
  ws().projectId = "";
  await flushPromises();
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta" });
  await flushPromises();
}
async function loadB(v: VueWrapper) {
  take("GET", PAGES, "oB").resolve(ok([PAGE_B]));
  take("GET", MONITORS, "pB").resolve(ok([monitor("m-b", "beta-http")]));
  take("GET", SERVICES, "pB").resolve(ok([service("sv-b", "beta-service")]));
  await flushPromises();
  expect(pageSlugs(v)).toEqual(["bravo-status"]);
}
async function selectB(v: VueWrapper) {
  await v.get('[data-testid="page-row"][data-slug="bravo-status"]').trigger("click");
  await flushPromises();
  take("GET", COMPONENTS, "sp-b").resolve(ok([component("c-b", "beta-api")]));
  await flushPromises();
  take("GET", SUBSCRIBERS, "sp-b").resolve(ok([]));
  await flushPromises();
}

describe("StatusPagesView · organization switch drops A at once (iter-0223)", () => {
  it("A's pages, selection, components, subscribers, forms, dialogs and messages go before B answers", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    expect(componentNames(v)).toEqual(["alpha-api"]);
    expect(v.text()).toContain("a@example.com");
    // Everything a person can have open on A's screen.
    await button(v, "New page").trigger("click");
    vm(v).pageForm.slug = "half-typed";
    vm(v).pageForm.title = "Half typed";
    vm(v).createError = "refused for A";
    vm(v).compForm.name = "draft component";
    vm(v).compForm.monitor_id = "m-a";
    vm(v).compError = "component refused for A";
    vm(v).startEdit();
    vm(v).editForm.title = "edited A";
    vm(v).editError = "edit refused for A";
    vm(v).confirmDelete = true;
    vm(v).confirmRemoveSub = "sub-a";
    vm(v).startConvert(vm(v).componentsList[0]);
    vm(v).convertError = "conversion refused for A";
    vm(v).error = "Could not load status pages.";
    await flushPromises();

    await switchToB();
    expect(pageSlugs(v), "no page of A").toEqual([]);
    expect(vm(v).selected).toBeNull();
    expect(componentNames(v)).toEqual([]);
    expect(vm(v).subscribers).toEqual([]);
    expect(vm(v).monitors).toEqual([]);
    expect(vm(v).services).toEqual([]);
    expect(v.text()).not.toContain("alpha");
    expect(v.text()).not.toContain("a@example.com");
    expect(vm(v).showCreate).toBe(false);
    expect(vm(v).pageForm.slug).toBe("");
    expect(vm(v).pageForm.title).toBe("");
    expect(vm(v).createError).toBe("");
    expect(vm(v).compForm.name).toBe("");
    expect(vm(v).compForm.monitor_id).toBe("");
    expect(vm(v).compError).toBe("");
    expect(vm(v).editing).toBe(false);
    expect(vm(v).editForm.title).toBe("");
    expect(vm(v).editError).toBe("");
    expect(vm(v).confirmDelete).toBe(false);
    expect(vm(v).confirmRemoveSub).toBe("");
    expect(vm(v).convertFor).toBeNull();
    expect(vm(v).convertError).toBe("");
    expect(vm(v).error).toBe("");
    expect(vm(v).loading).toBe(true);
    expect(v.text()).toContain("Select a page to manage its components.");

    await loadB(v);
    expect(vm(v).loading).toBe(false);
    expect(v.text()).toContain("Bravo status");
  });
});

describe("StatusPagesView · late answers of the previous tenant (iter-0223)", () => {
  it("A → B with answers in reverse order (B, then A): A's pages, monitors and services never land on B", async () => {
    const v = await mountView();
    const pagesA = take("GET", PAGES, "oA");
    const monA = take("GET", MONITORS, "pA");
    const svcA = take("GET", SERVICES, "pA");
    await switchToB();
    await loadB(v);

    pagesA.resolve(ok([PAGE_A]));
    monA.resolve(ok([monitor("m-a", "alpha-http")]));
    svcA.resolve(ok([service("sv-a", "alpha-service")]));
    await flushPromises();
    expect(pageSlugs(v)).toEqual(["bravo-status"]);
    expect((vm(v).monitors as Obj[]).map((m) => m.id)).toEqual(["m-b"]);
    expect((vm(v).services as Obj[]).map((s) => s.service.id)).toEqual(["sv-b"]);
  });

  it("a previous organization's failed load shows no error on B and does not end B's loading", async () => {
    const v = await mountView();
    const pagesA = take("GET", PAGES, "oA");
    await switchToB();
    pagesA.reject(new Error("network down"));
    await flushPromises();
    expect(vm(v).error, "no error of A on B").toBe("");
    expect(vm(v).loading, "B is still loading").toBe(true);
    await loadB(v);
    expect(vm(v).loading).toBe(false);
  });

  it("a page's components and subscribers read for A that answer after the switch never land on B's page", async () => {
    const v = await mountView();
    await loadA(v);
    await v.get('[data-testid="page-row"][data-slug="alpha-status"]').trigger("click");
    await flushPromises();
    const compA = take("GET", COMPONENTS, "sp-a");
    await switchToB();
    await loadB(v);
    await selectB(v);
    compA.resolve(ok([component("c-a", "alpha-api")]));
    await flushPromises();
    expect(componentNames(v)).toEqual(["beta-api"]);
    expect(has("GET", SUBSCRIBERS, "sp-a"), "no subscriber read for A's page after the switch").toBe(false);
    expect(vm(v).selected.id).toBe("sp-b");
  });

  it("a load that fails for the current organization ends loading and says so", async () => {
    const v = await mountView();
    take("GET", PAGES, "oA").reject(new Error("network down"));
    take("GET", MONITORS, "pA").resolve(ok([]));
    take("GET", SERVICES, "pA").resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
    expect(vm(v).error).toBe("Could not load status pages.");
  });
});

describe("StatusPagesView · project switch within the organization (iter-0223)", () => {
  it("the previous project's monitors and services go at once, the new project's are read, and A-project's late answer is dropped", async () => {
    const v = await mountView();
    take("GET", PAGES, "oA").resolve(ok([PAGE_A]));
    const monA = take("GET", MONITORS, "pA");
    const svcA = take("GET", SERVICES, "pA");
    await flushPromises();

    ws().projectId = "pA2";
    await flushPromises();
    take("GET", MONITORS, "pA2").resolve(ok([monitor("m-a2", "second-http")]));
    take("GET", SERVICES, "pA2").resolve(ok([service("sv-a2", "second-service")]));
    await flushPromises();
    monA.resolve(ok([monitor("m-a", "alpha-http")]));
    svcA.resolve(ok([service("sv-a", "alpha-service")]));
    await flushPromises();
    expect((vm(v).monitors as Obj[]).map((m) => m.id)).toEqual(["m-a2"]);
    expect((vm(v).services as Obj[]).map((s) => s.service.id)).toEqual(["sv-a2"]);
    // The organization did not change: its pages stay.
    expect(pageSlugs(v)).toEqual(["alpha-status"]);
  });

  it("a project switch drops the chosen monitor/service binding and closes the conversion dialog that offered them", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    vm(v).compForm.name = "api";
    vm(v).compForm.monitor_id = "m-a";
    vm(v).compForm.service_id = "sv-a";
    vm(v).startConvert(vm(v).componentsList[0]);
    await flushPromises();
    expect(v.find('[data-testid="conversion-dialog"]').exists()).toBe(true);

    ws().projectId = "pA2";
    await flushPromises();
    expect(vm(v).monitors).toEqual([]);
    expect(vm(v).services).toEqual([]);
    expect(vm(v).compForm.monitor_id).toBe("");
    expect(vm(v).compForm.service_id).toBe("");
    expect(v.find('[data-testid="conversion-dialog"]').exists()).toBe(false);
    // The page is the organization's and stays selected.
    expect(vm(v).selected.id).toBe("sp-a");
  });

  it("with no project selected no project request is sent, and the pages still load", async () => {
    ws().projectId = "";
    const v = await mountView();
    expect(has("GET", MONITORS, "")).toBe(false);
    expect(apiMock.GET.mock.calls.filter((c) => String(c[0]).startsWith("/api/v1/projects/"))).toHaveLength(0);
    take("GET", PAGES, "oA").resolve(ok([PAGE_A]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
    expect(pageSlugs(v)).toEqual(["alpha-status"]);
    expect(v.text()).toContain("Select a page to manage its components.");
  });

  it("with no organization no request is sent and the empty list is shown", async () => {
    ws().orgId = "";
    ws().projectId = "";
    const v = await mountView();
    expect(apiMock.GET).not.toHaveBeenCalled();
    expect(vm(v).loading).toBe(false);
    expect(v.text()).toContain("No status pages yet.");
  });
});

describe("StatusPagesView · mutations started for A (iter-0223)", () => {
  it("a page created for A that answers after the switch is not listed, not selected, and does not end B's Creating…", async () => {
    const v = await mountView();
    await loadA(v);
    await button(v, "New page").trigger("click");
    vm(v).pageForm.slug = "new-a";
    vm(v).pageForm.title = "New A";
    await flushPromises();
    await button(v, "Create").trigger("click");
    await flushPromises();
    const createA = take("POST", PAGES, "oA");

    await switchToB();
    await loadB(v);
    expect(vm(v).creating).toBe(false);
    await button(v, "New page").trigger("click");
    vm(v).pageForm.slug = "new-b";
    vm(v).pageForm.title = "New B";
    await flushPromises();
    await button(v, "Create").trigger("click");
    await flushPromises();
    expect(vm(v).creating).toBe(true);

    createA.resolve(ok(page("sp-new-a", "new-a", "New A")));
    await flushPromises();
    expect(pageSlugs(v)).toEqual(["bravo-status"]);
    expect(vm(v).selected).toBeNull();
    expect(has("GET", COMPONENTS, "sp-new-a")).toBe(false);
    expect(vm(v).creating, "B's create still owns Creating…").toBe(true);
    expect(vm(v).showCreate).toBe(true);
    expect(vm(v).pageForm.slug).toBe("new-b");
  });

  it("a refused page create for A shows no error on B", async () => {
    const v = await mountView();
    await loadA(v);
    await button(v, "New page").trigger("click");
    vm(v).pageForm.slug = "new-a";
    vm(v).pageForm.title = "New A";
    await flushPromises();
    await button(v, "Create").trigger("click");
    await flushPromises();
    const createA = take("POST", PAGES, "oA");
    await switchToB();
    await loadB(v);
    createA.resolve(fail(409, { error: "slug taken in A" }));
    await flushPromises();
    expect(vm(v).createError).toBe("");
    expect(v.text()).not.toContain("slug taken in A");
  });

  it("a component added on A's page that answers after the switch is not added to B's page", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    vm(v).compForm.source = "manual";
    vm(v).compForm.name = "alpha-db";
    await flushPromises();
    await button(v, "Add").trigger("click");
    await flushPromises();
    const addA = take("POST", COMPONENTS, "sp-a");

    await switchToB();
    await loadB(v);
    await selectB(v);
    addA.resolve(ok(component("c-a2", "alpha-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["beta-api"]);
    expect(vm(v).addingComp).toBe(false);
  });

  it("an edit of A's page that answers after the switch neither selects nor reports it on B", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    vm(v).startEdit();
    vm(v).editForm.title = "Alpha renamed";
    await flushPromises();
    await button(v, "Save").trigger("click");
    await flushPromises();
    const patchA = take("PATCH", PAGE, "sp-a");

    await switchToB();
    await loadB(v);
    await selectB(v);
    patchA.resolve(ok({ ...PAGE_A, title: "Alpha renamed" }));
    await flushPromises();
    expect(vm(v).selected.id).toBe("sp-b");
    expect(v.text()).not.toContain("Alpha renamed");
    expect(vm(v).savingEdit).toBe(false);
  });

  it("a delete of A's page that answers after the switch does not deselect B's page or close B's confirmation", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    await button(v, "Delete").trigger("click");
    await button(v, "Confirm").trigger("click");
    await flushPromises();
    const deleteA = take("DELETE", PAGE, "sp-a");

    await switchToB();
    await loadB(v);
    await selectB(v);
    await button(v, "Delete").trigger("click");
    await flushPromises();
    expect(vm(v).confirmDelete).toBe(true);
    deleteA.resolve(ok(undefined));
    await flushPromises();
    expect(vm(v).selected?.id).toBe("sp-b");
    expect(componentNames(v)).toEqual(["beta-api"]);
    expect(vm(v).confirmDelete, "B's confirmation stays open").toBe(true);
  });

  it("a conversion preview for A's component that answers after the switch is not shown on B", async () => {
    const v = await mountView();
    await loadA(v);
    await selectA(v);
    await v.get('[data-testid="convert-component"]').trigger("click");
    await flushPromises();
    await v.get('[data-testid="conversion-preview"]').trigger("click");
    await flushPromises();
    const previewA = take("POST", PREVIEW, "c-a");

    await switchToB();
    await loadB(v);
    await selectB(v);
    await v.get('[data-testid="convert-component"]').trigger("click");
    await flushPromises();
    previewA.resolve(fail(409, { error: "preview refused for A" }));
    await flushPromises();
    expect(vm(v).convertFor?.id).toBe("c-b");
    expect(vm(v).convertError).toBe("");
    expect(v.find('[data-testid="conversion-result"]').exists()).toBe(false);
  });
});
