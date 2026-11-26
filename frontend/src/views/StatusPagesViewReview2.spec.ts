import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import StatusPagesView from "@/views/StatusPagesView.vue";

// iter-0223 review round 2, finding 3: the conversion dialog's "needs a project" rule takes the
// component's dormant binding into account. Without a project a monitor or service target is
// refused only when nothing is chosen AND the component holds no binding of that kind; choosing the
// "— keep … —" option (value "", sent as an omitted id, which the server reads as the dormant
// binding) previews. With a project nothing changes.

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
  body: unknown;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
const PAGES = "/api/v1/organizations/{orgID}/status-pages";
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const SERVICES = "/api/v1/projects/{projectID}/services";
const COMPONENTS = "/api/v1/status-pages/{pageID}/components";
const SUBSCRIBERS = "/api/v1/status-pages/{pageID}/subscribers";
const PREVIEW = "/api/v1/components/{componentID}/conversion/preview";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> }; body?: unknown }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve) => {
      pending.push({ method, path, key: p.orgID ?? p.projectID ?? p.pageID ?? p.componentID ?? "", body: opts?.body, resolve });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });

const page = (id: string, slug: string, title: string) => ({ id, slug, title, visibility: "public" });
const PAGE_A = page("sp-a", "alpha-status", "Alpha status");
const monitor = (id: string, name: string) => ({ id, name });
const service = (id: string, name: string) => ({ service: { id, slug: id, name }, revision: 1, context_members: [], sli_members: [], epoch_seq: 1, repairing_count: 0 });
const component = (id: string, name: string, over: Obj = {}) => ({ id, name, source: "manual", manual_status: "operational", revision: 1, ...over });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const NO_PROJECT = "No project is selected.";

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
async function loadA(v: VueWrapper, pid: string) {
  take("GET", PAGES, "oA").resolve(ok([PAGE_A]));
  if (pid) {
    take("GET", MONITORS, pid).resolve(ok([monitor("m-a", "alpha-http")]));
    take("GET", SERVICES, pid).resolve(ok([service("sv-a", "alpha-service")]));
  }
  await flushPromises();
}
async function openConversion(v: VueWrapper, comp: unknown) {
  await v.get('[data-testid="page-row"][data-slug="alpha-status"]').trigger("click");
  await flushPromises();
  take("GET", COMPONENTS, "sp-a").resolve(ok([comp]));
  await flushPromises();
  take("GET", SUBSCRIBERS, "sp-a").resolve(ok([]));
  await flushPromises();
  await v.get('[data-testid="convert-component"]').trigger("click");
  await flushPromises();
}
async function setTarget(v: VueWrapper, source: "monitor" | "service" | "manual") {
  await v.get('[data-testid="conversion-source"]').setValue(source);
  await flushPromises();
}
// The second select of the dialog: the service or monitor picker, whose first option is "keep" / "choose".
const bindingSelect = (v: VueWrapper) => v.findAll('[data-testid="conversion-dialog"] select')[1];
async function chooseFirstOption(v: VueWrapper) {
  const sel = bindingSelect(v);
  const first = sel.findAll("option")[0];
  expect(first.attributes("value")).toBe("");
  await sel.setValue("");
  await flushPromises();
  return first.text();
}
const previewButton = (v: VueWrapper) => v.get('[data-testid="conversion-preview"]');
async function clickPreview(v: VueWrapper) {
  await previewButton(v).trigger("click");
  await flushPromises();
}
const previews = () => pending.filter((p) => p.method === "POST" && p.path === PREVIEW);

describe("StatusPagesView · review 2 finding 3: the conversion's project rule and the dormant binding", () => {
  it("without a project, choosing “keep” on a component with a dormant service binding previews, the id omitted", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await openConversion(v, component("c-a", "alpha-api", { service_id: "sv-old" }));
    expect(vm(v).convertTarget.source).toBe("service");

    const label = await chooseFirstOption(v);
    expect(label).toContain("keep");
    expect(previewButton(v).attributes("disabled")).toBeUndefined();
    expect(v.find('[data-testid="conversion-no-project"]').exists()).toBe(false);

    await clickPreview(v);
    const sent = previews();
    expect(sent).toHaveLength(1);
    expect(sent[0].key).toBe("c-a");
    expect(sent[0].body).toEqual({ source: "service" });
  });

  it("without a project, choosing “keep” on a component with a dormant monitor binding previews, the id omitted", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await openConversion(v, component("c-a", "alpha-api", { monitor_id: "m-old" }));
    await setTarget(v, "monitor");

    const label = await chooseFirstOption(v);
    expect(label).toContain("keep");
    expect(previewButton(v).attributes("disabled")).toBeUndefined();
    expect(v.find('[data-testid="conversion-no-project"]').exists()).toBe(false);

    await clickPreview(v);
    const sent = previews();
    expect(sent).toHaveLength(1);
    expect(sent[0].body).toEqual({ source: "monitor" });
  });

  it("without a project, a monitor target of a component that holds only a dormant service is still refused", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await openConversion(v, component("c-a", "alpha-api", { service_id: "sv-old" }));
    await setTarget(v, "monitor");
    expect(previewButton(v).attributes("disabled")).toBeDefined();
    expect(v.get('[data-testid="conversion-no-project"]').text()).toBe(NO_PROJECT);
    await clickPreview(v);
    expect(previews()).toHaveLength(0);
  });

  it("without a project and without a dormant binding, nothing chosen keeps Preview blocked with “No project is selected.”", async () => {
    ws().projectId = "";
    const v = await mountView();
    await loadA(v, "");
    await openConversion(v, component("c-a", "alpha-api"));

    for (const target of ["service", "monitor"] as const) {
      await setTarget(v, target);
      const label = await chooseFirstOption(v);
      expect(label).toContain("choose");
      expect(previewButton(v).attributes("disabled"), target).toBeDefined();
      expect(v.get('[data-testid="conversion-no-project"]').text()).toBe(NO_PROJECT);
      // The guard is in runPreview too, not only on the button.
      await vm(v).runPreview();
      await flushPromises();
      expect(previews(), target).toHaveLength(0);
    }

    await setTarget(v, "manual");
    expect(previewButton(v).attributes("disabled")).toBeUndefined();
    expect(v.find('[data-testid="conversion-no-project"]').exists()).toBe(false);
  });

  it("with a project, “keep” and a chosen service preview as before", async () => {
    const v = await mountView();
    await loadA(v, "pA");
    await openConversion(v, component("c-a", "alpha-api", { service_id: "sv-old" }));

    await chooseFirstOption(v);
    expect(previewButton(v).attributes("disabled")).toBeUndefined();
    expect(v.find('[data-testid="conversion-no-project"]').exists()).toBe(false);
    await clickPreview(v);
    expect(previews()[0].body).toEqual({ source: "service" });
    take("POST", PREVIEW, "c-a").resolve(ok({ component: {}, proposed: {}, summary: {}, proposed_summary: {}, revision: 1, page_generation: 1 }));
    await flushPromises();

    await bindingSelect(v).setValue("sv-a");
    await flushPromises();
    await clickPreview(v);
    expect(previews()[0].body).toEqual({ source: "service", service_id: "sv-a" });
  });

  it("with a project, a component without a dormant binding is not refused for want of a project", async () => {
    const v = await mountView();
    await loadA(v, "pA");
    await openConversion(v, component("c-a", "alpha-api"));
    await setTarget(v, "monitor");
    expect(v.find('[data-testid="conversion-no-project"]').exists()).toBe(false);
    expect(previewButton(v).attributes("disabled")).toBeUndefined();
  });
});
