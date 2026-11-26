import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SlaView from "@/views/SlaView.vue";

// iter-0223 review round 1, finding 7 (SlaView part): the "saved" flashes (the project objective's,
// and the ✓ on a monitor row) run on a timer. A project switch and the unmount clear those timers,
// so no timer of the previous project is left to fire into the next one (or into a view that is gone).
// Only setTimeout/clearTimeout are faked: flushPromises keeps its real setImmediate.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot /><slot name='actions' /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => wsHolder.value }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
const vm = (w: VueWrapper) => w.vm as unknown as Obj;

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  for (const f of Object.values(apiMock)) f.mockReset();
  wsHolder.value = reactive({
    init: () => Promise.resolve(),
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
    projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
    transitionPending: false,
  });
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/monitors")) return Promise.resolve({ data: [{ id: "mon-1", name: "api", type: "http", interval_seconds: 30 }] });
    if (path.endsWith("/sla")) return Promise.resolve({ data: { windows: [] } });
    return Promise.resolve({ data: [] });
  });
  apiMock.PUT.mockResolvedValue({ data: {} });
});
afterEach(() => {
  vi.clearAllTimers();
  vi.useRealTimers();
});

async function mountView(): Promise<VueWrapper> {
  const w = mount(SlaView);
  await flushPromises();
  return w;
}
async function saveProjectObjective(w: VueWrapper) {
  await w.get('[data-testid="project-objective-edit"]').trigger("click");
  await w.get('[data-testid="project-objective-input"]').setValue("99.9");
  await w.get('[data-testid="project-objective-save"]').trigger("click");
  await flushPromises();
  expect(vm(w).projSaved).toBe(true);
}
async function saveRow(w: VueWrapper) {
  const row = vm(w).rows[0];
  vm(w).editSlo(row);
  vm(w).draft = "99.9";
  await vm(w).saveSlo(row.monitor);
  await flushPromises();
  expect(vm(w).savedId).toBe("mon-1");
}
async function switchProject(pid: string) {
  (wsHolder.value as Obj).projectId = pid;
  await flushPromises();
}

describe("SlaView · review 1 finding 7: the saved flashes' timers", () => {
  it("a project switch clears the project objective's saved-flash timer", async () => {
    const w = await mountView();
    await saveProjectObjective(w);
    expect(vi.getTimerCount()).toBe(1);
    await switchProject("pB");
    expect(vi.getTimerCount(), "no timer of project A is left").toBe(0);
    expect(vm(w).projSaved).toBe(false);
    w.unmount();
  });

  it("a project switch clears a monitor row's saved-flash timer", async () => {
    const w = await mountView();
    await saveRow(w);
    expect(vi.getTimerCount()).toBe(1);
    await switchProject("pB");
    expect(vi.getTimerCount(), "no timer of project A is left").toBe(0);
    expect(vm(w).savedId).toBeNull();
    w.unmount();
  });

  it("the unmount clears both timers", async () => {
    const w = await mountView();
    await saveProjectObjective(w);
    await saveRow(w);
    expect(vi.getTimerCount()).toBe(2);
    w.unmount();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("without a switch the flashes still end on their own", async () => {
    const w = await mountView();
    await saveProjectObjective(w);
    await saveRow(w);
    vi.advanceTimersByTime(1600);
    expect(vm(w).savedId).toBeNull();
    expect(vm(w).projSaved).toBe(true);
    vi.advanceTimersByTime(900);
    expect(vm(w).projSaved).toBe(false);
    w.unmount();
  });
});

// Review round 1, finding 1 (SlaView part): `session.canProjectWrite` answers true for an organization
// admin or editor with an empty project id. With no project selected the page offers no write control
// and sends no project-scoped write (`/projects//sla-target`, `/maintenance`, `/sla-report`).
describe("SlaView · review 1 finding 1: no project, no write", () => {
  it("offers no objective editor or maintenance form and sends no project write without a project", async () => {
    (wsHolder.value as Obj).projectId = "";
    (wsHolder.value as Obj).projects = [];
    const w = await mountView();
    expect(vm(w).canWrite, "no write control without a project").toBe(false);
    expect(w.find('[data-testid="project-objective-edit"]').exists()).toBe(false);

    vm(w).projDraft = "99.9";
    await vm(w).saveProjectObjective();
    await vm(w).clearProjectObjective();
    await vm(w).toggleReport();
    await vm(w).addMaintenance();
    await vm(w).loadPreview();
    await flushPromises();
    const projectWrites = [apiMock.PUT, apiMock.POST, apiMock.DELETE]
      .flatMap((f) => f.mock.calls)
      .filter((c) => String(c[0]).includes("{projectID}"));
    expect(projectWrites, "no request to /projects//…").toEqual([]);
  });

  it("still offers the objective editor with a project selected", async () => {
    const w = await mountView();
    expect(vm(w).canWrite).toBe(true);
    expect(w.find('[data-testid="project-objective-edit"]').exists()).toBe(true);
  });
});
