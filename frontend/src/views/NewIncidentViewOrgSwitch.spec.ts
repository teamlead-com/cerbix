import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import NewIncidentView from "@/views/NewIncidentView.vue";

// iter-0223: "Open an incident" across an organization or project switch. What is pinned: the form,
// its monitor list and its error belong to the workspace it was opened in — on a switch they are
// dropped at once and the form follows the new project; an incident created for A that answers after
// the switch (with the page still open, or already left for B's dashboard) neither navigates to A's
// incident nor shows its error, and no `finally` of it ends a create in flight for B.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routerMock = vi.hoisted(() => ({ push: vi.fn() }));
vi.mock("vue-router", () => ({ useRouter: () => routerMock }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true }) }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => Promise.resolve(),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [
            { id: "pA", name: "alpha" },
            { id: "pA2", name: "alpha-two" },
          ],
          transitionPending: false,
          transition: { generation: 1 },
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const CREATE = "/api/v1/projects/{projectID}/incidents";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? "", resolve, reject });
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

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const monitorOptions = (w: VueWrapper) => w.findAll("select")[1].findAll("option").map((o) => o.text());

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  routerMock.push.mockReset();
  pending = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
  w = mount(NewIncidentView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
/** ws.selectOrg: the project is cleared while B's projects are read, then B is published in one patch. */
async function switchOrg() {
  Object.assign(ws(), { projectId: "", projects: [], transitionPending: true, transition: { generation: 2 } });
  await flushPromises();
  Object.assign(ws(), {
    orgId: "oB",
    projectId: "pB",
    orgName: "Bravo",
    projectName: "beta",
    projects: [{ id: "pB", name: "beta" }],
    transitionPending: false,
  });
  await flushPromises();
}
/** Mounted on A with A's monitors read, the title typed and Open incident pressed. */
async function submitForA(): Promise<{ v: VueWrapper; create: Pending }> {
  const v = await mountView();
  take("GET", MONITORS, "pA").resolve(ok([{ id: "mA", name: "alpha-api" }]));
  await flushPromises();
  await v.find('input[type="text"]').setValue("Alpha outage");
  await v.find("form").trigger("submit");
  await flushPromises();
  return { v, create: take("POST", CREATE, "pA") };
}

describe("NewIncidentView across an organization or project switch (iter-0223)", () => {
  it("without a switch, a created incident opens (unchanged)", async () => {
    const { create } = await submitForA();
    create.resolve(ok({ id: "iA" }));
    await flushPromises();
    expect(routerMock.push).toHaveBeenCalledWith({ name: "incident", params: { id: "iA" } });
  });

  it("an incident created for A and answered after a switch, with the page open, does not open A's incident", async () => {
    const { v, create } = await submitForA();
    await switchOrg();
    take("GET", MONITORS, "pB").resolve(ok([]));
    await flushPromises();
    create.resolve(ok({ id: "iA" }));
    await flushPromises();
    expect(routerMock.push).not.toHaveBeenCalled();
    expect(vm(v).submitting).toBe(false);
  });

  it("an incident created for A and answered after the switch left the page does not navigate to it", async () => {
    const { create } = await submitForA();
    // AppShell navigates to B's dashboard: the page is gone before the workspace publishes B.
    w!.unmount();
    w = null;
    await switchOrg();
    create.resolve(ok({ id: "iA" }));
    await flushPromises();
    expect(routerMock.push).not.toHaveBeenCalled();
  });

  it("A's refusal answered after the switch is not shown on B", async () => {
    const { v, create } = await submitForA();
    await switchOrg();
    create.resolve(fail(400, { error: "title is too long" }));
    await flushPromises();
    expect(vm(v).error).toBe("");
    expect(v.text()).not.toContain("title is too long");
  });

  it("A's create ending after the switch does not end a create in flight for B", async () => {
    const { v, create } = await submitForA();
    await switchOrg();
    take("GET", MONITORS, "pB").resolve(ok([]));
    await flushPromises();
    await v.find('input[type="text"]').setValue("Bravo outage");
    await v.find("form").trigger("submit");
    await flushPromises();
    const createB = take("POST", CREATE, "pB");
    expect(vm(v).submitting).toBe(true);

    create.resolve(ok({ id: "iA" }));
    await flushPromises();
    expect(vm(v).submitting, "B's create owns the flag").toBe(true);
    expect(routerMock.push).not.toHaveBeenCalled();
    createB.resolve(ok({ id: "iB" }));
    await flushPromises();
    expect(routerMock.push).toHaveBeenCalledWith({ name: "incident", params: { id: "iB" } });
  });

  it("a switch clears the form, its error and its monitor list at once, and the form follows B's project", async () => {
    const v = await mountView();
    take("GET", MONITORS, "pA").resolve(ok([{ id: "mA", name: "alpha-api" }]));
    await flushPromises();
    await v.find('input[type="text"]').setValue("Half-typed alpha title");
    await v.find("textarea").setValue("alpha draft body");
    await v.findAll("select")[1].setValue("mA");
    vm(v).error = "refused for A";
    await flushPromises();

    await switchOrg();
    expect(vm(v).form.title).toBe("");
    expect(vm(v).form.body).toBe("");
    expect(vm(v).form.monitorId).toBe("");
    expect(vm(v).form.projectId).toBe("pB");
    expect(vm(v).error).toBe("");
    expect(monitorOptions(v)).not.toContain("alpha-api");
    take("GET", MONITORS, "pB").resolve(ok([{ id: "mB", name: "bravo-api" }]));
    await flushPromises();
    expect(monitorOptions(v)).toContain("bravo-api");
  });

  it("A's monitor list answered after B's does not replace it", async () => {
    const v = await mountView();
    const monitorsA = take("GET", MONITORS, "pA");
    await switchOrg();
    take("GET", MONITORS, "pB").resolve(ok([{ id: "mB", name: "bravo-api" }]));
    await flushPromises();
    monitorsA.resolve(ok([{ id: "mA", name: "alpha-api" }]));
    await flushPromises();
    expect(monitorOptions(v)).toContain("bravo-api");
    expect(monitorOptions(v)).not.toContain("alpha-api");
  });

  it("the monitor list of a project chosen in the form before another one does not replace the later one's", async () => {
    const v = await mountView();
    const monitorsA = take("GET", MONITORS, "pA");
    await v.findAll("select")[0].setValue("pA2");
    await flushPromises();
    take("GET", MONITORS, "pA2").resolve(ok([{ id: "mA2", name: "alpha-two-api" }]));
    await flushPromises();
    monitorsA.resolve(ok([{ id: "mA", name: "alpha-api" }]));
    await flushPromises();
    expect(monitorOptions(v)).toContain("alpha-two-api");
    expect(monitorOptions(v)).not.toContain("alpha-api");
  });
});
