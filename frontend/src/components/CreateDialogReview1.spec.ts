import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import CreateDialog from "@/components/CreateDialog.vue";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";

// iter-0223 review 1: the create dialog has sessions. A session ends when the dialog is opened again
// (it can be closed by Escape or a click outside while its create is in flight), when its kind
// changes, and when the organization or project changes; each of these clears the busy flag and the
// error at once, and the answer of an ended session changes nothing: no error, no busy reset, no
// close, no navigation.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerPush = vi.hoisted(() => vi.fn());
vi.mock("vue-router", () => ({ useRouter: () => ({ push: routerPush }) }));

type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void };
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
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

const submitLabel = (w: VueWrapper) =>
  w.findAll("button").find((b) => /^(Creating…|Create (organization|project))$/.test(b.text()))!.text();

beforeEach(() => {
  localStorage.clear();
  document.body.innerHTML = "";
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  routerPush.mockReset();
});

afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
});

describe("CreateDialog sessions (review 1)", () => {
  it("closed by Escape while busy and opened again: the new session is not busy and the old error is not shown", async () => {
    const created = deferred<{ error: { error: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const { ui, w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(submitLabel(w)).toBe("Creating…");

    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    await flushPromises();
    expect(ui.createKind).toBe("");
    ui.openCreate("project");
    await flushPromises();
    expect(submitLabel(w)).toBe("Create project");

    created.resolve({ error: { error: "slug already exists" } });
    await flushPromises();
    expect(w.text()).not.toContain("slug already exists");
  });

  it("the success of an ended session does not close the reopened dialog or navigate", async () => {
    const created = deferred<{ data: { id: string; name: string } }>();
    apiMock.POST.mockImplementationOnce(() => created.promise);
    const { ui, w } = setup("project");
    await fillAndSubmit(w, "Gamma");

    ui.closeCreate();
    ui.openCreate("org");
    await flushPromises();

    created.resolve({ data: { id: "pA3", name: "Gamma" } });
    await flushPromises();
    expect(ui.createKind).toBe("org");
    expect(routerPush).not.toHaveBeenCalled();
  });

  it("a project switch clears the error and the busy flag, and the old answer does not end the new create", async () => {
    const first = deferred<{ error: { error: string } }>();
    const second = deferred<{ error: { error: string } }>();
    apiMock.POST.mockImplementationOnce(() => first.promise).mockImplementationOnce(() => second.promise);
    const { ws, w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(submitLabel(w)).toBe("Creating…");

    expect(ws.selectProject("pA2")).toBe(true);
    await flushPromises();
    expect(submitLabel(w)).toBe("Create project");

    await fillAndSubmit(w, "Delta");
    expect(submitLabel(w)).toBe("Creating…");
    first.resolve({ error: { error: "first refused" } });
    await flushPromises();
    expect(submitLabel(w), "the old answer does not release the new create").toBe("Creating…");
    expect(w.text()).not.toContain("first refused");

    second.resolve({ error: { error: "second refused" } });
    await flushPromises();
    expect(submitLabel(w)).toBe("Create project");
    expect(w.text()).toContain("second refused");
  });

  it("an error shown is cleared when the project changes", async () => {
    apiMock.POST.mockResolvedValueOnce({ error: { error: "slug already exists" } });
    const { ws, w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(w.text()).toContain("slug already exists");

    expect(ws.selectProject("pA2")).toBe(true);
    await flushPromises();
    expect(w.text()).not.toContain("slug already exists");
  });

  it("still shows the error of an organization create whose own switch could not load projects", async () => {
    apiMock.POST.mockResolvedValueOnce({ data: { id: "oN", name: "New" } });
    apiMock.GET.mockResolvedValueOnce({ error: { error: "boom" } });
    const { ws, ui, w } = setup("org");
    await fillAndSubmit(w, "New");
    expect(ws.orgId).toBe("oA");
    expect(ui.createKind).toBe("org");
    expect(w.text()).toContain("Could not load projects for the selected organization.");
    expect(submitLabel(w)).toBe("Create organization");
  });

  it("an organization create that went through closes the dialog and goes to the dashboard", async () => {
    apiMock.POST.mockResolvedValueOnce({ data: { id: "oN", name: "New" } });
    apiMock.GET.mockResolvedValueOnce({ data: [] });
    const { ws, ui, w } = setup("org");
    await fillAndSubmit(w, "New");
    expect(ws.orgId).toBe("oN");
    expect(ui.createKind).toBe("");
    expect(routerPush).toHaveBeenCalledWith({ name: "dashboard" });
  });

  it("a project create that went through closes the dialog and goes to the dashboard", async () => {
    apiMock.POST.mockResolvedValueOnce({ data: { id: "pA3", name: "Gamma" } });
    const { ws, ui, w } = setup("project");
    await fillAndSubmit(w, "Gamma");
    expect(ws.projectId).toBe("pA3");
    expect(ui.createKind).toBe("");
    expect(routerPush).toHaveBeenCalledWith({ name: "dashboard" });
  });
});
