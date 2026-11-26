import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";

import SlaView from "@/views/SlaView.vue";
import { useWorkspace } from "@/stores/workspace";

// iter-0223: the SLA page across an ORGANIZATION switch, as the store performs one: the project is
// emptied while the new organization's projects load, then the organization and its project are
// published together. SlaView.spec.ts pins the project switch; this pins that the organization
// switch reaches the same guard (the page is keyed by the project, and the project changes twice),
// and that a workspace with no project sends no project request and shows an empty state. These
// tests were green before iter-0223 touched anything: they record why SlaView needed no change.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot /><slot name='actions' /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({ canProjectWrite: () => true }),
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
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
          transitionPending: false,
        });
      }
      return wsHolder.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
const ws = () => useWorkspace() as unknown as Obj;

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
}
let pending: Pending[] = [];
let held = new Set<string>();
let calls: { method: string; path: string; key: string }[] = [];
const MONITORS = "/api/v1/projects/{projectID}/monitors";
const MAINT = "/api/v1/projects/{projectID}/maintenance";
const SLA_TARGET = "/api/v1/projects/{projectID}/sla-target";

const ok = (data: unknown) => ({ data, error: undefined });
const fail = (error: unknown) => ({ data: undefined, error });

function answer(path: string): unknown {
  if (path === "/api/v1/projects/{projectID}/sla") return ok({ windows: [] });
  if (path === "/api/v1/monitors/{monitorID}/sla") return ok({ windows: [] });
  return ok([]);
}
function call(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    const key = p.projectID ?? p.monitorID ?? "";
    calls.push({ method, path, key });
    if (!held.has(`${method} ${path}`)) return Promise.resolve(answer(path));
    return new Promise((resolve) => pending.push({ method, path, key, resolve }));
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}

/** The store's organization switch: the project is emptied, then org and project are published. */
async function switchOrg(org: string, project: string) {
  Object.assign(ws(), { projectId: "", transitionPending: true });
  await nextTick();
  await flushPromises();
  Object.assign(ws(), { orgId: org, projectId: project, transitionPending: false, projectName: project });
  await nextTick();
}

const monitor = (id: string, name: string) => ({ id, name, project_id: "p", type: "http", status: "up" });
const win = (id: string, reason: string) => ({
  id,
  reason,
  monitor_id: "",
  starts_at: new Date(Date.now() + 3600_000).toISOString(),
  ends_at: new Date(Date.now() + 7200_000).toISOString(),
});

beforeEach(() => {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  pending = [];
  held = new Set();
  calls = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(call("GET"));
  apiMock.POST.mockImplementation(call("POST"));
  apiMock.PUT.mockImplementation(call("PUT"));
  apiMock.PATCH.mockImplementation(call("PATCH"));
  apiMock.DELETE.mockImplementation(call("DELETE"));
});

describe("the SLA page across an organization switch", () => {
  it("drops the previous organization's answers when they arrive after the new one's", async () => {
    held.add(`GET ${MONITORS}`);
    held.add(`GET ${MAINT}`);
    const w = mount(SlaView);
    await flushPromises();
    const monitorsA = take("GET", MONITORS, "pA");
    const maintA = take("GET", MAINT, "pA");

    await switchOrg("oB", "pB");
    await flushPromises();
    take("GET", MONITORS, "pB").resolve(ok([monitor("mB", "beta-api")]));
    take("GET", MAINT, "pB").resolve(ok([win("wB", "beta-window")]));
    await flushPromises();
    monitorsA.resolve(ok([monitor("mA", "alpha-api")]));
    maintA.resolve(ok([win("wA", "alpha-window")]));
    await flushPromises();

    expect(w.text()).toContain("beta-api");
    expect(w.text()).toContain("beta-window");
    expect(w.text()).not.toContain("alpha-api");
    expect(w.text()).not.toContain("alpha-window");
  });

  it("shows no error from a project objective save refused after the organization switch", async () => {
    held.add(`PUT ${SLA_TARGET}`);
    const w = mount(SlaView);
    await flushPromises();
    await w.find('[data-testid="project-objective-edit"]').trigger("click");
    await w.find('[data-testid="project-objective-input"]').setValue("99.9");
    await w.find('[data-testid="project-objective-save"]').trigger("click");
    const save = take("PUT", SLA_TARGET, "pA");

    await switchOrg("oB", "pB");
    await flushPromises();
    save.resolve(fail({ error: "refused" }));
    await flushPromises();

    expect(w.text()).not.toContain("Could not save the project objective.");
    expect(w.find('[data-testid="project-objective-input"]').exists()).toBe(false);
  });

  it("sends no project request with no project selected, and shows the empty state", async () => {
    Object.assign(ws(), { projectId: "" });
    const w = mount(SlaView);
    await flushPromises();

    expect(calls.filter((c) => c.path.includes("{projectID}"))).toEqual([]);
    expect(w.text()).toContain("No monitors in this project yet.");
  });
});
