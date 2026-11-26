import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0223 review round 2 (sweep of finding 1): `select()` ended the component form's generation
// on every call, so clicking the page that is already selected — or the reselect after a reload of
// the pages — cut off an add still in flight on that same page: its refusal was lost, the busy flag
// went off early (a second Add could be sent) and a successful add left the form filled. The form
// now ends only when the selection moves to another page.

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


describe("StatusPagesView · review 2: reselecting the same page keeps its add", () => {
  it("clicking the page already selected keeps the add's busy flag, and its refusal still shows", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", []);
    await addManual(v, "alpha-db");
    const add = take("POST", COMPONENTS, "sp-a");

    await selectPage(v, "alpha-status", "sp-a", []);
    expect(vm(v).addingComp, "the same page's add is still in flight").toBe(true);

    add.resolve(fail(409, { error: "a component with this name exists" }));
    await flushPromises();
    expect(vm(v).compError).toContain("a component with this name exists");
    expect(vm(v).addingComp).toBe(false);
  });

  it("a successful add on the reselected page clears the form", async () => {
    const v = await mountView();
    await loadA(v);
    await selectPage(v, "alpha-status", "sp-a", []);
    await addManual(v, "alpha-db");
    const add = take("POST", COMPONENTS, "sp-a");

    await selectPage(v, "alpha-status", "sp-a", []);
    add.resolve(ok(component("c-db", "alpha-db")));
    await flushPromises();
    expect(componentNames(v)).toEqual(["alpha-db"]);
    expect(vm(v).compForm.name, "the form is cleared, inviting no duplicate").toBe("");
    expect(vm(v).addingComp).toBe(false);
  });
});
