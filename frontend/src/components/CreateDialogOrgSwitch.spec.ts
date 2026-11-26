import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import CreateDialog from "@/components/CreateDialog.vue";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";

// iter-0223: the create dialog (organization / project) across a switch. The dialog can be closed
// while its create is in flight and the operator can then move elsewhere; the late answer of that
// create must not select what it created, close a dialog opened since, navigate, or show its error on
// the screen of the organization or project the operator moved to.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerPush = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({ useRouter: () => ({ push: routerPush }) }));

type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void; reject: (e: unknown) => void };
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

let wrapper: VueWrapper | null = null;

function setup(kind: "org" | "project") {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ws = useWorkspace();
  const ui = useUi();
  ws.$patch({
    orgs: [
      { id: "oA", name: "Acme" },
      { id: "oB", name: "Bravo" },
    ],
    orgId: "oA",
    projects: [
      { id: "pA1", name: "alpha" },
      { id: "pA2", name: "beta" },
    ],
    projectId: "pA1",
    projectState: "ready",
    loaded: true,
  });
  ui.openCreate(kind);
  wrapper = mount(CreateDialog, { attachTo: document.body, global: { plugins: [pinia] } });
  return { ws, ui, w: wrapper };
}

async function fillAndSubmit(w: VueWrapper, name: string) {
  await w.get("#create-dialog-name").setValue(name);
  const submit = w.findAll("button").find((b) => /^Create (organization|project)$/.test(b.text()))!;
  await submit.trigger("click");
  await flushPromises();
}

beforeEach(() => {
  localStorage.clear();
  document.body.innerHTML = "";
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockImplementation((_path: string, opts: { params: { path: { orgID: string } } }) =>
    Promise.resolve({ data: [{ id: `${opts.params.path.orgID}-p`, name: "p" }] }),
  );
  routerPush.mockReset();
});

afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("CreateDialog across a switch", () => {
  it("does not switch to or navigate for an organization created before an organization switch", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const { ws, ui, w } = setup("org");
    await fillAndSubmit(w, "Org New");

    ui.closeCreate();
    expect(await ws.selectOrg("oB")).toBe(true);
    ui.openCreate("project");
    await flushPromises();

    created.resolve({ data: { id: "org-new", name: "Org New" } });
    await flushPromises();
    expect(ws.orgId).toBe("oB");
    expect(ui.createKind).toBe("project");
    expect(routerPush).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("changing organizations");
  });

  it("does not select, close a reopened dialog or navigate for a project created before a project switch", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const { ws, ui, w } = setup("project");
    await fillAndSubmit(w, "Gamma");

    ui.closeCreate();
    expect(ws.selectProject("pA2")).toBe(true);
    ui.openCreate("project");
    await flushPromises();

    created.resolve({ data: { id: "pA3", name: "Gamma" } });
    await flushPromises();
    expect(ws.projectId).toBe("pA2");
    expect(ui.createKind).toBe("project");
    expect(routerPush).not.toHaveBeenCalled();
    expect(w.text()).not.toContain("changing organizations");
  });

  it("does not show the error of a project create sent before an organization switch", async () => {
    const created = deferred<{ error: { error: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const { ws, ui, w } = setup("project");
    await fillAndSubmit(w, "Gamma");

    ui.closeCreate();
    expect(await ws.selectOrg("oB")).toBe(true);
    ui.openCreate("project");
    await flushPromises();

    created.resolve({ error: { error: "slug already exists" } });
    await flushPromises();
    expect(w.text()).not.toContain("slug already exists");
    expect(w.text()).not.toContain("changing organizations");
    expect(routerPush).not.toHaveBeenCalled();
  });

  it("still shows the error of a create answered in the same workspace", async () => {
    apiMock.POST.mockResolvedValueOnce({ error: { error: "slug already exists" } });
    const { w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(w.text()).toContain("slug already exists");
    expect(routerPush).not.toHaveBeenCalled();
  });

  it("releases the busy flag and says so when the create request throws", async () => {
    apiMock.POST.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    const { w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(w.text()).toContain("Create project");
    expect(w.text()).not.toContain("Creating…");
    expect(w.text()).toContain("Could not create the project.");
  });
});
